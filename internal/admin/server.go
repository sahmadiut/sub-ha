package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/sub-ha/sub-ha/internal/cache"
	"github.com/sub-ha/sub-ha/internal/config"
	"github.com/sub-ha/sub-ha/internal/health"
	"github.com/sub-ha/sub-ha/internal/proxy"
	"github.com/sub-ha/sub-ha/internal/xray"
)

// XrayPoolStatus summarizes the active blue/green Xray supervisor state.
type XrayPoolStatus struct {
	Enabled         bool      `json:"enabled"`
	Slot            xray.Slot `json:"slot"`
	BasePort        int       `json:"base_port"`
	NodeCount       int       `json:"node_count"`
	ReloadCount     int64     `json:"reload_count"`
	ReloadedAt      time.Time `json:"reloaded_at,omitempty"`
	ParseErrorCount int       `json:"parse_error_count"`
}

// StatusReport is the JSON payload returned by GET /status.
type StatusReport struct {
	Version           string               `json:"version"`
	StartedAt         time.Time            `json:"started_at"`
	UptimeSeconds     int64                `json:"uptime_seconds"`
	ListenAddr        string               `json:"listen_addr"`
	Upstream          string               `json:"upstream"`
	Proxy             proxy.Stats          `json:"proxy"`
	Cache             cache.Stats          `json:"cache"`
	XrayPool          XrayPoolStatus       `json:"xray_pool"`
	PrimaryTunnels    []health.TargetStats `json:"primary_tunnels"`
	FallbackUpstreams []health.TargetStats `json:"fallback_upstreams"`
	XrayNodes         []health.TargetStats `json:"xray_nodes"`
}

// Server serves local-only observability and reload endpoints over HTTP and/or Unix socket.
type Server struct {
	version   string
	startedAt time.Time
	cfg       *config.Config
	health    *health.Engine
	proxy     *proxy.Proxy
	cache     *cache.Cache
	xrayMgr   *xray.Manager
	logger    *log.Logger

	httpSrv   *http.Server
	listeners []net.Listener
}

// NewServer constructs a local admin Server.
func NewServer(
	version string,
	cfg *config.Config,
	eng *health.Engine,
	prx *proxy.Proxy,
	emCache *cache.Cache,
	xrayMgr *xray.Manager,
	logger *log.Logger,
) *Server {
	if logger == nil {
		logger = log.Default()
	}
	s := &Server{
		version:   version,
		startedAt: time.Now().UTC(),
		cfg:       cfg,
		health:    eng,
		proxy:     prx,
		cache:     emCache,
		xrayMgr:   xrayMgr,
		logger:    logger,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/status", s.handleStatus)
	mux.HandleFunc("/healthz", s.handleHealthz)
	mux.HandleFunc("/reload", s.handleReload)

	s.httpSrv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	return s
}

// Handler returns the underlying HTTP handler (useful for unit testing).
func (s *Server) Handler() http.Handler {
	return s.httpSrv.Handler
}

// Start binds the configured TCP and/or Unix socket listeners and starts serving.
func (s *Server) Start() error {
	if s.cfg.Admin.Listen != "" {
		ln, err := net.Listen("tcp", s.cfg.Admin.Listen)
		if err != nil {
			return fmt.Errorf("listen admin tcp %s: %w", s.cfg.Admin.Listen, err)
		}
		s.listeners = append(s.listeners, ln)
		go s.serve(ln, "tcp "+s.cfg.Admin.Listen)
	}

	if s.cfg.Admin.UnixSocket != "" {
		sockPath := s.cfg.Admin.UnixSocket
		if err := os.MkdirAll(filepath.Dir(sockPath), 0o755); err != nil {
			return fmt.Errorf("create admin socket dir: %w", err)
		}
		_ = os.Remove(sockPath)
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			return fmt.Errorf("listen admin unix %s: %w", sockPath, err)
		}
		_ = os.Chmod(sockPath, 0o600)
		s.listeners = append(s.listeners, ln)
		go s.serve(ln, "unix "+sockPath)
	}

	return nil
}

func (s *Server) serve(ln net.Listener, desc string) {
	s.logger.Printf("admin server listening on %s", desc)
	if err := s.httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		s.logger.Printf("admin server error (%s): %v", desc, err)
	}
}

// Shutdown gracefully closes the admin HTTP server and cleans up any Unix socket.
func (s *Server) Shutdown(ctx context.Context) error {
	err := s.httpSrv.Shutdown(ctx)
	if s.cfg.Admin.UnixSocket != "" {
		_ = os.Remove(s.cfg.Admin.UnixSocket)
	}
	return err
}

// BuildReport assembles the current StatusReport snapshot.
func (s *Server) BuildReport() StatusReport {
	primaries, fallbacks, xrays := s.health.AllStats()

	xp := XrayPoolStatus{
		Enabled: s.cfg.XrayPool.Enabled,
		Slot:    xray.SlotNone,
	}
	if s.xrayMgr != nil {
		snap := s.xrayMgr.Snapshot()
		xp.Slot = snap.Slot
		xp.BasePort = snap.BasePort
		xp.NodeCount = len(snap.Nodes)
		xp.ReloadCount = snap.ReloadCount
		xp.ReloadedAt = snap.ReloadedAt
		xp.ParseErrorCount = len(snap.ParseErrors)
	}

	var pStats proxy.Stats
	if s.proxy != nil {
		pStats = s.proxy.Stats()
	}
	var cStats cache.Stats
	if s.cache != nil {
		cStats = s.cache.Stats()
	}

	return StatusReport{
		Version:           s.version,
		StartedAt:         s.startedAt,
		UptimeSeconds:     int64(time.Since(s.startedAt).Seconds()),
		ListenAddr:        s.cfg.Listen.Addr,
		Upstream:          s.cfg.Upstream.URLBase(),
		Proxy:             pStats,
		Cache:             cStats,
		XrayPool:          xp,
		PrimaryTunnels:    primaries,
		FallbackUpstreams: fallbacks,
		XrayNodes:         xrays,
	}
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rep := s.BuildReport()
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(rep)
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"status":"ok"}` + "\n"))
}

func (s *Server) handleReload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "use POST /reload", http.StatusMethodNotAllowed)
		return
	}
	if s.xrayMgr == nil || !s.cfg.XrayPool.Enabled {
		http.Error(w, "xray pool is disabled", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	if err := s.xrayMgr.Reload(ctx); err != nil {
		http.Error(w, fmt.Sprintf("reload failed: %v", err), http.StatusInternalServerError)
		return
	}
	go s.health.ProbeNow(context.Background())

	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"status":"reloaded"}` + "\n"))
}
