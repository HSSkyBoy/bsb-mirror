package api

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/HSSkyBoy/bsb-mirror/internal/store"
)

const (
	defaultKVMaxEntries       int64 = 5000
	defaultKVMaxContentLabels int64 = 50_000
	minKVMaxEntries           int64 = 100
)

// Config configures the standalone VPS HTTP mirror server.
type Config struct {
	DataDir                   string
	DBPath                    string
	Host                      string
	Port                      int
	UpstreamPrimary           string
	UpstreamTimeout           time.Duration
	ServeStrategy             string
	CacheTTL                  time.Duration
	KVTTL                     time.Duration
	KVMaxEntries              int64
	KVMaxEntriesContentLabels int64
	SurvivalWrites            bool
	SyncMode                  string
	SyncDumpURL               string
	SyncEnabled               bool
	SyncRatePerSec            float64
	SyncConcurrency           int
	SyncIntervalHours         float64
	SyncSupplementary         bool
	MinFreeDiskMB             float64
	ProbeInterval             time.Duration
	SQLiteTuning              store.Tuning
	Logger                    *slog.Logger

	rawSyncMode          string
	syncEnabledExplicitF bool
	legacySyncIgnored    bool
}

// DefaultConfig returns the documented defaults matching HSSkyBoy/bsb-mirror
// (notably defaulting ServeStrategy to local-first).
func DefaultConfig() Config {
	return Config{
		DataDir:                   "./data",
		Host:                      "::",
		Port:                      9867,
		UpstreamTimeout:           5 * time.Second,
		ServeStrategy:             "local-first",
		CacheTTL:                  300 * time.Second,
		KVTTL:                     300 * time.Second,
		KVMaxEntries:              defaultKVMaxEntries,
		KVMaxEntriesContentLabels: defaultKVMaxContentLabels,
		SurvivalWrites:            true,
		SyncMode:                  "on-demand",
		SyncEnabled:               true,
		SyncRatePerSec:            2,
		SyncConcurrency:           1,
		SyncIntervalHours:         24,
		MinFreeDiskMB:             512,
		ProbeInterval:             time.Minute,
		SQLiteTuning:              store.ResolveTuning(nil),
	}
}

// ConfigFromEnv builds Config from process environment variables.
func ConfigFromEnv() Config {
	return ConfigFrom(os.Getenv)
}

// ConfigFrom builds Config from getenv, logging warnings for invalid values
// rather than aborting startup.
func ConfigFrom(getenv func(string) string) Config {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	cfg := DefaultConfig()
	cfg.Logger = NewLogger(getenv("LOG_LEVEL"), os.Stderr)
	cfg.SQLiteTuning = store.ResolveTuning(getenv)

	setStr := func(env string, dst *string) {
		if v := strings.TrimSpace(getenv(env)); v != "" {
			*dst = v
		}
	}
	setInt := func(env string, dst *int) {
		if raw := strings.TrimSpace(getenv(env)); raw != "" {
			if v, err := strconv.Atoi(raw); err == nil {
				*dst = v
			}
		}
	}
	setFloat := func(env string, dst *float64) {
		if raw := strings.TrimSpace(getenv(env)); raw != "" {
			if v, err := strconv.ParseFloat(raw, 64); err == nil {
				*dst = v
			}
		}
	}

	setStr("DATA_DIR", &cfg.DataDir)
	setStr("DB_PATH", &cfg.DBPath)
	setStr("HOST", &cfg.Host)
	setInt("PORT", &cfg.Port)
	setStr("UPSTREAM_PRIMARY", &cfg.UpstreamPrimary)
	if raw := strings.TrimSpace(getenv("UPSTREAM_TIMEOUT_MS")); raw != "" {
		if v, err := strconv.ParseFloat(raw, 64); err == nil && v > 0 {
			cfg.UpstreamTimeout = time.Duration(v * float64(time.Millisecond))
		}
	}
	setStr("SERVE_STRATEGY", &cfg.ServeStrategy)
	if raw := strings.TrimSpace(getenv("CACHE_TTL_SEC")); raw != "" {
		if v, err := strconv.ParseFloat(raw, 64); err == nil && v >= 0 {
			cfg.CacheTTL = time.Duration(v * float64(time.Second))
		}
	}
	if raw := strings.TrimSpace(getenv("KV_TTL_SEC")); raw != "" {
		if v, err := strconv.ParseFloat(raw, 64); err == nil && v >= 0 {
			cfg.KVTTL = time.Duration(v * float64(time.Second))
		}
	}
	cfg.KVMaxEntries = ResolveKVLimit("KV_MAX_ENTRIES", getenv("KV_MAX_ENTRIES"), defaultKVMaxEntries, cfg.Logger)
	cfg.KVMaxEntriesContentLabels = ResolveKVLimit("KV_MAX_ENTRIES_CONTENT_LABELS",
		getenv("KV_MAX_ENTRIES_CONTENT_LABELS"), defaultKVMaxContentLabels, cfg.Logger)
	if raw := strings.TrimSpace(getenv("SURVIVAL_WRITES")); raw != "" {
		cfg.SurvivalWrites = !strings.EqualFold(raw, "false")
	}

	cfg.rawSyncMode = strings.TrimSpace(getenv("SYNC_MODE"))
	cfg.SyncMode = cfg.rawSyncMode
	setStr("SYNC_DUMP_URL", &cfg.SyncDumpURL)
	rawSyncEnabled := strings.TrimSpace(getenv("SYNC_ENABLED"))
	if strings.EqualFold(rawSyncEnabled, "false") {
		cfg.SyncEnabled = false
		cfg.syncEnabledExplicitF = true
	} else {
		cfg.SyncEnabled = true
	}
	if cfg.UpstreamPrimary != "" && cfg.rawSyncMode == "" && cfg.SyncDumpURL == "" && strings.EqualFold(rawSyncEnabled, "true") {
		cfg.legacySyncIgnored = true
	}
	setFloat("SYNC_RATE_PER_SEC", &cfg.SyncRatePerSec)
	setInt("SYNC_CONCURRENCY", &cfg.SyncConcurrency)
	setFloat("SYNC_INTERVAL_HOURS", &cfg.SyncIntervalHours)
	if raw := strings.TrimSpace(getenv("SYNC_SUPPLEMENTARY")); raw != "" {
		cfg.SyncSupplementary = strings.EqualFold(raw, "true")
	}
	setFloat("MIN_FREE_DISK_MB", &cfg.MinFreeDiskMB)
	return cfg
}

var decimalDigits = regexp.MustCompile(`^\d+$`)

// ResolveKVLimit validates a positive decimal integer limit, clamping values
// below minKVMaxEntries (100) and falling back to defaultValue on malformed
// inputs while emitting warnings.
func ResolveKVLimit(name, raw string, defaultValue int64, logger *slog.Logger) int64 {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return defaultValue
	}
	if !decimalDigits.MatchString(trimmed) {
		if logger != nil {
			logger.Warn(fmt.Sprintf("[kv] %s=%s is invalid; using default %d", name, trimmed, defaultValue))
		}
		return defaultValue
	}
	parsed, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil || parsed <= 0 || parsed > 9007199254740991 {
		if logger != nil {
			logger.Warn(fmt.Sprintf("[kv] %s=%s is invalid; using default %d", name, trimmed, defaultValue))
		}
		return defaultValue
	}
	if parsed < minKVMaxEntries {
		if logger != nil {
			logger.Warn(fmt.Sprintf("[kv] %s=%s is below minimum; using %d", name, trimmed, minKVMaxEntries))
		}
		return minKVMaxEntries
	}
	return parsed
}

// NewLogger creates a level-filtered slog.Logger matching LOG_LEVEL
// (error|warn|info|debug|silent, default info).
func NewLogger(level string, w io.Writer) *slog.Logger {
	if w == nil {
		w = io.Discard
	}
	var slogLevel slog.Level
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "silent":
		slogLevel = slog.Level(127)
	case "error":
		slogLevel = slog.LevelError
	case "warn":
		slogLevel = slog.LevelWarn
	case "debug":
		slogLevel = slog.LevelDebug
	case "", "info":
		slogLevel = slog.LevelInfo
	default:
		slogLevel = slog.LevelInfo
	}
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slogLevel}))
}

func (c Config) resolvedDBPath() string {
	if strings.TrimSpace(c.DBPath) != "" {
		return c.DBPath
	}
	dir := strings.TrimSpace(c.DataDir)
	if dir == "" {
		dir = "./data"
	}
	return filepath.Join(dir, "bsb-mirror.sqlite")
}
