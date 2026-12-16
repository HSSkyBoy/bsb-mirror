package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/HSSkyBoy/bsb-mirror/internal/api"
	"github.com/HSSkyBoy/bsb-mirror/internal/importer"
	"github.com/HSSkyBoy/bsb-mirror/internal/store"
	"github.com/HSSkyBoy/bsb-mirror/internal/syncer"
)

var (
	version = "dev"
	commit  = "unknown"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	subcmd := "serve"
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		subcmd = args[0]
		rest = args[1:]
	} else if len(args) > 0 && (args[0] == "-v" || args[0] == "--version") {
		subcmd = "version"
	} else if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		printUsage()
		return 0
	}

	switch subcmd {
	case "serve":
		return runServe()
	case "sync":
		return runSync(rest)
	case "import":
		return runImport(rest)
	case "version":
		fmt.Printf("bsb-mirror %s (%s)\n", version, commit)
		return 0
	default:
		fmt.Fprintf(os.Stderr, "Unknown command: %s\n", subcmd)
		printUsage()
		return 1
	}
}

func printUsage() {
	fmt.Print(`bsb-mirror - BilibiliSponsorBlock standalone API mirror

Usage:
  bsb-mirror serve                       Start HTTP API server (default)
  bsb-mirror sync [options]              Sync upstream dump or prefix range
  bsb-mirror import <path> [--db PATH]   Import CSV directory or database.zip
  bsb-mirror version                     Print version information
`)
}

func runServe() int {
	cfg := api.ConfigFromEnv()
	srv, err := api.New(cfg)
	if err != nil {
		cfg.Logger.Error("[bsb-mirror] failed to start", "err", err)
		return 1
	}
	addr, err := srv.Start()
	if err != nil {
		cfg.Logger.Error("[bsb-mirror] failed to listen", "err", err)
		_ = srv.DB().Close()
		return 1
	}
	cfg.Logger.Info(fmt.Sprintf("[bsb-mirror] listening on %s (db=%s)", api.FormatListenURL(addr), srv.DB().Path()))

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	sig := <-sigCh
	cfg.Logger.Info(fmt.Sprintf("[bsb-mirror] received %s, shutting down...", sig))
	if err := srv.Close(); err != nil {
		cfg.Logger.Error("[bsb-mirror] error during shutdown", "err", err)
		return 1
	}
	return 0
}

func runSync(argv []string) int {
	dbPath := defaultDBPath()
	upstream := strings.TrimSpace(os.Getenv("UPSTREAM_PRIMARY"))
	dumpURL := strings.TrimSpace(os.Getenv("SYNC_DUMP_URL"))
	once := false
	fullCrawl := false
	hasExplicitRange := false
	endpoint := ""
	startHex := "0000"
	endHex := "ffff"
	rate := envFloat("SYNC_RATE_PER_SEC", 2)
	concurrency := int(envFloat("SYNC_CONCURRENCY", 1))
	supplementary := strings.EqualFold(strings.TrimSpace(os.Getenv("SYNC_SUPPLEMENTARY")), "true")

	for i := 0; i < len(argv); i++ {
		flag := argv[i]
		nextVal := func() (string, bool) {
			if i+1 >= len(argv) {
				fmt.Fprintf(os.Stderr, "Missing value for flag %s\n", flag)
				return "", false
			}
			i++
			return argv[i], true
		}
		switch flag {
		case "--once":
			once = true
		case "--full-crawl":
			fullCrawl = true
		case "--db":
			v, ok := nextVal()
			if !ok {
				return 1
			}
			dbPath = v
		case "--upstream":
			v, ok := nextVal()
			if !ok {
				return 1
			}
			upstream = strings.TrimSpace(v)
		case "--dump-url":
			v, ok := nextVal()
			if !ok {
				return 1
			}
			dumpURL = strings.TrimSpace(v)
		case "--endpoint":
			v, ok := nextVal()
			if !ok {
				return 1
			}
			endpoint = strings.TrimSpace(v)
		case "--start":
			v, ok := nextVal()
			if !ok {
				return 1
			}
			startHex = v
			hasExplicitRange = true
		case "--end":
			v, ok := nextVal()
			if !ok {
				return 1
			}
			endHex = v
			hasExplicitRange = true
		case "--rate":
			v, ok := nextVal()
			if !ok {
				return 1
			}
			rate = parseFloat(v, rate)
		case "--concurrency":
			v, ok := nextVal()
			if !ok {
				return 1
			}
			concurrency = int(parseFloat(v, float64(concurrency)))
		case "--supplementary":
			supplementary = true
		case "--no-supplementary":
			supplementary = false
		default:
			fmt.Fprintf(os.Stderr, "Unknown sync flag: %s\n", flag)
			return 1
		}
	}

	logger := api.NewLogger(os.Getenv("LOG_LEVEL"), os.Stderr)
	minFreeDiskMB := envFloat("MIN_FREE_DISK_MB", 512)
	intervalHours := envFloat("SYNC_INTERVAL_HOURS", 24)

	if dumpURL != "" && !fullCrawl && !hasExplicitRange {
		db, err := store.Open(dbPath, store.EnvTuning())
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to open database: %v\n", err)
			return 1
		}
		defer db.Close()

		s := syncer.New(syncer.Config{
			DB:             db,
			UpstreamOrigin: upstream,
			Mode:           "dump",
			DumpURL:        dumpURL,
			IntervalHours:  intervalHours,
			MinFreeDiskMB:  minFreeDiskMB,
			Logger:         logger,
		})
		ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer cancel()

		modeLabel := "periodic"
		if once {
			modeLabel = "once"
		}
		fmt.Printf("[sync] Starting dump sync (%s) dumpUrl=%s db=%s\n", modeLabel, dumpURL, db.Path())
		if once {
			res, err := s.SyncDump(ctx)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Dump sync failed: %v\n", err)
				return 1
			}
			encoded, _ := json.Marshal(res)
			fmt.Printf("[sync] Dump sync complete: %s\n", string(encoded))
			return 0
		}
		s.Start(ctx)
		<-ctx.Done()
		s.Stop()
		return 0
	}

	if upstream == "" {
		fmt.Fprintln(os.Stderr, "Error: UPSTREAM_PRIMARY or SYNC_DUMP_URL (--dump-url) is required. Configure it in config.env or pass --dump-url <url> / --upstream <url>.")
		return 1
	}

	if !hasExplicitRange && !fullCrawl {
		fmt.Fprintln(os.Stderr, "Error: Refusing to scan all 65,536 prefixes automatically (heavy upstream load).\n"+
			"Recommended alternatives:\n"+
			"  - Offline seed from archive: bsb-mirrorctl import /path/to/database.zip\n"+
			"  - Single-file dump sync:     bsb-mirrorctl sync --dump-url https://example.com/database.zip\n"+
			"  - Targeted prefix range:     bsb-mirrorctl sync --start 0000 --end 00ff\n"+
			"  - Explicit one-time crawl:   bsb-mirrorctl sync --full-crawl")
		return 1
	}

	db, err := store.Open(dbPath, store.EnvTuning())
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to open database: %v\n", err)
		return 1
	}
	defer db.Close()

	s := syncer.New(syncer.Config{
		DB:                db,
		UpstreamOrigin:    upstream,
		Mode:              "once",
		RatePerSec:        rate,
		Concurrency:       concurrency,
		SyncSupplementary: supplementary,
		MinFreeDiskMB:     minFreeDiskMB,
		Logger:            logger,
	})
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	startIndex := parseHexPrefix(startHex, 0)
	endIndex := parseHexPrefix(endHex, syncer.TotalPrefixes-1)
	var endpoints []string
	if endpoint != "" {
		endpoints = []string{endpoint}
	}

	fmt.Printf("[sync] Starting one-time prefix pass upstream=%s db=%s range=%04x-%04x rate=%.2g/s\n",
		upstream, db.Path(), startIndex, endIndex, rate)
	if err := s.RunPass(ctx, syncer.RunOptions{
		Endpoints:     endpoints,
		StartIndex:    startIndex,
		EndIndex:      endIndex,
		ExplicitRange: true,
	}); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintf(os.Stderr, "Sync failed: %v\n", err)
		return 1
	}
	stats, _ := db.Stats()
	encoded, _ := json.Marshal(stats.Endpoints)
	fmt.Printf("[sync] Complete: %s\n", string(encoded))
	return 0
}

func runImport(argv []string) int {
	dbPath := defaultDBPath()
	inputPath := ""
	for i := 0; i < len(argv); i++ {
		if argv[i] == "--db" {
			if i+1 >= len(argv) {
				fmt.Fprintln(os.Stderr, "Missing value for --db")
				return 1
			}
			i++
			dbPath = argv[i]
		} else if !strings.HasPrefix(argv[i], "-") && inputPath == "" {
			inputPath = argv[i]
		}
	}
	if inputPath == "" {
		fmt.Fprintln(os.Stderr, "Usage: bsb-mirror import <dir-or-database.zip> [--db ./data/bsb-mirror.sqlite]")
		return 1
	}

	db, err := store.Open(dbPath, store.EnvTuning())
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to open database: %v\n", err)
		return 1
	}
	defer db.Close()

	summary, err := importer.ImportPath(inputPath, db)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Import failed: %v\n", err)
		return 1
	}
	stats, _ := db.Stats()
	output := map[string]any{
		"ok":               true,
		"segmentsRead":     summary.SegmentsRead,
		"segmentsImported": summary.SegmentsImported,
		"segmentPrefixes":  summary.SegmentPrefixes,
		"videosImported":   summary.VideosImported,
		"locksRead":        summary.LocksRead,
		"locksImported":    summary.LocksImported,
		"lockPrefixes":     summary.LockPrefixes,
		"dbBytes":          stats.DBBytes,
	}
	encoded, _ := json.MarshalIndent(output, "", "  ")
	fmt.Println(string(encoded))
	return 0
}

func defaultDBPath() string {
	if dbPath := strings.TrimSpace(os.Getenv("DB_PATH")); dbPath != "" {
		return dbPath
	}
	dataDir := strings.TrimSpace(os.Getenv("DATA_DIR"))
	if dataDir == "" {
		dataDir = "./data"
	}
	return filepath.Join(dataDir, "bsb-mirror.sqlite")
}

func parseHexPrefix(raw string, fallback int) int {
	v, err := strconv.ParseInt(strings.TrimSpace(raw), 16, 64)
	if err != nil || v < 0 || v >= syncer.TotalPrefixes {
		return fallback
	}
	return int(v)
}

func envFloat(name string, fallback float64) float64 {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	return parseFloat(raw, fallback)
}

func parseFloat(raw string, fallback float64) float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil {
		return fallback
	}
	return v
}
