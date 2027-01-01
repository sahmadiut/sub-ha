package health

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"sync"
	"time"

	"github.com/sub-ha/sub-ha/internal/config"
	"github.com/sub-ha/sub-ha/internal/xray"
)

type targetState struct {
	target ProbeTarget
	stats  TargetStats
}

// Engine tracks health, EWMA latency, and exponential cooldowns for Tier 1
// primary tunnels, Tier 2 direct HTTPS/CDN fallback upstreams, and Tier 3 Xray outbounds.
type Engine struct {
	healthCfg config.HealthConfig
	prober    ProbeFunc
	gotunnel  *GotunnelDriver
	now       func() time.Time
	logger    *log.Logger

	mu        sync.RWMutex
	primaries []*targetState
	fallbacks []*targetState
	xrays     []*targetState
	byID      map[string]*targetState

	stopCh   chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
}

// Option customizes an Engine instance.
type Option func(*Engine)

// WithProber overrides the HTTP TTFB probe function (useful for unit tests).
func WithProber(fn ProbeFunc) Option {
	return func(e *Engine) { e.prober = fn }
}

// WithGotunnelDriver overrides the optional gotunnel Unix socket driver.
func WithGotunnelDriver(d *GotunnelDriver) Option {
	return func(e *Engine) { e.gotunnel = d }
}

// WithClock overrides the clock source for deterministic cooldown testing.
func WithClock(fn func() time.Time) Option {
	return func(e *Engine) { e.now = fn }
}

// WithLogger sets a custom logger.
func WithLogger(l *log.Logger) Option {
	return func(e *Engine) { e.logger = l }
}

// NewEngine initializes a health Engine with Tier 1 primary tunnels and Tier 2 fallback upstreams from cfg.
func NewEngine(cfg *config.Config, opts ...Option) *Engine {
	httpProber := NewHTTPProber(cfg.Upstream)
	e := &Engine{
		healthCfg: cfg.Health,
		prober:    httpProber.Probe,
		gotunnel:  NewGotunnelDriver(),
		now:       time.Now,
		logger:    log.Default(),
		byID:      make(map[string]*targetState),
		stopCh:    make(chan struct{}),
	}
	for _, opt := range opts {
		opt(e)
	}

	for _, t := range cfg.SortedPrimaryTunnels() {
		pt := ProbeTarget{
			ID:          t.Name,
			Name:        t.Name,
			Kind:        KindPrimary,
			Protocol:    "tunnel",
			Addr:        t.Addr,
			Priority:    t.Priority,
			Driver:      t.Driver,
			AdminSocket: t.AdminSocket,
		}
		st := &targetState{
			target: pt,
			stats: TargetStats{
				ID:       pt.ID,
				Name:     pt.Name,
				Kind:     KindPrimary,
				Protocol: pt.Protocol,
				Addr:     pt.Addr,
				Priority: pt.Priority,
				Driver:   pt.Driver,
				Status:   StatusUnknown,
			},
		}
		e.primaries = append(e.primaries, st)
		e.byID[pt.ID] = st
	}

	for _, f := range cfg.FallbackUpstreams {
		scheme, host, addr, err := f.ParsedEndpoint()
		if err != nil {
			e.logger.Printf("skipping invalid fallback upstream %q: %v", f.Name, err)
			continue
		}
		pt := ProbeTarget{
			ID:                  f.Name,
			Name:                f.Name,
			Kind:                KindFallback,
			Protocol:            scheme,
			Addr:                addr,
			Scheme:              scheme,
			Host:                host,
			HealthPath:          f.HealthPath,
			InsecureSkipVerify:  f.InsecureSkipVerify,
			ForwardOriginalHost: f.ShouldForwardOriginalHost(),
		}
		st := &targetState{
			target: pt,
			stats: TargetStats{
				ID:                  pt.ID,
				Name:                pt.Name,
				Kind:                KindFallback,
				Protocol:            pt.Protocol,
				Addr:                pt.Addr,
				Scheme:              pt.Scheme,
				Host:                pt.Host,
				InsecureSkipVerify:  pt.InsecureSkipVerify,
				ForwardOriginalHost: pt.ForwardOriginalHost,
				Status:              StatusUnknown,
			},
		}
		e.fallbacks = append(e.fallbacks, st)
		e.byID[pt.ID] = st
	}

	return e
}

// UpdateXrayPool replaces the tracked Tier 3 Xray nodes (called on startup and
// after every blue/green swap in internal/xray.Manager).
func (e *Engine) UpdateXrayPool(nodes []xray.PoolNode) {
	e.mu.Lock()
	for _, old := range e.xrays {
		delete(e.byID, old.target.ID)
	}

	next := make([]*targetState, 0, len(nodes))
	for _, n := range nodes {
		pt := ProbeTarget{
			ID:       n.Tag,
			Name:     n.Name,
			Kind:     KindXray,
			Protocol: n.Protocol,
			Addr:     n.SocksAddr,
		}
		st := &targetState{
			target: pt,
			stats: TargetStats{
				ID:       pt.ID,
				Name:     pt.Name,
				Kind:     KindXray,
				Protocol: pt.Protocol,
				Addr:     pt.Addr,
				Status:   StatusUnknown,
			},
		}
		next = append(next, st)
		e.byID[pt.ID] = st
	}
	e.xrays = next
	e.mu.Unlock()
}

// Start runs an immediate probe pass and starts the periodic background prober loop.
func (e *Engine) Start(ctx context.Context) {
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		e.ProbeNow(ctx)

		ticker := time.NewTicker(e.healthCfg.Interval.Duration)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-e.stopCh:
				return
			case <-ticker.C:
				e.ProbeNow(ctx)
			}
		}
	}()
}

// Stop halts the background prober loop and waits for in-flight probes to finish.
func (e *Engine) Stop() {
	e.stopOnce.Do(func() {
		close(e.stopCh)
	})
	e.wg.Wait()
}

// ProbeNow probes all primary tunnels, fallback CDN upstreams, and Xray outbounds with bounded concurrency.
func (e *Engine) ProbeNow(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	targets := e.snapshotTargets()
	if len(targets) == 0 {
		return
	}

	conc := e.healthCfg.Concurrency
	if conc < 1 {
		conc = 1
	}
	sem := make(chan struct{}, conc)
	var wg sync.WaitGroup

	for _, t := range targets {
		select {
		case <-ctx.Done():
			wg.Wait()
			return
		case sem <- struct{}{}:
		}

		wg.Add(1)
		go func(target ProbeTarget) {
			defer wg.Done()
			defer func() { <-sem }()
			e.probeOne(ctx, target)
		}(t)
	}
	wg.Wait()
}

func (e *Engine) probeOne(ctx context.Context, target ProbeTarget) {
	if ctx.Err() != nil {
		return
	}

	// Optional sub-millisecond gotunnel Unix socket telemetry check.
	if target.Kind == KindPrimary && target.Driver == config.DriverGotunnel && target.AdminSocket != "" && e.gotunnel != nil {
		st, err := e.gotunnel.Check(ctx, target.AdminSocket)
		if err == nil {
			e.recordGotunnelTelemetry(target.ID, st)
			if st.IsDown() {
				e.RecordFailure(target.ID, fmt.Errorf("gotunnel socket reports state=%s healthy=%d", st.State, st.Pool.Healthy))
				return
			}
		}
	}

	probeCtx, cancel := context.WithTimeout(ctx, e.healthCfg.Timeout.Duration)
	defer cancel()

	ttfb, err := e.prober(probeCtx, target)
	if err != nil {
		// Never blame a target when the parent probe context was canceled (e.g. during shutdown).
		if ctx.Err() != nil {
			return
		}
		e.RecordFailure(target.ID, err)
		return
	}
	e.RecordSuccess(target.ID, ttfb)
}

func (e *Engine) recordGotunnelTelemetry(id string, st GotunnelStatus) {
	e.mu.Lock()
	defer e.mu.Unlock()
	ts, ok := e.byID[id]
	if !ok {
		return
	}
	h := st.Pool.Healthy
	ts.stats.GotunnelState = st.State
	ts.stats.GotunnelHealthy = &h
}

// RecordSuccess updates EWMA latency, clears consecutive failures/cooldown, and marks target healthy.
func (e *Engine) RecordSuccess(id string, latency time.Duration) {
	now := e.now()
	ms := float64(latency.Microseconds()) / 1000.0
	alpha := e.healthCfg.EWMAAlpha
	if alpha <= 0 || alpha > 1 {
		alpha = 0.3
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	ts, ok := e.byID[id]
	if !ok {
		return
	}

	if ts.stats.SuccessCount == 0 || ts.stats.EWMALatencyMS == 0 {
		ts.stats.EWMALatencyMS = ms
	} else {
		ts.stats.EWMALatencyMS = alpha*ms + (1-alpha)*ts.stats.EWMALatencyMS
	}
	ts.stats.LastLatencyMS = ms
	ts.stats.LastChecked = now
	ts.stats.LastError = ""
	ts.stats.ConsecutiveFails = 0
	ts.stats.CooldownUntil = time.Time{}
	ts.stats.SuccessCount++
	ts.stats.Status = StatusHealthy
}

// RecordFailure increments failure counters and places the target into exponential cooldown.
// Client-side cancellations (context.Canceled) are explicitly ignored so disconnecting clients
// never penalize healthy upstreams.
func (e *Engine) RecordFailure(id string, err error) {
	if errors.Is(err, context.Canceled) {
		return
	}

	now := e.now()

	e.mu.Lock()
	defer e.mu.Unlock()
	ts, ok := e.byID[id]
	if !ok {
		return
	}

	ts.stats.ConsecutiveFails++
	ts.stats.FailCount++
	ts.stats.LastChecked = now
	if err != nil {
		ts.stats.LastError = err.Error()
	}

	cooldown := e.calcCooldown(ts.stats.ConsecutiveFails)
	ts.stats.CooldownUntil = now.Add(cooldown)
	ts.stats.Status = StatusCooldown
}

func (e *Engine) calcCooldown(consecutiveFails int) time.Duration {
	base := e.healthCfg.CooldownBase.Duration
	maxCD := e.healthCfg.CooldownMax.Duration
	if base <= 0 {
		base = 60 * time.Second
	}
	if maxCD < base {
		maxCD = base
	}

	cd := base
	for i := 1; i < consecutiveFails && cd < maxCD; i++ {
		cd *= 2
		if cd > maxCD {
			cd = maxCD
			break
		}
	}
	return cd
}

// HealthyPrimaries returns Tier 1 primary tunnels eligible for live requests in
// priority order, skipping any in active cooldown or reported DOWN via gotunnel's socket.
func (e *Engine) HealthyPrimaries(ctx context.Context) []TargetStats {
	now := e.now()

	e.mu.RLock()
	candidates := make([]targetState, 0, len(e.primaries))
	for _, ts := range e.primaries {
		if ts.stats.Status == StatusCooldown && now.Before(ts.stats.CooldownUntil) {
			continue
		}
		candidates = append(candidates, *ts)
	}
	e.mu.RUnlock()

	out := make([]TargetStats, 0, len(candidates))
	for _, c := range candidates {
		if c.target.Driver == config.DriverGotunnel && c.target.AdminSocket != "" && e.gotunnel != nil {
			if st, err := e.gotunnel.Check(ctx, c.target.AdminSocket); err == nil {
				e.recordGotunnelTelemetry(c.target.ID, st)
				if st.IsDown() {
					e.RecordFailure(c.target.ID, fmt.Errorf("gotunnel fast-check: state=%s healthy=%d", st.State, st.Pool.Healthy))
					continue
				}
			}
		}
		out = append(out, c.stats)
	}
	return out
}

// RankedFallbackUpstreams returns Tier 2 direct HTTPS/CDN fallback upstreams not in
// active cooldown, ranked by ascending EWMA latency (healthy first, then unprobed).
func (e *Engine) RankedFallbackUpstreams() []TargetStats {
	return e.rankedSlice(e.fallbacks)
}

// RankedXrayNodes returns Tier 3 Xray outbounds not in active cooldown, ranked
// by ascending EWMA latency (healthy nodes first, then unprobed StatusUnknown nodes).
func (e *Engine) RankedXrayNodes() []TargetStats {
	return e.rankedSlice(e.xrays)
}

func (e *Engine) rankedSlice(list []*targetState) []TargetStats {
	now := e.now()

	e.mu.RLock()
	out := make([]TargetStats, 0, len(list))
	for _, ts := range list {
		if ts.stats.Status == StatusCooldown && now.Before(ts.stats.CooldownUntil) {
			continue
		}
		out = append(out, ts.stats)
	}
	e.mu.RUnlock()

	sort.SliceStable(out, func(i, j int) bool {
		iHealthy := out[i].Status == StatusHealthy
		jHealthy := out[j].Status == StatusHealthy
		if iHealthy != jHealthy {
			return iHealthy
		}
		if iHealthy && jHealthy {
			return out[i].EWMALatencyMS < out[j].EWMALatencyMS
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// AllStats returns full immutable snapshots of all Tier 1, Tier 2, and Tier 3 targets for /status observability.
func (e *Engine) AllStats() (primaries []TargetStats, fallbacks []TargetStats, xrays []TargetStats) {
	e.mu.RLock()
	defer e.mu.RUnlock()

	primaries = make([]TargetStats, len(e.primaries))
	for i, ts := range e.primaries {
		primaries[i] = ts.stats
	}
	fallbacks = make([]TargetStats, len(e.fallbacks))
	for i, ts := range e.fallbacks {
		fallbacks[i] = ts.stats
	}
	xrays = make([]TargetStats, len(e.xrays))
	for i, ts := range e.xrays {
		xrays[i] = ts.stats
	}
	return primaries, fallbacks, xrays
}

func (e *Engine) snapshotTargets() []ProbeTarget {
	e.mu.RLock()
	defer e.mu.RUnlock()

	out := make([]ProbeTarget, 0, len(e.primaries)+len(e.fallbacks)+len(e.xrays))
	for _, ts := range e.primaries {
		out = append(out, ts.target)
	}
	for _, ts := range e.fallbacks {
		out = append(out, ts.target)
	}
	for _, ts := range e.xrays {
		out = append(out, ts.target)
	}
	return out
}
