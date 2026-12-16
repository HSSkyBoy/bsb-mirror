// Package syncer synchronizes prefix snapshots, KV stats, and database dumps
// from an upstream server into the local SQLite mirror.
package syncer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/HSSkyBoy/bsb-mirror/internal/importer"
	"github.com/HSSkyBoy/bsb-mirror/internal/store"
)

const (
	// TotalPrefixes is the 4-hex-character k-anonymity keyspace (65,536).
	TotalPrefixes = 0x10000
	maxBodyBytes  = 32 * 1024 * 1024
)

var validModes = map[string]bool{
	"on-demand": true,
	"off":       true,
	"dump":      true,
	"once":      true,
}

var kvSyncPaths = []string{
	"/api/overview",
	"/api/communityStats",
	"/api/leaderboard",
	"/api/contentLabels/categories",
}

// Config configures a Syncer instance.
type Config struct {
	DB                *store.DB
	UpstreamOrigin    string
	Mode              string
	DumpURL           string
	RatePerSec        float64
	Concurrency       int
	IntervalHours     float64
	SyncSupplementary bool
	MinFreeDiskMB     float64
	RequestTimeout    time.Duration
	DumpTimeout       time.Duration
	HTTPClient        *http.Client
	IsUpstreamBlocked func() bool
	OnUpstreamSuccess func()
	OnUpstreamFailure func(error)
	Logger            *slog.Logger
}

// State reports current sync worker progress.
type State struct {
	Running           bool    `json:"running"`
	Mode              string  `json:"mode"`
	CurrentEndpoint   *string `json:"currentEndpoint"`
	CurrentIndex      int     `json:"currentIndex"`
	PassesCompleted   int     `json:"passesCompleted"`
	PausedReason      *string `json:"pausedReason"`
	ConsecutiveErrors int     `json:"consecutiveErrors"`
}

// Status combines runtime State with normalized settings.
type Status struct {
	State
	DumpURLConfigured bool    `json:"dumpUrlConfigured"`
	RatePerSec        float64 `json:"ratePerSec"`
	Concurrency       int     `json:"concurrency"`
	IntervalHours     float64 `json:"intervalHours"`
	SyncSupplementary bool    `json:"syncSupplementary"`
}

// SyncResult describes the result of syncing a single prefix.
type SyncResult struct {
	Status      int
	NotModified bool
	ItemCount   int64
}

// DumpResult describes the result of a SyncDump execution.
type DumpResult struct {
	Status      int               `json:"status"`
	NotModified bool              `json:"notModified,omitempty"`
	Skipped     string            `json:"skipped,omitempty"`
	Summary     *importer.Summary `json:"summary,omitempty"`
}

// RunOptions selects target endpoints and prefix range for RunPass.
type RunOptions struct {
	Endpoints      []string
	StartIndex     int
	EndIndex       int
	ExplicitRange  bool
	ResumeFromMeta bool
}

// Syncer performs background dump/one-time sync and manual prefix passes.
type Syncer struct {
	cfg   Config
	state State
	mu    sync.Mutex

	loopCancel context.CancelFunc
	loopWG     sync.WaitGroup
}

// New normalizes cfg and returns a configured Syncer.
func New(cfg Config) *Syncer {
	cfg.UpstreamOrigin = strings.TrimRight(strings.TrimSpace(cfg.UpstreamOrigin), "/")
	cfg.DumpURL = strings.TrimSpace(cfg.DumpURL)
	mode := strings.ToLower(strings.TrimSpace(cfg.Mode))
	if !validModes[mode] {
		if cfg.DumpURL != "" {
			mode = "dump"
		} else {
			mode = "on-demand"
		}
	}
	cfg.Mode = mode
	if cfg.RatePerSec <= 0 {
		cfg.RatePerSec = 2
	}
	if cfg.RatePerSec < 0.5 {
		cfg.RatePerSec = 0.5
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = 1
	}
	if cfg.Concurrency > 8 {
		cfg.Concurrency = 8
	}
	if cfg.IntervalHours <= 0 {
		cfg.IntervalHours = 24
	}
	if cfg.MinFreeDiskMB < 0 {
		cfg.MinFreeDiskMB = 0
	}
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = 8 * time.Second
	}
	if cfg.DumpTimeout <= 0 {
		cfg.DumpTimeout = 120 * time.Second
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{}
	}
	if cfg.IsUpstreamBlocked == nil {
		cfg.IsUpstreamBlocked = func() bool { return false }
	}
	if cfg.OnUpstreamSuccess == nil {
		cfg.OnUpstreamSuccess = func() {}
	}
	if cfg.OnUpstreamFailure == nil {
		cfg.OnUpstreamFailure = func(error) {}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Syncer{
		cfg:   cfg,
		state: State{Mode: mode},
	}
}

// Status returns a thread-safe snapshot of worker state and settings.
func (s *Syncer) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.state
	if s.state.CurrentEndpoint != nil {
		ep := *s.state.CurrentEndpoint
		st.CurrentEndpoint = &ep
	}
	if s.state.PausedReason != nil {
		pr := *s.state.PausedReason
		st.PausedReason = &pr
	}
	return Status{
		State:             st,
		DumpURLConfigured: s.cfg.DumpURL != "",
		RatePerSec:        s.cfg.RatePerSec,
		Concurrency:       s.cfg.Concurrency,
		IntervalHours:     s.cfg.IntervalHours,
		SyncSupplementary: s.cfg.SyncSupplementary,
	}
}

func (s *Syncer) setState(fn func(*State)) {
	s.mu.Lock()
	fn(&s.state)
	s.mu.Unlock()
}

func strPtr(v string) *string { return &v }

func isHTTPURL(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// Start launches the configured background loop. Modes "off" and "on-demand"
// are intentional no-ops so 65,536 prefixes are never crawled silently.
func (s *Syncer) Start(parent context.Context) {
	if s.cfg.Mode == "off" || s.cfg.Mode == "on-demand" {
		s.cfg.Logger.Info("[sync] periodic prefix crawl disabled; using on-demand read-through + SWR caching",
			"mode", s.cfg.Mode)
		return
	}
	s.mu.Lock()
	if s.loopCancel != nil {
		s.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(parent)
	s.loopCancel = cancel
	s.loopWG.Add(1)
	s.mu.Unlock()

	go func() {
		defer s.loopWG.Done()
		switch s.cfg.Mode {
		case "dump":
			if !isHTTPURL(s.cfg.DumpURL) {
				s.cfg.Logger.Warn("[sync] SYNC_MODE=dump requested without a valid SYNC_DUMP_URL; dump sync disabled")
				return
			}
			interval := time.Duration(s.cfg.IntervalHours * float64(time.Hour))
			if interval < time.Second {
				interval = time.Second
			}
			for {
				res, err := s.SyncDump(ctx)
				if err != nil {
					if !errors.Is(err, context.Canceled) {
						s.cfg.Logger.Error("[sync] dump sync error", "err", err)
					}
				} else {
					s.cfg.Logger.Info("[sync] dump check finished",
						"status", res.Status, "notModified", res.NotModified)
				}
				if !sleepCtx(ctx, interval) {
					return
				}
			}
		case "once":
			if s.cfg.UpstreamOrigin == "" {
				s.cfg.Logger.Info("[sync] UPSTREAM_PRIMARY is empty; one-time prefix seed skipped (standalone local mode)")
				return
			}
			if s.cfg.DB.GetMeta("last_full_sync_at", "") != "" {
				s.cfg.Logger.Info("[sync] initial prefix seed already completed; skipping")
				return
			}
			if err := s.RunPass(ctx, RunOptions{ResumeFromMeta: true}); err != nil && !errors.Is(err, context.Canceled) {
				s.cfg.Logger.Error("[sync] one-time sync error", "err", err)
			}
		}
	}()
}

// Stop cancels any active background loop and waits for completion.
func (s *Syncer) Stop() {
	s.mu.Lock()
	cancel := s.loopCancel
	s.loopCancel = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.loopWG.Wait()
}

// SyncPrefix conditionally fetches one 4-hex prefix from upstream and updates SQLite.
func (s *Syncer) SyncPrefix(ctx context.Context, endpoint, prefix4 string) (SyncResult, error) {
	if s.cfg.UpstreamOrigin == "" {
		return SyncResult{}, errors.New("UPSTREAM_PRIMARY is not configured")
	}
	normalizedPrefix := strings.ToLower(prefix4)
	existing, err := s.cfg.DB.GetPrefixSnapshot(endpoint, normalizedPrefix)
	if err != nil {
		return SyncResult{}, err
	}

	reqCtx, cancel := context.WithTimeout(ctx, s.cfg.RequestTimeout)
	defer cancel()

	targetURL := fmt.Sprintf("%s/api/%s/%s", s.cfg.UpstreamOrigin, endpoint, normalizedPrefix)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, targetURL, nil)
	if err != nil {
		return SyncResult{}, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "bsb-mirror-vps-syncer/1.0")
	if existing != nil {
		if etag := store.NormalizeStrongEtag(existing.Etag); etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
	}

	res, err := s.cfg.HTTPClient.Do(req)
	if err != nil {
		return SyncResult{}, err
	}
	defer res.Body.Close()

	now := store.Now()
	respEtag := store.NormalizeStrongEtag(res.Header.Get("ETag"))

	if res.StatusCode == http.StatusNotModified {
		if err := s.cfg.DB.TouchPrefixSnapshot(endpoint, normalizedPrefix, respEtag, now); err != nil {
			return SyncResult{}, err
		}
		_, _ = s.cfg.DB.IncrementMeta("sync_304_count", 1)
		s.cfg.OnUpstreamSuccess()
		var itemCount int64
		if existing != nil {
			itemCount = existing.ItemCount
		}
		return SyncResult{Status: http.StatusNotModified, NotModified: true, ItemCount: itemCount}, nil
	}

	if res.StatusCode == http.StatusNotFound {
		if _, err := s.cfg.DB.PutPrefixSnapshot(endpoint, normalizedPrefix, []any{}, respEtag, now); err != nil {
			return SyncResult{}, err
		}
		_, _ = s.cfg.DB.IncrementMeta("sync_200_count", 1)
		s.cfg.OnUpstreamSuccess()
		return SyncResult{Status: http.StatusNotFound, NotModified: false, ItemCount: 0}, nil
	}

	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return SyncResult{Status: res.StatusCode}, &HTTPStatusError{Status: res.StatusCode, URL: targetURL}
	}

	body, err := io.ReadAll(io.LimitReader(res.Body, maxBodyBytes))
	if err != nil {
		return SyncResult{}, err
	}
	putRes, err := s.cfg.DB.PutPrefixSnapshot(endpoint, normalizedPrefix, body, respEtag, now)
	if err != nil {
		return SyncResult{}, err
	}
	_, _ = s.cfg.DB.IncrementMeta("sync_200_count", 1)
	s.cfg.OnUpstreamSuccess()
	return SyncResult{Status: http.StatusOK, NotModified: false, ItemCount: putRes.ItemCount}, nil
}

// HTTPStatusError captures non-2xx upstream HTTP status codes.
type HTTPStatusError struct {
	Status int
	URL    string
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("Sync HTTP %d for %s", e.Status, e.URL)
}

// SyncKVEndpoints refreshes fixed KV endpoints from upstream. Individual endpoint
// failures notify OnUpstreamFailure without failing the overall pass.
func (s *Syncer) SyncKVEndpoints(ctx context.Context) {
	if s.cfg.UpstreamOrigin == "" {
		return
	}
	for _, kvPath := range kvSyncPaths {
		if ctx.Err() != nil {
			return
		}
		func() {
			existing, _ := s.cfg.DB.GetKVCache(kvPath)
			reqCtx, cancel := context.WithTimeout(ctx, s.cfg.RequestTimeout)
			defer cancel()

			req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, s.cfg.UpstreamOrigin+kvPath, nil)
			if err != nil {
				s.cfg.OnUpstreamFailure(err)
				return
			}
			req.Header.Set("Accept", "application/json")
			if existing != nil {
				if etag := store.NormalizeStrongEtag(existing.Etag); etag != "" {
					req.Header.Set("If-None-Match", etag)
				}
			}
			res, err := s.cfg.HTTPClient.Do(req)
			if err != nil {
				s.cfg.OnUpstreamFailure(err)
				return
			}
			defer res.Body.Close()

			if res.StatusCode == http.StatusNotModified && existing != nil {
				nextEtag := store.NormalizeStrongEtag(res.Header.Get("ETag"))
				if nextEtag == "" {
					nextEtag = existing.Etag
				}
				_ = s.cfg.DB.PutKVCache(kvPath, existing.Status, existing.ContentType, existing.Body, nextEtag, store.Now())
				s.cfg.OnUpstreamSuccess()
				return
			}
			if res.StatusCode >= 200 && res.StatusCode < 300 {
				body, err := io.ReadAll(io.LimitReader(res.Body, maxBodyBytes))
				if err != nil {
					s.cfg.OnUpstreamFailure(err)
					return
				}
				ct := res.Header.Get("Content-Type")
				if ct == "" {
					ct = "application/json; charset=utf-8"
				}
				_ = s.cfg.DB.PutKVCache(kvPath, res.StatusCode, ct, body, res.Header.Get("ETag"), store.Now())
				s.cfg.OnUpstreamSuccess()
			}
		}()
	}
}

// SyncDump performs a conditional download of SYNC_DUMP_URL and imports it.
func (s *Syncer) SyncDump(ctx context.Context) (DumpResult, error) {
	if !isHTTPURL(s.cfg.DumpURL) {
		return DumpResult{}, errors.New("SYNC_DUMP_URL must start with http:// or https://")
	}

	if s.cfg.MinFreeDiskMB > 0 {
		freeMB := availableDiskMB(s.cfg.DB.Dir())
		if freeMB >= 0 && freeMB < s.cfg.MinFreeDiskMB {
			reason := fmt.Sprintf("low_disk_%dMB", int(freeMB+0.5))
			s.setState(func(st *State) { st.PausedReason = &reason })
			s.cfg.Logger.Warn("[sync] low free disk space; skipping dump sync",
				"freeMiB", int(freeMB+0.5), "minMiB", s.cfg.MinFreeDiskMB)
			return DumpResult{Status: 0, Skipped: "low_disk"}, nil
		}
	}

	s.setState(func(st *State) {
		st.Running = true
		st.CurrentEndpoint = strPtr("dump")
		st.PausedReason = nil
	})
	defer s.setState(func(st *State) {
		st.Running = false
		st.CurrentEndpoint = nil
	})

	sameUpstreamOrigin := s.cfg.UpstreamOrigin != "" && strings.HasPrefix(s.cfg.DumpURL, s.cfg.UpstreamOrigin)

	dlCtx, dlCancel := context.WithTimeout(ctx, s.cfg.DumpTimeout)
	defer dlCancel()

	req, err := http.NewRequestWithContext(dlCtx, http.MethodGet, s.cfg.DumpURL, nil)
	if err != nil {
		return DumpResult{}, err
	}
	req.Header.Set("User-Agent", "bsb-mirror-vps-syncer/1.0")
	if prevEtag := store.NormalizeStrongEtag(s.cfg.DB.GetMeta("dump_etag", "")); prevEtag != "" {
		req.Header.Set("If-None-Match", prevEtag)
	}
	if prevLastMod := s.cfg.DB.GetMeta("dump_last_modified", ""); prevLastMod != "" {
		req.Header.Set("If-Modified-Since", prevLastMod)
	}

	res, err := s.cfg.HTTPClient.Do(req)
	if err != nil {
		if sameUpstreamOrigin {
			s.cfg.OnUpstreamFailure(err)
		}
		return DumpResult{}, err
	}
	defer res.Body.Close()

	now := store.Now()
	respEtag := store.NormalizeStrongEtag(res.Header.Get("ETag"))
	respLastMod := strings.TrimSpace(res.Header.Get("Last-Modified"))

	if res.StatusCode == http.StatusNotModified {
		_ = s.cfg.DB.SetMeta("last_dump_check_at", strconv.FormatInt(now, 10))
		if respEtag != "" {
			_ = s.cfg.DB.SetMeta("dump_etag", respEtag)
		}
		if respLastMod != "" {
			_ = s.cfg.DB.SetMeta("dump_last_modified", respLastMod)
		}
		_, _ = s.cfg.DB.IncrementMeta("sync_304_count", 1)
		if sameUpstreamOrigin {
			s.cfg.OnUpstreamSuccess()
		}
		return DumpResult{Status: http.StatusNotModified, NotModified: true}, nil
	}

	if res.StatusCode < 200 || res.StatusCode >= 300 {
		err := &HTTPStatusError{Status: res.StatusCode, URL: s.cfg.DumpURL}
		if sameUpstreamOrigin {
			s.cfg.OnUpstreamFailure(err)
		}
		return DumpResult{Status: res.StatusCode}, err
	}

	tmpDir, err := os.MkdirTemp("", "bsb-dump-")
	if err != nil {
		return DumpResult{}, err
	}
	defer os.RemoveAll(tmpDir)

	zipPath := filepath.Join(tmpDir, "database.zip")
	f, err := os.OpenFile(zipPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return DumpResult{}, err
	}
	_, copyErr := io.Copy(f, res.Body)
	closeErr := f.Close()
	dlCancel()
	if copyErr != nil {
		if sameUpstreamOrigin {
			s.cfg.OnUpstreamFailure(copyErr)
		}
		return DumpResult{}, copyErr
	}
	if closeErr != nil {
		return DumpResult{}, closeErr
	}

	summary, err := importer.ImportPath(zipPath, s.cfg.DB)
	if err != nil {
		if sameUpstreamOrigin {
			s.cfg.OnUpstreamFailure(err)
		}
		return DumpResult{}, err
	}

	_ = s.cfg.DB.SetMeta("last_dump_check_at", strconv.FormatInt(now, 10))
	_ = s.cfg.DB.SetMeta("last_dump_sync_at", strconv.FormatInt(now, 10))
	if respEtag != "" {
		_ = s.cfg.DB.SetMeta("dump_etag", respEtag)
	}
	if respLastMod != "" {
		_ = s.cfg.DB.SetMeta("dump_last_modified", respLastMod)
	}
	_, _ = s.cfg.DB.IncrementMeta("sync_200_count", 1)
	s.setState(func(st *State) { st.PassesCompleted++ })
	if sameUpstreamOrigin {
		s.cfg.OnUpstreamSuccess()
	}
	return DumpResult{Status: http.StatusOK, NotModified: false, Summary: &summary}, nil
}

func (s *Syncer) waitIfPaused(ctx context.Context) bool {
	for ctx.Err() == nil {
		if s.cfg.IsUpstreamBlocked() {
			s.setState(func(st *State) { st.PausedReason = strPtr("upstream_circuit_open") })
			if !sleepCtx(ctx, 15*time.Second) {
				return false
			}
			continue
		}
		if s.cfg.MinFreeDiskMB > 0 {
			freeMB := availableDiskMB(s.cfg.DB.Dir())
			if freeMB >= 0 && freeMB < s.cfg.MinFreeDiskMB {
				reason := fmt.Sprintf("low_disk_%dMB", int(freeMB+0.5))
				s.setState(func(st *State) { st.PausedReason = &reason })
				s.cfg.Logger.Warn("[sync] low free disk space; pausing sync",
					"freeMiB", int(freeMB+0.5), "minMiB", s.cfg.MinFreeDiskMB)
				if !sleepCtx(ctx, 60*time.Second) {
					return false
				}
				continue
			}
		}
		s.setState(func(st *State) { st.PausedReason = nil })
		return true
	}
	return false
}

func (s *Syncer) syncEndpointRange(ctx context.Context, endpoint string, startIdx, endIdx int, resumeFromMeta bool) {
	cursorKey := "sync_cursor_" + endpoint
	start := startIdx
	if resumeFromMeta {
		if saved, err := strconv.Atoi(s.cfg.DB.GetMeta(cursorKey, "0")); err == nil && saved >= startIdx && saved <= endIdx {
			start = saved
		}
	}

	s.setState(func(st *State) {
		st.CurrentEndpoint = strPtr(endpoint)
		st.CurrentIndex = start
	})

	interval := time.Duration(float64(time.Second) / s.cfg.RatePerSec)
	var rateMu sync.Mutex
	nextDispatch := time.Now()
	var cursor atomic.Int64
	cursor.Store(int64(start))
	var completed atomic.Int64

	var wg sync.WaitGroup
	for range s.cfg.Concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				if !s.waitIfPaused(ctx) {
					return
				}
				idx := int(cursor.Add(1) - 1)
				if idx > endIdx {
					return
				}

				rateMu.Lock()
				now := time.Now()
				wait := time.Duration(0)
				if now.Before(nextDispatch) {
					wait = nextDispatch.Sub(now)
					nextDispatch = nextDispatch.Add(interval)
				} else {
					nextDispatch = now.Add(interval)
				}
				rateMu.Unlock()

				if wait > 0 && !sleepCtx(ctx, wait) {
					return
				}

				prefix4 := fmt.Sprintf("%04x", idx)
				for attempt := 1; attempt <= 5 && ctx.Err() == nil; attempt++ {
					_, err := s.SyncPrefix(ctx, endpoint, prefix4)
					if err == nil {
						s.setState(func(st *State) { st.ConsecutiveErrors = 0 })
						break
					}
					if errors.Is(err, context.Canceled) && ctx.Err() != nil {
						return
					}
					s.setState(func(st *State) { st.ConsecutiveErrors++ })
					s.cfg.OnUpstreamFailure(err)

					if s.cfg.IsUpstreamBlocked() || attempt >= 5 {
						if attempt >= 5 {
							s.cfg.Logger.Warn("[sync] giving up prefix",
								"endpoint", endpoint, "prefix", prefix4, "attempts", attempt, "err", err)
						}
						break
					}
					backoff := time.Duration(2<<uint(attempt-1)) * time.Second
					if backoff > 60*time.Second {
						backoff = 60 * time.Second
					}
					if !sleepCtx(ctx, backoff) {
						return
					}
				}

				count := completed.Add(1)
				s.setState(func(st *State) { st.CurrentIndex = idx })

				if count%64 == 0 {
					nextCursor := idx + 1
					if nextCursor > endIdx+1 {
						nextCursor = endIdx + 1
					}
					_ = s.cfg.DB.SetMeta(cursorKey, strconv.Itoa(nextCursor))
				}
				if count%256 == 0 && s.cfg.MinFreeDiskMB > 0 {
					freeMB := availableDiskMB(s.cfg.DB.Dir())
					if freeMB >= 0 && freeMB < s.cfg.MinFreeDiskMB {
						if !s.waitIfPaused(ctx) {
							return
						}
					}
				}
				if count%2048 == 0 {
					_ = s.cfg.DB.Checkpoint()
				}
			}
		}()
	}
	wg.Wait()

	finalCursor := int(cursor.Load())
	if ctx.Err() == nil && finalCursor > endIdx {
		_ = s.cfg.DB.SetMeta(cursorKey, "0")
		_ = s.cfg.DB.SetMeta("last_sync_"+endpoint, strconv.FormatInt(store.Now(), 10))
		_ = s.cfg.DB.Checkpoint()
	} else {
		if finalCursor > endIdx+1 {
			finalCursor = endIdx + 1
		}
		_ = s.cfg.DB.SetMeta(cursorKey, strconv.Itoa(finalCursor))
	}
}

// RunPass refreshes KV endpoints and syncs the requested prefix range.
func (s *Syncer) RunPass(ctx context.Context, opts RunOptions) error {
	if s.cfg.UpstreamOrigin == "" {
		return errors.New("UPSTREAM_PRIMARY is not configured")
	}
	endIdx := opts.EndIndex
	if !opts.ExplicitRange && opts.StartIndex == 0 && opts.EndIndex == 0 {
		endIdx = TotalPrefixes - 1
	}
	startIdx := opts.StartIndex
	if startIdx < 0 {
		startIdx = 0
	}
	if endIdx >= TotalPrefixes {
		endIdx = TotalPrefixes - 1
	}
	if endIdx < startIdx {
		endIdx = startIdx
	}

	endpoints := opts.Endpoints
	if len(endpoints) == 0 {
		if s.cfg.SyncSupplementary {
			endpoints = []string{"skipSegments", "videoLabels", "lockCategories", "portVideo"}
		} else {
			endpoints = []string{"skipSegments"}
		}
	}

	s.setState(func(st *State) { st.Running = true })
	defer s.setState(func(st *State) {
		st.Running = false
		st.CurrentEndpoint = nil
	})

	s.SyncKVEndpoints(ctx)
	for _, endpoint := range endpoints {
		if ctx.Err() != nil {
			break
		}
		s.syncEndpointRange(ctx, endpoint, startIdx, endIdx, opts.ResumeFromMeta)
	}
	if ctx.Err() == nil {
		s.setState(func(st *State) { st.PassesCompleted++ })
		_ = s.cfg.DB.SetMeta("last_full_sync_at", strconv.FormatInt(store.Now(), 10))
	}
	return ctx.Err()
}
