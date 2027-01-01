package proxy

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sub-ha/sub-ha/internal/cache"
	"github.com/sub-ha/sub-ha/internal/config"
	"github.com/sub-ha/sub-ha/internal/health"
)

type dialTimeoutCtxKey struct{}

// Stats exposes atomic request and failover counters for /status observability.
type Stats struct {
	TotalRequests     int64 `json:"total_requests"`
	Tier1Hits         int64 `json:"tier1_hits"`
	Tier2FallbackHits int64 `json:"tier2_fallback_hits"`
	Tier3XrayHits     int64 `json:"tier3_xray_hits"`
	Tier4CacheHits    int64 `json:"tier4_cache_hits"`
	TotalFailures     int64 `json:"total_failures"`
	Retries           int64 `json:"retries"`
}

// Proxy is the L7 cascading reverse proxy handling:
//   - Tier 1: Primary direct port-forwarding tunnels
//   - Tier 2: Direct HTTPS/CDN fallback upstreams (e.g., ArvanCloud, Cloudflare)
//   - Tier 3: Xray-core SOCKS5 failover pool
//   - Tier 4: In-memory subscription-only emergency stale-if-error cache
type Proxy struct {
	cfg    *config.Config
	health *health.Engine
	cache  *cache.Cache
	logger *log.Logger

	transMu    sync.RWMutex
	transports map[string]*http.Transport

	totalRequests     atomic.Int64
	tier1Hits         atomic.Int64
	tier2FallbackHits atomic.Int64
	tier3XrayHits     atomic.Int64
	tier4CacheHits    atomic.Int64
	totalFailures     atomic.Int64
	retries           atomic.Int64
}

// New creates a new cascading reverse proxy.
func New(cfg *config.Config, eng *health.Engine, emCache *cache.Cache, logger *log.Logger) *Proxy {
	if logger == nil {
		logger = log.Default()
	}
	return &Proxy{
		cfg:        cfg,
		health:     eng,
		cache:      emCache,
		logger:     logger,
		transports: make(map[string]*http.Transport),
	}
}

// Stats returns a snapshot of proxy traffic counters.
func (p *Proxy) Stats() Stats {
	return Stats{
		TotalRequests:     p.totalRequests.Load(),
		Tier1Hits:         p.tier1Hits.Load(),
		Tier2FallbackHits: p.tier2FallbackHits.Load(),
		Tier3XrayHits:     p.tier3XrayHits.Load(),
		Tier4CacheHits:    p.tier4CacheHits.Load(),
		TotalFailures:     p.totalFailures.Load(),
		Retries:           p.retries.Load(),
	}
}

// CloseIdleConnections releases idle pooled connections across all upstream transports.
func (p *Proxy) CloseIdleConnections() {
	p.transMu.RLock()
	defer p.transMu.RUnlock()
	for _, tr := range p.transports {
		tr.CloseIdleConnections()
	}
}

// ServeHTTP executes the Tier 1 -> Tier 2 (CDN) -> Tier 3 (Xray) -> Tier 4 (Cache) failover waterfall.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.totalRequests.Add(1)

	// Buffer small request bodies so pre-write (or opted-in) retries can replay cleanly.
	bufferedBody, bodyTooLarge, err := p.maybeBufferBody(r)
	if err != nil {
		if r.Context().Err() != nil || errors.Is(err, context.Canceled) {
			return
		}
		p.totalFailures.Add(1)
		http.Error(w, "failed to read request body", http.StatusBadRequest)
		return
	}

	candidates := p.buildCandidates(r.Context())
	failoverDeadline := time.Now().Add(p.cfg.Proxy.FailoverBudget.Duration)

	var lastErr error
	attempts := 0

	for _, target := range candidates {
		// Client disconnected before this attempt — stop immediately without penalizing any node.
		if r.Context().Err() != nil {
			return
		}

		remaining := time.Until(failoverDeadline)
		if attempts > 0 && remaining <= 0 {
			break
		}
		if attempts > 0 {
			p.retries.Add(1)
		}
		attempts++

		// Bound dial timeout by remaining failover budget without cancelling the body read after headers succeed.
		dialLimit := p.cfg.Proxy.DialTimeout.Duration
		budgetClamped := false
		if remaining > 0 && remaining < dialLimit {
			dialLimit = remaining
			budgetClamped = true
		}

		resp, wroteHeaders, ttfb, attemptErr := p.doAttempt(r, target, bufferedBody, bodyTooLarge, dialLimit)
		if attemptErr != nil {
			// Never penalize an upstream or cascade further when the client canceled/disconnected.
			if r.Context().Err() != nil || errors.Is(attemptErr, context.Canceled) {
				return
			}

			lastErr = attemptErr

			// If this attempt timed out only because the remaining failover_budget clamped its
			// dial timeout below the normal per-attempt dial_timeout, don't blame this node.
			budgetInducedTimeout := budgetClamped && errors.Is(attemptErr, context.DeadlineExceeded) && ttfb < p.cfg.Proxy.DialTimeout.Duration
			if !budgetInducedTimeout {
				p.health.RecordFailure(target.ID, attemptErr)
			}

			if budgetInducedTimeout || !p.canRetryAfterFailure(r.Method, wroteHeaders, bodyTooLarge) {
				break
			}
			continue
		}

		// Retryable upstream gateway errors (502/503/504)
		if isRetryableStatus(resp.StatusCode) && p.canRetryAfterFailure(r.Method, true, bodyTooLarge) {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			lastErr = fmt.Errorf("upstream %s returned HTTP %d", target.ID, resp.StatusCode)
			p.health.RecordFailure(target.ID, lastErr)
			continue
		}

		// Success: record passive health latency and stream response to client.
		p.health.RecordSuccess(target.ID, ttfb)
		switch target.Kind {
		case health.KindPrimary:
			p.tier1Hits.Add(1)
		case health.KindFallback:
			p.tier2FallbackHits.Add(1)
		case health.KindXray:
			p.tier3XrayHits.Add(1)
		}

		p.writeResponseAndMaybeCache(w, r, resp)
		return
	}

	// If the client disconnected during failover, do not log or serve an error/cache response.
	if r.Context().Err() != nil {
		return
	}

	// Tier 4: Emergency Stale-If-Error Cache (Subscriptions GETs ONLY)
	if p.cache != nil && p.cache.Enabled() && r.Method == http.MethodGet {
		if entry, ok := p.cache.Get(r); ok {
			p.tier4CacheHits.Add(1)
			copyHeaders(w.Header(), entry.Headers)
			w.Header().Set("X-Sub-HA-Cache", "STALE")
			w.WriteHeader(entry.StatusCode)
			_, _ = w.Write(entry.Body)
			return
		}
	}

	p.totalFailures.Add(1)
	if lastErr != nil {
		p.logger.Printf("all upstream paths failed for %s %s: %v", r.Method, r.URL.Path, lastErr)
	}
	http.Error(w, "upstream unavailable", http.StatusBadGateway)
}

func (p *Proxy) buildCandidates(ctx context.Context) []health.TargetStats {
	primaries := p.health.HealthyPrimaries(ctx)
	fallbacks := p.health.RankedFallbackUpstreams()
	xrays := p.health.RankedXrayNodes()

	maxXray := p.cfg.Proxy.MaxXrayRetries
	if maxXray > 0 && len(xrays) > maxXray {
		xrays = xrays[:maxXray]
	} else if maxXray == 0 {
		xrays = nil
	}

	out := make([]health.TargetStats, 0, len(primaries)+len(fallbacks)+len(xrays))
	out = append(out, primaries...)
	out = append(out, fallbacks...)
	out = append(out, xrays...)
	return out
}

func (p *Proxy) maybeBufferBody(r *http.Request) ([]byte, bool, error) {
	if r.Body == nil || r.Body == http.NoBody {
		return nil, false, nil
	}
	maxBytes := p.cfg.Proxy.MaxRetryBodyBytes
	if maxBytes <= 0 {
		return nil, true, nil
	}
	if r.ContentLength > maxBytes {
		return nil, true, nil
	}

	limited := io.LimitReader(r.Body, maxBytes+1)
	buf, err := io.ReadAll(limited)
	if err != nil {
		return nil, false, err
	}
	if int64(len(buf)) > maxBytes {
		r.Body = struct {
			io.Reader
			io.Closer
		}{
			Reader: io.MultiReader(bytes.NewReader(buf), r.Body),
			Closer: r.Body,
		}
		return nil, true, nil
	}
	_ = r.Body.Close()
	return buf, false, nil
}

func (p *Proxy) canRetryAfterFailure(method string, wroteHeaders bool, bodyTooLarge bool) bool {
	if bodyTooLarge {
		return false
	}
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	default:
		if !wroteHeaders {
			return true
		}
		return p.cfg.Proxy.AllowPostBodyRetry
	}
}

func (p *Proxy) doAttempt(
	inReq *http.Request,
	target health.TargetStats,
	bufferedBody []byte,
	bodyTooLarge bool,
	dialTimeout time.Duration,
) (*http.Response, bool, time.Duration, error) {
	var wroteHeaders atomic.Bool

	trace := &httptrace.ClientTrace{
		WroteHeaders: func() {
			wroteHeaders.Store(true)
		},
	}

	reqCtx := httptrace.WithClientTrace(inReq.Context(), trace)
	reqCtx = context.WithValue(reqCtx, dialTimeoutCtxKey{}, dialTimeout)

	targetURL := *inReq.URL
	if target.Kind == health.KindFallback {
		targetURL.Scheme = target.Scheme
		targetURL.Host = target.Addr
	} else {
		targetURL.Scheme = p.cfg.Upstream.Scheme
		targetURL.Host = p.cfg.Upstream.Address()
	}

	var bodyReader io.Reader
	if bodyTooLarge {
		bodyReader = inReq.Body
	} else if len(bufferedBody) > 0 {
		bodyReader = bytes.NewReader(bufferedBody)
	}

	outReq, err := http.NewRequestWithContext(reqCtx, inReq.Method, targetURL.String(), bodyReader)
	if err != nil {
		return nil, false, 0, err
	}

	if !bodyTooLarge && bufferedBody != nil {
		outReq.ContentLength = int64(len(bufferedBody))
	} else if bodyTooLarge {
		outReq.ContentLength = inReq.ContentLength
	}

	// Preserve all custom, auth (Authorization, Cookie, X-API-Key, X-*), and content headers.
	copyRequestHeaders(outReq.Header, inReq.Header, p.cfg.Proxy.ShouldPreserveAuthHeaders())
	appendForwardHeaders(outReq.Header, inReq)

	// Set Host header:
	// - Tier 2 CDN fallbacks MUST receive their own domain as Host (and SNI) so Cloudflare/Arvan accept it,
	//   optionally forwarding the incoming Host via X-Forwarded-Host.
	// - Tier 1 / Tier 3 follow upstream.preserve_host.
	if target.Kind == health.KindFallback {
		outReq.Host = target.Host
		if target.ForwardOriginalHost && inReq.Host != "" && outReq.Header.Get("X-Forwarded-Host") == "" {
			outReq.Header.Set("X-Forwarded-Host", inReq.Host)
		}
	} else if p.cfg.Upstream.ShouldPreserveHost() && inReq.Host != "" {
		outReq.Host = inReq.Host
	} else {
		outReq.Host = p.cfg.Upstream.Host
	}

	tr := p.getTransport(target)

	start := time.Now()
	resp, err := tr.RoundTrip(outReq)
	ttfb := time.Since(start)
	if err != nil {
		return nil, wroteHeaders.Load(), ttfb, err
	}
	return resp, true, ttfb, nil
}

func (p *Proxy) getTransport(target health.TargetStats) *http.Transport {
	serverName := p.cfg.Upstream.Host
	insecure := p.cfg.Upstream.InsecureSkipVerify
	if target.Kind == health.KindFallback {
		serverName = target.Host
		insecure = target.InsecureSkipVerify
	}

	key := fmt.Sprintf("%s|%s|%s|%t", target.Kind, target.Addr, serverName, insecure)

	p.transMu.RLock()
	if tr, ok := p.transports[key]; ok {
		p.transMu.RUnlock()
		return tr
	}
	p.transMu.RUnlock()

	p.transMu.Lock()
	defer p.transMu.Unlock()
	if tr, ok := p.transports[key]; ok {
		return tr
	}

	upstreamAddr := p.cfg.Upstream.Address()
	defaultDial := p.cfg.Proxy.DialTimeout.Duration
	respHdrTimeout := p.cfg.Proxy.ResponseHeaderTimeout.Duration

	tr := &http.Transport{
		TLSClientConfig: &tls.Config{
			ServerName:         serverName,
			InsecureSkipVerify: insecure,
		},
		TLSHandshakeTimeout:   defaultDial,
		ResponseHeaderTimeout: respHdrTimeout,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConnsPerHost:   32,
		ExpectContinueTimeout: 1 * time.Second,
		DisableCompression:    true,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			timeout := defaultDial
			if v, ok := ctx.Value(dialTimeoutCtxKey{}).(time.Duration); ok && v > 0 {
				timeout = v
			}
			dialCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()

			switch target.Kind {
			case health.KindPrimary, health.KindFallback:
				var d net.Dialer
				return d.DialContext(dialCtx, "tcp", target.Addr)
			case health.KindXray:
				return health.DialSOCKS5Context(dialCtx, target.Addr, upstreamAddr)
			default:
				return nil, fmt.Errorf("unsupported target kind %q", target.Kind)
			}
		},
	}

	p.transports[key] = tr
	return tr
}

func (p *Proxy) writeResponseAndMaybeCache(w http.ResponseWriter, r *http.Request, resp *http.Response) {
	defer resp.Body.Close()

	copyHeaders(w.Header(), resp.Header)

	var reader io.Reader = resp.Body
	if idle := p.cfg.Proxy.IdleBodyTimeout.Duration; idle > 0 {
		reader = &idleTimeoutReader{
			rc:      resp.Body,
			timeout: idle,
		}
	}

	// Only buffer/tee into emergency cache when strictly eligible as a subscription GET 200 OK.
	if p.cache != nil && p.cache.IsEligible(r, resp.StatusCode, resp.Header) {
		var buf bytes.Buffer
		w.WriteHeader(resp.StatusCode)
		tee := io.TeeReader(reader, &limitedWriter{buf: &buf, max: cache.MaxEntryBodyBytes + 1})
		_, copyErr := io.Copy(w, tee)
		if copyErr == nil && buf.Len() > 0 && buf.Len() <= cache.MaxEntryBodyBytes {
			p.cache.Store(r, resp.StatusCode, resp.Header, buf.Bytes())
		}
		return
	}

	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, reader)
}

type limitedWriter struct {
	buf *bytes.Buffer
	max int
}

func (lw *limitedWriter) Write(p []byte) (int, error) {
	if lw.buf.Len() < lw.max {
		remain := lw.max - lw.buf.Len()
		if len(p) <= remain {
			lw.buf.Write(p)
		} else {
			lw.buf.Write(p[:remain])
		}
	}
	return len(p), nil
}

type idleTimeoutReader struct {
	rc      io.ReadCloser
	timeout time.Duration
}

func (r *idleTimeoutReader) Read(p []byte) (int, error) {
	timer := time.AfterFunc(r.timeout, func() {
		_ = r.rc.Close()
	})
	n, err := r.rc.Read(p)
	if !timer.Stop() && err == nil {
		return n, errors.New("upstream body read idle timeout")
	}
	return n, err
}

func isRetryableStatus(code int) bool {
	return code == http.StatusBadGateway || code == http.StatusServiceUnavailable || code == http.StatusGatewayTimeout
}

var hopByHopHeaders = map[string]struct{}{
	"connection":          {},
	"keep-alive":          {},
	"proxy-authenticate":  {},
	"proxy-authorization": {},
	"te":                  {},
	"trailers":            {},
	"transfer-encoding":   {},
	"upgrade":             {},
}

func copyRequestHeaders(dst, src http.Header, preserveAuth bool) {
	connTokens := parseConnectionTokens(src.Values("Connection"))
	for k, vals := range src {
		lower := strings.ToLower(k)
		if _, hop := hopByHopHeaders[lower]; hop {
			continue
		}
		if _, extraHop := connTokens[lower]; extraHop {
			continue
		}
		if !preserveAuth && (lower == "authorization" || lower == "cookie") {
			continue
		}
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}

func copyHeaders(dst, src http.Header) {
	connTokens := parseConnectionTokens(src.Values("Connection"))
	for k, vals := range src {
		lower := strings.ToLower(k)
		if _, hop := hopByHopHeaders[lower]; hop {
			continue
		}
		if _, extraHop := connTokens[lower]; extraHop {
			continue
		}
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}

func parseConnectionTokens(vals []string) map[string]struct{} {
	if len(vals) == 0 {
		return nil
	}
	out := make(map[string]struct{})
	for _, v := range vals {
		for _, tok := range strings.Split(v, ",") {
			tok = strings.ToLower(strings.TrimSpace(tok))
			if tok != "" {
				out[tok] = struct{}{}
			}
		}
	}
	return out
}

func appendForwardHeaders(dst http.Header, r *http.Request) {
	clientIP, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		clientIP = r.RemoteAddr
	}
	if clientIP != "" {
		if prior := dst.Get("X-Forwarded-For"); prior != "" {
			dst.Set("X-Forwarded-For", prior+", "+clientIP)
		} else {
			dst.Set("X-Forwarded-For", clientIP)
		}
		if dst.Get("X-Real-IP") == "" {
			dst.Set("X-Real-IP", clientIP)
		}
	}
	if dst.Get("X-Forwarded-Proto") == "" {
		if r.TLS != nil {
			dst.Set("X-Forwarded-Proto", "https")
		} else {
			dst.Set("X-Forwarded-Proto", "http")
		}
	}
}
