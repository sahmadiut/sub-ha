package xray

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/sub-ha/sub-ha/internal/config"
	"github.com/sub-ha/sub-ha/internal/parser"
)

// Slot identifies which local SOCKS5 port block is currently active.
type Slot string

const (
	SlotNone  Slot = "none"
	SlotBlue  Slot = "blue"
	SlotGreen Slot = "green"
)

// Process abstracts a running Xray subprocess for clean lifecycle management and testing.
type Process interface {
	Wait() error
	Terminate() error
	Kill() error
}

// Launcher starts an Xray subprocess using the given binary and config file path.
type Launcher interface {
	Start(binary, configPath string) (Process, error)
}

// PortProbe verifies that a local SOCKS5 port is accepting connections.
type PortProbe func(ctx context.Context, addr string) error

// Snapshot is an immutable point-in-time view of the active Xray pool.
type Snapshot struct {
	Slot        Slot                `json:"slot"`
	BasePort    int                 `json:"base_port"`
	Nodes       []PoolNode          `json:"nodes"`
	ReloadCount int64               `json:"reload_count"`
	ReloadedAt  time.Time           `json:"reloaded_at"`
	ParseErrors []parser.ParseError `json:"parse_errors,omitempty"`
}

// ExecLauncher is the production Launcher backed by os/exec.
type ExecLauncher struct {
	Stdout io.Writer
	Stderr io.Writer
}

type execProcess struct {
	cmd  *exec.Cmd
	done chan error
}

func (l *ExecLauncher) Start(binary, configPath string) (Process, error) {
	cmd := exec.Command(binary, "run", "-c", configPath)
	if l.Stdout != nil {
		cmd.Stdout = l.Stdout
	}
	if l.Stderr != nil {
		cmd.Stderr = l.Stderr
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start xray (%s): %w", binary, err)
	}

	p := &execProcess{
		cmd:  cmd,
		done: make(chan error, 1),
	}
	go func() {
		p.done <- cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

func (p *execProcess) Wait() error {
	return <-p.done
}

func (p *execProcess) Terminate() error {
	if p.cmd.Process == nil {
		return nil
	}
	err := p.cmd.Process.Signal(syscall.SIGTERM)
	if errors.Is(err, os.ErrProcessDone) {
		return nil
	}
	return err
}

func (p *execProcess) Kill() error {
	if p.cmd.Process == nil {
		return nil
	}
	err := p.cmd.Process.Kill()
	if errors.Is(err, os.ErrProcessDone) {
		return nil
	}
	return err
}

// DefaultPortProbe performs a quick TCP dial to confirm a local SOCKS5 port is bound.
func DefaultPortProbe(ctx context.Context, addr string) error {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	_ = conn.Close()
	return nil
}

// Option customizes a Manager instance (useful for testing and callbacks).
type Option func(*Manager)

// WithLauncher overrides the subprocess launcher.
func WithLauncher(l Launcher) Option {
	return func(m *Manager) { m.launcher = l }
}

// WithPortProbe overrides the SOCKS5 readiness probe.
func WithPortProbe(p PortProbe) Option {
	return func(m *Manager) { m.portProbe = p }
}

// WithReadyTimeout sets how long Reload waits for the candidate Xray process to bind its ports.
func WithReadyTimeout(d time.Duration) Option {
	return func(m *Manager) { m.readyTimeout = d }
}

// WithDebounce sets the fsnotify reload debounce window.
func WithDebounce(d time.Duration) Option {
	return func(m *Manager) { m.debounce = d }
}

// WithOnSwap registers a callback invoked right after a successful blue/green swap.
func WithOnSwap(fn func(Snapshot)) Option {
	return func(m *Manager) { m.onSwap = fn }
}

// WithLogger sets a custom logger.
func WithLogger(l *log.Logger) Option {
	return func(m *Manager) { m.logger = l }
}

// Manager supervises the single-process Xray-core pool with zero-downtime blue/green hot-reloads.
type Manager struct {
	cfg          config.XrayPoolConfig
	launcher     Launcher
	portProbe    PortProbe
	readyTimeout time.Duration
	debounce     time.Duration
	onSwap       func(Snapshot)
	logger       *log.Logger

	reloadMu sync.Mutex

	mu        sync.RWMutex
	snapshot  Snapshot
	active    Process
	draining  map[Process]struct{}
	stopCh    chan struct{}
	stopOnce  sync.Once
	watchDone chan struct{}
}

// NewManager creates a new Xray pool supervisor.
func NewManager(cfg config.XrayPoolConfig, opts ...Option) *Manager {
	m := &Manager{
		cfg:          cfg,
		launcher:     &ExecLauncher{},
		portProbe:    DefaultPortProbe,
		readyTimeout: 5 * time.Second,
		debounce:     300 * time.Millisecond,
		logger:       log.Default(),
		snapshot:     Snapshot{Slot: SlotNone},
		draining:     make(map[Process]struct{}),
		stopCh:       make(chan struct{}),
	}
	for _, opt := range opts {
		opt(m)
	}
	return m
}

// Start performs the initial load of configs.txt and begins watching for live edits if enabled.
func (m *Manager) Start(ctx context.Context) error {
	if !m.cfg.Enabled {
		return nil
	}

	if err := m.Reload(ctx); err != nil {
		// Allow sub-ha to boot with Tier 1 primary tunnels even if configs.txt is initially empty or missing.
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrEmptyPool) {
			m.logger.Printf("xray pool starting empty (%v); waiting for configs.txt updates", err)
		} else {
			return err
		}
	}

	if m.cfg.ShouldWatchReload() {
		if err := m.startWatcher(); err != nil {
			return fmt.Errorf("start configs.txt watcher: %w", err)
		}
	}
	return nil
}

// ErrEmptyPool is returned when configs.txt contains zero valid proxy URIs.
var ErrEmptyPool = errors.New("configs file contains zero valid proxy URIs")

// Reload parses configs.txt, launches a candidate Xray instance on the alternate
// blue/green port block, verifies port readiness, atomically swaps the active pool,
// and gracefully drains the previous instance.
func (m *Manager) Reload(ctx context.Context) error {
	m.reloadMu.Lock()
	defer m.reloadMu.Unlock()

	nodes, parseErrs, err := parser.ParseFile(m.cfg.ConfigsFile)
	if err != nil {
		return err
	}
	if len(nodes) == 0 {
		m.mu.Lock()
		m.snapshot.ParseErrors = parseErrs
		m.mu.Unlock()
		return ErrEmptyPool
	}

	nextSlot, nextPort := m.nextSlotAndPort()
	cfgPath := m.slotConfigPath(nextSlot)

	gen, err := GenerateConfig(nodes, nextPort)
	if err != nil {
		return fmt.Errorf("generate xray config for slot %s: %w", nextSlot, err)
	}
	if err := WriteConfigFile(cfgPath, gen.JSON); err != nil {
		return err
	}

	proc, err := m.launcher.Start(m.cfg.XrayBinary, cfgPath)
	if err != nil {
		return fmt.Errorf("launch candidate xray (%s): %w", nextSlot, err)
	}

	// Monitor candidate exit in parallel so readiness fails fast if Xray crashes immediately.
	exitCh := make(chan error, 1)
	go func() {
		exitCh <- proc.Wait()
	}()

	readyCtx, cancel := context.WithTimeout(ctx, m.readyTimeout)
	defer cancel()

	if err := m.waitForPorts(readyCtx, gen.Nodes, exitCh); err != nil {
		_ = proc.Kill()
		return fmt.Errorf("candidate xray (%s) failed readiness check (keeping active pool): %w", nextSlot, err)
	}

	// Atomically swap active snapshot and process.
	m.mu.Lock()
	oldProc := m.active
	oldSlot := m.snapshot.Slot
	m.active = proc
	m.snapshot = Snapshot{
		Slot:        nextSlot,
		BasePort:    nextPort,
		Nodes:       gen.Nodes,
		ReloadCount: m.snapshot.ReloadCount + 1,
		ReloadedAt:  time.Now().UTC(),
		ParseErrors: parseErrs,
	}
	snapCopy := m.cloneSnapshotLocked()
	if oldProc != nil {
		m.draining[oldProc] = struct{}{}
	}
	m.mu.Unlock()

	m.logger.Printf(
		"xray pool swapped %s -> %s (%d nodes, base_port=%d, parse_errors=%d)",
		oldSlot, nextSlot, len(gen.Nodes), nextPort, len(parseErrs),
	)

	if m.onSwap != nil {
		m.onSwap(snapCopy)
	}

	if oldProc != nil {
		go m.drainProcess(oldProc, oldSlot)
	}

	return nil
}

// Snapshot returns a safe copy of the current active Xray pool state.
func (m *Manager) Snapshot() Snapshot {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cloneSnapshotLocked()
}

func (m *Manager) cloneSnapshotLocked() Snapshot {
	nodes := make([]PoolNode, len(m.snapshot.Nodes))
	copy(nodes, m.snapshot.Nodes)
	errs := make([]parser.ParseError, len(m.snapshot.ParseErrors))
	copy(errs, m.snapshot.ParseErrors)
	return Snapshot{
		Slot:        m.snapshot.Slot,
		BasePort:    m.snapshot.BasePort,
		Nodes:       nodes,
		ReloadCount: m.snapshot.ReloadCount,
		ReloadedAt:  m.snapshot.ReloadedAt,
		ParseErrors: errs,
	}
}

func (m *Manager) nextSlotAndPort() (Slot, int) {
	m.mu.RLock()
	cur := m.snapshot.Slot
	m.mu.RUnlock()

	if cur == SlotBlue {
		return SlotGreen, m.cfg.SecondarySocksPort
	}
	return SlotBlue, m.cfg.BaseSocksPort
}

func (m *Manager) slotConfigPath(slot Slot) string {
	base := m.cfg.GeneratedConfig
	ext := filepath.Ext(base)
	if ext == "" {
		return fmt.Sprintf("%s.%s.json", base, slot)
	}
	prefix := strings.TrimSuffix(base, ext)
	return fmt.Sprintf("%s.%s%s", prefix, slot, ext)
}

func (m *Manager) waitForPorts(ctx context.Context, nodes []PoolNode, exitCh <-chan error) error {
	// Check first and last port in the block to verify all inbounds are bound.
	targets := []string{nodes[0].SocksAddr}
	if len(nodes) > 1 {
		targets = append(targets, nodes[len(nodes)-1].SocksAddr)
	}

	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	for {
		allReady := true
		for _, addr := range targets {
			probeCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
			err := m.portProbe(probeCtx, addr)
			cancel()
			if err != nil {
				allReady = false
				break
			}
		}
		if allReady {
			return nil
		}

		select {
		case exitErr := <-exitCh:
			if exitErr != nil {
				return fmt.Errorf("process exited prematurely: %w", exitErr)
			}
			return errors.New("process exited prematurely with status 0")
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (m *Manager) drainProcess(proc Process, slot Slot) {
	drain := m.cfg.DrainTimeout.Duration
	if drain > 0 {
		timer := time.NewTimer(drain)
		select {
		case <-timer.C:
		case <-m.stopCh:
			timer.Stop()
		}
	}

	_ = proc.Terminate()

	done := make(chan struct{})
	go func() {
		_ = proc.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		m.logger.Printf("xray old slot %s did not exit after SIGTERM; sending SIGKILL", slot)
		_ = proc.Kill()
	}

	m.mu.Lock()
	delete(m.draining, proc)
	m.mu.Unlock()
}

func (m *Manager) startWatcher() error {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}

	absTarget, err := filepath.Abs(m.cfg.ConfigsFile)
	if err != nil {
		_ = watcher.Close()
		return err
	}
	watchDir := filepath.Dir(absTarget)
	targetBase := filepath.Base(absTarget)

	if err := os.MkdirAll(watchDir, 0o755); err != nil {
		_ = watcher.Close()
		return err
	}
	// Watch the parent directory so atomic editor saves (rename/create) are reliably detected.
	if err := watcher.Add(watchDir); err != nil {
		_ = watcher.Close()
		return err
	}

	m.watchDone = make(chan struct{})
	go func() {
		defer close(m.watchDone)
		defer watcher.Close()

		var debounceTimer *time.Timer
		var debounceCh <-chan time.Time

		trigger := func() {
			if debounceTimer == nil {
				debounceTimer = time.NewTimer(m.debounce)
			} else {
				if !debounceTimer.Stop() {
					select {
					case <-debounceTimer.C:
					default:
					}
				}
				debounceTimer.Reset(m.debounce)
			}
			debounceCh = debounceTimer.C
		}

		for {
			select {
			case <-m.stopCh:
				if debounceTimer != nil {
					debounceTimer.Stop()
				}
				return

			case ev, ok := <-watcher.Events:
				if !ok {
					return
				}
				if filepath.Base(ev.Name) != targetBase {
					continue
				}
				if ev.Has(fsnotify.Write) || ev.Has(fsnotify.Create) || ev.Has(fsnotify.Rename) {
					trigger()
				}

			case err, ok := <-watcher.Errors:
				if !ok {
					return
				}
				m.logger.Printf("configs.txt watcher error: %v", err)

			case <-debounceCh:
				debounceCh = nil
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				if err := m.Reload(ctx); err != nil {
					m.logger.Printf("configs.txt hot-reload failed: %v", err)
				}
				cancel()
			}
		}
	}()

	return nil
}

// Stop halts the fsnotify watcher and terminates all managed Xray processes.
func (m *Manager) Stop() error {
	m.stopOnce.Do(func() {
		close(m.stopCh)
	})

	if m.watchDone != nil {
		<-m.watchDone
	}

	m.mu.Lock()
	procs := make([]Process, 0, len(m.draining)+1)
	if m.active != nil {
		procs = append(procs, m.active)
		m.active = nil
	}
	for p := range m.draining {
		procs = append(procs, p)
	}
	m.draining = make(map[Process]struct{})
	m.mu.Unlock()

	for _, p := range procs {
		_ = p.Terminate()
	}
	return nil
}
