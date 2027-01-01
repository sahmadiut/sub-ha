package admin

import (
	"bytes"
	"context"
	"io"
	"log"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sub-ha/sub-ha/internal/cache"
	"github.com/sub-ha/sub-ha/internal/config"
	"github.com/sub-ha/sub-ha/internal/health"
	"github.com/sub-ha/sub-ha/internal/proxy"
	"github.com/sub-ha/sub-ha/internal/xray"
)

func TestAdminStatusEndpointAndFormatter(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Upstream.Host = "sub.example.com"
	cfg.PrimaryTunnels = []config.PrimaryTunnelConfig{
		{Name: "gotunnel-main", Addr: "127.0.0.1:10443", Driver: config.DriverGotunnel, Priority: 1},
	}
	cfg.FallbackUpstreams = []config.FallbackUpstreamConfig{
		{Name: "arvan-cdn", URL: "https://arvan.example.com"},
		{Name: "cloudflare-cdn", URL: "https://cloud.example2.com"},
	}

	eng := health.NewEngine(&cfg, health.WithLogger(log.New(io.Discard, "", 0)))
	eng.UpdateXrayPool([]xray.PoolNode{
		{Tag: "xray-01-de", Protocol: "vless", SocksAddr: "127.0.0.1:20001"},
	})
	eng.RecordSuccess("gotunnel-main", 42*time.Millisecond)
	eng.RecordSuccess("arvan-cdn", 68*time.Millisecond)
	eng.RecordSuccess("cloudflare-cdn", 115*time.Millisecond)
	eng.RecordSuccess("xray-01-de", 135*time.Millisecond)

	emCache := cache.New(cfg.EmergencyCache)
	prx := proxy.New(&cfg, eng, emCache, log.New(io.Discard, "", 0))

	adm := NewServer("v1.0.0-test", &cfg, eng, prx, emCache, nil, log.New(io.Discard, "", 0))
	ts := httptest.NewServer(adm.Handler())
	defer ts.Close()

	rep, err := FetchStatus(context.Background(), strings.TrimPrefix(ts.URL, "http://"), "")
	if err != nil {
		t.Fatalf("FetchStatus failed: %v", err)
	}
	if rep.Version != "v1.0.0-test" || len(rep.PrimaryTunnels) != 1 || len(rep.FallbackUpstreams) != 2 || len(rep.XrayNodes) != 1 {
		t.Fatalf("unexpected report: %+v", rep)
	}

	var buf bytes.Buffer
	FormatStatusTable(&buf, rep)
	out := buf.String()
	for _, want := range []string{"sub-ha v1.0.0-test", "gotunnel-main", "arvan-cdn", "cloudflare-cdn", "xray-01-de", "TIER 1", "TIER 2", "TIER 3"} {
		if !strings.Contains(out, want) {
			t.Errorf("formatted status missing %q:\n%s", want, out)
		}
	}
}
