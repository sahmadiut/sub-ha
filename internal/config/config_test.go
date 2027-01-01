package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseMinimalValidConfig(t *testing.T) {
	raw := []byte(`
upstream:
  host: "sub.example.com"
`)
	cfg, err := Parse(raw)
	if err != nil {
		t.Fatalf("expected valid config, got error: %v", err)
	}

	if cfg.Listen.Addr != "127.0.0.1:9000" {
		t.Errorf("unexpected default listen.addr: %s", cfg.Listen.Addr)
	}
	if cfg.Upstream.Scheme != "https" || cfg.Upstream.Port != 443 {
		t.Errorf("unexpected upstream defaults: %s:%d", cfg.Upstream.Scheme, cfg.Upstream.Port)
	}
	if !cfg.Upstream.ShouldPreserveHost() {
		t.Errorf("expected preserve_host default true")
	}
	if cfg.XrayPool.BaseSocksPort != 20001 || cfg.XrayPool.SecondarySocksPort != 21001 {
		t.Errorf("unexpected xray blue/green ports: %d / %d", cfg.XrayPool.BaseSocksPort, cfg.XrayPool.SecondarySocksPort)
	}
	if cfg.Proxy.AllowPostBodyRetry {
		t.Errorf("expected allow_post_body_retry default false")
	}
	if !cfg.Proxy.ShouldPreserveAuthHeaders() {
		t.Errorf("expected preserve_auth_headers default true")
	}
	if !cfg.EmergencyCache.ShouldDetectSubscriptionHeaders() || !cfg.EmergencyCache.ShouldVaryUserAgent() {
		t.Errorf("expected subscription header detection and UA variation enabled by default")
	}
}

func TestParseFallbackUpstreams(t *testing.T) {
	raw := []byte(`
upstream:
  host: "sub.example.com"
xray_pool:
  enabled: false
fallback_upstreams:
  - name: "arvan-cdn"
    url: "https://arvan.example.com"
  - name: "cloudflare-cdn"
    url: "https://cloud.example2.com:8443"
    forward_original_host: false
    health_path: "/ping"
`)
	cfg, err := Parse(raw)
	if err != nil {
		t.Fatalf("expected valid fallback_upstreams config, got error: %v", err)
	}
	if len(cfg.FallbackUpstreams) != 2 {
		t.Fatalf("expected 2 fallback_upstreams, got %d", len(cfg.FallbackUpstreams))
	}

	s1, h1, a1, err := cfg.FallbackUpstreams[0].ParsedEndpoint()
	if err != nil || s1 != "https" || h1 != "arvan.example.com" || a1 != "arvan.example.com:443" {
		t.Errorf("unexpected arvan parsed endpoint: %s %s %s err=%v", s1, h1, a1, err)
	}
	if !cfg.FallbackUpstreams[0].ShouldForwardOriginalHost() {
		t.Errorf("expected forward_original_host default true")
	}

	s2, h2, a2, err := cfg.FallbackUpstreams[1].ParsedEndpoint()
	if err != nil || s2 != "https" || h2 != "cloud.example2.com" || a2 != "cloud.example2.com:8443" {
		t.Errorf("unexpected cloudflare parsed endpoint: %s %s %s err=%v", s2, h2, a2, err)
	}
	if cfg.FallbackUpstreams[1].ShouldForwardOriginalHost() {
		t.Errorf("expected forward_original_host=false")
	}
}

func TestParseExampleConfigFile(t *testing.T) {
	examplePath := filepath.Join("..", "..", "configs", "config.example.yaml")
	data, err := os.ReadFile(examplePath)
	if err != nil {
		t.Fatalf("failed to read config.example.yaml: %v", err)
	}

	cfg, err := Parse(data)
	if err != nil {
		t.Fatalf("config.example.yaml failed validation: %v", err)
	}

	if cfg.Upstream.Host != "sub.example.com" {
		t.Errorf("unexpected upstream.host: %s", cfg.Upstream.Host)
	}
	if len(cfg.PrimaryTunnels) != 1 || cfg.PrimaryTunnels[0].Driver != DriverGotunnel {
		t.Errorf("unexpected primary_tunnels: %+v", cfg.PrimaryTunnels)
	}
	if len(cfg.FallbackUpstreams) != 2 {
		t.Errorf("expected 2 example fallback_upstreams, got %d", len(cfg.FallbackUpstreams))
	}
	if cfg.Proxy.FailoverBudget.Duration != 10*time.Second {
		t.Errorf("unexpected failover_budget: %v", cfg.Proxy.FailoverBudget.Duration)
	}
	if cfg.Proxy.IdleBodyTimeout.Duration != 60*time.Second {
		t.Errorf("unexpected idle_body_timeout: %v", cfg.Proxy.IdleBodyTimeout.Duration)
	}
}

func TestIdleBodyTimeoutZeroDisablesBodyCutoff(t *testing.T) {
	raw := []byte(`
upstream:
  host: "api.example.com"
proxy:
  idle_body_timeout: "0"
`)
	cfg, err := Parse(raw)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Proxy.IdleBodyTimeout.Duration != 0 {
		t.Errorf("expected idle_body_timeout=0, got %v", cfg.Proxy.IdleBodyTimeout.Duration)
	}
}

func TestSortedPrimaryTunnels(t *testing.T) {
	raw := []byte(`
upstream:
  host: "sub.example.com"
primary_tunnels:
  - name: "backup"
    addr: "127.0.0.1:10444"
    priority: 2
  - name: "main"
    addr: "127.0.0.1:10443"
    priority: 1
`)
	cfg, err := Parse(raw)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	sorted := cfg.SortedPrimaryTunnels()
	if len(sorted) != 2 || sorted[0].Name != "main" || sorted[1].Name != "backup" {
		t.Fatalf("unexpected tunnel order: %+v", sorted)
	}
}

func TestValidationErrors(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name:    "missing upstream host",
			yaml:    `listen: { addr: "127.0.0.1:9000" }`,
			wantErr: "upstream.host is required",
		},
		{
			name: "tls enabled without certs",
			yaml: `
listen:
  addr: "0.0.0.0:443"
  tls:
    enabled: true
upstream:
  host: "sub.example.com"
`,
			wantErr: "cert_file is required",
		},
		{
			name: "invalid tunnel driver",
			yaml: `
upstream:
  host: "sub.example.com"
primary_tunnels:
  - name: "t1"
    addr: "127.0.0.1:10443"
    driver: "unknown"
`,
			wantErr: "driver must be",
		},
		{
			name: "invalid fallback upstream url",
			yaml: `
upstream:
  host: "sub.example.com"
fallback_upstreams:
  - name: "bad-cdn"
    url: "ftp://arvan.example.com"
`,
			wantErr: "must use http or https scheme",
		},
		{
			name: "duplicate name across primary and fallback",
			yaml: `
upstream:
  host: "sub.example.com"
primary_tunnels:
  - name: "shared"
    addr: "127.0.0.1:10443"
fallback_upstreams:
  - name: "shared"
    url: "https://arvan.example.com"
`,
			wantErr: "duplicate target name",
		},
		{
			name: "overlapping blue green xray ports",
			yaml: `
upstream:
  host: "sub.example.com"
xray_pool:
  enabled: true
  base_socks_port: 20001
  secondary_socks_port: 20100
`,
			wantErr: "must differ by at least",
		},
		{
			name: "no tiers enabled",
			yaml: `
upstream:
  host: "sub.example.com"
xray_pool:
  enabled: false
`,
			wantErr: "at least one primary_tunnels entry, fallback_upstreams entry, or xray_pool.enabled=true",
		},
		{
			name: "cooldown max less than base",
			yaml: `
upstream:
  host: "sub.example.com"
health:
  cooldown_base: "120s"
  cooldown_max: "60s"
`,
			wantErr: "cooldown_max must be >= health.cooldown_base",
		},
		{
			name: "unknown yaml field rejected",
			yaml: `
upstream:
  host: "sub.example.com"
  bogus_field: true
`,
			wantErr: "bogus_field",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.yaml))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %q", tc.wantErr, err.Error())
			}
		})
	}
}
