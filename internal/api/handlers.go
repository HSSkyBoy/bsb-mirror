package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/HSSkyBoy/bsb-mirror/internal/store"
)

var (
	prefixRegex = regexp.MustCompile(`(?i)^[0-9a-f]{4,32}$`)
	bvIDRegex   = regexp.MustCompile(`^BV[0-9A-Za-z]{10}$`)
)

const maxVideoLabelBatch = 100

var kvCacheablePaths = map[string]bool{
	"/api/overview":                 true,
	"/api/communityStats":           true,
	"/api/leaderboard":              true,
	"/api/contentLabels/categories": true,
	"/api/contentLabels/list":       true,
	"/api/contentLabels":            true,
}

type trackingWriter struct {
	http.ResponseWriter
	wroteHeader bool
}

func (w *trackingWriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	w.ResponseWriter.WriteHeader(status)
}

func (w *trackingWriter) Write(body []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(body)
}

// ServeHTTP dispatches all mirror API and management routes.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	tw := &trackingWriter{ResponseWriter: w}
	defer func() {
		if recovered := recover(); recovered != nil {
			s.logger.Error("[server] unhandled panic", "panic", recovered)
			if !tw.wroteHeader {
				s.sendJSON(tw, r, http.StatusInternalServerError, map[string]any{"ok": false, "error": "internal_error"}, nil)
			}
		}
	}()
	s.handle(tw, r)
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	method := strings.ToUpper(r.Method)
	isHead := method == http.MethodHead
	path := r.URL.Path

	if method == http.MethodOptions {
		applyHeaders(w, corsHeaders(nil))
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if (method == http.MethodGet || isHead) && path == "/api/ready" {
		if err := s.db.HealthCheck(); err == nil {
			s.sendText(w, r, http.StatusOK, "OK", map[string]string{"X-BSB-Data-Source": "local-sqlite"})
		} else {
			s.sendText(w, r, http.StatusServiceUnavailable, "DB unavailable", nil)
		}
		return
	}

	if (method == http.MethodGet || isHead) && path == "/api/capabilities" {
		survival := s.isSurvivalMode()
		writePolicy := "upstream-proxy"
		if survival {
			if s.cfg.SurvivalWrites {
				writePolicy = "local-survival"
			} else {
				writePolicy = "disabled"
			}
		}
		dataSource := "mirror"
		if !s.hasUpstream {
			dataSource = "local"
		}
		s.sendJSON(w, r, http.StatusOK, map[string]any{
			"apiVersion":         1,
			"role":               "mirror",
			"readOnly":           survival && !s.cfg.SurvivalWrites,
			"writePolicy":        writePolicy,
			"dataSource":         dataSource,
			"upstreamConfigured": s.hasUpstream,
			"upstreamHealthy":    !survival,
			"survivalMode":       survival,
			"cidReplacement": map[string]any{
				"reporting":      false,
				"endpoint":       "/api/cidReplacement",
				"requiresVIP":    true,
				"singlePartOnly": true,
			},
			"contentLabels": map[string]any{
				"enabled":            true,
				"categoriesEndpoint": "/api/contentLabels/categories",
				"labelEndpoint":      "/api/contentLabels",
				"feedEndpoint":       "/api/contentLabels/list",
				"voteEndpoint":       "/api/contentLabels/vote",
			},
		}, map[string]string{"X-BSB-Data-Source": "mirror-capabilities"})
		return
	}

	if (method == http.MethodGet || isHead) && (path == "/api/status" || strings.HasPrefix(path, "/api/status/")) {
		statusObj := s.buildStatusPayload()
		if strings.HasPrefix(path, "/api/status/") {
			field := strings.TrimPrefix(path, "/api/status/")
			if field != "" {
				statusMap := statusAsMap(statusObj)
				if val, exists := statusMap[field]; exists {
					extra := map[string]string{"X-BSB-Data-Source": "mirror-status"}
					if field == "uptime" {
						s.sendText(w, r, http.StatusOK, fmt.Sprintf("%.3f", statusObj.Uptime), extra)
						return
					}
					switch val.(type) {
					case map[string]any, []any:
						s.sendJSON(w, r, http.StatusOK, val, extra)
					default:
						encoded, _ := json.Marshal(val)
						s.sendText(w, r, http.StatusOK, string(encoded), extra)
					}
					return
				}
			}
		}
		s.sendJSON(w, r, http.StatusOK, statusObj, map[string]string{"X-BSB-Data-Source": "mirror-status"})
		return
	}

	if (method == http.MethodGet || isHead) && (path == "/" || path == "/mirror" || path == "/mirror/") {
		statusObj := s.buildStatusPayload()
		rootMap := statusAsMap(statusObj)
		rootMap["service"] = "BilibiliSponsorBlock Standalone VPS Mirror"
		s.sendJSON(w, r, http.StatusOK, rootMap, map[string]string{"X-BSB-Data-Source": "mirror-status"})
		return
	}

	if strings.EqualFold(path, "/api/videoLabels/batch") {
		if method != http.MethodPost {
			w.Header().Set("Allow", "POST, OPTIONS")
			s.sendText(w, r, http.StatusMethodNotAllowed, "Method Not Allowed", nil)
			return
		}
		body, ok := s.readBody(w, r)
		if !ok {
			return
		}
		s.handleVideoLabelsBatch(w, r, body)
		return
	}

	if method == http.MethodGet || isHead {
		if path == "/api/skipSegments" {
			s.handleSkipSegmentsGet(w, r, "", false)
			return
		}
		if strings.HasPrefix(path, "/api/skipSegments/") {
			s.handleSkipSegmentsGet(w, r, strings.TrimPrefix(path, "/api/skipSegments/"), true)
			return
		}
		for _, endpoint := range []string{"videoLabels", "lockCategories", "portVideo"} {
			if path == "/api/"+endpoint {
				s.handleSecondaryPrefixGet(w, r, endpoint, "", false)
				return
			}
			if strings.HasPrefix(path, "/api/"+endpoint+"/") {
				s.handleSecondaryPrefixGet(w, r, endpoint, strings.TrimPrefix(path, "/api/"+endpoint+"/"), true)
				return
			}
		}
		if kvCacheablePaths[path] {
			s.handleKVGet(w, r)
			return
		}
	}

	var body []byte
	if method != http.MethodGet && !isHead {
		var ok bool
		if body, ok = s.readBody(w, r); !ok {
			return
		}
	}

	if method == http.MethodPost && path == "/api/skipSegments" {
		s.handlePostSkipSegments(w, r, body)
		return
	}
	if (method == http.MethodGet || method == http.MethodPost) && path == "/api/voteOnSponsorTime" {
		s.handleVote(w, r, method, body)
		return
	}
	if (method == http.MethodGet || method == http.MethodPost) && path == "/api/viewedVideoSponsorTime" {
		s.handleViewed(w, r, method, body)
		return
	}

	if !s.isUpstreamBlocked() {
		if wrote, _ := s.proxyUpstreamRequest(w, r, method, body, true); wrote {
			return
		}
	}

	if (method == http.MethodGet || isHead) && path == "/api/segmentInfo" {
		if s.handleSegmentInfo(w, r) {
			return
		}
	}

	s.sendJSON(w, r, http.StatusServiceUnavailable, map[string]any{
		"ok":           false,
		"error":        "upstream_offline",
		"survivalMode": true,
	}, map[string]string{"X-BSB-Data-Source": "local-survival"})
}

func (s *Server) readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	limited := http.MaxBytesReader(w, r.Body, maxBodyBytes)
	body, err := io.ReadAll(limited)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			s.sendText(w, r, http.StatusRequestEntityTooLarge, "Payload too large", nil)
			return nil, false
		}
		s.sendText(w, r, http.StatusBadRequest, err.Error(), nil)
		return nil, false
	}
	return body, true
}

func skipCacheRequested(r *http.Request) bool {
	value := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Skip-Cache")))
	return value == "1" || value == "true"
}

type prefixResolution struct {
	Snapshot *store.Snapshot
	Source   string
}

func emptySnapshot() *store.Snapshot {
	return &store.Snapshot{Items: []any{}}
}

func (s *Server) refreshPrefixFromUpstream(endpoint, prefix4 string) (*store.Snapshot, string, error) {
	key := endpoint + ":" + prefix4

	s.prefixMu.Lock()
	if existingCall, ok := s.prefixFlights[key]; ok {
		s.prefixMu.Unlock()
		<-existingCall.done
		return existingCall.snap, existingCall.source, existingCall.err
	}
	call := &prefixCall{done: make(chan struct{})}
	s.prefixFlights[key] = call
	s.prefixMu.Unlock()

	defer func() {
		s.prefixMu.Lock()
		delete(s.prefixFlights, key)
		s.prefixMu.Unlock()
		close(call.done)
	}()

	existing, _ := s.db.GetPrefixSnapshot(endpoint, prefix4)
	headers := http.Header{"Accept": []string{"application/json"}}
	if existing != nil {
		if etag := store.NormalizeStrongEtag(existing.Etag); etag != "" {
			headers.Set("If-None-Match", etag)
		}
	}

	res, err := s.fetchFromUpstream(s.bgCtx, "/api/"+endpoint+"/"+prefix4, http.MethodGet, headers, nil)
	if err != nil {
		call.err = err
		return nil, "", err
	}
	defer res.Body.Close()

	now := store.Now()
	respEtag := res.Header.Get("ETag")

	if res.StatusCode == http.StatusNotModified && existing != nil {
		if err := s.db.TouchPrefixSnapshot(endpoint, prefix4, respEtag, now); err != nil {
			call.err = err
			return nil, "", err
		}
		snap, err := s.db.GetPrefixSnapshot(endpoint, prefix4)
		call.snap, call.source, call.err = snap, "upstream-304", err
		return snap, "upstream-304", err
	}

	if res.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
		if _, err := s.db.PutPrefixSnapshot(endpoint, prefix4, []any{}, respEtag, now); err != nil {
			call.err = err
			return nil, "", err
		}
		snap, err := s.db.GetPrefixSnapshot(endpoint, prefix4)
		call.snap, call.source, call.err = snap, "upstream-live", err
		return snap, "upstream-live", err
	}

	if res.StatusCode < 200 || res.StatusCode >= 300 {
		call.err = fmt.Errorf("upstream %s/%s HTTP %d", endpoint, prefix4, res.StatusCode)
		return nil, "", call.err
	}

	raw, err := io.ReadAll(io.LimitReader(res.Body, 32*1024*1024))
	if err != nil {
		call.err = err
		return nil, "", err
	}
	if _, err := s.db.PutPrefixSnapshot(endpoint, prefix4, raw, respEtag, now); err != nil {
		call.err = err
		return nil, "", err
	}
	snap, err := s.db.GetPrefixSnapshot(endpoint, prefix4)
	call.snap, call.source, call.err = snap, "upstream-live", err
	return snap, "upstream-live", err
}

func (s *Server) scheduleBackgroundRefresh(endpoint, prefix4 string) {
	if s.closing.Load() || s.isUpstreamBlocked() {
		return
	}
	key := endpoint + ":" + prefix4

	s.swrMu.Lock()
	if s.closing.Load() || len(s.swrKeys) >= maxInflightSWR {
		s.swrMu.Unlock()
		return
	}
	if _, exists := s.swrKeys[key]; exists {
		s.swrMu.Unlock()
		return
	}
	s.swrKeys[key] = struct{}{}
	s.swrWG.Add(1)
	s.swrMu.Unlock()

	go func() {
		defer s.swrWG.Done()
		defer func() {
			s.swrMu.Lock()
			delete(s.swrKeys, key)
			s.swrMu.Unlock()
		}()
		_, _, _ = s.refreshPrefixFromUpstream(endpoint, prefix4)
	}()
}

func (s *Server) resolvePrefixSnapshot(endpoint, prefix4 string, skipCache bool) prefixResolution {
	existing, _ := s.db.GetPrefixSnapshot(endpoint, prefix4)

	if skipCache && !s.isUpstreamBlocked() {
		if snap, source, err := s.refreshPrefixFromUpstream(endpoint, prefix4); err == nil && snap != nil {
			return prefixResolution{Snapshot: snap, Source: source}
		}
		if existing != nil {
			return prefixResolution{Snapshot: existing, Source: "local-sqlite"}
		}
		return prefixResolution{Snapshot: emptySnapshot(), Source: "local-survival"}
	}

	if s.serveStrategy == "upstream-first" && !s.isUpstreamBlocked() {
		if snap, source, err := s.refreshPrefixFromUpstream(endpoint, prefix4); err == nil && snap != nil {
			return prefixResolution{Snapshot: snap, Source: source}
		}
		if existing != nil {
			return prefixResolution{Snapshot: existing, Source: "local-sqlite"}
		}
		return prefixResolution{Snapshot: emptySnapshot(), Source: "local-survival"}
	}

	if existing != nil {
		if timeSince(existing.UpdatedAt) > s.cfg.CacheTTL {
			s.scheduleBackgroundRefresh(endpoint, prefix4)
		}
		return prefixResolution{Snapshot: existing, Source: "local-sqlite"}
	}

	if !s.isUpstreamBlocked() {
		if snap, source, err := s.refreshPrefixFromUpstream(endpoint, prefix4); err == nil && snap != nil {
			return prefixResolution{Snapshot: snap, Source: source}
		}
	}

	return prefixResolution{Snapshot: emptySnapshot(), Source: "local-survival"}
}

func (s *Server) mergeAndFilterSkipSegments(
	snapshotItems []any,
	prefix4, fullPrefix, exactVideoID, cid string,
	categories, actionTypes []string,
) []map[string]any {
	byVideo := make(map[string][]map[string]any)
	var videoOrder []string
	var seenOrder []string
	seenUUIDs := make(map[string]struct{})

	addVideoSegment := func(videoID string, seg map[string]any) {
		if _, ok := byVideo[videoID]; !ok {
			videoOrder = append(videoOrder, videoID)
		}
		byVideo[videoID] = append(byVideo[videoID], seg)
	}

	for _, rawEntry := range snapshotItems {
		entry, ok := rawEntry.(map[string]any)
		if !ok {
			continue
		}
		vid := stringOf(entry["videoID"])
		segsAny, ok := entry["segments"].([]any)
		if vid == "" || !ok {
			continue
		}
		if exactVideoID != "" && vid != exactVideoID {
			continue
		}
		if len(fullPrefix) > 4 && !strings.HasPrefix(store.HashHex(vid), fullPrefix) {
			continue
		}
		for _, rawSeg := range segsAny {
			segMap, ok := rawSeg.(map[string]any)
			if !ok {
				continue
			}
			uuid := stringOf(segMap["UUID"])
			if uuid != "" {
				if _, seen := seenUUIDs[uuid]; !seen {
					seenUUIDs[uuid] = struct{}{}
					seenOrder = append(seenOrder, uuid)
				}
			}
			clone := make(map[string]any, len(segMap))
			for k, v := range segMap {
				clone[k] = v
			}
			addVideoSegment(vid, clone)
		}
	}

	var localRows []store.LocalSegment
	if exactVideoID != "" {
		localRows, _ = s.db.GetLocalSegmentsByVideo(exactVideoID)
	} else {
		localRows, _ = s.db.GetLocalSegmentsByPrefix(prefix4)
	}
	for _, row := range localRows {
		if len(fullPrefix) > 4 && !strings.HasPrefix(store.HashHex(row.VideoID), fullPrefix) {
			continue
		}
		if _, seen := seenUUIDs[row.UUID]; seen {
			continue
		}
		seenUUIDs[row.UUID] = struct{}{}
		seenOrder = append(seenOrder, row.UUID)
		addVideoSegment(row.VideoID, map[string]any{
			"cid":           row.CID,
			"category":      row.Category,
			"actionType":    row.ActionType,
			"segment":       []float64{row.StartTime, row.EndTime},
			"UUID":          row.UUID,
			"videoDuration": row.VideoDuration,
			"locked":        row.Locked,
			"votes":         row.Votes,
			"description":   row.Description,
		})
	}

	votesMap, _ := s.db.GetLocalVotesMap(seenOrder)
	output := make([]map[string]any, 0, len(videoOrder))

	for _, vid := range videoOrder {
		segs := byVideo[vid]
		filtered := make([]map[string]any, 0, len(segs))
		for _, seg := range segs {
			uuid := stringOf(seg["UUID"])
			delta := votesMap[uuid]
			effectiveVotes := toFloatDefaultZero(seg["votes"]) + float64(delta)
			if effectiveVotes <= -2 {
				continue
			}
			if cid != "" && stringOf(seg["cid"]) != cid {
				continue
			}
			if categories != nil && !slices.Contains(categories, stringOf(seg["category"])) {
				continue
			}
			if actionTypes != nil && !slices.Contains(actionTypes, stringOf(seg["actionType"])) {
				continue
			}
			if delta != 0 {
				seg["votes"] = effectiveVotes
			}
			filtered = append(filtered, seg)
		}
		if len(filtered) > 0 {
			output = append(output, map[string]any{
				"videoID":  vid,
				"segments": filtered,
			})
		}
	}
	return output
}

func (s *Server) handleSkipSegmentsGet(w http.ResponseWriter, r *http.Request, prefixParam string, hasPrefix bool) {
	query := r.URL.Query()
	skipCache := skipCacheRequested(r)
	categories, err := parseArrayParam(query, "category", "categories")
	if err != nil {
		s.sendText(w, r, http.StatusBadRequest, "Invalid query parameter format.", nil)
		return
	}
	actionTypes, err := parseArrayParam(query, "actionType", "actionTypes")
	if err != nil {
		s.sendText(w, r, http.StatusBadRequest, "Invalid query parameter format.", nil)
		return
	}

	if hasPrefix {
		if !prefixRegex.MatchString(prefixParam) {
			s.sendText(w, r, http.StatusBadRequest, "Hash prefix does not match format requirements.", nil)
			return
		}
		fullPrefix := strings.ToLower(prefixParam)
		prefix4 := fullPrefix[:4]
		result := s.resolvePrefixSnapshot("skipSegments", prefix4, skipCache)
		localRev := s.db.GetMeta("local_revision", "0")
		etag := fmt.Sprintf("\"mirror-skipSegments;%s;%d;%s\"", prefix4, snapshotVersion(result.Snapshot), localRev)

		if !skipCache && r.Header.Get("If-None-Match") == etag {
			applyHeaders(w, corsHeaders(map[string]string{"X-BSB-Data-Source": result.Source}))
			w.Header().Set("ETag", etag)
			w.Header().Set("Cache-Control", "no-cache")
			w.WriteHeader(http.StatusNotModified)
			return
		}

		output := s.mergeAndFilterSkipSegments(result.Snapshot.Items, prefix4, fullPrefix, "", "", categories, actionTypes)
		encoded, err := json.Marshal(output)
		if err != nil {
			s.sendJSON(w, r, http.StatusInternalServerError, map[string]any{"ok": false, "error": "internal_error"}, nil)
			return
		}
		cacheControl := "no-cache"
		if skipCache {
			cacheControl = "no-store"
		}
		applyHeaders(w, corsHeaders(map[string]string{"X-BSB-Data-Source": result.Source}))
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", cacheControl)
		w.Header().Set("ETag", etag)
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(encoded)
		}
		return
	}

	videoID := query.Get("videoID")
	if videoID == "" {
		s.sendText(w, r, http.StatusBadRequest, "videoID not specified", nil)
		return
	}
	cid := query.Get("cid")
	prefix4 := store.VideoPrefix4(videoID)
	result := s.resolvePrefixSnapshot("skipSegments", prefix4, skipCache)
	output := s.mergeAndFilterSkipSegments(result.Snapshot.Items, prefix4, "", videoID, cid, categories, actionTypes)
	var segments any = []any{}
	if len(output) > 0 {
		segments = output[0]["segments"]
	}
	s.sendJSON(w, r, http.StatusOK, segments, map[string]string{"X-BSB-Data-Source": result.Source})
}

func (s *Server) handleSecondaryPrefixGet(w http.ResponseWriter, r *http.Request, endpoint, prefixParam string, hasPrefix bool) {
	query := r.URL.Query()
	skipCache := skipCacheRequested(r)
	var actionTypes []string
	if endpoint == "lockCategories" {
		parsed, err := parseArrayParam(query, "actionType", "actionTypes")
		if err != nil {
			s.sendText(w, r, http.StatusBadRequest, "Invalid actionTypes parameter.", nil)
			return
		}
		actionTypes = parsed
		if actionTypes == nil {
			actionTypes = []string{"skip", "mute"}
		}
	}

	if hasPrefix {
		if !prefixRegex.MatchString(prefixParam) {
			s.sendText(w, r, http.StatusBadRequest, "Hash prefix does not match format requirements.", nil)
			return
		}
		fullPrefix := strings.ToLower(prefixParam)
		prefix4 := fullPrefix[:4]
		result := s.resolvePrefixSnapshot(endpoint, prefix4, skipCache)
		filtered := make([]any, 0, len(result.Snapshot.Items))
		for _, raw := range result.Snapshot.Items {
			item, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			vid := firstNonEmpty(stringOf(item["videoID"]), stringOf(item["bvID"]))
			if vid == "" {
				continue
			}
			if len(fullPrefix) > 4 && !strings.HasPrefix(store.HashHex(vid), fullPrefix) {
				continue
			}
			if endpoint == "lockCategories" {
				if rawActions, ok := item["actionTypes"].([]any); ok && actionTypes != nil {
					matched := false
					for _, a := range rawActions {
						if slices.Contains(actionTypes, stringOf(a)) {
							matched = true
							break
						}
					}
					if !matched {
						continue
					}
				}
			}
			filtered = append(filtered, item)
		}
		s.sendJSON(w, r, http.StatusOK, filtered, map[string]string{"X-BSB-Data-Source": result.Source})
		return
	}

	videoID := query.Get("videoID")
	if videoID == "" {
		s.sendText(w, r, http.StatusBadRequest, "videoID not specified", nil)
		return
	}
	prefix4 := store.VideoPrefix4(videoID)
	result := s.resolvePrefixSnapshot(endpoint, prefix4, skipCache)
	cid := query.Get("cid")
	extra := map[string]string{"X-BSB-Data-Source": result.Source}

	switch endpoint {
	case "videoLabels":
		var match map[string]any
		for _, raw := range result.Snapshot.Items {
			if m, ok := raw.(map[string]any); ok && stringOf(m["videoID"]) == videoID {
				match = m
				break
			}
		}
		var segments any = []any{}
		if match != nil && match["segments"] != nil {
			segments = match["segments"]
		}
		s.sendJSON(w, r, http.StatusOK, segments, extra)
	case "lockCategories":
		var match map[string]any
		for _, raw := range result.Snapshot.Items {
			if m, ok := raw.(map[string]any); ok && stringOf(m["videoID"]) == videoID {
				match = m
				break
			}
		}
		cats, hasCats := []any(nil), false
		if match != nil {
			cats, hasCats = match["categories"].([]any)
		}
		if match == nil || !hasCats || len(cats) == 0 {
			s.sendText(w, r, http.StatusNotFound, "Not Found", extra)
			return
		}
		s.sendJSON(w, r, http.StatusOK, map[string]any{
			"reason":      stringOf(match["reason"]),
			"categories":  cats,
			"actionTypes": actionTypes,
		}, extra)
	case "portVideo":
		var match map[string]any
		for _, raw := range result.Snapshot.Items {
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if (stringOf(m["bvID"]) == videoID || stringOf(m["videoID"]) == videoID) &&
				(cid == "" || stringOf(m["cid"]) == cid) {
				match = m
				break
			}
		}
		if match == nil {
			s.sendText(w, r, http.StatusNotFound, "Not Found", extra)
			return
		}
		s.sendJSON(w, r, http.StatusOK, match, extra)
	}
}

func (s *Server) handleKVGet(w http.ResponseWriter, r *http.Request) {
	key := r.URL.Path
	if r.URL.RawQuery != "" {
		key += "?" + r.URL.RawQuery
	}
	cached, _ := s.db.GetKVCache(key)
	shouldTryUpstream := !s.isUpstreamBlocked() &&
		(s.serveStrategy == "upstream-first" || cached == nil || timeSince(cached.UpdatedAt) > s.cfg.KVTTL)

	if shouldTryUpstream {
		headers := http.Header{"Accept": []string{"application/json"}}
		if cached != nil && cached.Etag != "" {
			headers.Set("If-None-Match", cached.Etag)
		}
		if res, err := s.fetchFromUpstream(r.Context(), key, http.MethodGet, headers, nil); err == nil {
			func() {
				defer res.Body.Close()
				if res.StatusCode == http.StatusNotModified && cached != nil {
					_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
					nextEtag := store.NormalizeStrongEtag(res.Header.Get("ETag"))
					if nextEtag == "" {
						nextEtag = cached.Etag
					}
					_ = s.db.PutKVCache(key, cached.Status, cached.ContentType, cached.Body, nextEtag, store.Now())
					applyHeaders(w, corsHeaders(map[string]string{"X-BSB-Data-Source": "local-kv-304"}))
					w.Header().Set("Content-Type", cached.ContentType)
					w.Header().Set("Cache-Control", "public, max-age=60")
					w.WriteHeader(cached.Status)
					if r.Method != http.MethodHead {
						_, _ = w.Write(cached.Body)
					}
					return
				}
				if res.StatusCode >= 200 && res.StatusCode < 300 {
					body, readErr := io.ReadAll(io.LimitReader(res.Body, 16*1024*1024))
					if readErr == nil {
						ct := res.Header.Get("Content-Type")
						if ct == "" {
							ct = "application/json; charset=utf-8"
						}
						_ = s.db.PutKVCache(key, res.StatusCode, ct, body, res.Header.Get("ETag"), store.Now())
						applyHeaders(w, corsHeaders(map[string]string{"X-BSB-Data-Source": "upstream-live"}))
						w.Header().Set("Content-Type", ct)
						w.Header().Set("Cache-Control", "public, max-age=60")
						w.WriteHeader(res.StatusCode)
						if r.Method != http.MethodHead {
							_, _ = w.Write(body)
						}
						s.recordKVPruneWrite(r.URL.Path, r.URL.RawQuery != "")
						return
					}
				}
				_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
				cached = nil // handled check: wait below only runs if not returned
			}()
			if tw, ok := w.(*trackingWriter); ok && tw.wroteHeader {
				return
			}
			// Re-fetch cached cleanly in case upstream returned 500 or failed mid-read.
			cached, _ = s.db.GetKVCache(key)
		}
	}

	if cached != nil {
		applyHeaders(w, corsHeaders(map[string]string{"X-BSB-Data-Source": "local-kv-fallback"}))
		w.Header().Set("Content-Type", cached.ContentType)
		w.Header().Set("Cache-Control", "public, max-age=30")
		w.WriteHeader(cached.Status)
		if r.Method != http.MethodHead {
			_, _ = w.Write(cached.Body)
		}
		return
	}

	s.sendJSON(w, r, http.StatusServiceUnavailable, map[string]any{
		"ok":    false,
		"error": "upstream_unavailable_no_cache",
	}, map[string]string{"X-BSB-Data-Source": "local-survival"})
}

func (s *Server) recordKVPruneWrite(pathname string, hasQuery bool) {
	s.kvMu.Lock()
	if hasQuery {
		s.kvDirtyPaths[pathname] = struct{}{}
	}
	s.kvPutsSincePrune++
	var toPrune []string
	if s.kvPutsSincePrune >= 100 {
		s.kvPutsSincePrune = 0
		for p := range s.kvDirtyPaths {
			toPrune = append(toPrune, p)
		}
		clear(s.kvDirtyPaths)
	}
	s.kvMu.Unlock()

	for _, p := range toPrune {
		limit := s.cfg.KVMaxEntries
		if p == "/api/contentLabels" {
			limit = s.cfg.KVMaxEntriesContentLabels
		}
		if _, err := s.pruneKVPathFn(p, limit); err != nil {
			s.logger.Warn("[kv] pruneKvPath failed", "path", p, "err", err)
		}
	}
}

func (s *Server) handleVideoLabelsBatch(w http.ResponseWriter, r *http.Request, body []byte) {
	if r.URL.RawQuery != "" {
		s.sendText(w, r, http.StatusBadRequest, "Expected a JSON object with 1 to 100 videoIDs.", map[string]string{
			"Cache-Control": "no-store",
		})
		return
	}

	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil || len(payload) != 1 {
		s.sendText(w, r, http.StatusBadRequest, "Expected a JSON object with 1 to 100 videoIDs.", map[string]string{
			"Cache-Control": "no-store",
		})
		return
	}
	rawIDs, ok := payload["videoIDs"].([]any)
	if !ok || len(rawIDs) == 0 || len(rawIDs) > maxVideoLabelBatch {
		s.sendText(w, r, http.StatusBadRequest, "Expected a JSON object with 1 to 100 videoIDs.", map[string]string{
			"Cache-Control": "no-store",
		})
		return
	}

	ids := make([]string, 0, len(rawIDs))
	seen := make(map[string]bool, len(rawIDs))
	for _, value := range rawIDs {
		id, ok := value.(string)
		if !ok || !bvIDRegex.MatchString(id) {
			s.sendText(w, r, http.StatusBadRequest, "Invalid videoID.", map[string]string{
				"Cache-Control": "no-store",
			})
			return
		}
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}

	skipCache := r.Header.Get("X-Skip-Cache") == "1"
	byPrefix := make(map[string]*store.Snapshot)
	for _, id := range ids {
		prefix4 := store.VideoPrefix4(id)
		if _, loaded := byPrefix[prefix4]; loaded {
			continue
		}
		res := s.resolvePrefixSnapshot("videoLabels", prefix4, skipCache)
		byPrefix[prefix4] = res.Snapshot
	}

	out := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		prefix4 := store.VideoPrefix4(id)
		var segments any = []any{}
		if snap := byPrefix[prefix4]; snap != nil {
			for _, raw := range snap.Items {
				if m, ok := raw.(map[string]any); ok && stringOf(m["videoID"]) == id && m["segments"] != nil {
					segments = m["segments"]
					break
				}
			}
		}
		out = append(out, map[string]any{
			"videoID":  id,
			"segments": segments,
		})
	}

	s.sendJSON(w, r, http.StatusOK, out, map[string]string{
		"Cache-Control":     "no-store",
		"X-BSB-Data-Source": "local-batch",
	})
}

func (s *Server) proxyUpstreamRequest(w http.ResponseWriter, r *http.Request, method string, body []byte, passthrough5xx bool) (bool, int) {
	forwardHeaders := make(http.Header)
	for _, key := range []string{
		"Accept",
		"Accept-Language",
		"Authorization",
		"Content-Type",
		"User-Agent",
		"X-Ext-Version",
	} {
		if vals := r.Header.Values(key); len(vals) > 0 {
			for _, v := range vals {
				forwardHeaders.Add(key, v)
			}
		}
	}
	pathAndSearch := r.URL.Path
	if r.URL.RawQuery != "" {
		pathAndSearch += "?" + r.URL.RawQuery
	}
	res, err := s.fetchFromUpstreamWithFailurePolicy(r.Context(), pathAndSearch, method, forwardHeaders, body, !passthrough5xx)
	if err != nil {
		return false, 0
	}
	defer res.Body.Close()

	if !passthrough5xx && res.StatusCode >= 500 {
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
		return false, res.StatusCode
	}

	respBody, err := io.ReadAll(io.LimitReader(res.Body, 32*1024*1024))
	if err != nil {
		return false, 0
	}
	ct := res.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/json; charset=utf-8"
	}
	applyHeaders(w, corsHeaders(map[string]string{"X-BSB-Data-Source": "upstream-proxy"}))
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(res.StatusCode)
	if r.Method != http.MethodHead {
		_, _ = w.Write(respBody)
	}
	return true, res.StatusCode
}

func (s *Server) handlePostSkipSegments(w http.ResponseWriter, r *http.Request, body []byte) {
	if !s.isUpstreamBlocked() {
		if wrote, status := s.proxyUpstreamRequest(w, r, http.MethodPost, body, false); wrote {
			if status >= 200 && status < 300 {
				var parsed map[string]any
				if len(body) > 0 {
					_ = json.Unmarshal(body, &parsed)
				}
				vid := firstNonEmpty(stringOf(parsed["videoID"]), r.URL.Query().Get("videoID"))
				if vid != "" {
					s.scheduleBackgroundRefresh("skipSegments", store.VideoPrefix4(vid))
				}
			}
			return
		}
	}

	if !s.cfg.SurvivalWrites {
		s.sendJSON(w, r, http.StatusServiceUnavailable, map[string]any{
			"ok":    false,
			"error": "mirror_read_only_offline",
		}, nil)
		return
	}

	parsed := map[string]any{}
	if len(body) > 0 {
		if err := json.Unmarshal(body, &parsed); err != nil {
			s.sendText(w, r, http.StatusBadRequest, "Invalid JSON body.", nil)
			return
		}
	}
	query := r.URL.Query()
	videoID := strings.TrimSpace(firstNonEmpty(stringOf(parsed["videoID"]), query.Get("videoID")))
	cid := strings.TrimSpace(firstNonEmpty(stringOf(parsed["cid"]), query.Get("cid")))
	userID := strings.TrimSpace(firstNonEmpty(stringOf(parsed["userID"]), query.Get("userID")))
	videoDuration := toFloatDefaultZero(parsed["videoDuration"])
	if parsed["videoDuration"] == nil && query.Has("videoDuration") {
		videoDuration = toFloatDefaultZero(query.Get("videoDuration"))
	}

	var rawSegments []map[string]any
	if segSlice, ok := parsed["segments"].([]any); ok {
		for _, item := range segSlice {
			if m, ok := item.(map[string]any); ok {
				rawSegments = append(rawSegments, m)
			} else {
				s.sendText(w, r, http.StatusBadRequest, "Invalid segment tuple.", nil)
				return
			}
		}
	} else if query.Has("startTime") && query.Has("endTime") {
		rawSegments = []map[string]any{{
			"segment":     []any{query.Get("startTime"), query.Get("endTime")},
			"category":    defaultString(query.Get("category"), "sponsor"),
			"actionType":  defaultString(query.Get("actionType"), "skip"),
			"description": query.Get("description"),
		}}
	}

	if videoID == "" || len(rawSegments) == 0 {
		s.sendText(w, r, http.StatusBadRequest, "Invalid submission payload.", nil)
		return
	}

	prefix4 := store.VideoPrefix4(videoID)
	hashedUser := ""
	if userID != "" {
		hashedUser = store.HashHex(userID)
	}

	created := make([]map[string]any, 0, len(rawSegments))
	for _, item := range rawSegments {
		segSlice, ok := item["segment"].([]any)
		if !ok || len(segSlice) != 2 {
			s.sendText(w, r, http.StatusBadRequest, "Invalid segment tuple.", nil)
			return
		}
		startTime := toFloat(segSlice[0])
		endTime := toFloat(segSlice[1])
		category := strings.TrimSpace(stringOf(item["category"]))
		actionType := strings.TrimSpace(stringOf(item["actionType"]))
		if actionType == "" {
			actionType = "skip"
		}
		if math.IsNaN(startTime) || math.IsInf(startTime, 0) ||
			math.IsNaN(endTime) || math.IsInf(endTime, 0) ||
			startTime < 0 || endTime < startTime || category == "" {
			s.sendText(w, r, http.StatusBadRequest, "Invalid segment bounds or category.", nil)
			return
		}

		uuid := generateSegmentUUID()
		err := s.db.InsertLocalSegment(store.LocalSegment{
			UUID:          uuid,
			Prefix:        prefix4,
			VideoID:       videoID,
			CID:           cid,
			Category:      category,
			ActionType:    actionType,
			StartTime:     startTime,
			EndTime:       endTime,
			VideoDuration: videoDuration,
			Description:   stringOf(item["description"]),
			UserID:        hashedUser,
			TimeSubmitted: store.Now(),
		})
		if err != nil {
			s.logger.Error("[db] insert local segment failed", "err", err)
			s.sendJSON(w, r, http.StatusInternalServerError, map[string]any{"ok": false, "error": "internal_error"}, nil)
			return
		}
		created = append(created, map[string]any{
			"UUID":     uuid,
			"category": category,
			"segment":  []float64{startTime, endTime},
		})
	}

	s.sendJSON(w, r, http.StatusOK, created, map[string]string{"X-BSB-Data-Source": "local-survival"})
}

func (s *Server) handleVote(w http.ResponseWriter, r *http.Request, method string, body []byte) {
	if !s.isUpstreamBlocked() {
		if wrote, _ := s.proxyUpstreamRequest(w, r, method, body, false); wrote {
			return
		}
	}

	if !s.cfg.SurvivalWrites {
		s.sendJSON(w, r, http.StatusServiceUnavailable, map[string]any{
			"ok":    false,
			"error": "mirror_read_only_offline",
		}, nil)
		return
	}

	parsed := map[string]any{}
	if len(body) > 0 {
		if err := json.Unmarshal(body, &parsed); err != nil {
			parsed = map[string]any{}
		}
	}
	query := r.URL.Query()
	uuid := strings.TrimSpace(firstNonEmpty(stringOf(parsed["UUID"]), query.Get("UUID")))

	var rawType any
	hasType := false
	if v, ok := parsed["type"]; ok && v != nil {
		rawType, hasType = v, true
	} else if vals, ok := query["type"]; ok && len(vals) > 0 {
		rawType, hasType = vals[0], true
	}
	voteType := math.NaN()
	if hasType {
		voteType = toFloat(rawType)
	}
	if uuid == "" || (voteType != 0 && voteType != 1 && voteType != 20) {
		s.sendText(w, r, http.StatusBadRequest, "Invalid vote parameters.", nil)
		return
	}
	if _, _, err := s.db.ApplyLocalVote(uuid, int(voteType), store.Now()); err != nil {
		s.logger.Error("[db] apply local vote failed", "err", err)
		s.sendJSON(w, r, http.StatusInternalServerError, map[string]any{"ok": false, "error": "internal_error"}, nil)
		return
	}
	s.sendText(w, r, http.StatusOK, "OK", map[string]string{"X-BSB-Data-Source": "local-survival"})
}

func (s *Server) handleViewed(w http.ResponseWriter, r *http.Request, method string, body []byte) {
	if !s.isUpstreamBlocked() {
		if wrote, _ := s.proxyUpstreamRequest(w, r, method, body, false); wrote {
			return
		}
	}
	s.sendText(w, r, http.StatusOK, "OK", map[string]string{"X-BSB-Data-Source": "local-survival"})
}

func (s *Server) handleSegmentInfo(w http.ResponseWriter, r *http.Request) bool {
	query := r.URL.Query()
	var uuids []string
	if query.Has("UUIDs") {
		var parsed []any
		if err := json.Unmarshal([]byte(query.Get("UUIDs")), &parsed); err != nil {
			s.sendText(w, r, http.StatusBadRequest, "Invalid UUIDs parameter.", nil)
			return true
		}
		for _, item := range parsed {
			uuids = append(uuids, stringOf(item))
		}
	} else {
		uuids = query["UUID"]
	}

	found := make([]map[string]any, 0, len(uuids))
	for _, uuid := range uuids {
		row, err := s.db.GetLocalSegmentByUUID(uuid)
		if err != nil || row == nil {
			continue
		}
		found = append(found, map[string]any{
			"videoID":       row.VideoID,
			"cid":           row.CID,
			"startTime":     row.StartTime,
			"endTime":       row.EndTime,
			"votes":         row.Votes,
			"locked":        row.Locked,
			"UUID":          row.UUID,
			"userID":        row.UserID,
			"timeSubmitted": row.TimeSubmitted,
			"category":      row.Category,
			"actionType":    row.ActionType,
			"videoDuration": row.VideoDuration,
			"description":   row.Description,
		})
	}
	if len(found) > 0 {
		s.sendJSON(w, r, http.StatusOK, found, map[string]string{"X-BSB-Data-Source": "local-survival"})
		return true
	}
	return false
}

type statusPayload struct {
	Uptime             float64      `json:"uptime"`
	Role               string       `json:"role"`
	DB                 int          `json:"db"`
	StartTime          int64        `json:"startTime"`
	LoadAvg            []float64    `json:"loadavg"`
	Hostname           string       `json:"hostname"`
	UpstreamConfigured bool         `json:"upstreamConfigured"`
	UpstreamPrimary    *string      `json:"upstreamPrimary"`
	UpstreamHealthy    bool         `json:"upstreamHealthy"`
	SurvivalMode       bool         `json:"survivalMode"`
	ServeStrategy      string       `json:"serveStrategy"`
	SurvivalWrites     bool         `json:"survivalWrites"`
	CircuitBreaker     breakerState `json:"circuitBreaker"`
	Sync               any          `json:"sync"`
	LocalSegments      int64        `json:"localSegments"`
	KVEntries          int64        `json:"kvEntries"`
	MemoryRssMB        float64      `json:"memoryRssMB"`
	DBSizeMB           float64      `json:"dbSizeMB"`
	WALSizeMB          float64      `json:"walSizeMB"`
}

func (s *Server) buildStatusPayload() statusPayload {
	stats, _ := s.db.Stats()
	skipCount := stats.Endpoints["skipSegments"].Prefixes

	var upstreamPtr *string
	if s.upstreamPrimary != "" {
		u := s.upstreamPrimary
		upstreamPtr = &u
	}

	sync200 := parseInt64Default(stats.Meta["sync_200_count"], 0)
	sync304 := parseInt64Default(stats.Meta["sync_304_count"], 0)

	return statusPayload{
		Uptime:             time.Since(s.startTime).Seconds(),
		Role:               "mirror",
		DB:                 47,
		StartTime:          s.startTime.UnixMilli(),
		LoadAvg:            loadAvg5And15(),
		Hostname:           hostname(),
		UpstreamConfigured: s.hasUpstream,
		UpstreamPrimary:    upstreamPtr,
		UpstreamHealthy:    s.isUpstreamHealthy(),
		SurvivalMode:       s.isSurvivalMode(),
		ServeStrategy:      s.serveStrategy,
		SurvivalWrites:     s.cfg.SurvivalWrites,
		CircuitBreaker:     s.breakerSnapshot(),
		Sync: map[string]any{
			"mode":                    s.syncMode,
			"skipSegmentsSynced":      skipCount,
			"skipSegmentsTotal":       65536,
			"skipSegmentsCoveragePct": round2(float64(skipCount) / 65536 * 100),
			"videoLabelsSynced":       stats.Endpoints["videoLabels"].Prefixes,
			"lockCategoriesSynced":    stats.Endpoints["lockCategories"].Prefixes,
			"portVideoSynced":         stats.Endpoints["portVideo"].Prefixes,
			"sync200Count":            sync200,
			"sync304Count":            sync304,
			"lastFullSyncAt":          parseOptionalInt64Ptr(stats.Meta["last_full_sync_at"]),
			"lastDumpSyncAt":          parseOptionalInt64Ptr(stats.Meta["last_dump_sync_at"]),
			"worker":                  s.sync.Status(),
		},
		LocalSegments: stats.LocalSegments,
		KVEntries:     stats.KVEntries,
		MemoryRssMB:   round2(float64(rssBytes()) / (1024 * 1024)),
		DBSizeMB:      round2(float64(stats.DBBytes) / (1024 * 1024)),
		WALSizeMB:     round2(float64(stats.WALBytes) / (1024 * 1024)),
	}
}

func statusAsMap(p statusPayload) map[string]any {
	raw, _ := json.Marshal(p)
	var out map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	_ = dec.Decode(&out)
	return out
}

func parseInt64Default(raw string, fallback int64) int64 {
	if raw == "" {
		return fallback
	}
	var val int64
	if _, err := fmt.Sscan(raw, &val); err != nil {
		return fallback
	}
	return val
}

func parseOptionalInt64Ptr(raw string) *int64 {
	if raw == "" {
		return nil
	}
	var val int64
	if _, err := fmt.Sscan(raw, &val); err != nil {
		return nil
	}
	return &val
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func defaultString(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

func timeSince(ms int64) time.Duration {
	return time.Duration(store.Now()-ms) * time.Millisecond
}
