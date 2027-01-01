package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"text/tabwriter"
	"time"
)

// FetchStatus queries GET /status from either a local TCP admin address or a Unix socket.
func FetchStatus(ctx context.Context, addr, unixSocket string) (*StatusReport, error) {
	transport := &http.Transport{
		DisableKeepAlives: true,
	}
	url := fmt.Sprintf("http://%s/status", strings.TrimPrefix(addr, "http://"))

	if strings.TrimSpace(unixSocket) != "" {
		transport.DialContext = func(c context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(c, "unix", unixSocket)
		}
		url = "http://unix/status"
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Transport: transport,
		Timeout:   5 * time.Second,
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("connect to sub-ha admin (%s): %w", url, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("admin /status returned HTTP %d", resp.StatusCode)
	}

	var rep StatusReport
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4*1024*1024)).Decode(&rep); err != nil {
		return nil, fmt.Errorf("decode status JSON: %w", err)
	}
	return &rep, nil
}

// FormatStatusTable renders a human-readable terminal dashboard for `sub-ha status`.
func FormatStatusTable(w io.Writer, rep *StatusReport) {
	uptime := (time.Duration(rep.UptimeSeconds) * time.Second).String()
	fmt.Fprintf(w, "sub-ha %s  |  uptime: %s  |  listen: %s -> %s\n", rep.Version, uptime, rep.ListenAddr, rep.Upstream)
	fmt.Fprintf(
		w,
		"Traffic: total=%d  tier1=%d  tier2_cdn=%d  tier3_xray=%d  tier4_cache=%d  retries=%d  failures=%d\n",
		rep.Proxy.TotalRequests,
		rep.Proxy.Tier1Hits,
		rep.Proxy.Tier2FallbackHits,
		rep.Proxy.Tier3XrayHits,
		rep.Proxy.Tier4CacheHits,
		rep.Proxy.Retries,
		rep.Proxy.TotalFailures,
	)
	fmt.Fprintf(
		w,
		"Xray Pool: enabled=%t  slot=%s  base_port=%d  nodes=%d  reloads=%d  parse_errors=%d\n",
		rep.XrayPool.Enabled,
		rep.XrayPool.Slot,
		rep.XrayPool.BasePort,
		rep.XrayPool.NodeCount,
		rep.XrayPool.ReloadCount,
		rep.XrayPool.ParseErrorCount,
	)
	fmt.Fprintf(
		w,
		"Emergency Cache (Tier 4, Subscriptions Only): enabled=%t  entries=%d/%d  hits=%d  stores=%d\n\n",
		rep.Cache.Enabled,
		rep.Cache.Entries,
		rep.Cache.MaxEntries,
		rep.Cache.Hits,
		rep.Cache.Stores,
	)

	now := time.Now()

	fmt.Fprintln(w, "TIER 1 — PRIMARY DIRECT TUNNELS")
	tw1 := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw1, "PRIO\tNAME\tADDR\tDRIVER\tSTATUS\tEWMA\tOK/FAIL\tGOTUNNEL")
	if len(rep.PrimaryTunnels) == 0 {
		fmt.Fprintln(tw1, "-\t(none)\t-\t-\t-\t-\t-\t-")
	}
	for _, t := range rep.PrimaryTunnels {
		gt := "-"
		if t.GotunnelHealthy != nil {
			gt = fmt.Sprintf("%s (%d)", t.GotunnelState, *t.GotunnelHealthy)
		}
		fmt.Fprintf(
			tw1,
			"%d\t%s\t%s\t%s\t%s\t%.1fms\t%d/%d\t%s\n",
			t.Priority, t.Name, t.Addr, t.Driver, t.Status, t.EWMALatencyMS, t.SuccessCount, t.FailCount, gt,
		)
	}
	_ = tw1.Flush()

	fmt.Fprintln(w, "\nTIER 2 — DIRECT HTTPS/CDN FALLBACK UPSTREAMS")
	tw2 := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw2, "NAME\tHOST\tADDR\tSTATUS\tEWMA\tOK/FAIL\tCOOLDOWN")
	if len(rep.FallbackUpstreams) == 0 {
		fmt.Fprintln(tw2, "(none)\t-\t-\t-\t-\t-\t-")
	}
	for _, f := range rep.FallbackUpstreams {
		cd := "-"
		if !f.CooldownUntil.IsZero() && now.Before(f.CooldownUntil) {
			cd = time.Until(f.CooldownUntil).Round(time.Second).String()
		}
		fmt.Fprintf(
			tw2,
			"%s\t%s\t%s\t%s\t%.1fms\t%d/%d\t%s\n",
			f.ID, f.Host, f.Addr, f.Status, f.EWMALatencyMS, f.SuccessCount, f.FailCount, cd,
		)
	}
	_ = tw2.Flush()

	fmt.Fprintln(w, "\nTIER 3 — XRAY FAILOVER POOL")
	tw3 := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw3, "TAG\tPROTO\tSOCKS5\tSTATUS\tEWMA\tOK/FAIL\tCOOLDOWN")
	if len(rep.XrayNodes) == 0 {
		fmt.Fprintln(tw3, "(none)\t-\t-\t-\t-\t-\t-")
	}
	for _, n := range rep.XrayNodes {
		cd := "-"
		if !n.CooldownUntil.IsZero() && now.Before(n.CooldownUntil) {
			cd = time.Until(n.CooldownUntil).Round(time.Second).String()
		}
		fmt.Fprintf(
			tw3,
			"%s\t%s\t%s\t%s\t%.1fms\t%d/%d\t%s\n",
			n.ID, n.Protocol, n.Addr, n.Status, n.EWMALatencyMS, n.SuccessCount, n.FailCount, cd,
		)
	}
	_ = tw3.Flush()
}
