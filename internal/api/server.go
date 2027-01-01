// Package api implements the local sessiondex HTTP REST API, embedded Web UI,
// background periodic scanner, security middleware, and mounted MCP Streamable
// HTTP endpoint using the Go standard library net/http.
package api

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/windviki/sessiondex/internal/archive/collectors"
	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/daemon"
	"github.com/windviki/sessiondex/internal/index"
	"github.com/windviki/sessiondex/internal/mcpserver"
	"github.com/windviki/sessiondex/internal/scanner"
)

// ServeOptions configures ListenAndServe for CLI `serve` and `web` entrypoints.
type ServeOptions struct {
	Host        string
	Port        int
	WebEnabled  bool
	NoScan      bool
	LogToFile   bool
	Token       string
	OpenBrowser bool
	// OnListen, when non-nil, is invoked with the bound listener address ("host:port")
	// right after net.Listen succeeds and server.json has been written.
	OnListen func(addr string)
}

type serverOptions struct {
	startBackgroundScan bool
	disableServiceSync  bool
	onListen            func(addr string)
}

// Option customizes NewServer behavior.
type Option func(*serverOptions)

// WithStartBackgroundScan controls whether NewServer starts the periodic
// background scan goroutine (when cfg.ScanInterval > 0).
func WithStartBackgroundScan(enabled bool) Option {
	return func(o *serverOptions) {
		o.startBackgroundScan = enabled
	}
}

// WithDisableServiceSync disables OS login autostart manager mutations in
// PUT /api/config and POST /api/service/sync (useful for isolated tests).
func WithDisableServiceSync(disabled bool) Option {
	return func(o *serverOptions) {
		o.disableServiceSync = disabled
	}
}

// WithOnListen registers a callback invoked with the bound listener address
// once (*Server).ListenAndServe starts accepting connections.
func WithOnListen(fn func(addr string)) Option {
	return func(o *serverOptions) {
		o.onListen = fn
	}
}

type liveSettings struct {
	cacheMissThreshold     int
	autostart              bool
	includeAntigravityDB   bool
	includeOpenCodeEvents  bool
	includeKimiServerEvent bool
	compressionLevel       int
	frameTargetKB          int
}

// Server hosts the sessiondex REST API, embedded Web UI, and /mcp Streamable HTTP endpoint.
type Server struct {
	cfg     *config.Config
	opts    serverOptions
	idx     *index.Index
	initErr error

	mcpHandler http.Handler
	handler    http.Handler

	mu            sync.Mutex
	scanning      bool
	lastScan      *int64
	lastScanError string
	live          liveSettings
	closed        bool

	bgOnce   sync.Once
	bgCtx    context.Context
	bgCancel context.CancelFunc
	bgWG     sync.WaitGroup
}

// NewServer constructs a Server configured from cfg. Call Close when finished
// to release the SQLite index handle and stop any background scan goroutine.
func NewServer(cfg *config.Config, opts ...Option) *Server {
	var o serverOptions
	for _, fn := range opts {
		if fn != nil {
			fn(&o)
		}
	}

	var effCfg *config.Config
	var initErr error
	if cfg != nil {
		effCfg = cfg.Clone()
	} else {
		loaded, err := config.Load()
		if err != nil {
			initErr = err
			effCfg = &config.Config{
				Host:         "127.0.0.1",
				Port:         8765,
				WebEnabled:   true,
				ScanInterval: 300,
			}
		} else {
			effCfg = loaded
		}
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())

	s := &Server{
		cfg:     effCfg,
		opts:    o,
		initErr: initErr,
		live: liveSettings{
			cacheMissThreshold:     effCfg.CacheMissThreshold,
			autostart:              effCfg.Autostart,
			includeAntigravityDB:   effCfg.ArchiveIncludeAntigravityDB,
			includeOpenCodeEvents:  effCfg.ArchiveIncludeOpenCodeEvents,
			includeKimiServerEvent: effCfg.ArchiveIncludeKimiServerEvents,
			compressionLevel:       effCfg.ArchiveCompressionLevel,
			frameTargetKB:          effCfg.ArchiveFrameTargetKB,
		},
		bgCtx:    bgCtx,
		bgCancel: bgCancel,
	}

	if s.initErr == nil {
		idx, err := s.openIndex()
		if err != nil {
			s.initErr = err
		} else {
			s.idx = idx
			if ts, err := idx.LastScanTS(); err == nil && ts > 0 {
				v := ts
				s.lastScan = &v
			}
		}
	}

	// Mount MCP Streamable HTTP handler (keeps REST working even if MCP init fails).
	if s.initErr == nil {
		if mcpSrv := mcpserver.NewServer(effCfg); mcpSrv != nil {
			s.mcpHandler = mcpSrv.HTTPHandler()
		}
	}

	s.handler = s.buildHandler()

	if o.startBackgroundScan && effCfg.ScanInterval > 0 && s.initErr == nil {
		s.startBackgroundScanLoop()
	}

	return s
}

// Err returns any initialization error encountered during NewServer.
func (s *Server) Err() error {
	return s.initErr
}

// Handler returns the root http.Handler (middleware + REST + Web UI + /mcp).
func (s *Server) Handler() http.Handler {
	return s.handler
}

// Close stops background goroutines and closes the underlying SQLite index.
func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()

	if s.bgCancel != nil {
		s.bgCancel()
	}
	s.bgWG.Wait()

	s.mu.Lock()
	idx := s.idx
	s.idx = nil
	s.mu.Unlock()
	if idx != nil {
		return idx.Close()
	}
	return nil
}

func (s *Server) openIndex() (*index.Index, error) {
	s.mu.Lock()
	threshold := s.live.cacheMissThreshold
	s.mu.Unlock()

	opts := []index.Option{
		index.WithBusyTimeoutMs(5000),
		index.WithCacheMissThreshold(threshold),
	}
	if s.cfg.ArchiveStoreExcerptCap > 0 {
		opts = append(opts, index.WithStoreExcerptCap(s.cfg.ArchiveStoreExcerptCap))
	}
	if s.cfg.ArchiveIndexToolOutputCap > 0 {
		opts = append(opts, index.WithIndexToolOutputCap(s.cfg.ArchiveIndexToolOutputCap))
	}
	return index.Open(s.cfg.IndexPath, opts...)
}

func (s *Server) startBackgroundScanLoop() {
	if s.cfg.ScanInterval <= 0 {
		return
	}
	s.bgOnce.Do(func() {
		interval := time.Duration(s.cfg.ScanInterval) * time.Second
		if interval < time.Second {
			interval = time.Second
		}
		s.bgWG.Add(1)
		go func() {
			defer s.bgWG.Done()
			for {
				select {
				case <-s.bgCtx.Done():
					return
				default:
				}

				s.mu.Lock()
				busy := s.scanning || s.closed
				if !busy {
					s.scanning = true
					s.lastScanError = ""
				}
				s.mu.Unlock()

				if !busy {
					_, _ = s.runScanLocked(s.bgCtx, scanner.ScanOptions{Full: false})
				}

				timer := time.NewTimer(interval)
				select {
				case <-s.bgCtx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			}
		}()
	})
}

// ListenAndServe starts the HTTP server, manages server.json state via internal/daemon,
// optionally runs the periodic background scanner, and shuts down gracefully when ctx is canceled.
func (s *Server) ListenAndServe(ctx context.Context) error {
	if s.initErr != nil {
		return s.initErr
	}
	if ctx == nil {
		ctx = context.Background()
	}

	host := strings.TrimSpace(s.cfg.Host)
	if host == "" {
		host = "127.0.0.1"
	}
	port := s.cfg.Port
	addr := net.JoinHostPort(host, strconv.Itoa(port))

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}

	actualPort := port
	if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok {
		actualPort = tcpAddr.Port
	}

	pid := os.Getpid()
	_, _ = daemon.WriteServerState(s.cfg, host, actualPort, s.cfg.WebEnabled, pid)
	defer daemon.ClearServerState(s.cfg, pid)

	if s.opts.startBackgroundScan && s.cfg.ScanInterval > 0 {
		s.startBackgroundScanLoop()
	}

	httpSrv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 30 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}

	if s.opts.onListen != nil {
		s.opts.onListen(ln.Addr().String())
	}

	errCh := make(chan error, 1)
	go func() {
		err := httpSrv.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		errCh <- err
	}()

	var serveErr error
	select {
	case serveErr = <-errCh:
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := httpSrv.Shutdown(shutdownCtx); err != nil {
			_ = httpSrv.Close()
		}
		cancel()
		serveErr = <-errCh
	}

	_ = s.Close()
	return serveErr
}

// ListenAndServe is the top-level entrypoint used by CLI `serve` and `web` commands.
// It applies opts onto a cloned copy of cfg, creates a Server, and serves until ctx is canceled.
func ListenAndServe(ctx context.Context, cfg *config.Config, opts ServeOptions) error {
	var eff *config.Config
	if cfg != nil {
		eff = cfg.Clone()
	} else {
		loaded, err := config.Load()
		if err != nil {
			return err
		}
		eff = loaded
	}

	if strings.TrimSpace(opts.Host) != "" {
		eff.Host = strings.TrimSpace(opts.Host)
	}
	if opts.Port > 0 {
		eff.Port = opts.Port
	}
	eff.WebEnabled = opts.WebEnabled
	if opts.Token != "" {
		eff.Token = opts.Token
	}
	if opts.NoScan {
		eff.ScanInterval = 0
	}

	srvOpts := []Option{
		WithStartBackgroundScan(!opts.NoScan && eff.ScanInterval > 0),
	}
	if opts.OnListen != nil {
		srvOpts = append(srvOpts, WithOnListen(opts.OnListen))
	}

	srv := NewServer(eff, srvOpts...)
	if srv.Err() != nil {
		_ = srv.Close()
		return srv.Err()
	}
	return srv.ListenAndServe(ctx)
}

func (s *Server) buildHandler() http.Handler {
	mux := http.NewServeMux()

	// Embedded Web UI
	if s.cfg.WebEnabled {
		mux.HandleFunc("GET /{$}", s.handleWebIndex)
		mux.HandleFunc("GET /index.html", s.handleWebIndex)
	}

	// Health / Status
	mux.HandleFunc("GET /api/health", s.handleHealth)
	mux.HandleFunc("GET /api/status", s.handleHealth)

	// Config & OS service sync
	mux.HandleFunc("GET /api/config", s.handleGetConfig)
	mux.HandleFunc("PUT /api/config", s.handlePutConfig)
	mux.HandleFunc("POST /api/service/sync", s.handleServiceSync)

	// Scanning & Archives
	mux.HandleFunc("POST /api/scan", s.handleScan)
	mux.HandleFunc("GET /api/archives", s.handleArchives)

	// Facets, Search, Sessions & Analytics
	mux.HandleFunc("GET /api/agents", s.handleAgents)
	mux.HandleFunc("GET /api/tools", s.handleTools)
	mux.HandleFunc("GET /api/models", s.handleModels)
	mux.HandleFunc("GET /api/workspaces", s.handleWorkspaces)
	mux.HandleFunc("GET /api/insights", s.handleInsights)
	mux.HandleFunc("GET /api/search", s.handleSearch)
	mux.HandleFunc("GET /api/sessions", s.handleSessions)

	// Batch session lifecycle (registered alongside {agent}/{session_id} routes;
	// Go 1.22+ ServeMux prioritizes literal "batch" segments cleanly)
	mux.HandleFunc("POST /api/sessions/batch/archive-plan", s.handleBatchArchivePlan)
	mux.HandleFunc("POST /api/sessions/batch/archive", s.handleBatchArchive)
	mux.HandleFunc("POST /api/sessions/batch/delete-plan", s.handleBatchDeletePlan)
	mux.HandleFunc("POST /api/sessions/batch/delete", s.handleBatchDelete)

	// Single-session reads
	mux.HandleFunc("GET /api/sessions/{agent}/{session_id}", s.handleSessionDetail)
	mux.HandleFunc("GET /api/sessions/{agent}/{session_id}/stats", s.handleSessionStats)
	mux.HandleFunc("GET /api/sessions/{agent}/{session_id}/outline", s.handleSessionOutline)
	mux.HandleFunc("GET /api/sessions/{agent}/{session_id}/messages", s.handleSessionMessages)
	mux.HandleFunc("GET /api/sessions/{agent}/{session_id}/export", s.handleSessionExport)
	mux.HandleFunc("GET /api/sessions/{agent}/{session_id}/artifacts", s.handleSessionArtifacts)
	mux.HandleFunc("GET /api/sessions/{agent}/{session_id}/artifacts/{key...}", s.handleSessionArtifactContent)

	// Single-session archive / delete / verify / restore lifecycle
	// Plan routes accept both GET (Web UI) and POST (API clients) for full compatibility.
	mux.HandleFunc("GET /api/sessions/{agent}/{session_id}/archive-plan", s.handleSessionArchivePlan)
	mux.HandleFunc("POST /api/sessions/{agent}/{session_id}/archive-plan", s.handleSessionArchivePlan)
	mux.HandleFunc("POST /api/sessions/{agent}/{session_id}/archive", s.handleSessionArchive)
	mux.HandleFunc("GET /api/sessions/{agent}/{session_id}/delete-plan", s.handleSessionDeletePlan)
	mux.HandleFunc("POST /api/sessions/{agent}/{session_id}/delete-plan", s.handleSessionDeletePlan)
	mux.HandleFunc("DELETE /api/sessions/{agent}/{session_id}", s.handleSessionDelete)
	mux.HandleFunc("POST /api/sessions/{agent}/{session_id}/delete", s.handleSessionDeletePost)
	mux.HandleFunc("POST /api/sessions/{agent}/{session_id}/verify", s.handleSessionVerify)
	mux.HandleFunc("GET /api/sessions/{agent}/{session_id}/restore-plan", s.handleSessionRestorePlan)
	mux.HandleFunc("POST /api/sessions/{agent}/{session_id}/restore-plan", s.handleSessionRestorePlan)
	mux.HandleFunc("POST /api/sessions/{agent}/{session_id}/restore", s.handleSessionRestore)

	// Maintenance
	mux.HandleFunc("GET /api/maintenance/caches", s.handleMaintenanceCaches)
	mux.HandleFunc("POST /api/maintenance/caches/clean", s.handleMaintenanceCleanCaches)
	mux.HandleFunc("GET /api/maintenance/dedup", s.handleMaintenanceDedupPreview)
	mux.HandleFunc("POST /api/maintenance/dedup", s.handleMaintenanceDedupApply)
	mux.HandleFunc("GET /api/maintenance/ledger", s.handleMaintenanceLedger)
	mux.HandleFunc("POST /api/maintenance/compact-index", s.handleMaintenanceCompactIndex)

	// Raw message reads
	mux.HandleFunc("GET /api/messages/{msg_id}/raw", s.handleMessageRaw)
	mux.HandleFunc("POST /api/messages/read", s.handleMessageRead)

	// Mounted MCP Streamable HTTP endpoint
	if s.mcpHandler != nil {
		mux.Handle("/mcp", s.mcpHandler)
		mux.Handle("/mcp/", s.mcpHandler)
	}

	return s.securityMiddleware(mux)
}

func (s *Server) securityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.initErr != nil {
			writeError(w, http.StatusInternalServerError, s.initErr.Error())
			return
		}

		// Optional token auth (exempt /api/health and the Web UI shell so the UI can unlock).
		if s.cfg.Token != "" {
			path := r.URL.Path
			isHealth := strings.HasPrefix(path, "/api/health")
			isWebShell := s.cfg.WebEnabled && (path == "/" || path == "/index.html")
			if !isHealth && !isWebShell {
				if !tokenMatches(r, s.cfg.Token) {
					w.Header().Set("Content-Type", "text/plain; charset=utf-8")
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = w.Write([]byte("unauthorized"))
					return
				}
			}
		}

		// Same-origin / loopback CSRF guard on ALL mutating REST endpoints.
		if isMutatingMethod(r.Method) && strings.HasPrefix(r.URL.Path, "/api/") {
			if !validOrigin(r) {
				writeError(w, http.StatusForbidden, "cross-origin request rejected")
				return
			}
		}

		next.ServeHTTP(w, r)
	})
}

func (s *Server) cfgFileTarget() string {
	if s.cfg.ConfigPath != "" {
		return s.cfg.ConfigPath
	}
	return config.DefaultConfigPath()
}

func (s *Server) canSyncService() bool {
	if s.opts.disableServiceSync {
		return false
	}
	if os.Getenv("SESSIONDEX_NO_SERVICE_SYNC") != "" {
		return false
	}
	if (testing.Testing() || os.Getenv("PYTEST_CURRENT_TEST") != "") && os.Getenv("SESSIONDEX_FAKE_HOME") == "" {
		return false
	}
	return true
}

func (s *Server) snapshotLive() liveSettings {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.live
}

func (s *Server) tryStartJob() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.scanning || s.closed {
		return false
	}
	s.scanning = true
	s.lastScanError = ""
	return true
}

func (s *Server) finishJob(lastScan *int64, errMsg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if lastScan != nil {
		v := *lastScan
		s.lastScan = &v
	}
	if errMsg != "" {
		s.lastScanError = errMsg
	} else {
		s.lastScanError = ""
	}
	s.scanning = false
}

// runScanLocked executes a scan assuming s.scanning is already true and releases it before returning.
func (s *Server) runScanLocked(ctx context.Context, opts scanner.ScanOptions) (*scanner.ScanStats, error) {
	var scanErr error
	var stats *scanner.ScanStats
	var lastMS *int64

	defer func() {
		errMsg := ""
		if scanErr != nil {
			errMsg = scanErr.Error()
		}
		s.finishJob(lastMS, errMsg)
	}()

	scanIdx, err := s.openIndex()
	if err != nil {
		scanErr = err
		return nil, err
	}
	defer scanIdx.Close()

	opts.Ctx = ctx
	stats, err = scanner.Scan(scanIdx, s.cfg, opts)
	if err != nil {
		scanErr = err
		return nil, err
	}

	if ts, err := scanIdx.LastScanTS(); err == nil && ts > 0 {
		v := ts
		lastMS = &v
	}
	return stats, nil
}

func (s *Server) buildArchiveOptions(
	includeAntigravityDB *bool,
	includeOpenCodeEvents *bool,
	includeKimiServerEvents *bool,
	activeGrace int,
	forceOnlineSQLite bool,
) collectors.ArchiveOptions {
	lv := s.snapshotLive()
	agDB := lv.includeAntigravityDB
	if includeAntigravityDB != nil {
		agDB = *includeAntigravityDB
	}
	ocEv := lv.includeOpenCodeEvents
	if includeOpenCodeEvents != nil {
		ocEv = *includeOpenCodeEvents
	}
	kmEv := lv.includeKimiServerEvent
	if includeKimiServerEvents != nil {
		kmEv = *includeKimiServerEvents
	}
	if activeGrace < 0 {
		activeGrace = 0
	}
	return collectors.ArchiveOptions{
		IncludeAntigravityDB:    agDB,
		IncludeOpenCodeEvents:   ocEv,
		IncludeKimiServerEvents: kmEv,
		CompressionLevel:        lv.compressionLevel,
		FrameTargetKB:           lv.frameTargetKB,
		ActiveGraceSeconds:      collectors.IntPtr(activeGrace),
		ForceOnlineSQLite:       forceOnlineSQLite,
	}
}

func (s *Server) liveConfig() *config.Config {
	c := s.cfg.Clone()
	lv := s.snapshotLive()
	c.CacheMissThreshold = lv.cacheMissThreshold
	c.Autostart = lv.autostart
	c.ArchiveIncludeAntigravityDB = lv.includeAntigravityDB
	c.ArchiveIncludeOpenCodeEvents = lv.includeOpenCodeEvents
	c.ArchiveIncludeKimiServerEvents = lv.includeKimiServerEvent
	c.ArchiveCompressionLevel = lv.compressionLevel
	c.ArchiveFrameTargetKB = lv.frameTargetKB
	return c
}

func (s *Server) archiveDefaultsMap() map[string]any {
	lv := s.snapshotLive()
	return map[string]any{
		"include_antigravity_db":     lv.includeAntigravityDB,
		"include_opencode_events":    lv.includeOpenCodeEvents,
		"include_kimi_server_events": lv.includeKimiServerEvent,
		"compression_level":          lv.compressionLevel,
		"frame_target_kb":            lv.frameTargetKB,
	}
}

func (s *Server) indexDiskBytes() int64 {
	var total int64
	base := s.cfg.IndexPath
	for _, p := range []string{base, base + "-wal", base + "-shm"} {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			total += fi.Size()
		}
	}
	return total
}

func normMountPath(p string) string {
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		if eval, err := filepath.EvalSymlinks(abs); err == nil {
			return eval
		}
		return abs
	}
	return filepath.Clean(p)
}
