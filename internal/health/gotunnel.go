package health

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// GotunnelStatus represents the subset of fields queried from gotunnel's local
// Unix domain socket (GET /status).
type GotunnelStatus struct {
	State string `json:"state"`
	Pool  struct {
		Healthy int `json:"healthy"`
		Total   int `json:"total"`
	} `json:"pool"`
}

// IsDown reports whether gotunnel telemetry indicates no usable tunnel connections.
func (s GotunnelStatus) IsDown() bool {
	if strings.EqualFold(strings.TrimSpace(s.State), "DOWN") {
		return true
	}
	return s.Pool.Healthy <= 0
}

// GotunnelDriver queries gotunnel's optional admin Unix socket for sub-millisecond
// tunnel health detection, avoiding gotunnel's grace_period hold time.
type GotunnelDriver struct {
	Timeout time.Duration
}

// NewGotunnelDriver returns a GotunnelDriver with a tight local socket timeout.
func NewGotunnelDriver() *GotunnelDriver {
	return &GotunnelDriver{
		Timeout: 250 * time.Millisecond,
	}
}

// Check queries GET /status over socketPath. If the socket is unavailable, an error
// is returned so the caller can fall back cleanly to standard HTTP probing.
func (d *GotunnelDriver) Check(ctx context.Context, socketPath string) (GotunnelStatus, error) {
	if strings.TrimSpace(socketPath) == "" {
		return GotunnelStatus{}, fmt.Errorf("gotunnel admin_socket not configured")
	}

	timeout := d.Timeout
	if timeout <= 0 {
		timeout = 250 * time.Millisecond
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	transport := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(c context.Context, _, _ string) (net.Conn, error) {
			var nd net.Dialer
			return nd.DialContext(c, "unix", socketPath)
		},
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{Transport: transport}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://unix/status", nil)
	if err != nil {
		return GotunnelStatus{}, err
	}

	resp, err := client.Do(req)
	if err != nil {
		return GotunnelStatus{}, fmt.Errorf("gotunnel socket %q: %w", socketPath, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return GotunnelStatus{}, fmt.Errorf("gotunnel status returned HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return GotunnelStatus{}, fmt.Errorf("read gotunnel status: %w", err)
	}

	var st GotunnelStatus
	if err := json.Unmarshal(body, &st); err != nil {
		return GotunnelStatus{}, fmt.Errorf("decode gotunnel status: %w", err)
	}
	return st, nil
}
