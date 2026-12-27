package api

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/HSSkyBoy/bsb-mirror/internal/store"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestDefaultServeStrategyIsLocalFirst(t *testing.T) {
	def := DefaultConfig()
	if def.ServeStrategy != "local-first" {
		t.Fatalf("expected DefaultConfig().ServeStrategy to be local-first, got %q", def.ServeStrategy)
	}
	envCfg := ConfigFrom(func(string) string { return "" })
	if envCfg.ServeStrategy != "local-first" {
		t.Fatalf("expected ConfigFrom empty env ServeStrategy=local-first, got %q", envCfg.ServeStrategy)
	}
}

func TestStandaloneModeZeroOutboundRequests(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Host = "127.0.0.1"
	cfg.Port = 0
	cfg.DataDir = t.TempDir()
	cfg.UpstreamPrimary = ""
	cfg.SyncEnabled = true

	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var outbound atomic.Int32
	srv.httpClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			outbound.Add(1)
			return nil, errors.New("should not perform outbound fetch in standalone mode")
		}),
	}

	addr, err := srv.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	baseURL := FormatListenURL(addr)

	// /api/ready
	resp, err := http.Get(baseURL + "/api/ready")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("/api/ready: status=%v err=%v", resp, err)
	}
	resp.Body.Close()

	// /api/status/uptime
	resp, err = http.Get(baseURL + "/api/status/uptime")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("/api/status/uptime failed: %v", err)
	}
	uptimeBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(strings.ToLower(ct), "text/plain") {
		t.Fatalf("unexpected uptime content-type: %q", ct)
	}
	if resp.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("missing CORS header")
	}
	if !regexp.MustCompile(`^\d+\.\d+$`).Match(uptimeBody) {
		t.Fatalf("unexpected uptime body: %q", string(uptimeBody))
	}

	// /api/status/db
	resp, err = http.Get(baseURL + "/api/status/db")
	if err != nil || resp.StatusCode != 200 {
		t.Fatal(err)
	}
	dbBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(dbBody) != "47" {
		t.Fatalf("expected db=47, got %q", string(dbBody))
	}

	// /api/status
	resp, err = http.Get(baseURL + "/api/status")
	if err != nil || resp.StatusCode != 200 {
		t.Fatal(err)
	}
	var statusObj map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&statusObj)
	resp.Body.Close()
	if statusObj["serveStrategy"] != "local-first" {
		t.Fatalf("expected serveStrategy=local-first, got %v", statusObj["serveStrategy"])
	}
	if _, ok := statusObj["loadavg"].([]any); !ok {
		t.Fatalf("expected loadavg slice, got %T", statusObj["loadavg"])
	}

	// /api/capabilities
	resp, err = http.Get(baseURL + "/api/capabilities")
	if err != nil {
		t.Fatal(err)
	}
	var capObj map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&capObj)
	resp.Body.Close()
	if capObj["upstreamConfigured"] != false || capObj["dataSource"] != "local" || capObj["writePolicy"] != "local-survival" {
		t.Fatalf("unexpected capabilities: %+v", capObj)
	}

	// POST /api/skipSegments in standalone mode
	bv := "BV1StandaloneOnly"
	prefix4 := store.VideoPrefix4(bv)
	postResp, err := http.Post(
		baseURL+"/api/skipSegments",
		"application/json",
		strings.NewReader(`{"videoID":"`+bv+`","cid":"12345","segments":[{"segment":[5,20],"category":"sponsor","actionType":"skip"}]}`),
	)
	if err != nil || postResp.StatusCode != 200 {
		t.Fatalf("POST /api/skipSegments failed: %v %v", postResp, err)
	}
	postResp.Body.Close()

	listResp, err := http.Get(baseURL + "/api/skipSegments/" + prefix4)
	if err != nil || listResp.StatusCode != 200 {
		t.Fatal(err)
	}
	var list []map[string]any
	_ = json.NewDecoder(listResp.Body).Decode(&list)
	listResp.Body.Close()
	if len(list) != 1 || list[0]["videoID"] != bv {
		t.Fatalf("unexpected skipSegments list: %+v", list)
	}

	if outbound.Load() != 0 {
		t.Fatalf("expected 0 outbound HTTP calls, got %d", outbound.Load())
	}
}

func TestOnlineCachingFilteringSurvivalOutageWritesAndVotes(t *testing.T) {
	bv1 := "BV1TestVideoAlpha"
	bv2 := "BV1TestVideoBeta"
	hash1 := store.HashHex(bv1)
	prefix4 := hash1[:4]

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		switch r.URL.Path {
		case "/api/skipSegments/" + prefix4:
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"videoID": bv1,
					"segments": []map[string]any{
						{
							"cid": "1001", "category": "sponsor", "actionType": "skip",
							"segment": []float64{10, 25}, "UUID": strings.Repeat("a", 65),
							"videoDuration": 120, "locked": 0, "votes": 2, "description": "ad",
						},
						{
							"cid": "1002", "category": "intro", "actionType": "skip",
							"segment": []float64{0, 8}, "UUID": strings.Repeat("b", 65),
							"videoDuration": 120, "locked": 0, "votes": 0, "description": "op",
						},
					},
				},
				{
					"videoID": bv2,
					"segments": []map[string]any{
						{
							"cid": "2001", "category": "sponsor", "actionType": "skip",
							"segment": []float64{5, 15}, "UUID": strings.Repeat("c", 65),
							"videoDuration": 90, "locked": 0, "votes": 0, "description": "other",
						},
					},
				},
			})
		case "/api/videoLabels/" + prefix4:
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"videoID": bv1, "segments": []map[string]any{{"category": "exclusive_access"}}},
			})
		case "/api/lockCategories/" + prefix4:
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"videoID": bv1, "hash": hash1, "reason": "locked", "categories": []string{"sponsor"}, "actionTypes": []string{"skip"}},
			})
		case "/api/portVideo/" + prefix4:
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"bvID": bv1, "cid": "1001", "ytbID": "dQw4w9WgXcQ", "UUID": strings.Repeat("d", 65), "votes": 3, "locked": 0},
			})
		case "/api/overview":
			_ = json.NewEncoder(w).Encode(map[string]any{"apiVersion": 1, "totals": map[string]any{"segments": 3}})
		case "/api/contentLabels":
			_ = json.NewEncoder(w).Encode(map[string]any{"videoID": r.URL.Query().Get("videoID")})
		case "/api/leaderboard":
			sort := r.URL.Query().Get("sort")
			if sort == "" {
				sort = "submissions"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"sort": sort})
		case "/api/ready":
			_, _ = w.Write([]byte("OK"))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("Not Found"))
		}
	}))

	cfg := DefaultConfig()
	cfg.Host = "127.0.0.1"
	cfg.Port = 0
	cfg.DataDir = t.TempDir()
	cfg.UpstreamPrimary = upstream.URL
	cfg.KVMaxEntries = 100
	cfg.SyncEnabled = false
	cfg.ProbeInterval = time.Minute

	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	addr, err := srv.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	baseURL := FormatListenURL(addr)

	// Online read-through
	rSkip, err := http.Get(baseURL + "/api/skipSegments/" + prefix4)
	if err != nil || rSkip.StatusCode != 200 || rSkip.Header.Get("X-BSB-Data-Source") != "upstream-live" {
		t.Fatalf("unexpected rSkip: %v", rSkip)
	}
	var skipList []map[string]any
	_ = json.NewDecoder(rSkip.Body).Decode(&skipList)
	rSkip.Body.Close()
	if len(skipList) != 2 {
		t.Fatalf("expected 2 videos, got %d", len(skipList))
	}

	for _, ep := range []string{
		"/api/videoLabels/" + prefix4,
		"/api/lockCategories/" + prefix4,
		"/api/portVideo/" + prefix4,
		"/api/overview",
	} {
		r, err := http.Get(baseURL + ep)
		if err != nil || r.StatusCode != 200 {
			t.Fatalf("%s failed: %v %v", ep, r, err)
		}
		r.Body.Close()
	}

	// Distinct query params for /api/leaderboard
	rSkips, _ := http.Get(baseURL + "/api/leaderboard?sort=skips")
	var m map[string]any
	_ = json.NewDecoder(rSkips.Body).Decode(&m)
	rSkips.Body.Close()
	if m["sort"] != "skips" {
		t.Fatalf("expected sort=skips, got %v", m)
	}
	rDef, _ := http.Get(baseURL + "/api/leaderboard")
	_ = json.NewDecoder(rDef.Body).Decode(&m)
	rDef.Body.Close()
	if m["sort"] != "submissions" {
		t.Fatalf("expected sort=submissions, got %v", m)
	}

	// Per-path KV cap under cache-busting query flooding
	labelKey := "/api/contentLabels?videoID=" + bv1
	if r, err := http.Get(baseURL + labelKey); err != nil || r.StatusCode != 200 {
		t.Fatal(err)
	} else {
		r.Body.Close()
	}
	for i := range 250 {
		r, err := http.Get(fmt.Sprintf("%s/api/overview?junk=%d", baseURL, i))
		if err != nil || r.StatusCode != 200 {
			t.Fatalf("overview flood %d failed: %v", i, err)
		}
		r.Body.Close()
	}
	stats, _ := srv.DB().Stats()
	if stats.KVEntries >= 220 {
		t.Fatalf("expected bounded KV entries < 220, got %d", stats.KVEntries)
	}
	if e, _ := srv.DB().GetKVCache("/api/overview"); e == nil {
		t.Fatal("/api/overview queryless entry must survive")
	}
	if e, _ := srv.DB().GetKVCache(labelKey); e == nil {
		t.Fatal("other path KV entry must survive")
	}

	// >4 hex prefix + categories filtering
	q := url.QueryEscape(`["sponsor"]`)
	rLong, _ := http.Get(fmt.Sprintf("%s/api/skipSegments/%s?categories=%s", baseURL, hash1[:8], q))
	if rLong.StatusCode != 200 || rLong.Header.Get("X-BSB-Data-Source") != "local-sqlite" {
		t.Fatalf("unexpected rLong: status=%d src=%q", rLong.StatusCode, rLong.Header.Get("X-BSB-Data-Source"))
	}
	var longJSON []map[string]any
	_ = json.NewDecoder(rLong.Body).Decode(&longJSON)
	rLong.Body.Close()
	if len(longJSON) != 1 || longJSON[0]["videoID"] != bv1 || len(longJSON[0]["segments"].([]any)) != 1 {
		t.Fatalf("unexpected longJSON: %+v", longJSON)
	}

	// ?videoID=&cid=
	rByVid, _ := http.Get(fmt.Sprintf("%s/api/skipSegments?videoID=%s&cid=1002", baseURL, bv1))
	var byVidJSON []map[string]any
	_ = json.NewDecoder(rByVid.Body).Decode(&byVidJSON)
	rByVid.Body.Close()
	if len(byVidJSON) != 1 || byVidJSON[0]["category"] != "intro" {
		t.Fatalf("unexpected byVidJSON: %+v", byVidJSON)
	}

	// KILL UPSTREAM COMPLETELY
	upstream.Close()

	for _, ep := range []string{
		"/api/ready",
		"/api/skipSegments/" + prefix4,
		"/api/videoLabels?videoID=" + bv1,
		"/api/lockCategories?videoID=" + bv1,
		"/api/portVideo?videoID=" + bv1 + "&cid=1001",
		"/api/overview",
	} {
		r, err := http.Get(baseURL + ep)
		if err != nil || r.StatusCode != 200 {
			t.Fatalf("offline cached GET %s failed: %v %v", ep, r, err)
		}
		r.Body.Close()
	}

	// Survival write
	postRes, err := http.Post(
		baseURL+"/api/skipSegments",
		"application/json",
		strings.NewReader(`{"videoID":"`+bv1+`","cid":"1001","userID":"local-test-user-id-1234567890123456","videoDuration":120,"segments":[{"segment":[40,55],"category":"selfpromo","actionType":"skip","description":"survival write"}]}`),
	)
	if err != nil || postRes.StatusCode != 200 {
		t.Fatalf("survival write failed: %v", err)
	}
	var created []map[string]any
	_ = json.NewDecoder(postRes.Body).Decode(&created)
	postRes.Body.Close()
	uuidCreated := created[0]["UUID"].(string)
	if !regexp.MustCompile(`^[a-f0-9]{65}$`).MatchString(uuidCreated) {
		t.Fatalf("unexpected UUID format: %q", uuidCreated)
	}

	rAfter, _ := http.Get(baseURL + "/api/skipSegments?videoID=" + bv1)
	var afterSegs []map[string]any
	_ = json.NewDecoder(rAfter.Body).Decode(&afterSegs)
	rAfter.Body.Close()
	foundCreated := false
	for _, s := range afterSegs {
		if s["UUID"] == uuidCreated {
			foundCreated = true
		}
	}
	if !foundCreated {
		t.Fatal("created survival segment not returned by GET /api/skipSegments")
	}

	// Survival downvote b* twice -> votes = -2 -> hidden
	voteTarget := strings.Repeat("b", 65)
	for range 2 {
		vr, err := http.Post(baseURL+"/api/voteOnSponsorTime?UUID="+voteTarget+"&type=0", "", nil)
		if err != nil || vr.StatusCode != 200 {
			t.Fatalf("vote failed: %v %v", vr, err)
		}
		vr.Body.Close()
	}
	rDown, _ := http.Get(baseURL + "/api/skipSegments?videoID=" + bv1)
	var downSegs []map[string]any
	_ = json.NewDecoder(rDown.Body).Decode(&downSegs)
	rDown.Body.Close()
	for _, s := range downSegs {
		if s["UUID"] == voteTarget {
			t.Fatalf("expected downvoted segment %s to be hidden", voteTarget)
		}
	}

	// /api/segmentInfo fallback
	rInfo, _ := http.Get(baseURL + "/api/segmentInfo?UUID=" + uuidCreated)
	if rInfo.StatusCode != 200 {
		t.Fatalf("expected 200 from /api/segmentInfo for survival segment, got %d", rInfo.StatusCode)
	}
	rInfo.Body.Close()

	// Survival viewed telemetry
	rViewed, _ := http.Post(baseURL+"/api/viewedVideoSponsorTime?UUID="+uuidCreated, "", nil)
	if rViewed.StatusCode != 200 {
		t.Fatalf("viewed failed: %d", rViewed.StatusCode)
	}
	rViewed.Body.Close()
}

func TestKVPruneErrorNonFatalAndBadLimitsWarn(t *testing.T) {
	var logBuf bytes.Buffer
	var logMu sync.Mutex
	logger := NewLogger("info", &lockedWriter{mu: &logMu, buf: &logBuf})

	cfg := ConfigFrom(func(k string) string {
		switch k {
		case "KV_MAX_ENTRIES":
			return "0"
		case "KV_MAX_ENTRIES_CONTENT_LABELS":
			return "abc"
		default:
			return ""
		}
	})
	_ = cfg

	for _, bad := range []string{"0", "1e20", "99999999999999999", "0.5", "150.9", "0x1388", "5e3", "-200"} {
		logMu.Lock()
		logBuf.Reset()
		logMu.Unlock()
		got := ResolveKVLimit("KV_MAX_ENTRIES", bad, 5000, logger)
		if got != 5000 {
			t.Fatalf("expected default 5000 for %q, got %d", bad, got)
		}
		logMu.Lock()
		logged := logBuf.String()
		logMu.Unlock()
		if !strings.Contains(logged, "KV_MAX_ENTRIES="+bad) {
			t.Fatalf("expected warning mentioning %q, got %q", bad, logged)
		}
	}
	logMu.Lock()
	logBuf.Reset()
	logMu.Unlock()
	if got := ResolveKVLimit("KV_MAX_ENTRIES_CONTENT_LABELS", "abc", 50000, logger); got != 50000 {
		t.Fatalf("expected 50000, got %d", got)
	}
	logMu.Lock()
	if !strings.Contains(logBuf.String(), "KV_MAX_ENTRIES_CONTENT_LABELS=abc is invalid; using default 50000") {
		t.Fatalf("unexpected log: %q", logBuf.String())
	}
	logMu.Unlock()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"q":%q}`, "?"+r.URL.RawQuery)
	}))
	defer upstream.Close()

	srvCfg := DefaultConfig()
	srvCfg.Host = "127.0.0.1"
	srvCfg.Port = 0
	srvCfg.DataDir = t.TempDir()
	srvCfg.UpstreamPrimary = upstream.URL
	srvCfg.SyncEnabled = false
	srvCfg.Logger = logger
	srv, err := New(srvCfg)
	if err != nil {
		t.Fatal(err)
	}
	srv.pruneKVPathFn = func(string, int64) (int64, error) {
		return 0, errors.New("SQLITE_BUSY: database is locked")
	}

	addr, err := srv.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	srv.WaitForStartupPrune()
	logMu.Lock()
	logBuf.Reset()
	logMu.Unlock()

	baseURL := FormatListenURL(addr)
	for i := range 101 {
		r, err := http.Get(fmt.Sprintf("%s/api/overview?n=%d", baseURL, i))
		if err != nil || r.StatusCode != 200 || r.Header.Get("X-BSB-Data-Source") != "upstream-live" {
			t.Fatalf("request %d failed: %v %v", i, r, err)
		}
		r.Body.Close()
	}
	logMu.Lock()
	if !strings.Contains(logBuf.String(), "pruneKvPath failed") {
		t.Fatalf("expected pruneKvPath failed warning, got %q", logBuf.String())
	}
	logMu.Unlock()
}

type lockedWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func TestStartupPruneBackgroundNonBlocking(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := store.Open(filepath.Join(tmpDir, "bsb-mirror.sqlite"), store.EnvTuning())
	if err != nil {
		t.Fatal(err)
	}
	for i := range 150 {
		_ = db.PutKVCache(fmt.Sprintf("/api/overview?n=%d", i), 200, "application/json", []byte("{}"), "", int64(i))
		_ = db.PutKVCache(fmt.Sprintf("/api/contentLabels?videoID=BV%d", i), 200, "application/json", []byte("{}"), "", int64(i))
	}
	_ = db.PutKVCache("/api/overview", 200, "application/json", []byte("{}"), "", 0)
	_ = db.Close()

	var logBuf bytes.Buffer
	var logMu sync.Mutex
	cfg := DefaultConfig()
	cfg.Host = "127.0.0.1"
	cfg.Port = 0
	cfg.DataDir = tmpDir
	cfg.SyncEnabled = false
	cfg.KVMaxEntries = 100
	cfg.Logger = NewLogger("info", &lockedWriter{mu: &logMu, buf: &logBuf})

	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	addr, err := srv.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	rReady, err := http.Get(FormatListenURL(addr) + "/api/ready")
	if err != nil || rReady.StatusCode != 200 {
		t.Fatalf("ready failed: %v", err)
	}
	rReady.Body.Close()

	if pruned := srv.WaitForStartupPrune(); pruned != 50 {
		t.Fatalf("expected 50 pruned on startup, got %d", pruned)
	}
	stats, _ := srv.DB().Stats()
	if stats.KVEntries != 251 {
		t.Fatalf("expected 251 KV entries left, got %d", stats.KVEntries)
	}
	if e, _ := srv.DB().GetKVCache("/api/contentLabels?videoID=BV0"); e == nil {
		t.Fatal("contentLabels entry should not be pruned")
	}
	if e, _ := srv.DB().GetKVCache("/api/overview"); e == nil {
		t.Fatal("queryless /api/overview should not be pruned")
	}
	if e, _ := srv.DB().GetKVCache("/api/overview?n=49"); e != nil {
		t.Fatal("oldest /api/overview?n=49 should be evicted")
	}
}

func TestDefaultOnDemandIgnoresLegacySyncEnabledAndUsesSWR304(t *testing.T) {
	bv := "BV1OnDemandOnly"
	prefix4 := store.VideoPrefix4(bv)

	var callsMu sync.Mutex
	var upstreamCalls []string
	var ifNoneMatches []string

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callsMu.Lock()
		upstreamCalls = append(upstreamCalls, r.URL.Path)
		ifNoneMatches = append(ifNoneMatches, r.Header.Get("If-None-Match"))
		callsMu.Unlock()

		if r.URL.Path == "/api/skipSegments/"+prefix4 {
			if r.Header.Get("If-None-Match") == `"etag-ondemand-1"` {
				w.Header().Set("ETag", `"etag-ondemand-1"`)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("ETag", `W/"etag-ondemand-1"`)
			_, _ = w.Write([]byte(`[{"videoID":"` + bv + `","segments":[{"cid":"3001","category":"sponsor","actionType":"skip","segment":[10,20],"UUID":"` + strings.Repeat("9", 65) + `","videoDuration":100,"locked":0,"votes":1,"description":"on-demand"}]}]`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer upstream.Close()

	cfg := ConfigFrom(func(k string) string {
		switch k {
		case "UPSTREAM_PRIMARY":
			return upstream.URL
		case "SYNC_ENABLED":
			return "true"
		case "CACHE_TTL_SEC":
			return "0.05"
		default:
			return ""
		}
	})
	cfg.Host = "127.0.0.1"
	cfg.Port = 0
	cfg.DataDir = t.TempDir()

	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	addr, err := srv.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	baseURL := FormatListenURL(addr)

	time.Sleep(120 * time.Millisecond)
	callsMu.Lock()
	if len(upstreamCalls) != 0 {
		t.Fatalf("expected 0 background scans, got %v", upstreamCalls)
	}
	callsMu.Unlock()

	rStatus, _ := http.Get(baseURL + "/api/status")
	var status map[string]any
	_ = json.NewDecoder(rStatus.Body).Decode(&status)
	rStatus.Body.Close()
	if status["sync"].(map[string]any)["mode"] != "on-demand" {
		t.Fatalf("expected sync mode on-demand, got %v", status["sync"])
	}

	// First fetch populates SQLite
	r1, _ := http.Get(baseURL + "/api/skipSegments/" + prefix4)
	r1.Body.Close()
	if r1.Header.Get("X-BSB-Data-Source") != "upstream-live" {
		t.Fatalf("expected upstream-live, got %q", r1.Header.Get("X-BSB-Data-Source"))
	}

	// Immediate second fetch hits local-sqlite with 0 upstream requests
	r2, _ := http.Get(baseURL + "/api/skipSegments/" + prefix4)
	r2.Body.Close()
	if r2.Header.Get("X-BSB-Data-Source") != "local-sqlite" {
		t.Fatalf("expected local-sqlite, got %q", r2.Header.Get("X-BSB-Data-Source"))
	}
	callsMu.Lock()
	if len(upstreamCalls) != 1 {
		t.Fatalf("expected 1 upstream call so far, got %d", len(upstreamCalls))
	}
	callsMu.Unlock()

	// After CacheTTL (50ms), fetch triggers async SWR 304
	time.Sleep(70 * time.Millisecond)
	r3, _ := http.Get(baseURL + "/api/skipSegments/" + prefix4)
	r3.Body.Close()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		callsMu.Lock()
		n := len(upstreamCalls)
		callsMu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	callsMu.Lock()
	defer callsMu.Unlock()
	if len(upstreamCalls) != 2 || ifNoneMatches[1] != `"etag-ondemand-1"` {
		t.Fatalf("expected SWR 304 refresh, calls=%v inm=%v", upstreamCalls, ifNoneMatches)
	}
}

func TestSyncDumpEndToEndThroughServer(t *testing.T) {
	bvDump := "BV1ServerDumpZip"
	prefixDump := store.VideoPrefix4(bvDump)

	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	w, _ := zw.Create("sponsorTimes.csv")
	_, _ = w.Write([]byte("videoID,cid,startTime,endTime,votes,locked,UUID,category,actionType,videoDuration,hidden,shadowHidden,description\n" +
		bvDump + ",888,15.0,30.0,3,0," + strings.Repeat("7", 65) + ",sponsor,skip,200,0,0,dump\n"))
	_ = zw.Close()

	dumpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == `"dump-srv-1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `W/"dump-srv-1"`)
		_, _ = w.Write(zipBuf.Bytes())
	}))
	defer dumpSrv.Close()

	cfg := DefaultConfig()
	cfg.Host = "127.0.0.1"
	cfg.Port = 0
	cfg.DataDir = t.TempDir()
	cfg.SyncMode = "dump"
	cfg.SyncDumpURL = dumpSrv.URL + "/database.zip"
	cfg.SyncEnabled = false

	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	addr, err := srv.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	res, err := srv.Syncer().SyncDump(srv.bgCtx)
	if err != nil || res.Status != 200 || res.Summary.SegmentsImported != 1 {
		t.Fatalf("unexpected dump sync result: %+v err=%v", res, err)
	}
	rSeg, _ := http.Get(FormatListenURL(addr) + "/api/skipSegments/" + prefixDump)
	var items []map[string]any
	_ = json.NewDecoder(rSeg.Body).Decode(&items)
	rSeg.Body.Close()
	if len(items) != 1 || items[0]["videoID"] != bvDump {
		t.Fatalf("unexpected items after dump: %+v", items)
	}
}

func TestLoggerFiltering(t *testing.T) {
	var buf bytes.Buffer
	l := NewLogger("error", &buf)
	l.Info("drop-info")
	l.Warn("drop-warn")
	l.Error("keep-err")
	out := buf.String()
	if strings.Contains(out, "drop-") || !strings.Contains(out, "keep-err") {
		t.Fatalf("unexpected error-level log output: %q", out)
	}

	buf.Reset()
	s := NewLogger("silent", &buf)
	s.Error("drop-silent")
	if buf.Len() != 0 {
		t.Fatalf("expected silent logger to drop everything, got %q", buf.String())
	}
}

func TestDualStackListenFallbackAndPortConflict(t *testing.T) {
	if got := FormatListenURL(&net.TCPAddr{IP: net.ParseIP("::"), Port: 9867}); got != "http://[::]:9867" {
		t.Fatalf("unexpected IPv6 FormatListenURL: %q", got)
	}
	if got := FormatListenURL(&net.TCPAddr{IP: net.ParseIP("0.0.0.0"), Port: 9867}); got != "http://0.0.0.0:9867" {
		t.Fatalf("unexpected IPv4 FormatListenURL: %q", got)
	}

	// Mock IPv6 unavailable on "::" -> automatic fallback to "0.0.0.0"
	var logBuf bytes.Buffer
	var logMu sync.Mutex
	cfg := DefaultConfig()
	cfg.Port = 0
	cfg.DataDir = t.TempDir()
	cfg.Logger = NewLogger("warn", &lockedWriter{mu: &logMu, buf: &logBuf})

	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var attempted []string
	srv.listenFn = func(network, address string) (net.Listener, error) {
		attempted = append(attempted, address)
		if strings.HasPrefix(address, "[::]:") {
			return nil, &net.OpError{Op: "listen", Net: network, Err: syscall.EAFNOSUPPORT}
		}
		return net.Listen(network, address)
	}
	addr, err := srv.Start()
	if err != nil {
		t.Fatalf("Start with IPv6 fallback failed: %v", err)
	}
	if len(attempted) != 2 || !strings.HasPrefix(attempted[0], "[::]:") || !strings.HasPrefix(attempted[1], "0.0.0.0:") {
		t.Fatalf("unexpected listen attempts: %v", attempted)
	}
	tcpAddr := addr.(*net.TCPAddr)
	if tcpAddr.IP.String() != "0.0.0.0" {
		t.Fatalf("expected 0.0.0.0 listener, got %v", tcpAddr.IP)
	}
	_ = srv.Close()

	// Port conflict (EADDRINUSE) must NOT be swallowed
	blocker, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()

	busyCfg := DefaultConfig()
	busyCfg.Host = "127.0.0.1"
	busyCfg.Port = blocker.Addr().(*net.TCPAddr).Port
	busyCfg.DataDir = t.TempDir()
	busySrv, err := New(busyCfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := busySrv.Start(); err == nil {
		_ = busySrv.Close()
		t.Fatal("expected Start on occupied port to return EADDRINUSE error")
	}
	_ = busySrv.DB().Close()
}

func TestVideoLabelsBatchAndProxyPassthrough(t *testing.T) {
	bv1 := "BV1xx411c7mD"
	bv2 := "BV1234567890"
	prefix1 := store.VideoPrefix4(bv1)
	prefix2 := store.VideoPrefix4(bv2)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/ready":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("OK"))
		case "/api/videoLabels/" + prefix1:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"videoID":"` + bv1 + `","segments":[{"cid":"1001","category":"sponsor","UUID":"u1","locked":0,"votes":3,"videoDuration":120}]}]`))
		case "/api/videoLabels/" + prefix2:
			w.WriteHeader(http.StatusNotFound)
		case "/api/portVideo":
			switch r.Header.Get("X-Test-Mode") {
			case "502":
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte("无法获取搬运片段，请稍后重试。"))
			default:
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte("无法获取YouTube视频信息，请重试。"))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	cfg := DefaultConfig()
	cfg.Port = 0
	cfg.DataDir = t.TempDir()
	cfg.UpstreamPrimary = upstream.URL
	cfg.Logger = NewLogger("silent", io.Discard)

	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	addr, err := srv.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	baseURL := "http://" + addr.String()

	// 1. Method validation for /api/videoLabels/batch
	if r, err := http.Get(baseURL + "/api/videoLabels/batch"); err != nil || r.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for GET /api/videoLabels/batch, got %v %v", r, err)
	} else {
		r.Body.Close()
	}

	// 2. Rejects query params, invalid BV IDs, and empty arrays
	for _, tc := range []struct {
		url  string
		body string
	}{
		{baseURL + "/api/videoLabels/batch?foo=1", `{"videoIDs":["` + bv1 + `"]}`},
		{baseURL + "/api/videoLabels/batch", `{"videoIDs":[]}`},
		{baseURL + "/api/videoLabels/batch", `{"videoIDs":["invalid"]}`},
		{baseURL + "/api/videoLabels/batch", `{"videoIDs":["` + bv1 + `"],"extra":1}`},
	} {
		r, err := http.Post(tc.url, "application/json", strings.NewReader(tc.body))
		if err != nil || r.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400 for %s %s, got %v %v", tc.url, tc.body, r, err)
		}
		r.Body.Close()
	}

	// 3. Valid batch dedupes in order, returns [] for unlabeled videos, and sets no-store
	rBatch, err := http.Post(
		baseURL+"/api/videoLabels/batch",
		"application/json",
		strings.NewReader(`{"videoIDs":["`+bv1+`","`+bv2+`","`+bv1+`"]}`),
	)
	if err != nil || rBatch.StatusCode != http.StatusOK {
		t.Fatalf("batch request failed: %v %v", rBatch, err)
	}
	if rBatch.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %q", rBatch.Header.Get("Cache-Control"))
	}
	var batchOut []map[string]any
	_ = json.NewDecoder(rBatch.Body).Decode(&batchOut)
	rBatch.Body.Close()
	if len(batchOut) != 2 || batchOut[0]["videoID"] != bv1 || len(batchOut[0]["segments"].([]any)) != 1 || batchOut[1]["videoID"] != bv2 || len(batchOut[1]["segments"].([]any)) != 0 {
		t.Fatalf("unexpected batch output: %+v", batchOut)
	}

	// 4. Generic proxied write endpoints pass through upstream 500 without tripping breaker
	for range 4 {
		rPort, err := http.Post(baseURL+"/api/portVideo", "application/json", strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(rPort.Body)
		rPort.Body.Close()
		if rPort.StatusCode != http.StatusInternalServerError || string(b) != "无法获取YouTube视频信息，请重试。" {
			t.Fatalf("expected passthrough 500 with upstream message, got %d %q", rPort.StatusCode, string(b))
		}
	}
	if srv.isUpstreamBlocked() {
		t.Fatal("upstream 500 on passthrough endpoint must not trip mirror circuit breaker")
	}

	// 5. Upstream unreachable still returns 503 upstream_offline, while cached batch still serves locally
	upstream.Close()

	rOfflineBatch, err := http.Post(
		baseURL+"/api/videoLabels/batch",
		"application/json",
		strings.NewReader(`{"videoIDs":["`+bv1+`","`+bv2+`"]}`),
	)
	if err != nil || rOfflineBatch.StatusCode != http.StatusOK {
		t.Fatalf("offline batch failed: %v %v", rOfflineBatch, err)
	}
	rOfflineBatch.Body.Close()

	rOfflinePort, err := http.Post(baseURL+"/api/portVideo", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	var offlineBody map[string]any
	_ = json.NewDecoder(rOfflinePort.Body).Decode(&offlineBody)
	rOfflinePort.Body.Close()
	if rOfflinePort.StatusCode != http.StatusServiceUnavailable || offlineBody["error"] != "upstream_offline" {
		t.Fatalf("expected 503 upstream_offline when upstream unreachable, got %d %+v", rOfflinePort.StatusCode, offlineBody)
	}
}
