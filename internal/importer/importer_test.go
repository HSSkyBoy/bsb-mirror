package importer

import (
	"archive/zip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/HSSkyBoy/bsb-mirror/internal/store"
)

func TestImportDirectoryFilteringAndLockMerging(t *testing.T) {
	tmpDir := t.TempDir()
	csvDir := filepath.Join(tmpDir, "csv")
	if err := os.MkdirAll(csvDir, 0o755); err != nil {
		t.Fatal(err)
	}

	bvVis := "BV1CsvVisible"
	bvHidden := "BV1CsvHidden"
	hashVis := store.HashHex(bvVis)
	hashHid := store.HashHex(bvHidden)

	sponsorCSV := strings.Join([]string{
		"\uFEFFvideoID,cid,startTime,endTime,votes,locked,UUID,userID,timeSubmitted,views,category,actionType,service,videoDuration,hidden,shadowHidden,hashedVideoID,description",
		bvVis + ",777,12.5,33.0,5,0," + strings.Repeat("e", 65) + ",user1,1700000000000,10,sponsor,skip,YouTube,300,0,0," + hashVis + `,"quoted, desc"`,
		bvHidden + ",888,1.0,5.0,-3,0," + strings.Repeat("f", 65) + ",user2,1700000000000,1,sponsor,skip,YouTube,100,0,0," + hashHid + ",downvoted",
		bvVis + ",777,40.0,50.0,1,0," + strings.Repeat("1", 65) + ",user3,1700000000000,2,intro,skip,YouTube,300,1,0," + hashVis + ",hidden",
		bvVis + ",777,55.0,65.0,1,0," + strings.Repeat("2", 65) + ",user4,1700000000000,2,outro,skip,YouTube,300,0,1," + hashVis + ",shadowhidden",
	}, "\n")
	if err := os.WriteFile(filepath.Join(csvDir, "sponsorTimes.csv"), []byte(sponsorCSV), 0o644); err != nil {
		t.Fatal(err)
	}

	lockCSV := strings.Join([]string{
		"videoID,category,actionType,reason,hashedVideoID",
		bvVis + ",sponsor,skip,short," + hashVis,
		bvVis + ",intro,skip,longer lock reason," + hashVis,
		bvVis + ",sponsor,skip,mid," + hashVis,
	}, "\n")
	if err := os.WriteFile(filepath.Join(csvDir, "lockCategories.csv"), []byte(lockCSV), 0o644); err != nil {
		t.Fatal(err)
	}

	db, err := store.Open(filepath.Join(tmpDir, "bsb-mirror.sqlite"), store.EnvTuning())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	summary, err := ImportPath(csvDir, db)
	if err != nil {
		t.Fatalf("ImportPath: %v", err)
	}
	if summary.SegmentsRead != 4 || summary.SegmentsImported != 1 || summary.SegmentPrefixes != 1 || summary.VideosImported != 1 {
		t.Fatalf("unexpected segment summary: %+v", summary)
	}
	if summary.LocksRead != 3 || summary.LocksImported != 3 || summary.LockPrefixes != 1 {
		t.Fatalf("unexpected lock summary: %+v", summary)
	}

	snap, err := db.GetPrefixSnapshot("skipSegments", hashVis[:4])
	if err != nil || snap == nil || len(snap.Items) != 1 {
		t.Fatalf("unexpected skipSegments snapshot: %+v err=%v", snap, err)
	}
	entry := snap.Items[0].(map[string]any)
	segs := entry["segments"].([]any)
	if len(segs) != 1 {
		t.Fatalf("expected 1 segment, got %d", len(segs))
	}
	if got := segs[0].(map[string]any)["description"]; got != "quoted, desc" {
		t.Fatalf("unexpected description: %v", got)
	}

	lockSnap, err := db.GetPrefixSnapshot("lockCategories", hashVis[:4])
	if err != nil || lockSnap == nil || len(lockSnap.Items) != 1 {
		t.Fatalf("unexpected lockCategories snapshot: %+v err=%v", lockSnap, err)
	}
	lockItem := lockSnap.Items[0].(map[string]any)
	if lockItem["reason"] != "longer lock reason" {
		t.Fatalf("expected longest reason preserved, got %v", lockItem["reason"])
	}
	cats := lockItem["categories"].([]any)
	if len(cats) != 2 {
		t.Fatalf("expected 2 deduplicated categories, got %v", cats)
	}
	if db.GetMeta("last_csv_import_at", "") == "" {
		t.Fatal("expected last_csv_import_at meta to be set")
	}
}

func TestImportZipArchive(t *testing.T) {
	tmpDir := t.TempDir()
	zipPath := filepath.Join(tmpDir, "database.zip")
	bv := "BV1ZipNestedTest"
	hash := store.HashHex(bv)

	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, err := zw.Create("nested/sponsorTimes.csv")
	if err != nil {
		t.Fatal(err)
	}
	csvBody := strings.Join([]string{
		"videoID,cid,startTime,endTime,votes,locked,UUID,category,actionType,videoDuration,hidden,shadowHidden,description",
		bv + ",888,15.0,30.0,3,0," + strings.Repeat("7", 65) + ",sponsor,skip,200,0,0,zip-entry",
	}, "\n")
	if _, err := w.Write([]byte(csvBody)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := store.Open(filepath.Join(tmpDir, "zip.sqlite"), store.EnvTuning())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	summary, err := ImportPath(zipPath, db)
	if err != nil {
		t.Fatalf("ImportPath(zip): %v", err)
	}
	if summary.SegmentsImported != 1 {
		t.Fatalf("expected 1 segment imported, got %+v", summary)
	}
	snap, err := db.GetPrefixSnapshot("skipSegments", hash[:4])
	if err != nil || snap == nil || len(snap.Items) != 1 {
		t.Fatalf("unexpected zip snapshot: %+v err=%v", snap, err)
	}
}
