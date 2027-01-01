package health

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/sub-ha/sub-ha/internal/config"
	"github.com/sub-ha/sub-ha/internal/xray"
)

func TestEWMARankingAndExponentialCooldown(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	cfg := config.DefaultConfig()
	cfg.Upstream.Host = "sub.example.com"
	cfg.Health.CooldownBase = config.Duration{Duration: 60 * time.Second}
	cfg.Health.CooldownMax = config.Duration{Duration: 300 * time.Second}
	cfg.Health.EWMAAlpha = 0.5
	cfg.FallbackUpstreams = []config.FallbackUpstreamConfig{
		{Name: "cloudflare-cdn", URL: "https://cloud.example2.com"},
		{Name: "arvan-cdn", URL: "https://arvan.example.com"},
	}

	eng := NewEngine(
		&cfg,
		WithClock(func() time.Time { return now }),
		WithLogger(log.New(io.Discard, "", 0)),
	)

	// Tier 2 CDN EWMA ranking: arvan faster than cloudflare
	eng.RecordSuccess("cloudflare-cdn", 180*time.Millisecond)
	eng.RecordSuccess("arvan-cdn", 65*time.Millisecond)
	rankedCDNs := eng.RankedFallbackUpstreams()
	if len(rankedCDNs) != 2 || rankedCDNs[0].ID != "arvan-cdn" || rankedCDNs[1].ID != "cloudflare-cdn" {
		t.Fatalf("expected arvan-cdn ranked ahead of cloudflare-cdn, got %+v", rankedCDNs)
	}

	eng.UpdateXrayPool([]xray.PoolNode{
		{Tag: "xray-slow", Protocol: "vless", SocksAddr: "127.0.0.1:20001"},
		{Tag: "xray-fast", Protocol: "vless", SocksAddr: "127.0.0.1:20002"},
		{Tag: "xray-dead", Protocol: "trojan", SocksAddr: "127.0.0.1:20003"},
	})

	// Record latencies & smooth with EWMA (alpha=0.5)
	eng.RecordSuccess("xray-slow", 200*time.Millisecond)
	eng.RecordSuccess("xray-slow", 240*time.Millisecond) // EWMA = 220ms
	eng.RecordSuccess("xray-fast", 100*time.Millisecond)
	eng.RecordSuccess("xray-fast", 80*time.Millisecond) // EWMA = 90ms

	// First failure -> 60s cooldown
	eng.RecordFailure("xray-dead", errors.New("timeout"))
	ranked := eng.RankedXrayNodes()
	if len(ranked) != 2 {
		t.Fatalf("expected 2 non-cooldown nodes, got %d", len(ranked))
	}
	if ranked[0].ID != "xray-fast" || ranked[1].ID != "xray-slow" {
		t.Fatalf("expected xray-fast before xray-slow, got %s, %s", ranked[0].ID, ranked[1].ID)
	}
	if ranked[0].EWMALatencyMS < 89.9 || ranked[0].EWMALatencyMS > 90.1 {
		t.Errorf("expected EWMA ~90ms, got %.2f", ranked[0].EWMALatencyMS)
	}

	// Verify exponential backoff: fail 2 -> 120s, fail 3 -> 240s, fail 4 -> capped at 300s
	eng.RecordFailure("xray-dead", errors.New("timeout 2"))
	_, _, xrays := eng.AllStats()
	var dead TargetStats
	for _, x := range xrays {
		if x.ID == "xray-dead" {
			dead = x
		}
	}
	if got := dead.CooldownUntil.Sub(now); got != 120*time.Second {
		t.Errorf("expected 120s cooldown on 2nd fail, got %v", got)
	}

	eng.RecordFailure("xray-dead", errors.New("timeout 3"))
	eng.RecordFailure("xray-dead", errors.New("timeout 4"))
	_, _, xrays = eng.AllStats()
	for _, x := range xrays {
		if x.ID == "xray-dead" {
			dead = x
		}
	}
	if got := dead.CooldownUntil.Sub(now); got != 300*time.Second {
		t.Errorf("expected capped 300s cooldown on 4th fail, got %v", got)
	}

	// Advance clock past cooldown -> node becomes eligible again
	now = now.Add(301 * time.Second)
	rankedAfter := eng.RankedXrayNodes()
	if len(rankedAfter) != 3 {
		t.Fatalf("expected 3 eligible nodes after cooldown expiry, got %d", len(rankedAfter))
	}
}

func TestGotunnelUnixSocketFastSkipAndFallback(t *testing.T) {
	sockPath := filepath.Join(t.TempDir(), "edge.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()

	stateResp := `{"state":"DOWN","pool":{"healthy":0,"total":4}}`
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, stateResp)
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	cfg := config.DefaultConfig()
	cfg.Upstream.Host = "sub.example.com"
	cfg.PrimaryTunnels = []config.PrimaryTunnelConfig{
		{
			Name:        "gotunnel-main",
			Addr:        "127.0.0.1:10443",
			Driver:      config.DriverGotunnel,
			AdminSocket: sockPath,
			Priority:    1,
		},
		{
			Name:        "generic-backup",
			Addr:        "127.0.0.1:10444",
			Driver:      config.DriverGeneric,
			AdminSocket: "",
			Priority:    2,
		},
	}

	eng := NewEngine(&cfg, WithLogger(log.New(io.Discard, "", 0)))

	primaries := eng.HealthyPrimaries(context.Background())
	if len(primaries) != 1 || primaries[0].ID != "generic-backup" {
		t.Fatalf("expected gotunnel-main to be skipped, got %+v", primaries)
	}

	driver := NewGotunnelDriver()
	if _, err := driver.Check(context.Background(), filepath.Join(t.TempDir(), "missing.sock")); err == nil {
		t.Errorf("expected error for missing unix socket")
	}
}

func TestHTTPProberExpectedStatusCodesAndFallbackCDNHost(t *testing.T) {
	var seenHost string
	statusCode := http.StatusNotFound
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenHost = r.Host
		w.WriteHeader(statusCode)
	}))
	defer srv.Close()

	addr := srv.Listener.Addr().String()
	_, portStr, _ := net.SplitHostPort(addr)
	var port int
	_, _ = fmt.Sscanf(portStr, "%d", &port)

	up := config.UpstreamConfig{
		Scheme:              "https",
		Host:                "sub.example.com",
		Port:                port,
		InsecureSkipVerify:  true,
		HealthPath:          "/healthz",
		ExpectedStatusCodes: []int{200, 404},
	}
	prober := NewHTTPProber(up)

	// Tier 1 primary probe
	if _, err := prober.Probe(context.Background(), ProbeTarget{
		ID:   "local-tunnel",
		Kind: KindPrimary,
		Addr: addr,
	}); err != nil {
		t.Fatalf("expected 404 to pass probe, got error: %v", err)
	}
	if seenHost != "sub.example.com" {
		t.Errorf("expected Host=sub.example.com, got %q", seenHost)
	}

	// Tier 2 CDN fallback probe must use its own Host/SNI
	if _, err := prober.Probe(context.Background(), ProbeTarget{
		ID:                 "arvan-cdn",
		Kind:               KindFallback,
		Scheme:             "https",
		Host:               "arvan.example.com",
		Addr:               addr,
		InsecureSkipVerify: true,
	}); err != nil {
		t.Fatalf("expected fallback CDN probe to pass, got error: %v", err)
	}
	if seenHost != "arvan.example.com" {
		t.Errorf("expected fallback Host=arvan.example.com, got %q", seenHost)
	}

	// 503 is NOT in ExpectedStatusCodes -> fails
	statusCode = http.StatusServiceUnavailable
	if _, err := prober.Probe(context.Background(), ProbeTarget{
		ID:   "local-tunnel",
		Kind: KindPrimary,
		Addr: addr,
	}); err == nil {
		t.Fatalf("expected 503 to fail probe")
	}
}

func TestDialSOCKS5ContextSuccessAndCancel(t *testing.T) {
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echoLn.Close()
	go func() {
		for {
			c, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	socksLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer socksLn.Close()

	go func() {
		for {
			c, err := socksLn.Accept()
			if err != nil {
				return
			}
			go handleMockSOCKS5(c)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	conn, err := DialSOCKS5Context(ctx, socksLn.Addr().String(), echoLn.Addr().String())
	if err != nil {
		t.Fatalf("DialSOCKS5Context failed: %v", err)
	}
	defer conn.Close()

	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatal(err)
	}
	if string(buf) != "ping" {
		t.Fatalf("expected echo 'ping', got %q", string(buf))
	}

	hungLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer hungLn.Close()
	go func() {
		c, err := hungLn.Accept()
		if err == nil {
			time.Sleep(2 * time.Second)
			_ = c.Close()
		}
	}()

	shortCtx, shortCancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer shortCancel()
	start := time.Now()
	if _, err := DialSOCKS5Context(shortCtx, hungLn.Addr().String(), echoLn.Addr().String()); err == nil {
		t.Fatal("expected timeout error on hung SOCKS5 handshake")
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Fatalf("hung SOCKS5 dial took too long to cancel: %v", time.Since(start))
	}
}

func handleMockSOCKS5(c net.Conn) {
	defer c.Close()
	var hdr [3]byte
	if _, err := io.ReadFull(c, hdr[:]); err != nil {
		return
	}
	_, _ = c.Write([]byte{0x05, 0x00})

	var req [4]byte
	if _, err := io.ReadFull(c, req[:]); err != nil {
		return
	}
	var host string
	switch req[3] {
	case 0x01:
		var ip [4]byte
		if _, err := io.ReadFull(c, ip[:]); err != nil {
			return
		}
		host = net.IP(ip[:]).String()
	case 0x03:
		var l [1]byte
		if _, err := io.ReadFull(c, l[:]); err != nil {
			return
		}
		b := make([]byte, l[0])
		if _, err := io.ReadFull(c, b); err != nil {
			return
		}
		host = string(b)
	default:
		return
	}
	var p [2]byte
	if _, err := io.ReadFull(c, p[:]); err != nil {
		return
	}
	port := binary.BigEndian.Uint16(p[:])
	dst, err := net.Dial("tcp", fmt.Sprintf("%s:%d", host, port))
	if err != nil {
		_, _ = c.Write([]byte{0x05, 0x05, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}
	defer dst.Close()
	_, _ = c.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0})

	go func() { _, _ = io.Copy(dst, c) }()
	_, _ = io.Copy(c, dst)
}

func TestRecordFailureIgnoresContextCanceled(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Upstream.Host = "sub.example.com"
	cfg.FallbackUpstreams = []config.FallbackUpstreamConfig{
		{Name: "arvan-cdn", URL: "https://arvan.example.com"},
	}

	eng := NewEngine(&cfg, WithLogger(log.New(io.Discard, "", 0)))
	eng.RecordSuccess("arvan-cdn", 45*time.Millisecond)

	// Direct and wrapped context.Canceled must never penalize or put a healthy node in cooldown.
	eng.RecordFailure("arvan-cdn", context.Canceled)
	eng.RecordFailure("arvan-cdn", fmt.Errorf("upstream dial: %w", context.Canceled))

	_, fallbacks, _ := eng.AllStats()
	if len(fallbacks) != 1 {
		t.Fatalf("expected 1 fallback, got %d", len(fallbacks))
	}
	if fallbacks[0].Status != StatusHealthy || fallbacks[0].FailCount != 0 || !fallbacks[0].CooldownUntil.IsZero() {
		t.Fatalf("context.Canceled should not penalize healthy node, got %+v", fallbacks[0])
	}

	// Real upstream timeout (context.DeadlineExceeded) still triggers cooldown.
	eng.RecordFailure("arvan-cdn", context.DeadlineExceeded)
	_, fallbacks, _ = eng.AllStats()
	if fallbacks[0].Status != StatusCooldown || fallbacks[0].FailCount != 1 {
		t.Fatalf("expected real DeadlineExceeded to trigger cooldown, got %+v", fallbacks[0])
	}
}
