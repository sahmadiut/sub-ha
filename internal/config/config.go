package config

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	DriverGeneric  = "generic"
	DriverGotunnel = "gotunnel"

	// DefaultXrayPortBlockSize reserves a minimum non-overlapping gap between
	// the blue and green Xray SOCKS5 port blocks for zero-downtime hot-reloads.
	DefaultXrayPortBlockSize = 500
)

// Duration wraps time.Duration to support human-readable YAML strings like "20s" or "24h".
type Duration struct {
	time.Duration
}

// UnmarshalYAML parses a YAML duration string (or integer nanoseconds) into Duration.
func (d *Duration) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode && value.Tag == "!!null" {
		d.Duration = 0
		return nil
	}

	var s string
	if err := value.Decode(&s); err == nil {
		s = strings.TrimSpace(s)
		if s == "" || s == "0" {
			d.Duration = 0
			return nil
		}
		parsed, err := time.ParseDuration(s)
		if err != nil {
			return fmt.Errorf("invalid duration %q: %w", s, err)
		}
		d.Duration = parsed
		return nil
	}

	var ns int64
	if err := value.Decode(&ns); err == nil {
		d.Duration = time.Duration(ns)
		return nil
	}

	return fmt.Errorf("cannot decode %q as duration", value.Value)
}

// MarshalYAML renders Duration as a compact Go duration string.
func (d Duration) MarshalYAML() (any, error) {
	return d.Duration.String(), nil
}

// Config is the top-level YAML configuration for sub-ha.
type Config struct {
	Listen            ListenConfig             `yaml:"listen"`
	Upstream          UpstreamConfig           `yaml:"upstream"`
	PrimaryTunnels    []PrimaryTunnelConfig    `yaml:"primary_tunnels"`
	FallbackUpstreams []FallbackUpstreamConfig `yaml:"fallback_upstreams"`
	XrayPool          XrayPoolConfig           `yaml:"xray_pool"`
	Health            HealthConfig             `yaml:"health"`
	Proxy             ProxyConfig              `yaml:"proxy"`
	EmergencyCache    EmergencyCacheConfig     `yaml:"emergency_cache"`
	Admin             AdminConfig              `yaml:"admin"`
}

type ListenConfig struct {
	Addr string    `yaml:"addr"`
	TLS  TLSConfig `yaml:"tls"`
}

type TLSConfig struct {
	Enabled  bool   `yaml:"enabled"`
	CertFile string `yaml:"cert_file"`
	KeyFile  string `yaml:"key_file"`
}

type UpstreamConfig struct {
	Scheme              string `yaml:"scheme"`
	Host                string `yaml:"host"`
	Port                int    `yaml:"port"`
	InsecureSkipVerify  bool   `yaml:"insecure_skip_verify"`
	PreserveHost        *bool  `yaml:"preserve_host"`
	HealthPath          string `yaml:"health_path"`
	ExpectedStatusCodes []int  `yaml:"expected_status_codes"`
}

// ShouldPreserveHost reports whether the incoming Host header should be preserved.
func (u UpstreamConfig) ShouldPreserveHost() bool {
	if u.PreserveHost == nil {
		return true
	}
	return *u.PreserveHost
}

// Address returns host:port for dialing the foreign origin.
func (u UpstreamConfig) Address() string {
	return net.JoinHostPort(u.Host, fmt.Sprintf("%d", u.Port))
}

// URLBase returns scheme://host[:port] for logging and health probes.
func (u UpstreamConfig) URLBase() string {
	defaultPort := (u.Scheme == "https" && u.Port == 443) || (u.Scheme == "http" && u.Port == 80)
	if defaultPort {
		return fmt.Sprintf("%s://%s", u.Scheme, u.Host)
	}
	return fmt.Sprintf("%s://%s:%d", u.Scheme, u.Host, u.Port)
}

type PrimaryTunnelConfig struct {
	Name        string `yaml:"name"`
	Addr        string `yaml:"addr"`
	Driver      string `yaml:"driver"`
	AdminSocket string `yaml:"admin_socket"`
	Priority    int    `yaml:"priority"`
}

// FallbackUpstreamConfig defines a Tier 2 direct HTTPS/CDN fallback domain
// (e.g., ArvanCloud or Cloudflare) tried after Tier 1 primary tunnels and before Tier 3 Xray.
type FallbackUpstreamConfig struct {
	Name                string `yaml:"name"`
	URL                 string `yaml:"url"`
	InsecureSkipVerify  bool   `yaml:"insecure_skip_verify"`
	ForwardOriginalHost *bool  `yaml:"forward_original_host"`
	HealthPath          string `yaml:"health_path"`
}

// ShouldForwardOriginalHost reports whether the incoming Host header is forwarded via X-Forwarded-Host.
func (f FallbackUpstreamConfig) ShouldForwardOriginalHost() bool {
	if f.ForwardOriginalHost == nil {
		return true
	}
	return *f.ForwardOriginalHost
}

// ParsedEndpoint parses f.URL into scheme, hostname (used for TLS SNI and Host), and host:port dial address.
func (f FallbackUpstreamConfig) ParsedEndpoint() (scheme, host, addr string, err error) {
	u, err := url.Parse(strings.TrimSpace(f.URL))
	if err != nil {
		return "", "", "", fmt.Errorf("invalid url %q: %w", f.URL, err)
	}
	scheme = strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return "", "", "", fmt.Errorf("url %q must use http or https scheme", f.URL)
	}
	host = u.Hostname()
	if host == "" {
		return "", "", "", fmt.Errorf("url %q missing host", f.URL)
	}
	portStr := u.Port()
	if portStr == "" {
		if scheme == "http" {
			portStr = "80"
		} else {
			portStr = "443"
		}
	} else {
		p, pErr := strconv.Atoi(portStr)
		if pErr != nil || p < 1 || p > 65535 {
			return "", "", "", fmt.Errorf("url %q has invalid port %q", f.URL, portStr)
		}
	}
	return scheme, host, net.JoinHostPort(host, portStr), nil
}

type XrayPoolConfig struct {
	Enabled            bool     `yaml:"enabled"`
	XrayBinary         string   `yaml:"xray_binary"`
	ConfigsFile        string   `yaml:"configs_file"`
	GeneratedConfig    string   `yaml:"generated_config"`
	BaseSocksPort      int      `yaml:"base_socks_port"`
	SecondarySocksPort int      `yaml:"secondary_socks_port"`
	WatchReload        *bool    `yaml:"watch_reload"`
	DrainTimeout       Duration `yaml:"drain_timeout"`
}

// ShouldWatchReload reports whether configs.txt is watched for live hot-reloads.
func (x XrayPoolConfig) ShouldWatchReload() bool {
	if x.WatchReload == nil {
		return true
	}
	return *x.WatchReload
}

type HealthConfig struct {
	Interval     Duration `yaml:"interval"`
	Timeout      Duration `yaml:"timeout"`
	Concurrency  int      `yaml:"concurrency"`
	CooldownBase Duration `yaml:"cooldown_base"`
	CooldownMax  Duration `yaml:"cooldown_max"`
	EWMAAlpha    float64  `yaml:"ewma_alpha"`
}

type ProxyConfig struct {
	DialTimeout           Duration `yaml:"dial_timeout"`
	ResponseHeaderTimeout Duration `yaml:"response_header_timeout"`
	FailoverBudget        Duration `yaml:"failover_budget"`
	IdleBodyTimeout       Duration `yaml:"idle_body_timeout"`
	MaxXrayRetries        int      `yaml:"max_xray_retries"`
	MaxRetryBodyBytes     int64    `yaml:"max_retry_body_bytes"`
	AllowPostBodyRetry    bool     `yaml:"allow_post_body_retry"`
	PreserveAuthHeaders   *bool    `yaml:"preserve_auth_headers"`
}

// ShouldPreserveAuthHeaders reports whether Authorization, Cookie, and custom headers pass through intact.
func (p ProxyConfig) ShouldPreserveAuthHeaders() bool {
	if p.PreserveAuthHeaders == nil {
		return true
	}
	return *p.PreserveAuthHeaders
}

type EmergencyCacheConfig struct {
	Enabled                   bool     `yaml:"enabled"`
	PathPrefixes              []string `yaml:"path_prefixes"`
	DetectSubscriptionHeaders *bool    `yaml:"detect_subscription_headers"`
	SubscriptionHeaders       []string `yaml:"subscription_headers"`
	VaryUserAgent             *bool    `yaml:"vary_user_agent"`
	MaxEntries                int      `yaml:"max_entries"`
	MaxAge                    Duration `yaml:"max_age"`
}

// ShouldDetectSubscriptionHeaders reports whether emergency cache stores responses carrying subscription headers.
func (e EmergencyCacheConfig) ShouldDetectSubscriptionHeaders() bool {
	if e.DetectSubscriptionHeaders == nil {
		return true
	}
	return *e.DetectSubscriptionHeaders
}

// ShouldVaryUserAgent reports whether emergency cache keys include a normalized User-Agent.
func (e EmergencyCacheConfig) ShouldVaryUserAgent() bool {
	if e.VaryUserAgent == nil {
		return true
	}
	return *e.VaryUserAgent
}

type AdminConfig struct {
	Listen     string `yaml:"listen"`
	UnixSocket string `yaml:"unix_socket"`
}

func boolPtr(v bool) *bool { return &v }

// DefaultConfig returns a Config pre-populated with safe production defaults.
func DefaultConfig() Config {
	return Config{
		Listen: ListenConfig{
			Addr: "127.0.0.1:9000",
		},
		Upstream: UpstreamConfig{
			Scheme:              "https",
			Port:                443,
			PreserveHost:        boolPtr(true),
			HealthPath:          "/healthz",
			ExpectedStatusCodes: []int{200, 204, 301, 302, 401, 403, 404},
		},
		XrayPool: XrayPoolConfig{
			Enabled:            true,
			XrayBinary:         "/usr/local/bin/xray",
			ConfigsFile:        "/etc/sub-ha/configs.txt",
			GeneratedConfig:    "/run/sub-ha/xray-config.json",
			BaseSocksPort:      20001,
			SecondarySocksPort: 21001,
			WatchReload:        boolPtr(true),
			DrainTimeout:       Duration{15 * time.Second},
		},
		Health: HealthConfig{
			Interval:     Duration{20 * time.Second},
			Timeout:      Duration{4 * time.Second},
			Concurrency:  8,
			CooldownBase: Duration{60 * time.Second},
			CooldownMax:  Duration{300 * time.Second},
			EWMAAlpha:    0.3,
		},
		Proxy: ProxyConfig{
			DialTimeout:           Duration{2 * time.Second},
			ResponseHeaderTimeout: Duration{3 * time.Second},
			FailoverBudget:        Duration{10 * time.Second},
			IdleBodyTimeout:       Duration{60 * time.Second},
			MaxXrayRetries:        3,
			MaxRetryBodyBytes:     2 * 1024 * 1024,
			AllowPostBodyRetry:    false,
			PreserveAuthHeaders:   boolPtr(true),
		},
		EmergencyCache: EmergencyCacheConfig{
			Enabled:                   true,
			PathPrefixes:              []string{"/sub/"},
			DetectSubscriptionHeaders: boolPtr(true),
			SubscriptionHeaders:       []string{"subscription-userinfo", "profile-title"},
			VaryUserAgent:             boolPtr(true),
			MaxEntries:                10000,
			MaxAge:                    Duration{24 * time.Hour},
		},
		Admin: AdminConfig{
			Listen: "127.0.0.1:9090",
		},
	}
}

// Load reads, parses, applies defaults to, and validates a YAML config file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config file: %w", err)
	}
	return Parse(data)
}

// Parse decodes YAML bytes into a validated Config with defaults applied.
func Parse(data []byte) (*Config, error) {
	cfg := DefaultConfig()

	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("parse yaml: %w", err)
	}

	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// ApplyDefaults fills any zero-value fields that were cleared or omitted during YAML decoding.
func (c *Config) ApplyDefaults() {
	def := DefaultConfig()

	if strings.TrimSpace(c.Listen.Addr) == "" {
		c.Listen.Addr = def.Listen.Addr
	}

	c.Upstream.Scheme = strings.ToLower(strings.TrimSpace(c.Upstream.Scheme))
	if c.Upstream.Scheme == "" {
		c.Upstream.Scheme = def.Upstream.Scheme
	}
	c.Upstream.Host = strings.TrimSpace(c.Upstream.Host)
	if c.Upstream.Port == 0 {
		if c.Upstream.Scheme == "http" {
			c.Upstream.Port = 80
		} else {
			c.Upstream.Port = 443
		}
	}
	if c.Upstream.PreserveHost == nil {
		c.Upstream.PreserveHost = boolPtr(true)
	}
	if strings.TrimSpace(c.Upstream.HealthPath) == "" {
		c.Upstream.HealthPath = def.Upstream.HealthPath
	}
	if len(c.Upstream.ExpectedStatusCodes) == 0 {
		c.Upstream.ExpectedStatusCodes = def.Upstream.ExpectedStatusCodes
	}

	for i := range c.PrimaryTunnels {
		t := &c.PrimaryTunnels[i]
		t.Name = strings.TrimSpace(t.Name)
		t.Addr = strings.TrimSpace(t.Addr)
		t.Driver = strings.ToLower(strings.TrimSpace(t.Driver))
		if t.Driver == "" {
			t.Driver = DriverGeneric
		}
		if t.Priority == 0 {
			t.Priority = i + 1
		}
	}

	for i := range c.FallbackUpstreams {
		f := &c.FallbackUpstreams[i]
		f.Name = strings.TrimSpace(f.Name)
		f.URL = strings.TrimSpace(f.URL)
		f.HealthPath = strings.TrimSpace(f.HealthPath)
		if f.ForwardOriginalHost == nil {
			f.ForwardOriginalHost = boolPtr(true)
		}
	}

	if strings.TrimSpace(c.XrayPool.XrayBinary) == "" {
		c.XrayPool.XrayBinary = def.XrayPool.XrayBinary
	}
	if strings.TrimSpace(c.XrayPool.ConfigsFile) == "" {
		c.XrayPool.ConfigsFile = def.XrayPool.ConfigsFile
	}
	if strings.TrimSpace(c.XrayPool.GeneratedConfig) == "" {
		c.XrayPool.GeneratedConfig = def.XrayPool.GeneratedConfig
	}
	if c.XrayPool.BaseSocksPort == 0 {
		c.XrayPool.BaseSocksPort = def.XrayPool.BaseSocksPort
	}
	if c.XrayPool.SecondarySocksPort == 0 {
		c.XrayPool.SecondarySocksPort = c.XrayPool.BaseSocksPort + 1000
	}
	if c.XrayPool.WatchReload == nil {
		c.XrayPool.WatchReload = boolPtr(true)
	}
	if c.XrayPool.DrainTimeout.Duration == 0 {
		c.XrayPool.DrainTimeout = def.XrayPool.DrainTimeout
	}

	if c.Health.Interval.Duration == 0 {
		c.Health.Interval = def.Health.Interval
	}
	if c.Health.Timeout.Duration == 0 {
		c.Health.Timeout = def.Health.Timeout
	}
	if c.Health.Concurrency == 0 {
		c.Health.Concurrency = def.Health.Concurrency
	}
	if c.Health.CooldownBase.Duration == 0 {
		c.Health.CooldownBase = def.Health.CooldownBase
	}
	if c.Health.CooldownMax.Duration == 0 {
		c.Health.CooldownMax = def.Health.CooldownMax
	}
	if c.Health.EWMAAlpha == 0 {
		c.Health.EWMAAlpha = def.Health.EWMAAlpha
	}

	if c.Proxy.DialTimeout.Duration == 0 {
		c.Proxy.DialTimeout = def.Proxy.DialTimeout
	}
	if c.Proxy.ResponseHeaderTimeout.Duration == 0 {
		c.Proxy.ResponseHeaderTimeout = def.Proxy.ResponseHeaderTimeout
	}
	if c.Proxy.FailoverBudget.Duration == 0 {
		c.Proxy.FailoverBudget = def.Proxy.FailoverBudget
	}
	if c.Proxy.MaxXrayRetries == 0 {
		c.Proxy.MaxXrayRetries = def.Proxy.MaxXrayRetries
	}
	if c.Proxy.MaxRetryBodyBytes == 0 {
		c.Proxy.MaxRetryBodyBytes = def.Proxy.MaxRetryBodyBytes
	}
	if c.Proxy.PreserveAuthHeaders == nil {
		c.Proxy.PreserveAuthHeaders = boolPtr(true)
	}

	if c.EmergencyCache.DetectSubscriptionHeaders == nil {
		c.EmergencyCache.DetectSubscriptionHeaders = boolPtr(true)
	}
	if len(c.EmergencyCache.SubscriptionHeaders) == 0 {
		c.EmergencyCache.SubscriptionHeaders = def.EmergencyCache.SubscriptionHeaders
	} else {
		for i, h := range c.EmergencyCache.SubscriptionHeaders {
			c.EmergencyCache.SubscriptionHeaders[i] = strings.ToLower(strings.TrimSpace(h))
		}
	}
	if c.EmergencyCache.VaryUserAgent == nil {
		c.EmergencyCache.VaryUserAgent = boolPtr(true)
	}
	if c.EmergencyCache.MaxEntries == 0 {
		c.EmergencyCache.MaxEntries = def.EmergencyCache.MaxEntries
	}
	if c.EmergencyCache.MaxAge.Duration == 0 {
		c.EmergencyCache.MaxAge = def.EmergencyCache.MaxAge
	}
}

// Validate checks all configuration invariants and returns a joined error if invalid.
func (c *Config) Validate() error {
	var errs []error

	if _, _, err := net.SplitHostPort(c.Listen.Addr); err != nil {
		errs = append(errs, fmt.Errorf("listen.addr %q must be host:port: %w", c.Listen.Addr, err))
	}
	if c.Listen.TLS.Enabled {
		if strings.TrimSpace(c.Listen.TLS.CertFile) == "" {
			errs = append(errs, errors.New("listen.tls.cert_file is required when listen.tls.enabled is true"))
		}
		if strings.TrimSpace(c.Listen.TLS.KeyFile) == "" {
			errs = append(errs, errors.New("listen.tls.key_file is required when listen.tls.enabled is true"))
		}
	}

	if c.Upstream.Scheme != "http" && c.Upstream.Scheme != "https" {
		errs = append(errs, fmt.Errorf("upstream.scheme must be \"http\" or \"https\", got %q", c.Upstream.Scheme))
	}
	if c.Upstream.Host == "" {
		errs = append(errs, errors.New("upstream.host is required"))
	}
	if c.Upstream.Port < 1 || c.Upstream.Port > 65535 {
		errs = append(errs, fmt.Errorf("upstream.port must be between 1 and 65535, got %d", c.Upstream.Port))
	}
	if !strings.HasPrefix(c.Upstream.HealthPath, "/") {
		errs = append(errs, fmt.Errorf("upstream.health_path must start with '/', got %q", c.Upstream.HealthPath))
	}
	for _, code := range c.Upstream.ExpectedStatusCodes {
		if code < 100 || code > 599 {
			errs = append(errs, fmt.Errorf("upstream.expected_status_codes contains invalid HTTP status %d", code))
		}
	}

	if len(c.PrimaryTunnels) == 0 && len(c.FallbackUpstreams) == 0 && !c.XrayPool.Enabled {
		errs = append(errs, errors.New("at least one primary_tunnels entry, fallback_upstreams entry, or xray_pool.enabled=true is required"))
	}

	seenNames := make(map[string]struct{}, len(c.PrimaryTunnels)+len(c.FallbackUpstreams))
	for i, t := range c.PrimaryTunnels {
		if t.Name == "" {
			errs = append(errs, fmt.Errorf("primary_tunnels[%d].name is required", i))
		} else {
			if _, exists := seenNames[t.Name]; exists {
				errs = append(errs, fmt.Errorf("duplicate target name %q", t.Name))
			}
			seenNames[t.Name] = struct{}{}
		}
		if _, _, err := net.SplitHostPort(t.Addr); err != nil {
			errs = append(errs, fmt.Errorf("primary_tunnels[%d].addr %q must be host:port: %w", i, t.Addr, err))
		}
		if t.Driver != DriverGeneric && t.Driver != DriverGotunnel {
			errs = append(errs, fmt.Errorf("primary_tunnels[%d].driver must be %q or %q, got %q", i, DriverGeneric, DriverGotunnel, t.Driver))
		}
		if t.Priority < 1 {
			errs = append(errs, fmt.Errorf("primary_tunnels[%d].priority must be >= 1, got %d", i, t.Priority))
		}
	}

	for i, f := range c.FallbackUpstreams {
		if f.Name == "" {
			errs = append(errs, fmt.Errorf("fallback_upstreams[%d].name is required", i))
		} else {
			if _, exists := seenNames[f.Name]; exists {
				errs = append(errs, fmt.Errorf("duplicate target name %q", f.Name))
			}
			seenNames[f.Name] = struct{}{}
		}
		if _, _, _, err := f.ParsedEndpoint(); err != nil {
			errs = append(errs, fmt.Errorf("fallback_upstreams[%d]: %w", i, err))
		}
		if f.HealthPath != "" && !strings.HasPrefix(f.HealthPath, "/") {
			errs = append(errs, fmt.Errorf("fallback_upstreams[%d].health_path must start with '/', got %q", i, f.HealthPath))
		}
	}

	if c.XrayPool.Enabled {
		if c.XrayPool.BaseSocksPort < 1024 || c.XrayPool.BaseSocksPort > 65000 {
			errs = append(errs, fmt.Errorf("xray_pool.base_socks_port must be between 1024 and 65000, got %d", c.XrayPool.BaseSocksPort))
		}
		if c.XrayPool.SecondarySocksPort < 1024 || c.XrayPool.SecondarySocksPort > 65000 {
			errs = append(errs, fmt.Errorf("xray_pool.secondary_socks_port must be between 1024 and 65000, got %d", c.XrayPool.SecondarySocksPort))
		}
		diff := c.XrayPool.BaseSocksPort - c.XrayPool.SecondarySocksPort
		if diff < 0 {
			diff = -diff
		}
		if diff < DefaultXrayPortBlockSize {
			errs = append(errs, fmt.Errorf("xray_pool.base_socks_port (%d) and secondary_socks_port (%d) must differ by at least %d ports to avoid overlap during blue/green reloads",
				c.XrayPool.BaseSocksPort, c.XrayPool.SecondarySocksPort, DefaultXrayPortBlockSize))
		}
		if c.XrayPool.DrainTimeout.Duration < 0 {
			errs = append(errs, errors.New("xray_pool.drain_timeout must be >= 0"))
		}
	}

	if c.Health.Interval.Duration <= 0 {
		errs = append(errs, errors.New("health.interval must be > 0"))
	}
	if c.Health.Timeout.Duration <= 0 {
		errs = append(errs, errors.New("health.timeout must be > 0"))
	}
	if c.Health.Concurrency < 1 {
		errs = append(errs, errors.New("health.concurrency must be >= 1"))
	}
	if c.Health.CooldownBase.Duration <= 0 {
		errs = append(errs, errors.New("health.cooldown_base must be > 0"))
	}
	if c.Health.CooldownMax.Duration < c.Health.CooldownBase.Duration {
		errs = append(errs, errors.New("health.cooldown_max must be >= health.cooldown_base"))
	}
	if c.Health.EWMAAlpha <= 0 || c.Health.EWMAAlpha > 1 {
		errs = append(errs, fmt.Errorf("health.ewma_alpha must be in (0, 1], got %v", c.Health.EWMAAlpha))
	}

	if c.Proxy.DialTimeout.Duration <= 0 {
		errs = append(errs, errors.New("proxy.dial_timeout must be > 0"))
	}
	if c.Proxy.ResponseHeaderTimeout.Duration <= 0 {
		errs = append(errs, errors.New("proxy.response_header_timeout must be > 0"))
	}
	if c.Proxy.FailoverBudget.Duration < c.Proxy.DialTimeout.Duration {
		errs = append(errs, errors.New("proxy.failover_budget must be >= proxy.dial_timeout"))
	}
	if c.Proxy.IdleBodyTimeout.Duration < 0 {
		errs = append(errs, errors.New("proxy.idle_body_timeout must be >= 0"))
	}
	if c.Proxy.MaxXrayRetries < 0 {
		errs = append(errs, errors.New("proxy.max_xray_retries must be >= 0"))
	}
	if c.Proxy.MaxRetryBodyBytes < 0 {
		errs = append(errs, errors.New("proxy.max_retry_body_bytes must be >= 0"))
	}

	if c.EmergencyCache.Enabled {
		if len(c.EmergencyCache.PathPrefixes) == 0 && !c.EmergencyCache.ShouldDetectSubscriptionHeaders() {
			errs = append(errs, errors.New("emergency_cache requires at least one path_prefixes entry or detect_subscription_headers=true"))
		}
		for _, p := range c.EmergencyCache.PathPrefixes {
			if !strings.HasPrefix(p, "/") {
				errs = append(errs, fmt.Errorf("emergency_cache.path_prefixes entry %q must start with '/'", p))
			}
		}
		if c.EmergencyCache.MaxEntries < 1 {
			errs = append(errs, errors.New("emergency_cache.max_entries must be >= 1"))
		}
		if c.EmergencyCache.MaxAge.Duration <= 0 {
			errs = append(errs, errors.New("emergency_cache.max_age must be > 0"))
		}
	}

	if c.Admin.Listen != "" {
		if _, _, err := net.SplitHostPort(c.Admin.Listen); err != nil {
			errs = append(errs, fmt.Errorf("admin.listen %q must be host:port: %w", c.Admin.Listen, err))
		}
	}

	return errors.Join(errs...)
}

// SortedPrimaryTunnels returns a copy of PrimaryTunnels ordered by ascending priority.
func (c *Config) SortedPrimaryTunnels() []PrimaryTunnelConfig {
	out := make([]PrimaryTunnelConfig, len(c.PrimaryTunnels))
	copy(out, c.PrimaryTunnels)
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].Priority < out[j].Priority
	})
	return out
}
