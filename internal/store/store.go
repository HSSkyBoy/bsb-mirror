// Package store implements the dual-pool SQLite persistence layer for bsb-mirror.
//
// The schema and meta keys match the previous Node.js implementation so an
// existing data/bsb-mirror.sqlite database can be reused in place.
//
// Reads and writes are separated into two pools:
//   - writeDB uses a single serialized connection with _txlock=immediate and writeMu
//     to eliminate SQLITE_BUSY races across SWR, KV caching, sync, and local writes.
//   - readDB uses query_only(ON) connections sharing the configured SQLITE_CACHE_SIZE_KB
//     budget so multi-connection reads cannot multiply per-connection page cache memory.
package store

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const (
	defaultCacheSizeKB       = 8000
	minCacheSizeKB           = 512
	maxCacheSizeKB           = 262144
	defaultWALAutocheckpoint = 500
	minWALAutocheckpoint     = 100
	maxWALAutocheckpoint     = 100000
	defaultBusyTimeoutMs     = 5000
	maxBusyTimeoutMs         = 60000
	defaultReadConns         = 4
	minReadConns             = 1
	maxReadConns             = 8
	minWriteCacheKB          = 512
	minReadCacheKB           = 256
)

// HashHex returns the lowercase SHA-256 hex digest used for k-anonymity prefixes.
func HashHex(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// VideoPrefix4 returns the 4-hex-character k-anonymity prefix of a video ID.
func VideoPrefix4(videoID string) string {
	return HashHex(videoID)[:4]
}

// NormalizeStrongEtag strips a weak W/ validator prefix. Empty or whitespace-only
// values return "".
func NormalizeStrongEtag(etag string) string {
	trimmed := strings.TrimSpace(etag)
	if trimmed == "" {
		return ""
	}
	if len(trimmed) >= 2 && (trimmed[0] == 'W' || trimmed[0] == 'w') && trimmed[1] == '/' {
		return trimmed[2:]
	}
	return trimmed
}

// Now returns the current Unix millisecond timestamp used throughout the schema.
func Now() int64 {
	return time.Now().UnixMilli()
}

// Tuning holds SQLite parameters tuned for low-memory VPS / LXC deployments.
type Tuning struct {
	CacheSizeKB       int
	Synchronous       string
	WALAutocheckpoint int
	BusyTimeoutMs     int
	ReadConns         int
	WriteCacheKB      int
	ReadCacheKB       int
}

var synchronousModes = map[string]bool{
	"OFF":    true,
	"NORMAL": true,
	"FULL":   true,
	"EXTRA":  true,
}

func intSetting(raw string, defaultValue, minVal, maxVal int) int {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return defaultValue
	}
	value, err := strconv.Atoi(trimmed)
	if err != nil {
		return defaultValue
	}
	if value < minVal {
		return minVal
	}
	if value > maxVal {
		return maxVal
	}
	return value
}

// ResolveTuning parses SQLite tuning knobs from getenv, falling back to safe
// defaults on invalid or out-of-range values instead of failing startup.
func ResolveTuning(getenv func(string) string) Tuning {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	syncMode := strings.ToUpper(strings.TrimSpace(getenv("SQLITE_SYNCHRONOUS")))
	if !synchronousModes[syncMode] {
		syncMode = "NORMAL"
	}

	totalCacheKB := intSetting(getenv("SQLITE_CACHE_SIZE_KB"), defaultCacheSizeKB, minCacheSizeKB, maxCacheSizeKB)
	walAutocheckpoint := intSetting(getenv("SQLITE_WAL_AUTOCHECKPOINT"), defaultWALAutocheckpoint, minWALAutocheckpoint, maxWALAutocheckpoint)
	busyTimeoutMs := intSetting(getenv("SQLITE_BUSY_TIMEOUT_MS"), defaultBusyTimeoutMs, 0, maxBusyTimeoutMs)
	readConns := intSetting(getenv("SQLITE_READ_CONNS"), defaultReadConns, minReadConns, maxReadConns)

	writeCacheKB := totalCacheKB / 2
	if writeCacheKB < minWriteCacheKB {
		writeCacheKB = minWriteCacheKB
	}
	remainingKB := totalCacheKB - writeCacheKB
	if remainingKB < 0 {
		remainingKB = 0
	}
	readCacheKB := remainingKB / readConns
	if readCacheKB < minReadCacheKB {
		readCacheKB = minReadCacheKB
	}

	return Tuning{
		CacheSizeKB:       totalCacheKB,
		Synchronous:       syncMode,
		WALAutocheckpoint: walAutocheckpoint,
		BusyTimeoutMs:     busyTimeoutMs,
		ReadConns:         readConns,
		WriteCacheKB:      writeCacheKB,
		ReadCacheKB:       readCacheKB,
	}
}

// EnvTuning resolves SQLite tuning from process environment variables.
func EnvTuning() Tuning {
	return ResolveTuning(os.Getenv)
}

// Snapshot represents a cached prefix snapshot row.
type Snapshot struct {
	Items     []any
	Etag      string
	UpdatedAt int64
	ItemCount int64
}

// PutResult describes what PutPrefixSnapshot stored.
type PutResult struct {
	ItemCount int64
	Etag      string
	UpdatedAt int64
}

// BatchEntry represents one item of PutPrefixSnapshotsBatch.
type BatchEntry struct {
	Endpoint string
	Prefix4  string
	Items    any
	Etag     string
	Now      int64
}

// LocalSegment mirrors a row in local_segments.
type LocalSegment struct {
	UUID          string
	Prefix        string
	VideoID       string
	CID           string
	Category      string
	ActionType    string
	StartTime     float64
	EndTime       float64
	VideoDuration float64
	Locked        int64
	Votes         int64
	Description   string
	UserID        string
	TimeSubmitted int64
	Hidden        int64
}

// KVCacheEntry represents a cached HTTP response from kv_cache.
type KVCacheEntry struct {
	Status      int
	ContentType string
	Body        []byte
	Etag        string
	UpdatedAt   int64
}

// EndpointStat holds prefix and item counts for one snapshot endpoint.
type EndpointStat struct {
	Prefixes int64
	Items    int64
}

// Stats summarizes database metrics exposed by /api/status and CLI tools.
type Stats struct {
	DBPath        string
	DBDir         string
	DBBytes       int64
	WALBytes      int64
	LocalSegments int64
	KVEntries     int64
	Endpoints     map[string]EndpointStat
	Meta          map[string]string
}

const schemaSQL = `
PRAGMA journal_mode = WAL;

CREATE TABLE IF NOT EXISTS prefix_snapshots (
	endpoint TEXT NOT NULL,
	prefix TEXT NOT NULL,
	payload_gz BLOB,
	etag TEXT,
	updated_at INTEGER NOT NULL,
	item_count INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (endpoint, prefix)
);

CREATE TABLE IF NOT EXISTS local_segments (
	uuid TEXT PRIMARY KEY,
	prefix TEXT NOT NULL,
	video_id TEXT NOT NULL,
	cid TEXT NOT NULL,
	category TEXT NOT NULL,
	action_type TEXT NOT NULL,
	start_time REAL NOT NULL,
	end_time REAL NOT NULL,
	video_duration REAL NOT NULL DEFAULT 0,
	locked INTEGER NOT NULL DEFAULT 0,
	votes INTEGER NOT NULL DEFAULT 0,
	description TEXT NOT NULL DEFAULT '',
	user_id TEXT NOT NULL DEFAULT '',
	time_submitted INTEGER NOT NULL,
	hidden INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_local_segments_prefix ON local_segments(prefix);
CREATE INDEX IF NOT EXISTS idx_local_segments_video ON local_segments(video_id);

CREATE TABLE IF NOT EXISTS local_votes (
	uuid TEXT PRIMARY KEY,
	delta INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS kv_cache (
	cache_key TEXT PRIMARY KEY,
	status INTEGER NOT NULL,
	content_type TEXT NOT NULL,
	payload_gz BLOB NOT NULL,
	etag TEXT,
	updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS meta (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
`

const prunePlanTableSQL = `CREATE TEMP TABLE IF NOT EXISTS kv_prune_plan (
	seq INTEGER PRIMARY KEY,
	cache_key TEXT NOT NULL,
	updated_at INTEGER NOT NULL
)`

const putSnapSQL = `
INSERT INTO prefix_snapshots (endpoint, prefix, payload_gz, etag, updated_at, item_count)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(endpoint, prefix) DO UPDATE SET
	payload_gz = excluded.payload_gz,
	etag = excluded.etag,
	updated_at = excluded.updated_at,
	item_count = excluded.item_count
`

const putKVSQL = `
INSERT INTO kv_cache (cache_key, status, content_type, payload_gz, etag, updated_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(cache_key) DO UPDATE SET
	status = excluded.status,
	content_type = excluded.content_type,
	payload_gz = excluded.payload_gz,
	etag = excluded.etag,
	updated_at = excluded.updated_at
`

const touchSnapSQL = `
UPDATE prefix_snapshots
SET updated_at = ?, etag = COALESCE(?, etag)
WHERE endpoint = ? AND prefix = ?
`

const insertLocalSegSQL = `
INSERT INTO local_segments (
	uuid, prefix, video_id, cid, category, action_type,
	start_time, end_time, video_duration, locked, votes,
	description, user_id, time_submitted, hidden
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(uuid) DO NOTHING
`

const upsertVoteSQL = `
INSERT INTO local_votes (uuid, delta, updated_at) VALUES (?, ?, ?)
ON CONFLICT(uuid) DO UPDATE SET
	delta = excluded.delta,
	updated_at = excluded.updated_at
`

const setMetaSQL = `
INSERT INTO meta (key, value) VALUES (?, ?)
ON CONFLICT(key) DO UPDATE SET value = excluded.value
`

const kvOverLimitSQL = `
SELECT cache_key, updated_at FROM (
	SELECT cache_key, updated_at,
		substr(cache_key, 1, instr(cache_key, '?') - 1) AS kv_path,
		ROW_NUMBER() OVER (
			PARTITION BY substr(cache_key, 1, instr(cache_key, '?') - 1)
			ORDER BY updated_at DESC, cache_key DESC
		) AS rn
	FROM kv_cache WHERE instr(cache_key, '?') > 0
)
WHERE rn > COALESCE((SELECT value FROM json_each(?) WHERE key = kv_path), ?)
`

// DB wraps the separated SQLite write and read pools.
type DB struct {
	writeDB *sql.DB
	readDB  *sql.DB
	path    string
	dir     string
	tuning  Tuning

	writeMu sync.Mutex

	// Write statements bound to writeDB
	stmtPutSnap      *sql.Stmt
	stmtTouchSnap    *sql.Stmt
	stmtInsLocalSeg  *sql.Stmt
	stmtGetVoteW     *sql.Stmt
	stmtUpsertVote   *sql.Stmt
	stmtUpdateVotes  *sql.Stmt
	stmtPutKV        *sql.Stmt
	stmtCountKVPathW *sql.Stmt
	stmtPruneKVPathW *sql.Stmt
	stmtSetMeta      *sql.Stmt

	// Read statements bound to readDB
	stmtGetSnap       *sql.Stmt
	stmtLocalByPrefix *sql.Stmt
	stmtLocalByVideo  *sql.Stmt
	stmtLocalByUUID   *sql.Stmt
	stmtGetKV         *sql.Stmt
	stmtGetMeta       *sql.Stmt
	stmtHealth        *sql.Stmt
	stmtCountSnaps    *sql.Stmt
	stmtCountLocal    *sql.Stmt
	stmtCountKV       *sql.Stmt
	stmtAllMeta       *sql.Stmt

	closeOnce sync.Once
	closed    bool
}

// Open opens and initializes the SQLite mirror database with separate write and
// query_only read pools.
func Open(dbPath string, tuning Tuning) (*DB, error) {
	resolved, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, fmt.Errorf("resolve db path: %w", err)
	}
	dir := filepath.Dir(resolved)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create db dir: %w", err)
	}

	if tuning.CacheSizeKB <= 0 {
		tuning = EnvTuning()
	}
	if tuning.ReadConns <= 0 {
		tuning.ReadConns = defaultReadConns
	}
	if tuning.WriteCacheKB <= 0 {
		tuning.WriteCacheKB = max(minWriteCacheKB, tuning.CacheSizeKB/2)
	}
	if tuning.ReadCacheKB <= 0 {
		tuning.ReadCacheKB = max(minReadCacheKB, max(0, tuning.CacheSizeKB-tuning.WriteCacheKB)/tuning.ReadConns)
	}

	slashPath := filepath.ToSlash(resolved)
	writeDSN := slashPath +
		"?_txlock=immediate" +
		"&_pragma=journal_mode(WAL)" +
		"&_pragma=synchronous(" + tuning.Synchronous + ")" +
		"&_pragma=cache_size(-" + strconv.Itoa(tuning.WriteCacheKB) + ")" +
		"&_pragma=temp_store(FILE)" +
		"&_pragma=mmap_size(0)" +
		"&_pragma=wal_autocheckpoint(" + strconv.Itoa(tuning.WALAutocheckpoint) + ")" +
		"&_pragma=busy_timeout(" + strconv.Itoa(tuning.BusyTimeoutMs) + ")"

	writeDB, err := sql.Open("sqlite", writeDSN)
	if err != nil {
		return nil, fmt.Errorf("open write sqlite: %w", err)
	}
	writeDB.SetMaxOpenConns(1)
	writeDB.SetMaxIdleConns(1)
	writeDB.SetConnMaxLifetime(0)
	writeDB.SetConnMaxIdleTime(0)

	if _, err := writeDB.Exec(schemaSQL); err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("init schema: %w", err)
	}
	if _, err := writeDB.Exec(prunePlanTableSQL); err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("init prune plan table: %w", err)
	}

	readDSN := slashPath +
		"?_pragma=query_only(ON)" +
		"&_pragma=cache_size(-" + strconv.Itoa(tuning.ReadCacheKB) + ")" +
		"&_pragma=temp_store(FILE)" +
		"&_pragma=mmap_size(0)" +
		"&_pragma=busy_timeout(" + strconv.Itoa(tuning.BusyTimeoutMs) + ")"

	readDB, err := sql.Open("sqlite", readDSN)
	if err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("open read sqlite: %w", err)
	}
	readDB.SetMaxOpenConns(tuning.ReadConns)
	readDB.SetMaxIdleConns(tuning.ReadConns)
	readDB.SetConnMaxLifetime(0)

	if err := readDB.Ping(); err != nil {
		_ = readDB.Close()
		_ = writeDB.Close()
		return nil, fmt.Errorf("ping read sqlite: %w", err)
	}

	d := &DB{
		writeDB: writeDB,
		readDB:  readDB,
		path:    resolved,
		dir:     dir,
		tuning:  tuning,
	}
	if err := d.prepare(); err != nil {
		_ = readDB.Close()
		_ = writeDB.Close()
		return nil, err
	}
	return d, nil
}

func (d *DB) prepare() error {
	var err error
	for _, item := range []struct {
		pool  *sql.DB
		dst   **sql.Stmt
		query string
	}{
		// Writer statements
		{d.writeDB, &d.stmtPutSnap, putSnapSQL},
		{d.writeDB, &d.stmtTouchSnap, touchSnapSQL},
		{d.writeDB, &d.stmtInsLocalSeg, insertLocalSegSQL},
		{d.writeDB, &d.stmtGetVoteW, "SELECT delta FROM local_votes WHERE uuid = ?"},
		{d.writeDB, &d.stmtUpsertVote, upsertVoteSQL},
		{d.writeDB, &d.stmtUpdateVotes, "UPDATE local_segments SET votes = votes + ? WHERE uuid = ?"},
		{d.writeDB, &d.stmtPutKV, putKVSQL},
		{d.writeDB, &d.stmtCountKVPathW, "SELECT COUNT(*) FROM kv_cache WHERE cache_key >= ? AND cache_key < ?"},
		{d.writeDB, &d.stmtPruneKVPathW, `DELETE FROM kv_cache WHERE rowid IN (
			SELECT rowid FROM kv_cache WHERE cache_key >= ? AND cache_key < ?
			ORDER BY updated_at ASC, cache_key ASC LIMIT ?)`},
		{d.writeDB, &d.stmtSetMeta, setMetaSQL},

		// Reader statements
		{d.readDB, &d.stmtGetSnap, "SELECT payload_gz, etag, updated_at, item_count FROM prefix_snapshots WHERE endpoint = ? AND prefix = ?"},
		{d.readDB, &d.stmtLocalByPrefix, "SELECT * FROM local_segments WHERE prefix = ? AND hidden = 0 ORDER BY time_submitted ASC"},
		{d.readDB, &d.stmtLocalByVideo, "SELECT * FROM local_segments WHERE video_id = ? AND hidden = 0 ORDER BY time_submitted ASC"},
		{d.readDB, &d.stmtLocalByUUID, "SELECT * FROM local_segments WHERE uuid = ?"},
		{d.readDB, &d.stmtGetKV, "SELECT status, content_type, payload_gz, etag, updated_at FROM kv_cache WHERE cache_key = ?"},
		{d.readDB, &d.stmtGetMeta, "SELECT value FROM meta WHERE key = ?"},
		{d.readDB, &d.stmtHealth, "SELECT 1"},
		{d.readDB, &d.stmtCountSnaps, "SELECT endpoint, COUNT(*), COALESCE(SUM(item_count), 0) FROM prefix_snapshots GROUP BY endpoint"},
		{d.readDB, &d.stmtCountLocal, "SELECT COUNT(*) FROM local_segments WHERE hidden = 0"},
		{d.readDB, &d.stmtCountKV, "SELECT COUNT(*) FROM kv_cache"},
		{d.readDB, &d.stmtAllMeta, "SELECT key, value FROM meta"},
	} {
		*item.dst, err = item.pool.Prepare(item.query)
		if err != nil {
			return fmt.Errorf("prepare %q: %w", firstLine(item.query), err)
		}
	}
	return nil
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// Path returns the absolute SQLite database path.
func (d *DB) Path() string { return d.path }

// Dir returns the directory containing the SQLite database.
func (d *DB) Dir() string { return d.dir }

// Tuning returns the active SQLite tuning configuration.
func (d *DB) Tuning() Tuning { return d.tuning }

// GetMeta reads a meta value or returns defaultValue if absent.
func (d *DB) GetMeta(key, defaultValue string) string {
	var value string
	if err := d.stmtGetMeta.QueryRow(key).Scan(&value); err != nil {
		return defaultValue
	}
	return value
}

// SetMeta writes a meta key/value pair.
func (d *DB) SetMeta(key, value string) error {
	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	if d.closed {
		return errors.New("database is closed")
	}
	_, err := d.stmtSetMeta.Exec(key, value)
	return err
}

func setMetaTx(tx *sql.Tx, key, value string) error {
	_, err := tx.Exec(setMetaSQL, key, value)
	return err
}

func getMetaTx(tx *sql.Tx, key, defaultValue string) (string, error) {
	var value string
	err := tx.QueryRow("SELECT value FROM meta WHERE key = ?", key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return defaultValue, nil
	}
	if err != nil {
		return "", err
	}
	return value, nil
}

func incrementMetaTx(tx *sql.Tx, key string, delta int64) (int64, error) {
	raw, err := getMetaTx(tx, key, "0")
	if err != nil {
		return 0, err
	}
	current, _ := strconv.ParseInt(raw, 10, 64)
	next := current + delta
	if err := setMetaTx(tx, key, strconv.FormatInt(next, 10)); err != nil {
		return 0, err
	}
	return next, nil
}

// IncrementMeta atomically increments a numeric meta counter.
func (d *DB) IncrementMeta(key string, delta int64) (int64, error) {
	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	if d.closed {
		return 0, errors.New("database is closed")
	}
	tx, err := d.writeDB.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	next, err := incrementMetaTx(tx, key, delta)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return next, nil
}

// BumpLocalRevision increments local_revision used in mirror ETags.
func (d *DB) BumpLocalRevision() (int64, error) {
	return d.IncrementMeta("local_revision", 1)
}

func gzipBytes(raw []byte, level int) ([]byte, error) {
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, level)
	if err != nil {
		return nil, err
	}
	if _, err := zw.Write(raw); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func gunzipBytes(raw []byte) ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	return io.ReadAll(zr)
}

// EncodeSnapshotPayload validates JSON and compresses non-empty payloads at gzip level 4.
// Empty arrays store payload_gz = NULL matching the Node.js implementation.
func EncodeSnapshotPayload(itemsOrRawJSON any) (gz []byte, itemCount int64, err error) {
	var rawBytes []byte
	switch value := itemsOrRawJSON.(type) {
	case nil:
		rawBytes = []byte("[]")
	case string:
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			rawBytes = []byte("[]")
		} else {
			rawBytes = []byte(trimmed)
		}
	case []byte:
		trimmed := bytes.TrimSpace(value)
		if len(trimmed) == 0 {
			rawBytes = []byte("[]")
		} else {
			rawBytes = trimmed
		}
	case json.RawMessage:
		trimmed := bytes.TrimSpace(value)
		if len(trimmed) == 0 {
			rawBytes = []byte("[]")
		} else {
			rawBytes = trimmed
		}
	case []any:
		encoded, marshalErr := json.Marshal(value)
		if marshalErr != nil {
			return nil, 0, marshalErr
		}
		rawBytes = encoded
	case []map[string]any:
		encoded, marshalErr := json.Marshal(value)
		if marshalErr != nil {
			return nil, 0, marshalErr
		}
		rawBytes = encoded
	default:
		encoded, marshalErr := json.Marshal(value)
		if marshalErr != nil {
			return nil, 0, marshalErr
		}
		rawBytes = encoded
	}

	var parsed any
	if err := json.Unmarshal(rawBytes, &parsed); err != nil {
		return nil, 0, fmt.Errorf("invalid snapshot JSON: %w", err)
	}
	if list, ok := parsed.([]any); ok {
		itemCount = int64(len(list))
		if len(list) == 0 {
			return nil, 0, nil
		}
	} else {
		itemCount = 1
	}

	gz, err = gzipBytes(rawBytes, 4)
	return gz, itemCount, err
}

// GetPrefixSnapshot reads and decompresses a cached snapshot, returning nil if absent.
func (d *DB) GetPrefixSnapshot(endpoint, prefix4 string) (*Snapshot, error) {
	var payload []byte
	var etag sql.NullString
	var updatedAt, itemCount int64
	err := d.stmtGetSnap.QueryRow(endpoint, strings.ToLower(prefix4)).
		Scan(&payload, &etag, &updatedAt, &itemCount)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	items := []any{}
	if len(payload) > 0 {
		raw, err := gunzipBytes(payload)
		if err != nil {
			return nil, fmt.Errorf("gunzip snapshot %s/%s: %w", endpoint, prefix4, err)
		}
		var parsed any
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return nil, fmt.Errorf("parse snapshot %s/%s: %w", endpoint, prefix4, err)
		}
		if list, ok := parsed.([]any); ok {
			items = list
		} else if parsed != nil {
			items = []any{parsed}
		}
	}
	return &Snapshot{
		Items:     items,
		Etag:      etag.String,
		UpdatedAt: updatedAt,
		ItemCount: itemCount,
	}, nil
}

// PutPrefixSnapshot validates, compresses, and stores a prefix snapshot.
func (d *DB) PutPrefixSnapshot(endpoint, prefix4 string, itemsOrRawJSON any, etag string, now int64) (PutResult, error) {
	gz, itemCount, err := EncodeSnapshotPayload(itemsOrRawJSON)
	if err != nil {
		return PutResult{}, err
	}
	normalizedEtag := NormalizeStrongEtag(etag)
	var etagArg any
	if normalizedEtag != "" {
		etagArg = normalizedEtag
	}
	var gzArg any
	if len(gz) > 0 {
		gzArg = gz
	}

	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	if d.closed {
		return PutResult{}, errors.New("database is closed")
	}
	if _, err := d.stmtPutSnap.Exec(endpoint, strings.ToLower(prefix4), gzArg, etagArg, now, itemCount); err != nil {
		return PutResult{}, err
	}
	return PutResult{ItemCount: itemCount, Etag: normalizedEtag, UpdatedAt: now}, nil
}

// PutPrefixSnapshotsBatch writes a slice of snapshots in a single SQLite transaction.
func (d *DB) PutPrefixSnapshotsBatch(entries []BatchEntry) error {
	if len(entries) == 0 {
		return nil
	}

	type encodedEntry struct {
		endpoint  string
		prefix4   string
		gz        any
		etag      any
		now       int64
		itemCount int64
	}
	prepared := make([]encodedEntry, 0, len(entries))
	for _, entry := range entries {
		gz, itemCount, err := EncodeSnapshotPayload(entry.Items)
		if err != nil {
			return err
		}
		var gzArg any
		if len(gz) > 0 {
			gzArg = gz
		}
		var etagArg any
		if normalized := NormalizeStrongEtag(entry.Etag); normalized != "" {
			etagArg = normalized
		}
		ts := entry.Now
		if ts == 0 {
			ts = Now()
		}
		prepared = append(prepared, encodedEntry{
			endpoint:  entry.Endpoint,
			prefix4:   strings.ToLower(entry.Prefix4),
			gz:        gzArg,
			etag:      etagArg,
			now:       ts,
			itemCount: itemCount,
		})
	}

	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	if d.closed {
		return errors.New("database is closed")
	}
	tx, err := d.writeDB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt := tx.Stmt(d.stmtPutSnap)
	for _, item := range prepared {
		if _, err := stmt.Exec(item.endpoint, item.prefix4, item.gz, item.etag, item.now, item.itemCount); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// TouchPrefixSnapshot updates updated_at and optionally ETag after an HTTP 304.
func (d *DB) TouchPrefixSnapshot(endpoint, prefix4, etag string, now int64) error {
	var etagArg any
	if normalized := NormalizeStrongEtag(etag); normalized != "" {
		etagArg = normalized
	}
	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	if d.closed {
		return errors.New("database is closed")
	}
	_, err := d.stmtTouchSnap.Exec(now, etagArg, endpoint, strings.ToLower(prefix4))
	return err
}

// InsertLocalSegment records a locally submitted segment and increments local_revision.
func (d *DB) InsertLocalSegment(seg LocalSegment) error {
	prefix := strings.ToLower(seg.Prefix)
	if prefix == "" {
		prefix = VideoPrefix4(seg.VideoID)
	}
	actionType := seg.ActionType
	if actionType == "" {
		actionType = "skip"
	}
	timeSubmitted := seg.TimeSubmitted
	if timeSubmitted == 0 {
		timeSubmitted = Now()
	}

	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	if d.closed {
		return errors.New("database is closed")
	}
	tx, err := d.writeDB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Stmt(d.stmtInsLocalSeg).Exec(
		seg.UUID, prefix, seg.VideoID, seg.CID, seg.Category, actionType,
		seg.StartTime, seg.EndTime, seg.VideoDuration, seg.Locked, seg.Votes,
		seg.Description, seg.UserID, timeSubmitted, seg.Hidden,
	); err != nil {
		return err
	}
	if _, err := incrementMetaTx(tx, "local_revision", 1); err != nil {
		return err
	}
	return tx.Commit()
}

func scanLocalSegment(scan func(...any) error) (LocalSegment, error) {
	var seg LocalSegment
	err := scan(
		&seg.UUID, &seg.Prefix, &seg.VideoID, &seg.CID, &seg.Category, &seg.ActionType,
		&seg.StartTime, &seg.EndTime, &seg.VideoDuration, &seg.Locked, &seg.Votes,
		&seg.Description, &seg.UserID, &seg.TimeSubmitted, &seg.Hidden,
	)
	return seg, err
}

func (d *DB) queryLocalSegments(stmt *sql.Stmt, arg any) ([]LocalSegment, error) {
	rows, err := stmt.Query(arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LocalSegment
	for rows.Next() {
		seg, err := scanLocalSegment(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, seg)
	}
	return out, rows.Err()
}

// GetLocalSegmentsByPrefix returns visible local segments matching a 4-hex prefix.
func (d *DB) GetLocalSegmentsByPrefix(prefix4 string) ([]LocalSegment, error) {
	return d.queryLocalSegments(d.stmtLocalByPrefix, strings.ToLower(prefix4))
}

// GetLocalSegmentsByVideo returns visible local segments for an exact videoID.
func (d *DB) GetLocalSegmentsByVideo(videoID string) ([]LocalSegment, error) {
	return d.queryLocalSegments(d.stmtLocalByVideo, videoID)
}

// GetLocalSegmentByUUID fetches a single local segment by UUID or returns nil.
func (d *DB) GetLocalSegmentByUUID(uuid string) (*LocalSegment, error) {
	seg, err := scanLocalSegment(d.stmtLocalByUUID.QueryRow(uuid).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &seg, nil
}

// ApplyLocalVote records a local vote delta (1 up, 0 down, 20 undo) and bumps local_revision.
func (d *DB) ApplyLocalVote(uuid string, voteType int, now int64) (delta int64, changed bool, err error) {
	if voteType != 0 && voteType != 1 && voteType != 20 {
		var existing int64
		if scanErr := d.readDB.QueryRow("SELECT delta FROM local_votes WHERE uuid = ?", uuid).Scan(&existing); scanErr == nil {
			return existing, false, nil
		}
		return 0, false, nil
	}

	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	if d.closed {
		return 0, false, errors.New("database is closed")
	}
	tx, err := d.writeDB.Begin()
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()

	var current int64
	if scanErr := tx.Stmt(d.stmtGetVoteW).QueryRow(uuid).Scan(&current); scanErr != nil && !errors.Is(scanErr, sql.ErrNoRows) {
		return 0, false, scanErr
	}

	nextDelta := current
	var step int64
	switch voteType {
	case 1:
		nextDelta++
		step = 1
	case 0:
		nextDelta--
		step = -1
	case 20:
		step = -current
		nextDelta = 0
	}

	if _, err := tx.Stmt(d.stmtUpsertVote).Exec(uuid, nextDelta, now); err != nil {
		return 0, false, err
	}
	if step != 0 {
		if _, err := tx.Stmt(d.stmtUpdateVotes).Exec(step, uuid); err != nil {
			return 0, false, err
		}
	}
	if _, err := incrementMetaTx(tx, "local_revision", 1); err != nil {
		return 0, false, err
	}
	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	return nextDelta, true, nil
}

// GetLocalVotesMap fetches vote deltas for a list of segment UUIDs in 200-item chunks.
func (d *DB) GetLocalVotesMap(uuids []string) (map[string]int64, error) {
	result := make(map[string]int64)
	if len(uuids) == 0 {
		return result, nil
	}
	seen := make(map[string]struct{}, len(uuids))
	unique := make([]string, 0, len(uuids))
	for _, u := range uuids {
		if u == "" {
			continue
		}
		if _, ok := seen[u]; ok {
			continue
		}
		seen[u] = struct{}{}
		unique = append(unique, u)
	}
	const chunkSize = 200
	for i := 0; i < len(unique); i += chunkSize {
		end := i + chunkSize
		if end > len(unique) {
			end = len(unique)
		}
		chunk := unique[i:end]
		placeholders := strings.Repeat("?,", len(chunk)-1) + "?"
		args := make([]any, len(chunk))
		for idx, id := range chunk {
			args[idx] = id
		}
		rows, err := d.readDB.Query(
			"SELECT uuid, delta FROM local_votes WHERE uuid IN ("+placeholders+")",
			args...,
		)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			var delta int64
			if err := rows.Scan(&id, &delta); err != nil {
				rows.Close()
				return nil, err
			}
			result[id] = delta
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return result, nil
}

// GetKVCache returns a decompressed KV entry or nil if not found.
func (d *DB) GetKVCache(key string) (*KVCacheEntry, error) {
	var status int
	var contentType string
	var payload []byte
	var etag sql.NullString
	var updatedAt int64
	err := d.stmtGetKV.QueryRow(key).Scan(&status, &contentType, &payload, &etag, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	body, err := gunzipBytes(payload)
	if err != nil {
		return nil, fmt.Errorf("gunzip kv_cache %q: %w", key, err)
	}
	return &KVCacheEntry{
		Status:      status,
		ContentType: contentType,
		Body:        body,
		Etag:        etag.String,
		UpdatedAt:   updatedAt,
	}, nil
}

// PutKVCache compresses and stores a KV cache entry.
func (d *DB) PutKVCache(key string, status int, contentType string, body []byte, etag string, now int64) error {
	if contentType == "" {
		contentType = "application/json; charset=utf-8"
	}
	gz, err := gzipBytes(body, 4)
	if err != nil {
		return err
	}
	var etagArg any
	if normalized := NormalizeStrongEtag(etag); normalized != "" {
		etagArg = normalized
	}

	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	if d.closed {
		return errors.New("database is closed")
	}
	_, err = d.stmtPutKV.Exec(key, status, contentType, gz, etagArg, now)
	return err
}

func assertPositiveInt(name string, value int64) error {
	if value < 1 {
		return fmt.Errorf("%s must be a positive integer, got %d", name, value)
	}
	return nil
}

// PruneKVPath trims query-bearing kv_cache entries under pathname down to limit,
// keeping the most recently updated rows (breaking ties by descending cache_key).
// Query-less keys (e.g. "/api/overview") are never evicted.
func (d *DB) PruneKVPath(pathname string, limit int64) (int64, error) {
	if !strings.HasPrefix(pathname, "/") || strings.Contains(pathname, "?") {
		return 0, fmt.Errorf("pathname must start with / and exclude query, got %q", pathname)
	}
	if err := assertPositiveInt("limit", limit); err != nil {
		return 0, err
	}
	lo := pathname + "?"
	hi := pathname + "@"

	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	if d.closed {
		return 0, errors.New("database is closed")
	}
	var count int64
	if err := d.stmtCountKVPathW.QueryRow(lo, hi).Scan(&count); err != nil {
		return 0, err
	}
	excess := count - limit
	if excess <= 0 {
		return 0, nil
	}
	res, err := d.stmtPruneKVPathW.Exec(lo, hi, excess)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// PlanKVPrune computes over-limit query-bearing kv_cache keys into the temp table
// kv_prune_plan sorted once, so RunKVPrunePlan can delete safely in batches.
func (d *DB) PlanKVPrune(maxEntries int64, pathLimits map[string]int64) (int64, error) {
	if err := assertPositiveInt("maxEntries", maxEntries); err != nil {
		return 0, err
	}
	if pathLimits == nil {
		pathLimits = map[string]int64{}
	}
	for p, n := range pathLimits {
		if err := assertPositiveInt("pathLimits["+p+"]", n); err != nil {
			return 0, err
		}
	}
	limitsJSON, err := json.Marshal(pathLimits)
	if err != nil {
		return 0, err
	}

	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	if d.closed {
		return 0, errors.New("database is closed")
	}
	if _, err := d.writeDB.Exec(prunePlanTableSQL); err != nil {
		return 0, err
	}
	tx, err := d.writeDB.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DELETE FROM kv_prune_plan"); err != nil {
		return 0, err
	}
	res, err := tx.Exec("INSERT INTO kv_prune_plan (cache_key, updated_at) "+kvOverLimitSQL, string(limitsJSON), maxEntries)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// RunKVPrunePlan deletes up to batchSize planned entries whose updated_at has
// not changed since planning. Because kv_prune_plan stores cache_key rather than
// rowid, concurrent VACUUM cannot misdirect deletions.
func (d *DB) RunKVPrunePlan(batchSize int64) (removed int64, done bool, err error) {
	if err := assertPositiveInt("batchSize", batchSize); err != nil {
		return 0, false, err
	}

	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	if d.closed {
		return 0, false, errors.New("database is closed")
	}
	if _, err := d.writeDB.Exec(prunePlanTableSQL); err != nil {
		return 0, false, err
	}
	tx, err := d.writeDB.Begin()
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()

	res, err := tx.Exec(`DELETE FROM kv_cache WHERE cache_key IN (
		SELECT p.cache_key FROM (
			SELECT cache_key, updated_at FROM kv_prune_plan ORDER BY seq LIMIT ?
		) AS p
		WHERE p.updated_at = (SELECT updated_at FROM kv_cache AS k WHERE k.cache_key = p.cache_key)
	)`, batchSize)
	if err != nil {
		return 0, false, err
	}
	removed, _ = res.RowsAffected()

	shifted, err := tx.Exec("DELETE FROM kv_prune_plan WHERE seq IN (SELECT seq FROM kv_prune_plan ORDER BY seq LIMIT ?)", batchSize)
	if err != nil {
		return 0, false, err
	}
	shiftedCount, _ := shifted.RowsAffected()

	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	return removed, shiftedCount < batchSize, nil
}

// HealthCheck verifies SQLite read availability.
func (d *DB) HealthCheck() error {
	var one int
	if err := d.stmtHealth.QueryRow().Scan(&one); err != nil {
		return err
	}
	if one != 1 {
		return errors.New("unexpected health check result")
	}
	return nil
}

// Checkpoint folds the WAL back into the main SQLite database file.
func (d *DB) Checkpoint() error {
	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	if d.closed {
		return nil
	}
	_, err := d.writeDB.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	return err
}

// Stats collects database sizes, row counts, and metadata.
func (d *DB) Stats() (Stats, error) {
	stats := Stats{
		DBPath: d.path,
		DBDir:  d.dir,
		Endpoints: map[string]EndpointStat{
			"skipSegments":   {},
			"videoLabels":    {},
			"lockCategories": {},
			"portVideo":      {},
		},
		Meta: map[string]string{},
	}

	rows, err := d.stmtCountSnaps.Query()
	if err != nil {
		return stats, err
	}
	for rows.Next() {
		var ep string
		var count, items int64
		if err := rows.Scan(&ep, &count, &items); err != nil {
			rows.Close()
			return stats, err
		}
		stats.Endpoints[ep] = EndpointStat{Prefixes: count, Items: items}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return stats, err
	}
	rows.Close()

	if info, err := os.Stat(d.path); err == nil {
		stats.DBBytes = info.Size()
	}
	if info, err := os.Stat(d.path + "-wal"); err == nil {
		stats.WALBytes = info.Size()
	}
	if err := d.stmtCountLocal.QueryRow().Scan(&stats.LocalSegments); err != nil {
		return stats, err
	}
	if err := d.stmtCountKV.QueryRow().Scan(&stats.KVEntries); err != nil {
		return stats, err
	}

	metaRows, err := d.stmtAllMeta.Query()
	if err != nil {
		return stats, err
	}
	defer metaRows.Close()
	for metaRows.Next() {
		var key, value string
		if err := metaRows.Scan(&key, &value); err != nil {
			return stats, err
		}
		stats.Meta[key] = value
	}
	return stats, metaRows.Err()
}

// Close closes the read pool first so WAL readers release snapshots, checkpoints
// on the writer, and closes the write pool.
func (d *DB) Close() error {
	var firstErr error
	d.closeOnce.Do(func() {
		if d.readDB != nil {
			if err := d.readDB.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		d.writeMu.Lock()
		if !d.closed && d.writeDB != nil {
			_, _ = d.writeDB.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
			d.closed = true
			if err := d.writeDB.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		d.writeMu.Unlock()
	})
	return firstErr
}
