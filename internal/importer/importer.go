// Package importer seeds the mirror SQLite store from an official database.zip
// archive or a directory containing sponsorTimes.csv / lockCategories.csv.
package importer

import (
	"archive/zip"
	"bufio"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/HSSkyBoy/bsb-mirror/internal/store"
)

const (
	shardChars          = "0123456789abcdef"
	flushBatchSize      = 512
	maxScanLineBytes    = 8 * 1024 * 1024
	defaultBufWriteSize = 64 * 1024
)

// Summary matches the import counters produced by the Node.js importer.
type Summary struct {
	SegmentsRead     int64 `json:"segmentsRead"`
	SegmentsImported int64 `json:"segmentsImported"`
	SegmentPrefixes  int64 `json:"segmentPrefixes"`
	VideosImported   int64 `json:"videosImported"`
	LocksRead        int64 `json:"locksRead"`
	LocksImported    int64 `json:"locksImported"`
	LockPrefixes     int64 `json:"lockPrefixes"`
}

type segmentRecord struct {
	Prefix4 string         `json:"prefix4"`
	VideoID string         `json:"videoID"`
	Segment map[string]any `json:"segment"`
}

type lockRecord struct {
	Prefix4    string `json:"prefix4"`
	VideoID    string `json:"videoID"`
	Hash       string `json:"hash"`
	Category   string `json:"category"`
	ActionType string `json:"actionType"`
	Reason     string `json:"reason"`
}

type lockAggregate struct {
	VideoID     string   `json:"videoID"`
	Hash        string   `json:"hash"`
	Reason      string   `json:"reason"`
	Categories  []string `json:"categories"`
	ActionTypes []string `json:"actionTypes"`
}

// ImportPath streams sponsorTimes.csv and lockCategories.csv from a directory
// or .zip archive into db.
func ImportPath(inputPath string, db *store.DB) (Summary, error) {
	resolved, err := filepath.Abs(inputPath)
	if err != nil {
		return Summary{}, err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return Summary{}, fmt.Errorf("input path does not exist: %s", resolved)
	}

	var summary Summary
	if info.IsDir() {
		summary, err = importDirectory(resolved, db)
	} else {
		if !strings.HasSuffix(strings.ToLower(resolved), ".zip") {
			return Summary{}, errors.New("input file must be a .zip archive or a directory containing CSV files")
		}
		summary, err = importZip(resolved, db)
	}
	if err != nil {
		return summary, err
	}
	if err := db.SetMeta("last_csv_import_at", strconv.FormatInt(store.Now(), 10)); err != nil {
		return summary, err
	}
	if err := db.Checkpoint(); err != nil {
		return summary, err
	}
	return summary, nil
}

func importDirectory(dir string, db *store.DB) (Summary, error) {
	sponsorPath := findCSVInDir(dir, "sponsorTimes.csv")
	lockPath := findCSVInDir(dir, "lockCategories.csv")
	if sponsorPath == "" && lockPath == "" {
		return Summary{}, fmt.Errorf("no sponsorTimes.csv or lockCategories.csv found under %s", dir)
	}

	openFile := func(p string) (io.ReadCloser, error) { return os.Open(p) }
	var sponsorOpener, lockOpener func() (io.ReadCloser, error)
	if sponsorPath != "" {
		p := sponsorPath
		sponsorOpener = func() (io.ReadCloser, error) { return openFile(p) }
	}
	if lockPath != "" {
		p := lockPath
		lockOpener = func() (io.ReadCloser, error) { return openFile(p) }
	}
	return importOpeners(sponsorOpener, lockOpener, db)
}

func importZip(zipPath string, db *store.DB) (Summary, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return Summary{}, fmt.Errorf("open zip archive: %w", err)
	}
	defer zr.Close()

	sponsorFile := findCSVInZip(zr.File, "sponsorTimes.csv")
	lockFile := findCSVInZip(zr.File, "lockCategories.csv")
	if sponsorFile == nil && lockFile == nil {
		return Summary{}, fmt.Errorf("no sponsorTimes.csv or lockCategories.csv found in %s", zipPath)
	}

	var sponsorOpener, lockOpener func() (io.ReadCloser, error)
	if sponsorFile != nil {
		f := sponsorFile
		sponsorOpener = func() (io.ReadCloser, error) { return f.Open() }
	}
	if lockFile != nil {
		f := lockFile
		lockOpener = func() (io.ReadCloser, error) { return f.Open() }
	}
	return importOpeners(sponsorOpener, lockOpener, db)
}

func importOpeners(openSponsor, openLock func() (io.ReadCloser, error), db *store.DB) (Summary, error) {
	var summary Summary

	if openSponsor != nil {
		stageDir, err := os.MkdirTemp("", "bsb-stage-seg-")
		if err != nil {
			return summary, err
		}
		defer os.RemoveAll(stageDir)

		rc, err := openSponsor()
		if err != nil {
			return summary, err
		}
		read, kept, err := shardCSV(rc, stageDir, buildSegmentRecord)
		_ = rc.Close()
		if err != nil {
			return summary, fmt.Errorf("import sponsorTimes.csv: %w", err)
		}
		prefixes, videos, err := flushSkipSegmentShards(stageDir, db)
		if err != nil {
			return summary, err
		}
		summary.SegmentsRead = read
		summary.SegmentsImported = kept
		summary.SegmentPrefixes = prefixes
		summary.VideosImported = videos
	}

	if openLock != nil {
		stageDir, err := os.MkdirTemp("", "bsb-stage-lock-")
		if err != nil {
			return summary, err
		}
		defer os.RemoveAll(stageDir)

		rc, err := openLock()
		if err != nil {
			return summary, err
		}
		read, kept, err := shardCSV(rc, stageDir, buildLockRecord)
		_ = rc.Close()
		if err != nil {
			return summary, fmt.Errorf("import lockCategories.csv: %w", err)
		}
		prefixes, err := flushLockCategoryShards(stageDir, db)
		if err != nil {
			return summary, err
		}
		summary.LocksRead = read
		summary.LocksImported = kept
		summary.LockPrefixes = prefixes
	}

	return summary, nil
}

func findCSVInDir(dirPath, targetBase string) string {
	direct := filepath.Join(dirPath, targetBase)
	if info, err := os.Stat(direct); err == nil && !info.IsDir() {
		return direct
	}
	entries, err := os.ReadDir(dirPath)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		if !entry.IsDir() && strings.EqualFold(entry.Name(), targetBase) {
			return filepath.Join(dirPath, entry.Name())
		}
	}
	for _, entry := range entries {
		if entry.IsDir() {
			if found := findCSVInDir(filepath.Join(dirPath, entry.Name()), targetBase); found != "" {
				return found
			}
		}
	}
	return ""
}

func findCSVInZip(files []*zip.File, targetBase string) *zip.File {
	var best *zip.File
	for _, f := range files {
		if f.FileInfo().IsDir() {
			continue
		}
		base := filepath.Base(filepath.FromSlash(f.Name))
		if !strings.EqualFold(base, targetBase) {
			continue
		}
		if best == nil || len(f.Name) < len(best.Name) {
			best = f
		}
	}
	return best
}

func computePrefix4(videoID, rawHashed string) string {
	trimmed := strings.TrimSpace(rawHashed)
	if isHexAtLeast4(trimmed) {
		return strings.ToLower(trimmed[:4])
	}
	return store.VideoPrefix4(videoID)
}

func isHexAtLeast4(s string) bool {
	if len(s) < 4 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func defaultString(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

func parseCSVNumber(raw string) (float64, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, false
	}
	val, err := strconv.ParseFloat(trimmed, 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) {
		return 0, false
	}
	return val, true
}

func parseCSVNumberDefaultZero(raw string) float64 {
	val, ok := parseCSVNumber(raw)
	if !ok {
		return 0
	}
	return val
}

func buildSegmentRecord(col func(string) string) (prefix4 string, encoded []byte, keep bool) {
	videoID := strings.TrimSpace(col("videoID"))
	uuid := strings.TrimSpace(col("UUID"))
	if videoID == "" || uuid == "" {
		return "", nil, false
	}
	hidden := parseCSVNumberDefaultZero(col("hidden"))
	shadowHidden := parseCSVNumberDefaultZero(col("shadowHidden"))
	votes := parseCSVNumberDefaultZero(col("votes"))
	if hidden != 0 || shadowHidden != 0 || votes <= -2 {
		return "", nil, false
	}

	startTime, okStart := parseCSVNumber(col("startTime"))
	endTime, okEnd := parseCSVNumber(col("endTime"))
	if !okStart || !okEnd {
		return "", nil, false
	}

	prefix4 = computePrefix4(videoID, col("hashedVideoID"))
	rec := segmentRecord{
		Prefix4: prefix4,
		VideoID: videoID,
		Segment: map[string]any{
			"cid":           col("cid"),
			"category":      defaultString(col("category"), "sponsor"),
			"actionType":    defaultString(col("actionType"), "skip"),
			"segment":       []float64{startTime, endTime},
			"UUID":          uuid,
			"videoDuration": parseCSVNumberDefaultZero(col("videoDuration")),
			"locked":        parseCSVNumberDefaultZero(col("locked")),
			"votes":         votes,
			"description":   col("description"),
		},
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return "", nil, false
	}
	return prefix4, raw, true
}

func buildLockRecord(col func(string) string) (prefix4 string, encoded []byte, keep bool) {
	videoID := strings.TrimSpace(col("videoID"))
	category := strings.TrimSpace(col("category"))
	if videoID == "" || category == "" {
		return "", nil, false
	}
	hash := strings.TrimSpace(strings.ToLower(col("hashedVideoID")))
	if hash == "" {
		hash = store.HashHex(videoID)
	}
	if len(hash) >= 4 {
		prefix4 = hash[:4]
	} else {
		prefix4 = store.VideoPrefix4(videoID)
	}
	actionType := strings.TrimSpace(col("actionType"))
	if actionType == "" {
		actionType = "skip"
	}
	rec := lockRecord{
		Prefix4:    prefix4,
		VideoID:    videoID,
		Hash:       hash,
		Category:   category,
		ActionType: actionType,
		Reason:     col("reason"),
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return "", nil, false
	}
	return prefix4, raw, true
}

func shardCSV(
	r io.Reader,
	stageDir string,
	convert func(col func(string) string) (prefix4 string, encoded []byte, keep bool),
) (rowsRead, rowsKept int64, err error) {
	files := make(map[byte]*os.File, len(shardChars))
	writers := make(map[byte]*bufio.Writer, len(shardChars))
	defer func() {
		for ch, w := range writers {
			if w != nil {
				_ = w.Flush()
			}
			if f := files[ch]; f != nil {
				_ = f.Close()
			}
		}
	}()

	for i := 0; i < len(shardChars); i++ {
		ch := shardChars[i]
		f, err := os.OpenFile(filepath.Join(stageDir, string(ch)+".ndjson"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return rowsRead, rowsKept, err
		}
		files[ch] = f
		writers[ch] = bufio.NewWriterSize(f, defaultBufWriteSize)
	}

	csvReader := csv.NewReader(bufio.NewReaderSize(r, defaultBufWriteSize))
	csvReader.LazyQuotes = true
	csvReader.FieldsPerRecord = -1
	csvReader.ReuseRecord = true

	headerRow, err := csvReader.Read()
	if errors.Is(err, io.EOF) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	colIndex := make(map[string]int, len(headerRow))
	for i, name := range headerRow {
		clean := strings.TrimSpace(strings.TrimPrefix(name, "\uFEFF"))
		if clean != "" {
			colIndex[clean] = i
		}
	}

	var currentRow []string
	col := func(name string) string {
		idx, ok := colIndex[name]
		if !ok || idx >= len(currentRow) {
			return ""
		}
		return currentRow[idx]
	}

	for {
		rec, err := csvReader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return rowsRead, rowsKept, err
		}
		if len(rec) == 0 || (len(rec) == 1 && rec[0] == "") {
			continue
		}
		rowsRead++
		currentRow = rec
		prefix4, encoded, keep := convert(col)
		if !keep || len(prefix4) == 0 {
			continue
		}
		w := writers[prefix4[0]]
		if w == nil {
			continue
		}
		rowsKept++
		if _, err := w.Write(encoded); err != nil {
			return rowsRead, rowsKept, err
		}
		if err := w.WriteByte('\n'); err != nil {
			return rowsRead, rowsKept, err
		}
	}

	for _, w := range writers {
		if err := w.Flush(); err != nil {
			return rowsRead, rowsKept, err
		}
	}
	return rowsRead, rowsKept, nil
}

func flushSkipSegmentShards(stageDir string, db *store.DB) (prefixCount, videoCount int64, err error) {
	for i := 0; i < len(shardChars); i++ {
		shardPath := filepath.Join(stageDir, string(shardChars[i])+".ndjson")
		info, statErr := os.Stat(shardPath)
		if statErr != nil || info.Size() == 0 {
			continue
		}

		f, err := os.Open(shardPath)
		if err != nil {
			return prefixCount, videoCount, err
		}
		byPrefix := make(map[string]map[string][]map[string]any)
		var prefixOrder []string
		videoOrders := make(map[string][]string)

		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, defaultBufWriteSize), maxScanLineBytes)
		for scanner.Scan() {
			line := scanner.Bytes()
			if len(line) == 0 {
				continue
			}
			var rec segmentRecord
			if err := json.Unmarshal(line, &rec); err != nil {
				_ = f.Close()
				return prefixCount, videoCount, err
			}
			videosMap, exists := byPrefix[rec.Prefix4]
			if !exists {
				videosMap = make(map[string][]map[string]any)
				byPrefix[rec.Prefix4] = videosMap
				prefixOrder = append(prefixOrder, rec.Prefix4)
			}
			if _, seenVid := videosMap[rec.VideoID]; !seenVid {
				videoOrders[rec.Prefix4] = append(videoOrders[rec.Prefix4], rec.VideoID)
			}
			videosMap[rec.VideoID] = append(videosMap[rec.VideoID], rec.Segment)
		}
		scanErr := scanner.Err()
		_ = f.Close()
		if scanErr != nil {
			return prefixCount, videoCount, scanErr
		}

		now := store.Now()
		batch := make([]store.BatchEntry, 0, flushBatchSize)
		for _, prefix4 := range prefixOrder {
			videosMap := byPrefix[prefix4]
			vidList := videoOrders[prefix4]
			items := make([]map[string]any, 0, len(vidList))
			for _, vid := range vidList {
				items = append(items, map[string]any{
					"videoID":  vid,
					"segments": videosMap[vid],
				})
				videoCount++
			}
			batch = append(batch, store.BatchEntry{
				Endpoint: "skipSegments",
				Prefix4:  prefix4,
				Items:    items,
				Now:      now,
			})
			prefixCount++
			if len(batch) >= flushBatchSize {
				if err := db.PutPrefixSnapshotsBatch(batch); err != nil {
					return prefixCount, videoCount, err
				}
				batch = batch[:0]
			}
		}
		if len(batch) > 0 {
			if err := db.PutPrefixSnapshotsBatch(batch); err != nil {
				return prefixCount, videoCount, err
			}
		}
	}
	return prefixCount, videoCount, nil
}

func flushLockCategoryShards(stageDir string, db *store.DB) (prefixCount int64, err error) {
	for i := 0; i < len(shardChars); i++ {
		shardPath := filepath.Join(stageDir, string(shardChars[i])+".ndjson")
		info, statErr := os.Stat(shardPath)
		if statErr != nil || info.Size() == 0 {
			continue
		}

		f, err := os.Open(shardPath)
		if err != nil {
			return prefixCount, err
		}
		byPrefix := make(map[string]map[string]*lockAggregate)
		var prefixOrder []string
		videoOrders := make(map[string][]string)

		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, defaultBufWriteSize), maxScanLineBytes)
		for scanner.Scan() {
			line := scanner.Bytes()
			if len(line) == 0 {
				continue
			}
			var rec lockRecord
			if err := json.Unmarshal(line, &rec); err != nil {
				_ = f.Close()
				return prefixCount, err
			}
			videosMap, exists := byPrefix[rec.Prefix4]
			if !exists {
				videosMap = make(map[string]*lockAggregate)
				byPrefix[rec.Prefix4] = videosMap
				prefixOrder = append(prefixOrder, rec.Prefix4)
			}
			agg, seenVid := videosMap[rec.VideoID]
			if !seenVid {
				agg = &lockAggregate{
					VideoID:     rec.VideoID,
					Hash:        rec.Hash,
					Reason:      rec.Reason,
					Categories:  []string{},
					ActionTypes: []string{},
				}
				videosMap[rec.VideoID] = agg
				videoOrders[rec.Prefix4] = append(videoOrders[rec.Prefix4], rec.VideoID)
			}
			if len(rec.Reason) > len(agg.Reason) {
				agg.Reason = rec.Reason
			}
			if !slices.Contains(agg.Categories, rec.Category) {
				agg.Categories = append(agg.Categories, rec.Category)
			}
			if rec.ActionType != "" && !slices.Contains(agg.ActionTypes, rec.ActionType) {
				agg.ActionTypes = append(agg.ActionTypes, rec.ActionType)
			}
		}
		scanErr := scanner.Err()
		_ = f.Close()
		if scanErr != nil {
			return prefixCount, scanErr
		}

		now := store.Now()
		batch := make([]store.BatchEntry, 0, flushBatchSize)
		for _, prefix4 := range prefixOrder {
			videosMap := byPrefix[prefix4]
			vidList := videoOrders[prefix4]
			items := make([]*lockAggregate, 0, len(vidList))
			for _, vid := range vidList {
				items = append(items, videosMap[vid])
			}
			batch = append(batch, store.BatchEntry{
				Endpoint: "lockCategories",
				Prefix4:  prefix4,
				Items:    items,
				Now:      now,
			})
			prefixCount++
			if len(batch) >= flushBatchSize {
				if err := db.PutPrefixSnapshotsBatch(batch); err != nil {
					return prefixCount, err
				}
				batch = batch[:0]
			}
		}
		if len(batch) > 0 {
			if err := db.PutPrefixSnapshotsBatch(batch); err != nil {
				return prefixCount, err
			}
		}
	}
	return prefixCount, nil
}
