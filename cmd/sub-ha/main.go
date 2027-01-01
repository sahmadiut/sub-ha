package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/sub-ha/sub-ha/internal/admin"
	"github.com/sub-ha/sub-ha/internal/cache"
	"github.com/sub-ha/sub-ha/internal/config"
	"github.com/sub-ha/sub-ha/internal/health"
	"github.com/sub-ha/sub-ha/internal/proxy"
	"github.com/sub-ha/sub-ha/internal/xray"
)

var (
	version   = "dev"
	commit    = "none"
	buildDate = "unknown"
)

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "version", "-v", "--version":
			fmt.Printf("sub-ha %s (commit=%s, built=%s)\n", version, commit, buildDate)
			return
		case "validate":
			os.Exit(runValidate(os.Args[2:]))
		case "status":
			os.Exit(runStatus(os.Args[2:]))
		}
	}

	fs := flag.NewFlagSet("sub-ha", flag.ExitOnError)
	configPath := fs.String("config", "/etc/sub-ha/config.yaml", "path to YAML configuration file")
	_ = fs.Parse(os.Args[1:])

	logger := log.New(os.Stdout, "[sub-ha] ", log.LstdFlags)

	cfg, err := config.Load(*configPath)
	if err != nil {
		logger.Fatalf("failed to load config %q: %v", *configPath, err)
	}

	rootCtx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()

	// 1. Tier 4 in-memory subscription-only emergency cache.
	emCache := cache.New(cfg.EmergencyCache)

	// 2. Health engine (Tier 1 primary tunnels, Tier 2 direct HTTPS/CDN fallbacks, Tier 3 Xray outbounds).
	healthEng := health.NewEngine(cfg, health.WithLogger(logger))

	// 3. Tier 3 blue/green Xray supervisor.
	var xrayMgr *xray.Manager
	if cfg.XrayPool.Enabled {
		xrayMgr = xray.NewManager(
			cfg.XrayPool,
			xray.WithLogger(logger),
			xray.WithOnSwap(func(snap xray.Snapshot) {
				healthEng.UpdateXrayPool(snap.Nodes)
				go healthEng.ProbeNow(rootCtx)
			}),
		)
		if err := xrayMgr.Start(rootCtx); err != nil {
			logger.Fatalf("failed to start xray pool supervisor: %v", err)
		}
	}

	healthEng.Start(rootCtx)

	// 4. Cascading L7 reverse proxy.
	prx := proxy.New(cfg, healthEng, emCache, logger)

	// 5. Local observability & reload admin server.
	adminSrv := admin.NewServer(version, cfg, healthEng, prx, emCache, xrayMgr, logger)
	if err := adminSrv.Start(); err != nil {
		logger.Fatalf("failed to start admin server: %v", err)
	}

	// 6. Main HTTP/HTTPS reverse proxy listener.
	// Deliberately omit WriteTimeout so long-running script API calls and file downloads are never cut off.
	httpSrv := &http.Server{
		Addr:              cfg.Listen.Addr,
		Handler:           prx,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Printf(
			"starting sub-ha %s on %s (tls=%t) -> %s (primary_tunnels=%d, fallback_upstreams=%d, xray_pool=%t, emergency_cache=%t)",
			version,
			cfg.Listen.Addr,
			cfg.Listen.TLS.Enabled,
			cfg.Upstream.URLBase(),
			len(cfg.PrimaryTunnels),
			len(cfg.FallbackUpstreams),
			cfg.XrayPool.Enabled,
			cfg.EmergencyCache.Enabled,
		)
		if cfg.Listen.TLS.Enabled {
			errCh <- httpSrv.ListenAndServeTLS(cfg.Listen.TLS.CertFile, cfg.Listen.TLS.KeyFile)
		} else {
			errCh <- httpSrv.ListenAndServe()
		}
	}()

	select {
	case <-rootCtx.Done():
		logger.Println("received shutdown signal; draining active connections...")
	case serveErr := <-errCh:
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			logger.Printf("proxy server exited with error: %v", serveErr)
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	_ = httpSrv.Shutdown(shutdownCtx)
	_ = adminSrv.Shutdown(shutdownCtx)
	healthEng.Stop()
	prx.CloseIdleConnections()
	if xrayMgr != nil {
		_ = xrayMgr.Stop()
	}
	logger.Println("sub-ha stopped cleanly")
}

func runValidate(args []string) int {
	fs := flag.NewFlagSet("validate", flag.ContinueOnError)
	configPath := fs.String("config", "/etc/sub-ha/config.yaml", "path to YAML configuration file")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "config invalid: %v\n", err)
		return 1
	}

	fmt.Printf(
		"config valid: listen=%s upstream=%s tunnels=%d fallback_upstreams=%d xray_pool=%t cache=%t\n",
		cfg.Listen.Addr,
		cfg.Upstream.URLBase(),
		len(cfg.PrimaryTunnels),
		len(cfg.FallbackUpstreams),
		cfg.XrayPool.Enabled,
		cfg.EmergencyCache.Enabled,
	)
	return 0
}

func runStatus(args []string) int {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	adminAddr := fs.String("addr", "127.0.0.1:9090", "admin HTTP address")
	unixSock := fs.String("socket", "", "optional admin Unix socket path")
	asJSON := fs.Bool("json", false, "output raw JSON status")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	rep, err := admin.FetchStatus(ctx, *adminAddr, *unixSock)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}

	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
		return 0
	}

	admin.FormatStatusTable(os.Stdout, rep)
	return 0
}
