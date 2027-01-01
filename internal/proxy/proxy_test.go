package proxy

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sub-ha/sub-ha/internal/cache"
	"github.com/sub-ha/sub-ha/internal/config"
	"github.com/sub-ha/sub-ha/internal/health"
	"github.com/sub-ha/sub-ha/internal/xray"
)

func startMockSOCKS5(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				var hdr [3]byte
				if _, err := io.ReadFull(conn, hdr[:]); err != nil {
					return
				}
				_, _ = conn.Write([]byte{0x05, 0x00})

				var req [4]byte
				if _, err := io.ReadFull(conn, req[:]); err != nil {
					return
				}
				var host string
				switch req[3] {
				case 0x01:
					var ip [4]byte
					if _, err := io.ReadFull(conn, ip[:]); err != nil {
						return
					}
					host = net.IP(ip[:]).String()
				case 0x03:
					var l [1]byte
					if _, err := io.ReadFull(conn, l[:]); err != nil {
						return
					}
					b := make([]byte, l[0])
					if _, err := io.ReadFull(conn, b); err != nil {
						return
					}
					host = string(b)
				default:
					return
				}
				var p [2]byte
				if _, err := io.ReadFull(conn, p[:]); err != nil {
					return
				}
				port := binary.BigEndian.Uint16(p[:])
				dst, err := net.Dial("tcp", fmt.Sprintf("%s:%d", host, port))
				if err != nil {
					_, _ = conn.Write([]byte{0x05, 0x05, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
					return
				}
				defer dst.Close()
				_, _ = conn.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0})
				go func() { _, _ = io.Copy(dst, conn) }()
				_, _ = io.Copy(conn, dst)
			}(c)
		}
	}()
	return ln.Addr().String()
}

func makeTestConfig(upstreamHost string, upstreamPort int, primaryAddr string) *config.Config {
	cfg := config.DefaultConfig()
	cfg.Upstream.Scheme = "https"
	cfg.Upstream.Host = upstreamHost
	cfg.Upstream.Port = upstreamPort
	cfg.Upstream.InsecureSkipVerify = true
	cfg.Proxy.DialTimeout = config.Duration{Duration: 1 * time.Second}
	cfg.Proxy.ResponseHeaderTimeout = config.Duration{Duration: 2 * time.Second}
	cfg.Proxy.FailoverBudget = config.Duration{Duration: 5 * time.Second}
	cfg.Proxy.IdleBodyTimeout = config.Duration{Duration: 5 * time.Second}
	if primaryAddr != "" {
		cfg.PrimaryTunnels = []config.PrimaryTunnelConfig{
			{
				Name:     "primary-1",
				Addr:     primaryAddr,
				Driver:   config.DriverGeneric,
				Priority: 1,
			},
		}
	}
	return &cfg
}

func splitHostPortInt(t *testing.T, addr string) (string, int) {
	t.Helper()
	h, pStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	p, err := strconv.Atoi(pStr)
	if err != nil {
		t.Fatal(err)
	}
	return h, p
}

func TestTier1ToTier2FallbackCDNAndXForwardedHost(t *testing.T) {
	// Mock ArvanCloud CDN fallback server
	var gotHost, gotXFH, gotAuth, gotPath, gotQuery string
	arvan := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		gotXFH = r.Header.Get("X-Forwarded-Host")
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "served-by-arvan-cdn")
	}))
	defer arvan.Close()

	// Mock slower Cloudflare CDN fallback server
	cf := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "served-by-cloudflare-cdn")
	}))
	defer cf.Close()

	// Dead Tier 1 primary tunnel
	deadLn, _ := net.Listen("tcp", "127.0.0.1:0")
	deadAddr := deadLn.Addr().String()
	_ = deadLn.Close()

	cfg := makeTestConfig("sub.example.com", 443, deadAddr)
	cfg.FallbackUpstreams = []config.FallbackUpstreamConfig{
		{
			Name:               "cloudflare-cdn",
			URL:                cf.URL,
			InsecureSkipVerify: true,
		},
		{
			Name:               "arvan-cdn",
			URL:                arvan.URL,
			InsecureSkipVerify: true,
		},
	}

	eng := health.NewEngine(cfg, health.WithLogger(log.New(io.Discard, "", 0)))
	// Make arvan faster than cloudflare so EWMA ranking picks arvan first.
	eng.RecordSuccess("cloudflare-cdn", 180*time.Millisecond)
	eng.RecordSuccess("arvan-cdn", 50*time.Millisecond)

	p := New(cfg, eng, cache.New(cfg.EmergencyCache), log.New(io.Discard, "", 0))

	req := httptest.NewRequest(http.MethodGet, "https://sub.example.com/api/v1/sync?node=ir-1", nil)
	req.Host = "sub.example.com"
	req.Header.Set("Authorization", "Bearer token-xyz")
	rec := httptest.NewRecorder()

	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK || rec.Body.String() != "served-by-arvan-cdn" {
		t.Fatalf("expected arvan-cdn to serve failover, got code=%d body=%q", rec.Code, rec.Body.String())
	}
	arvanHost, _ := splitHostPortInt(t, arvan.Listener.Addr().String())
	if gotHost != arvanHost {
		t.Errorf("expected outbound Host rewritten to CDN host %q, got %q", arvanHost, gotHost)
	}
	if gotXFH != "sub.example.com" {
		t.Errorf("expected X-Forwarded-Host=sub.example.com, got %q", gotXFH)
	}
	if gotAuth != "Bearer token-xyz" || gotPath != "/api/v1/sync" || gotQuery != "node=ir-1" {
		t.Errorf("request details not preserved: auth=%q path=%q query=%q", gotAuth, gotPath, gotQuery)
	}
	if st := p.Stats(); st.Tier2FallbackHits != 1 || st.Retries != 1 {
		t.Errorf("expected Tier2FallbackHits=1 Retries=1, got %+v", st)
	}
}

func TestTier1ToTier3XrayFailoverAndHeaderPreservation(t *testing.T) {
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret-api-key" {
			t.Errorf("missing Authorization header")
		}
		if r.Header.Get("X-Script-ID") != "iran-node-3" {
			t.Errorf("missing custom X-Script-ID header")
		}
		w.Header().Set("subscription-userinfo", "upload=1; download=2; total=100")
		w.Header().Set("profile-title", "MySub")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "vless://ok")
	}))
	defer origin.Close()

	originHost, originPort := splitHostPortInt(t, origin.Listener.Addr().String())
	socksAddr := startMockSOCKS5(t)

	// Point Tier 1 to a closed port so it fails immediately and cascades to Tier 3 Xray SOCKS5.
	deadLn, _ := net.Listen("tcp", "127.0.0.1:0")
	deadAddr := deadLn.Addr().String()
	_ = deadLn.Close()

	cfg := makeTestConfig(originHost, originPort, deadAddr)
	eng := health.NewEngine(cfg, health.WithLogger(log.New(io.Discard, "", 0)))
	eng.UpdateXrayPool([]xray.PoolNode{
		{Tag: "xray-1", Protocol: "vless", SocksAddr: socksAddr},
	})
	emCache := cache.New(cfg.EmergencyCache)
	p := New(cfg, eng, emCache, log.New(io.Discard, "", 0))

	req := httptest.NewRequest(http.MethodGet, "https://sub.example.com/sub/user1", nil)
	req.Header.Set("Authorization", "Bearer secret-api-key")
	req.Header.Set("X-Script-ID", "iran-node-3")
	rec := httptest.NewRecorder()

	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 after Tier 3 Xray failover, got %d (%s)", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("subscription-userinfo") == "" || rec.Header().Get("profile-title") != "MySub" {
		t.Errorf("subscription headers were not preserved: %+v", rec.Header())
	}
	if st := p.Stats(); st.Tier3XrayHits != 1 || st.Retries != 1 {
		t.Errorf("unexpected proxy stats: %+v", st)
	}
}

func TestTier4EmergencyCacheSubscriptionsOnly(t *testing.T) {
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/sub/") {
			w.Header().Set("subscription-userinfo", "total=100")
			_, _ = io.WriteString(w, "sub-payload")
			return
		}
		_, _ = io.WriteString(w, `{"status":"live-api"}`)
	}))
	originHost, originPort := splitHostPortInt(t, origin.Listener.Addr().String())

	cfg := makeTestConfig(originHost, originPort, origin.Listener.Addr().String())
	cfg.XrayPool.Enabled = false
	eng := health.NewEngine(cfg, health.WithLogger(log.New(io.Discard, "", 0)))
	emCache := cache.New(cfg.EmergencyCache)
	p := New(cfg, eng, emCache, log.New(io.Discard, "", 0))

	rSub := httptest.NewRequest(http.MethodGet, "https://sub.example.com/sub/u1", nil)
	rec1 := httptest.NewRecorder()
	p.ServeHTTP(rec1, rSub)
	if rec1.Code != http.StatusOK {
		t.Fatalf("warm /sub/u1 failed: %d", rec1.Code)
	}

	rAPI := httptest.NewRequest(http.MethodGet, "https://sub.example.com/api/v1/bot", nil)
	rec2 := httptest.NewRecorder()
	p.ServeHTTP(rec2, rAPI)
	if rec2.Code != http.StatusOK {
		t.Fatalf("warm /api/v1/bot failed: %d", rec2.Code)
	}

	origin.Close()

	recSubDown := httptest.NewRecorder()
	p.ServeHTTP(recSubDown, httptest.NewRequest(http.MethodGet, "https://sub.example.com/sub/u1", nil))
	if recSubDown.Code != http.StatusOK || recSubDown.Body.String() != "sub-payload" || recSubDown.Header().Get("X-Sub-HA-Cache") != "STALE" {
		t.Fatalf("expected Tier 4 stale hit, got code=%d body=%q cacheHdr=%q",
			recSubDown.Code, recSubDown.Body.String(), recSubDown.Header().Get("X-Sub-HA-Cache"))
	}

	recAPIDown := httptest.NewRecorder()
	p.ServeHTTP(recAPIDown, httptest.NewRequest(http.MethodGet, "https://sub.example.com/api/v1/bot", nil))
	if recAPIDown.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 for uncached API route during blackout, got %d", recAPIDown.Code)
	}
}

func TestSafePostRetriesPreWriteOnlyByDefault(t *testing.T) {
	var tier3Calls atomic.Int32
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tier3Calls.Add(1)
		body, _ := io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}))
	defer origin.Close()

	originHost, originPort := splitHostPortInt(t, origin.Listener.Addr().String())
	socksAddr := startMockSOCKS5(t)

	deadLn, _ := net.Listen("tcp", "127.0.0.1:0")
	deadAddr := deadLn.Addr().String()
	_ = deadLn.Close()

	cfg := makeTestConfig(originHost, originPort, deadAddr)
	cfg.Proxy.AllowPostBodyRetry = false
	eng := health.NewEngine(cfg, health.WithLogger(log.New(io.Discard, "", 0)))
	eng.UpdateXrayPool([]xray.PoolNode{{Tag: "xray-1", Protocol: "vless", SocksAddr: socksAddr}})
	p := New(cfg, eng, cache.New(cfg.EmergencyCache), log.New(io.Discard, "", 0))

	req := httptest.NewRequest(http.MethodPost, "https://sub.example.com/bot/webhook", bytes.NewBufferString(`{"update_id":42}`))
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK || rec.Body.String() != `{"update_id":42}` {
		t.Fatalf("expected pre-write POST retry to succeed, got code=%d body=%q", rec.Code, rec.Body.String())
	}
	if tier3Calls.Load() != 1 {
		t.Fatalf("expected 1 Tier 3 call, got %d", tier3Calls.Load())
	}

	tier3Calls.Store(0)
	flakyOrigin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer flakyOrigin.Close()

	cfg2 := makeTestConfig(originHost, originPort, flakyOrigin.Listener.Addr().String())
	cfg2.Proxy.AllowPostBodyRetry = false
	eng2 := health.NewEngine(cfg2, health.WithLogger(log.New(io.Discard, "", 0)))
	eng2.UpdateXrayPool([]xray.PoolNode{{Tag: "xray-1", Protocol: "vless", SocksAddr: socksAddr}})
	p2 := New(cfg2, eng2, cache.New(cfg2.EmergencyCache), log.New(io.Discard, "", 0))

	req2 := httptest.NewRequest(http.MethodPost, "https://sub.example.com/bot/webhook", bytes.NewBufferString(`{"update_id":99}`))
	rec2 := httptest.NewRecorder()
	p2.ServeHTTP(rec2, req2)

	if tier3Calls.Load() != 0 {
		t.Fatalf("post-write POST must not retry when allow_post_body_retry=false, got %d Tier 3 calls", tier3Calls.Load())
	}
}

func TestStreamingBodyNotCutOffByFailoverBudget(t *testing.T) {
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, _ := w.(http.Flusher)
		w.WriteHeader(http.StatusOK)
		if flusher != nil {
			flusher.Flush()
		}
		for i := 0; i < 4; i++ {
			time.Sleep(80 * time.Millisecond)
			_, _ = io.WriteString(w, "chunk-")
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer origin.Close()

	originHost, originPort := splitHostPortInt(t, origin.Listener.Addr().String())
	cfg := makeTestConfig(originHost, originPort, origin.Listener.Addr().String())
	cfg.Proxy.ResponseHeaderTimeout = config.Duration{Duration: 150 * time.Millisecond}
	cfg.Proxy.FailoverBudget = config.Duration{Duration: 200 * time.Millisecond}
	cfg.Proxy.IdleBodyTimeout = config.Duration{Duration: 2 * time.Second}

	eng := health.NewEngine(cfg, health.WithLogger(log.New(io.Discard, "", 0)))
	p := New(cfg, eng, cache.New(cfg.EmergencyCache), log.New(io.Discard, "", 0))

	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "https://sub.example.com/api/download", nil))

	if rec.Code != http.StatusOK || rec.Body.String() != "chunk-chunk-chunk-chunk-" {
		t.Fatalf("streaming download was cut off: code=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestClientCancellationDoesNotPenalizeUpstream(t *testing.T) {
	slowCDN := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(500 * time.Millisecond):
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "slow-ok")
		}
	}))
	defer slowCDN.Close()

	cfg := makeTestConfig("sub.example.com", 443, "")
	cfg.FallbackUpstreams = []config.FallbackUpstreamConfig{
		{
			Name:               "arvan-cdn",
			URL:                slowCDN.URL,
			InsecureSkipVerify: true,
		},
	}

	eng := health.NewEngine(cfg, health.WithLogger(log.New(io.Discard, "", 0)))
	eng.RecordSuccess("arvan-cdn", 40*time.Millisecond)
	p := New(cfg, eng, cache.New(cfg.EmergencyCache), log.New(io.Discard, "", 0))

	clientCtx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()

	req := httptest.NewRequest(http.MethodGet, "https://sub.example.com/sub/u1", nil).WithContext(clientCtx)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	_, fallbacks, _ := eng.AllStats()
	if len(fallbacks) != 1 {
		t.Fatalf("expected 1 fallback, got %d", len(fallbacks))
	}
	if fallbacks[0].Status != health.StatusHealthy || fallbacks[0].FailCount != 0 || !fallbacks[0].CooldownUntil.IsZero() {
		t.Fatalf("client cancellation must not penalize arvan-cdn, got %+v", fallbacks[0])
	}
}
