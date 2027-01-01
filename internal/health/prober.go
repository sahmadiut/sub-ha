package health

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/sub-ha/sub-ha/internal/config"
)

// TargetKind distinguishes Tier 1 primary tunnels, Tier 2 direct HTTPS/CDN fallbacks,
// and Tier 3 Xray SOCKS5 outbounds.
type TargetKind string

const (
	KindPrimary  TargetKind = "primary"
	KindFallback TargetKind = "fallback"
	KindXray     TargetKind = "xray"
)

// Status describes the current health state of a target.
type Status string

const (
	StatusUnknown  Status = "unknown"
	StatusHealthy  Status = "healthy"
	StatusDegraded Status = "degraded"
	StatusCooldown Status = "cooldown"
)

// ProbeTarget identifies a single primary tunnel, direct HTTPS/CDN fallback, or Xray SOCKS5 outbound.
type ProbeTarget struct {
	ID                  string
	Name                string
	Kind                TargetKind
	Protocol            string
	Addr                string
	Scheme              string
	Host                string
	HealthPath          string
	InsecureSkipVerify  bool
	ForwardOriginalHost bool
	Priority            int
	Driver              string
	AdminSocket         string
}

// TargetStats is an immutable snapshot of a target's health, EWMA latency, and circuit breaker state.
type TargetStats struct {
	ID                  string     `json:"id"`
	Name                string     `json:"name"`
	Kind                TargetKind `json:"kind"`
	Protocol            string     `json:"protocol"`
	Addr                string     `json:"addr"`
	Scheme              string     `json:"scheme,omitempty"`
	Host                string     `json:"host,omitempty"`
	InsecureSkipVerify  bool       `json:"insecure_skip_verify,omitempty"`
	ForwardOriginalHost bool       `json:"forward_original_host,omitempty"`
	Priority            int        `json:"priority,omitempty"`
	Driver              string     `json:"driver,omitempty"`
	Status              Status     `json:"status"`
	EWMALatencyMS       float64    `json:"ewma_latency_ms"`
	LastLatencyMS       float64    `json:"last_latency_ms"`
	LastChecked         time.Time  `json:"last_checked,omitempty"`
	LastError           string     `json:"last_error,omitempty"`
	ConsecutiveFails    int        `json:"consecutive_fails"`
	SuccessCount        int64      `json:"success_count"`
	FailCount           int64      `json:"fail_count"`
	CooldownUntil       time.Time  `json:"cooldown_until,omitempty"`
	GotunnelState       string     `json:"gotunnel_state,omitempty"`
	GotunnelHealthy     *int       `json:"gotunnel_healthy,omitempty"`
}

// ProbeFunc measures real end-to-end HTTP TTFB to the target origin.
type ProbeFunc func(ctx context.Context, target ProbeTarget) (time.Duration, error)

// HTTPProber performs end-to-end HTTP TTFB probes using a dedicated, non-keepalive
// transport per probe so stale pooled sockets never mask a dead path.
type HTTPProber struct {
	upstream      config.UpstreamConfig
	expectedCodes map[int]struct{}
}

// NewHTTPProber builds an HTTPProber configured from upstream settings.
func NewHTTPProber(upstream config.UpstreamConfig) *HTTPProber {
	codes := make(map[int]struct{}, len(upstream.ExpectedStatusCodes))
	for _, c := range upstream.ExpectedStatusCodes {
		codes[c] = struct{}{}
	}
	return &HTTPProber{
		upstream:      upstream,
		expectedCodes: codes,
	}
}

// Probe executes a single end-to-end HTTP GET through target and returns measured TTFB.
func (p *HTTPProber) Probe(ctx context.Context, target ProbeTarget) (time.Duration, error) {
	serverName := p.upstream.Host
	insecure := p.upstream.InsecureSkipVerify
	probeURL := p.upstream.URLBase() + p.upstream.HealthPath

	if target.Kind == KindFallback {
		serverName = target.Host
		insecure = target.InsecureSkipVerify
		hp := target.HealthPath
		if hp == "" {
			hp = p.upstream.HealthPath
		}
		probeURL = fmt.Sprintf("%s://%s%s", target.Scheme, target.Addr, hp)
	}

	transport := &http.Transport{
		DisableKeepAlives: true,
		ForceAttemptHTTP2: false,
		TLSClientConfig: &tls.Config{
			ServerName:         serverName,
			InsecureSkipVerify: insecure,
		},
		DialContext: func(dialCtx context.Context, network, _ string) (net.Conn, error) {
			switch target.Kind {
			case KindPrimary, KindFallback:
				var d net.Dialer
				return d.DialContext(dialCtx, "tcp", target.Addr)
			case KindXray:
				return DialSOCKS5Context(dialCtx, target.Addr, p.upstream.Address())
			default:
				return nil, fmt.Errorf("unknown probe target kind %q", target.Kind)
			}
		},
	}
	defer transport.CloseIdleConnections()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, probeURL, nil)
	if err != nil {
		return 0, fmt.Errorf("build probe request: %w", err)
	}
	req.Host = serverName
	req.Header.Set("User-Agent", "sub-ha-health-probe/1.0")
	req.Header.Set("Connection", "close")

	client := &http.Client{
		Transport: transport,
		// Do not follow redirects; a 301/302 from the origin/CDN already proves reachability.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	ttfb := time.Since(start)
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()

	if len(p.expectedCodes) > 0 {
		if _, ok := p.expectedCodes[resp.StatusCode]; !ok {
			return ttfb, fmt.Errorf("unexpected health HTTP status %d", resp.StatusCode)
		}
	} else if resp.StatusCode >= 500 {
		return ttfb, fmt.Errorf("upstream health returned %d", resp.StatusCode)
	}

	return ttfb, nil
}
