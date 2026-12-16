package syncer

import (
	"archive/zip"
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/HSSkyBoy/bsb-mirror/internal/store"
)

func TestSyncPrefixWeakEtag304(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "sync.sqlite"), store.EnvTuning())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var received []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/skipSegments/0000" {
			inm := r.Header.Get("If-None-Match")
			received = append(received, inm)
			if inm == `"skipSegmentsHash;0000;YouTube;999;sig"` {
				w.Header().Set("ETag", `"skipSegmentsHash;0000;YouTube;999;sig"`)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `W/"skipSegmentsHash;0000;YouTube;999;sig"`)
			_, _ = w.Write([]byte(`[{"videoID":"BV1000","segments":[]}]`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer upstream.Close()

	s := New(Config{
		DB:             db,
		UpstreamOrigin: upstream.URL,
		RatePerSec:     100,
		Concurrency:    1,
	})

	if err := s.RunPass(context.Background(), RunOptions{
		Endpoints:     []string{"skipSegments"},
		StartIndex:    0,
		EndIndex:      1,
		ExplicitRange: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.RunPass(context.Background(), RunOptions{
		Endpoints:     []string{"skipSegments"},
		StartIndex:    0,
		EndIndex:      1,
		ExplicitRange: true,
	}); err != nil {
		t.Fatal(err)
	}

	if len(received) != 2 {
		t.Fatalf("expected 2 requests to 0000, got %v", received)
	}
	if received[0] != "" || received[1] != `"skipSegmentsHash;0000;YouTube;999;sig"` {
		t.Fatalf("unexpected If-None-Match sequence: %v", received)
	}
	stats, err := db.Stats()
	if err != nil {
		t.Fatal(err)
	}
	if stats.Meta["sync_304_count"] != "1" {
		t.Fatalf("expected sync_304_count=1, got %q", stats.Meta["sync_304_count"])
	}
}

func TestOnceModeSkipsWhenAlreadySyncedAndEmptyUpstreamGuard(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "once.sqlite"), store.EnvTuning())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// Empty upstream guard
	emptySyncer := New(Config{DB: db, UpstreamOrigin: ""})
	emptySyncer.Start(context.Background())
	emptySyncer.Stop()
	if err := emptySyncer.RunPass(context.Background(), RunOptions{}); err == nil || !strings.Contains(err.Error(), "UPSTREAM_PRIMARY") {
		t.Fatalf("expected UPSTREAM_PRIMARY error, got %v", err)
	}

	// Already synced once -> Start skips
	_ = db.SetMeta("last_full_sync_at", strconv.FormatInt(store.Now(), 10))
	onceSyncer := New(Config{
		DB:             db,
		UpstreamOrigin: srv.URL,
		Mode:           "once",
	})
	onceSyncer.Start(context.Background())
	onceSyncer.Stop()
	if calls.Load() != 0 {
		t.Fatalf("expected 0 fetches when already synced once, got %d", calls.Load())
	}
}

func TestSyncDumpZipImportAnd304(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "dump.sqlite"), store.EnvTuning())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	bvDump := "BV1DumpZipSync"
	hashDump := store.HashHex(bvDump)

	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	w, err := zw.Create("sponsorTimes.csv")
	if err != nil {
		t.Fatal(err)
	}
	csvData := strings.Join([]string{
		"videoID,cid,startTime,endTime,votes,locked,UUID,userID,timeSubmitted,views,category,actionType,service,videoDuration,hidden,shadowHidden,hashedVideoID,description",
		bvDump + ",888,15.0,30.0,3,0," + strings.Repeat("7", 65) + ",u1,1700000000000,5,sponsor,skip,YouTube,200,0,0," + hashDump + ",dump-sync",
	}, "\n")
	if _, err := w.Write([]byte(csvData)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	var requests []string
	dumpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inm := r.Header.Get("If-None-Match")
		requests = append(requests, inm)
		if inm == `"dump-v1"` {
			w.Header().Set("ETag", `"dump-v1"`)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("ETag", `W/"dump-v1"`)
		_, _ = w.Write(zipBuf.Bytes())
	}))
	defer dumpServer.Close()

	s := New(Config{
		DB:      db,
		Mode:    "dump",
		DumpURL: dumpServer.URL + "/database.zip",
	})

	first, err := s.SyncDump(context.Background())
	if err != nil {
		t.Fatalf("SyncDump(1): %v", err)
	}
	if first.Status != 200 || first.NotModified || first.Summary == nil || first.Summary.SegmentsImported != 1 {
		t.Fatalf("unexpected first dump result: %+v", first)
	}

	snap, err := db.GetPrefixSnapshot("skipSegments", hashDump[:4])
	if err != nil || snap == nil || len(snap.Items) != 1 {
		t.Fatalf("expected imported dump prefix, got %+v err=%v", snap, err)
	}

	second, err := s.SyncDump(context.Background())
	if err != nil {
		t.Fatalf("SyncDump(2): %v", err)
	}
	if second.Status != 304 || !second.NotModified {
		t.Fatalf("unexpected second dump result: %+v", second)
	}
	if len(requests) != 2 || requests[1] != `"dump-v1"` {
		t.Fatalf("unexpected dump headers: %v", requests)
	}
}
