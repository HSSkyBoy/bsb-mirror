package api

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/HSSkyBoy/bsb-mirror/internal/store"
	"github.com/HSSkyBoy/bsb-mirror/internal/syncer"
)

const (
	maxBodyBytes    = 512 * 1024
	maxInflightSWR  = 64
	breakerBackoff1 = 60 * time.Second
	breakerBackoff2 = 2 * time.Minute
	breakerBackoff3 = 5 * time.Minute
	kvStartupBatch  = 10_000
)

type breakerState struct {
	ConsecutiveFailures int     `json:"consecutiveFailures"`
	OpenUntil           int64   `json:"openUntil"`
	BackoffLevel        int     `json:"backoffLevel"`
	LastOkAt            int64   `json:"lastOkAt"`
	LastError           *string `json:"lastError"`
}

type prefixCall struct {
	done   chan struct{}
	snap   *store.Snapshot
	source string
	err    error
}

// Server is the standalone VPS mirror HTTP service.
type Server struct {
	cfg    Config
	db     *store.DB
	sync   *syncer.Syncer
	logger *slog.Logger

	upstreamPrimary string
	hasUpstream     bool
	serveStrategy   string
	syncMode        string
	syncEnabled     bool
	httpClient      *http.Client

	httpServer *http.Server
	listener   net.Listener
	listenFn   func(network, address string) (net.Listener, error)
	startTime  time.Time

	breakerMu sync.Mutex
	breaker   breakerState

	bgCtx    context.Context
	bgCancel context.CancelFunc

	swrMu   sync.Mutex
	swrKeys map[string]struct{}
	swrWG   sync.WaitGroup

	prefixMu      sync.Mutex
	prefixFlights map[string]*prefixCall

	kvMu             sync.Mutex
	kvPutsSincePrune int
	kvDirtyPaths     map[string]struct{}
	pruneKVPathFn    func(pathname string, limit int64) (int64, error)

	probeCancel context.CancelFunc
	probeWG     sync.WaitGroup

	pruneDone  chan struct{}
	pruneTotal atomic.Int64
	pruneWG    sync.WaitGroup
	closing    atomic.Bool
}

// New opens the database and constructs a mirror Server. Call Start to begin serving.
func New(cfg Config) (*Server, error) {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if cfg.UpstreamTimeout <= 0 {
		cfg.UpstreamTimeout = 5 * time.Second
	}
	if cfg.KVMaxEntries <= 0 {
		cfg.KVMaxEntries = defaultKVMaxEntries
	} else if cfg.KVMaxEntries < minKVMaxEntries {
		cfg.KVMaxEntries = minKVMaxEntries
	}
	if cfg.KVMaxEntriesContentLabels <= 0 {
		cfg.KVMaxEntriesContentLabels = defaultKVMaxContentLabels
	} else if cfg.KVMaxEntriesContentLabels < minKVMaxEntries {
		cfg.KVMaxEntriesContentLabels = minKVMaxEntries
	}

	serveStrategy := strings.ToLower(strings.TrimSpace(cfg.ServeStrategy))
	if serveStrategy == "" {
		serveStrategy = "local-first"
	}

	upstream := strings.TrimRight(strings.TrimSpace(cfg.UpstreamPrimary), "/")
	hasUpstream := upstream != ""

	rawMode := strings.ToLower(strings.TrimSpace(cfg.SyncMode))
	validModes := map[string]bool{"on-demand": true, "off": true, "dump": true, "once": true}
	mode := rawMode
	switch {
	case mode == "":
		if strings.TrimSpace(cfg.SyncDumpURL) != "" {
			mode = "dump"
		} else {
			mode = "on-demand"
		}
	case !validModes[mode]:
		cfg.Logger.Warn("[sync] invalid SYNC_MODE; falling back to on-demand", "mode", rawMode)
		mode = "on-demand"
	}
	syncEnabled := !cfg.syncEnabledExplicitF && cfg.SyncEnabled && (mode == "dump" || mode == "once")

	tuning := cfg.SQLiteTuning
	if tuning.CacheSizeKB <= 0 {
		tuning = store.EnvTuning()
	}
	db, err := store.Open(cfg.resolvedDBPath(), tuning)
	if err != nil {
		return nil, err
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())
	pruneDone := make(chan struct{})

	s := &Server{
		cfg:             cfg,
		db:              db,
		logger:          cfg.Logger,
		upstreamPrimary: upstream,
		hasUpstream:     hasUpstream,
		serveStrategy:   serveStrategy,
		syncMode:        mode,
		syncEnabled:     syncEnabled,
		httpClient:      &http.Client{},
		listenFn:        net.Listen,
		startTime:       time.Now(),
		bgCtx:           bgCtx,
		bgCancel:        bgCancel,
		swrKeys:         make(map[string]struct{}),
		prefixFlights:   make(map[string]*prefixCall),
		kvDirtyPaths:    make(map[string]struct{}),
		pruneKVPathFn:   db.PruneKVPath,
		pruneDone:       pruneDone,
	}

	s.sync = syncer.New(syncer.Config{
		DB:                db,
		UpstreamOrigin:    upstream,
		Mode:              mode,
		DumpURL:           cfg.SyncDumpURL,
		RatePerSec:        cfg.SyncRatePerSec,
		Concurrency:       cfg.SyncConcurrency,
		IntervalHours:     cfg.SyncIntervalHours,
		SyncSupplementary: cfg.SyncSupplementary,
		MinFreeDiskMB:     cfg.MinFreeDiskMB,
		IsUpstreamBlocked: s.isUpstreamBlocked,
		OnUpstreamSuccess: s.recordUpstreamSuccess,
		OnUpstreamFailure: s.recordUpstreamFailure,
		Logger:            s.logger,
	})

	if hasUpstream && cfg.legacySyncIgnored {
		s.logger.Info("[bsb-mirror] periodic 65,536-prefix full crawl is disabled by default; ignoring legacy SYNC_ENABLED=true without SYNC_MODE")
	}

	return s, nil
}

// DB exposes the underlying database for tests and management commands.
func (s *Server) DB() *store.DB { return s.db }

// Syncer exposes the server's sync worker.
func (s *Server) Syncer() *syncer.Syncer { return s.sync }

// Addr returns the bound network listener address (nil before Start).
func (s *Server) Addr() net.Addr {
	if s.listener == nil {
		return nil
	}
	return s.listener.Addr()
}

// Start binds the HTTP listener (with dual-stack "::" falling back to "0.0.0.0"
// when IPv6 is unavailable on the host) and starts background workers.
func (s *Server) Start() (net.Addr, error) {
	host := strings.TrimSpace(s.cfg.Host)
	if host == "" {
		host = "::"
	}
	listen := func(network, bindHost string) (net.Listener, error) {
		return s.listenFn(network, net.JoinHostPort(bindHost, strconv.Itoa(s.cfg.Port)))
	}

	network := "tcp"
	if host == "0.0.0.0" {
		network = "tcp4"
	}
	listener, err := listen(network, host)
	if err != nil && host == "::" && isIPv6Unavailable(err) {
		s.logger.Warn("[bsb-mirror] IPv6 is unavailable; falling back to 0.0.0.0", "err", err)
		listener, err = listen("tcp4", "0.0.0.0")
	}
	if err != nil {
		return nil, err
	}
	s.listener = listener
	s.httpServer = &http.Server{
		Handler:           s,
		ReadHeaderTimeout: 66 * time.Second,
		IdleTimeout:       65 * time.Second,
	}

	go func() {
		if err := s.httpServer.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.logger.Error("[bsb-mirror] HTTP server stopped", "err", err)
		}
	}()

	probeCtx, probeCancel := context.WithCancel(context.Background())
	s.probeCancel = probeCancel
	s.probeWG.Add(1)
	go s.probeLoop(probeCtx)

	if s.syncEnabled && ((s.syncMode == "dump" && strings.TrimSpace(s.cfg.SyncDumpURL) != "") ||
		(s.syncMode == "once" && s.hasUpstream)) {
		s.sync.Start(context.Background())
	} else if !s.hasUpstream && s.syncMode != "dump" {
		s.logger.Info("[bsb-mirror] no UPSTREAM_PRIMARY configured; running in standalone local-only mode")
	} else if s.hasUpstream {
		s.logger.Info("[bsb-mirror] serving via on-demand read-through + SWR caching (no periodic full crawl)",
			"syncMode", s.syncMode)
	}

	s.pruneWG.Add(1)
	go s.pruneKVCacheOnStartup()

	return listener.Addr(), nil
}

func isIPv6Unavailable(err error) bool {
	if errors.Is(err, syscall.EAFNOSUPPORT) ||
		errors.Is(err, syscall.EADDRNOTAVAIL) ||
		errors.Is(err, syscall.EPROTONOSUPPORT) ||
		errors.Is(err, syscall.EINVAL) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"address family not supported",
		"cannot assign requested address",
		"protocol not supported",
		"eafnosupport",
		"eaddrnotavail",
		"eprotonosupport",
		"invalid argument",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

// Close stops HTTP serving, cancels background workers and SWR goroutines, and
// safely checkpoints and closes SQLite.
func (s *Server) Close() error {
	s.closing.Store(true)
	if s.probeCancel != nil {
		s.probeCancel()
	}
	s.sync.Stop()
	if s.httpServer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := s.httpServer.Shutdown(ctx); err != nil {
			_ = s.httpServer.Close()
		}
		cancel()
	}
	s.bgCancel()
	s.swrMu.Lock()
	s.swrMu.Unlock()
	s.swrWG.Wait()
	s.probeWG.Wait()
	s.pruneWG.Wait()
	return s.db.Close()
}

// WaitForStartupPrune blocks until startup KV pruning completes and returns
// the number of rows deleted.
func (s *Server) WaitForStartupPrune() int64 {
	<-s.pruneDone
	return s.pruneTotal.Load()
}

func (s *Server) pruneKVCacheOnStartup() {
	defer s.pruneWG.Done()
	var total int64
	defer func() {
		s.pruneTotal.Store(total)
		close(s.pruneDone)
		if total > 0 {
			s.logger.Info("[kv] pruned cached entries on startup", "count", total)
		}
	}()

	if s.closing.Load() {
		return
	}
	planned, err := s.db.PlanKVPrune(s.cfg.KVMaxEntries, map[string]int64{
		"/api/contentLabels": s.cfg.KVMaxEntriesContentLabels,
	})
	if err != nil {
		s.logger.Warn("[kv] startup prune failed", "err", err)
		return
	}
	if planned == 0 {
		return
	}
	for !s.closing.Load() {
		removed, done, err := s.db.RunKVPrunePlan(kvStartupBatch)
		if err != nil {
			s.logger.Warn("[kv] startup prune failed", "err", err)
			return
		}
		total += removed
		if done {
			return
		}
	}
}

func (s *Server) probeLoop(ctx context.Context) {
	defer s.probeWG.Done()
	interval := s.cfg.ProbeInterval
	if interval <= 0 {
		interval = time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !s.hasUpstream {
				continue
			}
			b := s.breakerSnapshot()
			if !s.isUpstreamBlocked() && b.ConsecutiveFailures == 0 {
				continue
			}
			probeCtx, cancel := context.WithTimeout(ctx, s.cfg.UpstreamTimeout)
			req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, s.upstreamPrimary+"/api/ready", nil)
			if err == nil {
				if res, err := s.httpClient.Do(req); err == nil {
					_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
					_ = res.Body.Close()
					if res.StatusCode >= 200 && res.StatusCode < 300 {
						s.recordUpstreamSuccess()
					}
				}
			}
			cancel()
		}
	}
}

func (s *Server) breakerSnapshot() breakerState {
	s.breakerMu.Lock()
	defer s.breakerMu.Unlock()
	cp := s.breaker
	if s.breaker.LastError != nil {
		msg := *s.breaker.LastError
		cp.LastError = &msg
	}
	return cp
}

func (s *Server) isUpstreamBlocked() bool {
	if !s.hasUpstream {
		return true
	}
	s.breakerMu.Lock()
	openUntil := s.breaker.OpenUntil
	s.breakerMu.Unlock()
	return store.Now() < openUntil
}

func (s *Server) isUpstreamHealthy() bool {
	if !s.hasUpstream {
		return false
	}
	s.breakerMu.Lock()
	blocked := store.Now() < s.breaker.OpenUntil
	failures := s.breaker.ConsecutiveFailures
	s.breakerMu.Unlock()
	return !blocked && failures < 3
}

func (s *Server) isSurvivalMode() bool {
	return !s.isUpstreamHealthy()
}

func (s *Server) recordUpstreamSuccess() {
	s.breakerMu.Lock()
	s.breaker.ConsecutiveFailures = 0
	s.breaker.OpenUntil = 0
	s.breaker.BackoffLevel = 0
	s.breaker.LastOkAt = store.Now()
	s.breaker.LastError = nil
	s.breakerMu.Unlock()
}

func (s *Server) recordUpstreamFailure(err error) {
	backoffs := []time.Duration{breakerBackoff1, breakerBackoff2, breakerBackoff3}
	s.breakerMu.Lock()
	defer s.breakerMu.Unlock()
	s.breaker.ConsecutiveFailures++
	if err != nil {
		msg := err.Error()
		s.breaker.LastError = &msg
	}
	if s.breaker.ConsecutiveFailures >= 3 {
		idx := s.breaker.BackoffLevel
		if idx >= len(backoffs) {
			idx = len(backoffs) - 1
		}
		s.breaker.OpenUntil = store.Now() + backoffs[idx].Milliseconds()
		if s.breaker.BackoffLevel < len(backoffs)-1 {
			s.breaker.BackoffLevel++
		}
	}
}

func (s *Server) fetchFromUpstream(ctx context.Context, pathAndSearch, method string, headers http.Header, body []byte) (*http.Response, error) {
	return s.fetchFromUpstreamWithFailurePolicy(ctx, pathAndSearch, method, headers, body, true)
}

func (s *Server) fetchFromUpstreamWithFailurePolicy(ctx context.Context, pathAndSearch, method string, headers http.Header, body []byte, record500AsFailure bool) (*http.Response, error) {
	if !s.hasUpstream {
		return nil, errors.New("Upstream is not configured")
	}
	if ctx == nil {
		ctx = s.bgCtx
	}
	reqCtx, cancel := context.WithTimeout(ctx, s.cfg.UpstreamTimeout)

	var bodyReader io.Reader
	if len(body) > 0 && method != http.MethodGet && method != http.MethodHead {
		bodyReader = strings.NewReader(string(body))
	}
	req, err := http.NewRequestWithContext(reqCtx, method, s.upstreamPrimary+pathAndSearch, bodyReader)
	if err != nil {
		cancel()
		s.recordUpstreamFailure(err)
		return nil, err
	}
	for k, vals := range headers {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}

	res, err := s.httpClient.Do(req)
	if err != nil {
		cancel()
		s.recordUpstreamFailure(err)
		return nil, err
	}

	// Wrap body so timeout context stays active until caller finishes reading and closing.
	res.Body = &cancelOnClose{ReadCloser: res.Body, cancel: cancel}

	if res.StatusCode >= 500 {
		if record500AsFailure || res.StatusCode != http.StatusInternalServerError {
			s.recordUpstreamFailure(&syncer.HTTPStatusError{Status: res.StatusCode, URL: pathAndSearch})
		}
	} else {
		s.recordUpstreamSuccess()
	}
	return res, nil
}

type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}
