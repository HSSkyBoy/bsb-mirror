package store

import (
	"compress/gzip"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestResolveTuningAndBudget(t *testing.T) {
	def := ResolveTuning(nil)
	if def.CacheSizeKB != 8000 || def.Synchronous != "NORMAL" || def.WALAutocheckpoint != 500 ||
		def.BusyTimeoutMs != 5000 || def.ReadConns != 4 {
		t.Fatalf("unexpected default tuning: %+v", def)
	}
	if def.WriteCacheKB+def.ReadConns*def.ReadCacheKB > def.CacheSizeKB {
		t.Fatalf("cache budget exceeded: write=%d read=%d*%d total=%d",
			def.WriteCacheKB, def.ReadConns, def.ReadCacheKB, def.CacheSizeKB)
	}

	custom := ResolveTuning(func(k string) string {
		switch k {
		case "SQLITE_CACHE_SIZE_KB":
			return "4000"
		case "SQLITE_SYNCHRONOUS":
			return "full"
		case "SQLITE_WAL_AUTOCHECKPOINT":
			return "1000"
		case "SQLITE_BUSY_TIMEOUT_MS":
			return "2000"
		case "SQLITE_READ_CONNS":
			return "2"
		default:
			return ""
		}
	})
	if custom.CacheSizeKB != 4000 || custom.Synchronous != "FULL" || custom.WALAutocheckpoint != 1000 ||
		custom.BusyTimeoutMs != 2000 || custom.ReadConns != 2 {
		t.Fatalf("unexpected custom tuning: %+v", custom)
	}
	if custom.WriteCacheKB+custom.ReadConns*custom.ReadCacheKB > custom.CacheSizeKB {
		t.Fatalf("custom cache budget exceeded: %+v", custom)
	}

	// Malformed or injected inputs must never reach SQLite PRAGMAs.
	bad := ResolveTuning(func(k string) string {
		switch k {
		case "SQLITE_CACHE_SIZE_KB":
			return "8000; DROP TABLE x"
		case "SQLITE_SYNCHRONOUS":
			return "NORMAL; PRAGMA x"
		case "SQLITE_WAL_AUTOCHECKPOINT":
			return "1"
		case "SQLITE_BUSY_TIMEOUT_MS":
			return "abc"
		case "SQLITE_READ_CONNS":
			return "99"
		default:
			return ""
		}
	})
	if bad.CacheSizeKB != 8000 || bad.Synchronous != "NORMAL" || bad.WALAutocheckpoint != 100 ||
		bad.BusyTimeoutMs != 5000 || bad.ReadConns != 8 {
		t.Fatalf("unexpected sanitized tuning: %+v", bad)
	}

	// Minimal floor case: 512 KiB budget clamps safely.
	tiny := ResolveTuning(func(k string) string {
		if k == "SQLITE_CACHE_SIZE_KB" {
			return "256"
		}
		return ""
	})
	if tiny.CacheSizeKB != 512 || tiny.WriteCacheKB != 512 || tiny.ReadCacheKB != 256 {
		t.Fatalf("unexpected tiny tuning: %+v", tiny)
	}
}

func TestSnapshotsAndEtagNormalization(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "snap.sqlite"), EnvTuning())
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	if got := NormalizeStrongEtag(`  W/"abc"  `); got != `"abc"` {
		t.Fatalf("NormalizeStrongEtag(W/): got %q", got)
	}
	if got := NormalizeStrongEtag(`w/"xyz"`); got != `"xyz"` {
		t.Fatalf("NormalizeStrongEtag(w/): got %q", got)
	}

	// Empty arrays must store item_count=0 and payload_gz=NULL.
	emptyRes, err := db.PutPrefixSnapshot("skipSegments", "000A", []any{}, `W/"e0"`, 100)
	if err != nil {
		t.Fatalf("put empty snapshot: %v", err)
	}
	if emptyRes.ItemCount != 0 || emptyRes.Etag != `"e0"` {
		t.Fatalf("unexpected empty put result: %+v", emptyRes)
	}
	var isNull bool
	if err := db.readDB.QueryRow("SELECT payload_gz IS NULL FROM prefix_snapshots WHERE endpoint = 'skipSegments' AND prefix = '000a'").Scan(&isNull); err != nil || !isNull {
		t.Fatalf("expected NULL payload_gz for empty snapshot (err=%v, isNull=%v)", err, isNull)
	}

	// Raw JSON bytes must be stored cleanly (not base64 encoded).
	raw := []byte(`[{"videoID":"BV1test","segments":[{"UUID":"` + strings.Repeat("a", 65) + `"}]}]`)
	res, err := db.PutPrefixSnapshot("skipSegments", "000A", raw, `W/"e1"`, 200)
	if err != nil {
		t.Fatalf("put raw snapshot: %v", err)
	}
	if res.ItemCount != 1 || res.Etag != `"e1"` {
		t.Fatalf("unexpected put result: %+v", res)
	}

	snap, err := db.GetPrefixSnapshot("skipSegments", "000a")
	if err != nil || snap == nil {
		t.Fatalf("get snapshot: %v, snap=%v", err, snap)
	}
	if snap.ItemCount != 1 || snap.Etag != `"e1"` || snap.UpdatedAt != 200 || len(snap.Items) != 1 {
		t.Fatalf("unexpected snapshot loaded: %+v", snap)
	}

	if err := db.TouchPrefixSnapshot("skipSegments", "000A", `w/"e2"`, 300); err != nil {
		t.Fatalf("touch snapshot: %v", err)
	}
	snap, err = db.GetPrefixSnapshot("skipSegments", "000A")
	if err != nil || snap.UpdatedAt != 300 || snap.Etag != `"e2"` {
		t.Fatalf("unexpected touched snapshot: %+v (err=%v)", snap, err)
	}
}

func TestLocalSegmentsAndVotes(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "local.sqlite"), EnvTuning())
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	uuid := strings.Repeat("c", 65)
	err = db.InsertLocalSegment(LocalSegment{
		UUID:          uuid,
		VideoID:       "BV1LocalTest",
		CID:           "99",
		Category:      "sponsor",
		ActionType:    "skip",
		StartTime:     1.5,
		EndTime:       10.5,
		VideoDuration: 120,
		TimeSubmitted: 1000,
	})
	if err != nil {
		t.Fatalf("insert local segment: %v", err)
	}
	if rev := db.GetMeta("local_revision", "0"); rev != "1" {
		t.Fatalf("expected local_revision=1, got %q", rev)
	}

	byVid, err := db.GetLocalSegmentsByVideo("BV1LocalTest")
	if err != nil || len(byVid) != 1 || byVid[0].UUID != uuid {
		t.Fatalf("unexpected GetLocalSegmentsByVideo: %+v (err=%v)", byVid, err)
	}
	byPref, err := db.GetLocalSegmentsByPrefix(VideoPrefix4("BV1LocalTest"))
	if err != nil || len(byPref) != 1 {
		t.Fatalf("unexpected GetLocalSegmentsByPrefix: %+v (err=%v)", byPref, err)
	}

	// Vote up (+1), down twice (-2 -> net -1), undo (-> 0)
	if delta, changed, err := db.ApplyLocalVote(uuid, 1, 100); err != nil || !changed || delta != 1 {
		t.Fatalf("upvote failed: delta=%d changed=%v err=%v", delta, changed, err)
	}
	_, _, _ = db.ApplyLocalVote(uuid, 0, 101)
	if delta, changed, err := db.ApplyLocalVote(uuid, 0, 102); err != nil || !changed || delta != -1 {
		t.Fatalf("downvote failed: delta=%d changed=%v err=%v", delta, changed, err)
	}
	if delta, changed, err := db.ApplyLocalVote(uuid, 20, 103); err != nil || !changed || delta != 0 {
		t.Fatalf("undo vote failed: delta=%d changed=%v err=%v", delta, changed, err)
	}

	votesMap, err := db.GetLocalVotesMap([]string{uuid, "missing"})
	if err != nil || votesMap[uuid] != 0 {
		t.Fatalf("unexpected votes map: %+v (err=%v)", votesMap, err)
	}
	if rev := db.GetMeta("local_revision", "0"); rev != "5" {
		t.Fatalf("expected local_revision=5 after insert + 4 votes, got %q", rev)
	}
}

func TestKVPruneValidationIsolationAndDeterministicTieBreaking(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "kv.sqlite"), EnvTuning())
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	put := func(key string, at int64) {
		t.Helper()
		if err := db.PutKVCache(key, 200, "application/json", []byte("{}"), "", at); err != nil {
			t.Fatalf("PutKVCache(%q): %v", key, err)
		}
	}

	for _, bad := range []int64{0, -1} {
		if _, err := db.PruneKVPath("/api/x", bad); err == nil {
			t.Fatalf("expected error for PruneKVPath limit=%d", bad)
		}
		if _, err := db.PlanKVPrune(bad, nil); err == nil {
			t.Fatalf("expected error for PlanKVPrune maxEntries=%d", bad)
		}
		if _, err := db.PlanKVPrune(2, map[string]int64{"/api/y": bad}); err == nil {
			t.Fatalf("expected error for pathLimits=%d", bad)
		}
		if _, _, err := db.RunKVPrunePlan(bad); err == nil {
			t.Fatalf("expected error for RunKVPrunePlan batchSize=%d", bad)
		}
	}
	for _, badPath := range []string{"", "api/x", "/api/x?a=1"} {
		if _, err := db.PruneKVPath(badPath, 2); err == nil {
			t.Fatalf("expected error for bad pathname %q", badPath)
		}
	}

	// Same updated_at: survivors must be deterministic (/api/x?n=4, /api/x?n=3).
	for i := range 5 {
		put(fmt.Sprintf("/api/x?n=%d", i), 1000)
	}
	put("/api/x", 1)
	for i := range 5 {
		put(fmt.Sprintf("/api/x/list?n=%d", i), int64(i))
	}

	pruned, err := db.PruneKVPath("/api/x", 2)
	if err != nil || pruned != 3 {
		t.Fatalf("PruneKVPath: pruned=%d err=%v", pruned, err)
	}
	if entry, _ := db.GetKVCache("/api/x?n=4"); entry == nil {
		t.Fatal("expected /api/x?n=4 to survive")
	}
	if entry, _ := db.GetKVCache("/api/x?n=3"); entry == nil {
		t.Fatal("expected /api/x?n=3 to survive")
	}
	if entry, _ := db.GetKVCache("/api/x?n=2"); entry != nil {
		t.Fatal("expected /api/x?n=2 to be evicted")
	}
	if entry, _ := db.GetKVCache("/api/x"); entry == nil {
		t.Fatal("query-less key /api/x must never be evicted")
	}

	stats, err := db.Stats()
	if err != nil || stats.KVEntries != 8 {
		t.Fatalf("expected kvEntries=8, got %d (err=%v)", stats.KVEntries, err)
	}

	// PlanKVPrune with per-path limits
	for i := range 5 {
		put(fmt.Sprintf("/api/y?n=%d", i), 1000)
	}
	planned, err := db.PlanKVPrune(1, map[string]int64{"/api/y": 3})
	if err != nil || planned != 1+4+2 {
		t.Fatalf("PlanKVPrune: planned=%d err=%v", planned, err)
	}
	for {
		_, done, err := db.RunKVPrunePlan(100)
		if err != nil {
			t.Fatalf("RunKVPrunePlan: %v", err)
		}
		if done {
			break
		}
	}
	if e, _ := db.GetKVCache("/api/x?n=4"); e == nil {
		t.Fatal("expected /api/x?n=4")
	}
	if e, _ := db.GetKVCache("/api/x?n=3"); e != nil {
		t.Fatal("expected /api/x?n=3 evicted")
	}
	if e, _ := db.GetKVCache("/api/y?n=2"); e == nil {
		t.Fatal("expected /api/y?n=2")
	}
	if e, _ := db.GetKVCache("/api/y?n=1"); e != nil {
		t.Fatal("expected /api/y?n=1 evicted")
	}
}

func TestPlanKVPruneBatchesAndRefreshedRowsSurvive(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "kv-batch.sqlite"), EnvTuning())
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	for i := range 12 {
		if err := db.PutKVCache(fmt.Sprintf("/api/x?n=%d", i), 200, "application/json", []byte("{}"), "", int64(i)); err != nil {
			t.Fatal(err)
		}
	}
	planned, err := db.PlanKVPrune(2, nil)
	if err != nil || planned != 10 {
		t.Fatalf("expected planned=10, got %d err=%v", planned, err)
	}
	// Refresh row /api/x?n=0 after planning: it must survive pruning.
	if err := db.PutKVCache("/api/x?n=0", 200, "application/json", []byte("{}"), "", 100); err != nil {
		t.Fatal(err)
	}
	var batches []int64
	var totalRemoved int64
	for {
		removed, done, err := db.RunKVPrunePlan(4)
		if err != nil {
			t.Fatal(err)
		}
		batches = append(batches, removed)
		totalRemoved += removed
		if done {
			break
		}
	}
	if len(batches) != 3 || totalRemoved != 9 {
		t.Fatalf("expected 3 batches totaling 9 removed, got %v (total=%d)", batches, totalRemoved)
	}
	if e, _ := db.GetKVCache("/api/x?n=0"); e == nil {
		t.Fatal("refreshed row must survive")
	}
	stats, _ := db.Stats()
	if stats.KVEntries != 3 {
		t.Fatalf("expected 3 kv entries left, got %d", stats.KVEntries)
	}
}

func TestKVPrunePlanVacuumSafety(t *testing.T) {
	file := filepath.Join(t.TempDir(), "kv-vacuum.sqlite")
	db, err := Open(file, EnvTuning())
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	for i := range 5 {
		if err := db.PutKVCache(fmt.Sprintf("/api/x?n=%d", i), 200, "application/json", []byte("{}"), "", 1); err != nil {
			t.Fatal(err)
		}
	}
	planned, err := db.PlanKVPrune(2, nil)
	if err != nil || planned != 3 {
		t.Fatalf("expected planned=3, got %d err=%v", planned, err)
	}

	// Simulate another connection deleting a planned row, inserting unrelated rows,
	// and running VACUUM so rowids get renumbered.
	other, err := sql.Open("sqlite", filepath.ToSlash(file)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Exec("DELETE FROM kv_cache WHERE cache_key = '/api/x?n=0'"); err != nil {
		t.Fatal(err)
	}
	gz, _ := gzipBytes([]byte("{}"), gzip.DefaultCompression)
	for i := range 5 {
		if _, err := other.Exec(
			"INSERT INTO kv_cache (cache_key, status, content_type, payload_gz, etag, updated_at) VALUES (?, 200, 'a', ?, NULL, 1)",
			fmt.Sprintf("/api/a%d", i), gz,
		); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := other.Exec("VACUUM"); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Exec("UPDATE kv_cache SET rowid = 1 WHERE cache_key = '/api/a0' AND NOT EXISTS (SELECT 1 FROM kv_cache WHERE rowid = 1)"); err != nil {
		t.Fatal(err)
	}
	_ = other.Close()

	for {
		_, done, err := db.RunKVPrunePlan(100)
		if err != nil {
			t.Fatal(err)
		}
		if done {
			break
		}
	}

	for i := range 5 {
		if e, _ := db.GetKVCache(fmt.Sprintf("/api/a%d", i)); e == nil {
			t.Fatalf("unrelated /api/a%d was unexpectedly deleted", i)
		}
	}
	if e, _ := db.GetKVCache("/api/x?n=1"); e != nil {
		t.Fatal("expected /api/x?n=1 to be deleted")
	}
	if e, _ := db.GetKVCache("/api/x?n=2"); e != nil {
		t.Fatal("expected /api/x?n=2 to be deleted")
	}
	if e, _ := db.GetKVCache("/api/x?n=3"); e == nil {
		t.Fatal("expected /api/x?n=3 to survive")
	}
	if e, _ := db.GetKVCache("/api/x?n=4"); e == nil {
		t.Fatal("expected /api/x?n=4 to survive")
	}
}

func TestConcurrentReadersAndWritersZeroBusy(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "race.sqlite"), EnvTuning())
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	if _, err := db.PutPrefixSnapshot("skipSegments", "0000", []any{}, `"init"`, 1); err != nil {
		t.Fatal(err)
	}

	const workers = 12
	const iters = 30
	var wg sync.WaitGroup
	errs := make(chan error, workers*iters)

	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range iters {
				switch id % 3 {
				case 0:
					if _, err := db.PutPrefixSnapshot("skipSegments", fmt.Sprintf("%04x", i%16), []map[string]any{{"videoID": fmt.Sprintf("BV%d", i), "segments": []any{}}}, `"e"`, Now()); err != nil {
						errs <- fmt.Errorf("PutPrefixSnapshot: %w", err)
					}
					if err := db.PutKVCache(fmt.Sprintf("/api/overview?w=%d&i=%d", id, i%5), 200, "application/json", []byte("{}"), "", Now()); err != nil {
						errs <- fmt.Errorf("PutKVCache: %w", err)
					}
				case 1:
					if err := db.InsertLocalSegment(LocalSegment{
						UUID:          fmt.Sprintf("%064x0", id*1000+i),
						VideoID:       fmt.Sprintf("BV%d", i),
						Category:      "sponsor",
						ActionType:    "skip",
						StartTime:     1,
						EndTime:       5,
						TimeSubmitted: Now(),
					}); err != nil {
						errs <- fmt.Errorf("InsertLocalSegment: %w", err)
					}
				case 2:
					if _, err := db.GetPrefixSnapshot("skipSegments", fmt.Sprintf("%04x", i%16)); err != nil {
						errs <- fmt.Errorf("GetPrefixSnapshot: %w", err)
					}
					if _, err := db.GetLocalSegmentsByVideo(fmt.Sprintf("BV%d", i)); err != nil {
						errs <- fmt.Errorf("GetLocalSegmentsByVideo: %w", err)
					}
					if err := db.HealthCheck(); err != nil {
						errs <- fmt.Errorf("HealthCheck: %w", err)
					}
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}
