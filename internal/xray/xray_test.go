package xray

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sub-ha/sub-ha/internal/config"
	"github.com/sub-ha/sub-ha/internal/parser"
)

type fakeProcess struct {
	mu         sync.Mutex
	terminated bool
	killed     bool
	done       chan error
}

func newFakeProcess() *fakeProcess {
	return &fakeProcess{done: make(chan error, 1)}
}

func (f *fakeProcess) Wait() error {
	return <-f.done
}

func (f *fakeProcess) Terminate() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.terminated && !f.killed {
		f.terminated = true
		f.done <- nil
		close(f.done)
	}
	return nil
}

func (f *fakeProcess) Kill() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.terminated && !f.killed {
		f.killed = true
		f.done <- errors.New("killed")
		close(f.done)
	}
	return nil
}

func (f *fakeProcess) wasTerminated() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.terminated
}

type fakeLauncher struct {
	mu        sync.Mutex
	started   []*fakeProcess
	failNext  bool
	startHook func(configPath string) error
}

func (l *fakeLauncher) Start(binary, configPath string) (Process, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.failNext {
		l.failNext = false
		return nil, errors.New("simulated xray launch failure")
	}
	if l.startHook != nil {
		if err := l.startHook(configPath); err != nil {
			return nil, err
		}
	}
	p := newFakeProcess()
	l.started = append(l.started, p)
	return p, nil
}

func TestGenerateConfigMapping(t *testing.T) {
	nodes, errs := parser.ParseReader(strings.NewReader(strings.Join([]string{
		"trojan://pass1@203.0.113.1:443#Node-A",
		"trojan://pass2@203.0.113.2:443#Node-B",
	}, "\n")))
	if len(errs) != 0 || len(nodes) != 2 {
		t.Fatalf("unexpected parse result: nodes=%d errs=%d", len(nodes), len(errs))
	}

	gen, err := GenerateConfig(nodes, 20001)
	if err != nil {
		t.Fatalf("GenerateConfig failed: %v", err)
	}
	if len(gen.Nodes) != 2 {
		t.Fatalf("expected 2 pool nodes, got %d", len(gen.Nodes))
	}
	if gen.Nodes[0].SocksAddr != "127.0.0.1:20001" || gen.Nodes[1].SocksAddr != "127.0.0.1:20002" {
		t.Errorf("unexpected socks addrs: %+v", gen.Nodes)
	}

	var parsed map[string]any
	if err := json.Unmarshal(gen.JSON, &parsed); err != nil {
		t.Fatalf("generated config is not valid JSON: %v", err)
	}
	inbounds := parsed["inbounds"].([]any)
	outbounds := parsed["outbounds"].([]any)
	routing := parsed["routing"].(map[string]any)
	rules := routing["rules"].([]any)

	if len(inbounds) != 2 || len(rules) != 2 || len(outbounds) != 4 {
		t.Fatalf("unexpected config counts: inbounds=%d rules=%d outbounds=%d", len(inbounds), len(rules), len(outbounds))
	}
}

func TestBlueGreenSwapAndRollback(t *testing.T) {
	tmpDir := t.TempDir()
	configsPath := filepath.Join(tmpDir, "configs.txt")
	genPath := filepath.Join(tmpDir, "xray-config.json")

	if err := os.WriteFile(configsPath, []byte("trojan://p1@203.0.113.1:443#A\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	watchOff := false
	cfg := config.XrayPoolConfig{
		Enabled:            true,
		XrayBinary:         "/usr/local/bin/xray",
		ConfigsFile:        configsPath,
		GeneratedConfig:    genPath,
		BaseSocksPort:      20001,
		SecondarySocksPort: 21001,
		WatchReload:        &watchOff,
		DrainTimeout:       config.Duration{Duration: 20 * time.Millisecond},
	}

	launcher := &fakeLauncher{}
	var swapCount atomic.Int32

	mgr := NewManager(
		cfg,
		WithLauncher(launcher),
		WithPortProbe(func(ctx context.Context, addr string) error { return nil }),
		WithOnSwap(func(s Snapshot) { swapCount.Add(1) }),
		WithLogger(log.New(io.Discard, "", 0)),
	)
	defer mgr.Stop()

	ctx := context.Background()

	// 1. Initial start -> SlotBlue on 20001
	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	snap1 := mgr.Snapshot()
	if snap1.Slot != SlotBlue || snap1.BasePort != 20001 || len(snap1.Nodes) != 1 {
		t.Fatalf("unexpected initial snapshot: %+v", snap1)
	}
	firstProc := launcher.started[0]

	// 2. Update configs.txt and reload -> SlotGreen on 21001, old blue process drained
	if err := os.WriteFile(configsPath, []byte("trojan://p1@203.0.113.1:443#A\ntrojan://p2@203.0.113.2:443#B\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Reload(ctx); err != nil {
		t.Fatalf("Reload to green failed: %v", err)
	}
	snap2 := mgr.Snapshot()
	if snap2.Slot != SlotGreen || snap2.BasePort != 21001 || len(snap2.Nodes) != 2 {
		t.Fatalf("unexpected green snapshot: %+v", snap2)
	}

	// Wait briefly for graceful drain of firstProc
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) && !firstProc.wasTerminated() {
		time.Sleep(10 * time.Millisecond)
	}
	if !firstProc.wasTerminated() {
		t.Errorf("expected old blue process to be gracefully terminated after drain")
	}

	// 3. Simulate failed reload -> active green slot must remain intact
	launcher.failNext = true
	if err := mgr.Reload(ctx); err == nil {
		t.Fatalf("expected error on simulated launch failure")
	}
	snap3 := mgr.Snapshot()
	if snap3.Slot != SlotGreen || snap3.BasePort != 21001 || len(snap3.Nodes) != 2 {
		t.Fatalf("active green slot should be preserved on failed reload, got: %+v", snap3)
	}
	if swapCount.Load() != 2 {
		t.Errorf("expected 2 successful swaps, got %d", swapCount.Load())
	}
}

func TestFSNotifyAutoReload(t *testing.T) {
	tmpDir := t.TempDir()
	configsPath := filepath.Join(tmpDir, "configs.txt")
	genPath := filepath.Join(tmpDir, "xray-config.json")

	if err := os.WriteFile(configsPath, []byte("trojan://p1@203.0.113.1:443#Initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	watchOn := true
	cfg := config.XrayPoolConfig{
		Enabled:            true,
		XrayBinary:         "/usr/local/bin/xray",
		ConfigsFile:        configsPath,
		GeneratedConfig:    genPath,
		BaseSocksPort:      20001,
		SecondarySocksPort: 21001,
		WatchReload:        &watchOn,
		DrainTimeout:       config.Duration{Duration: 10 * time.Millisecond},
	}

	swappedCh := make(chan Snapshot, 4)
	mgr := NewManager(
		cfg,
		WithLauncher(&fakeLauncher{}),
		WithPortProbe(func(ctx context.Context, addr string) error { return nil }),
		WithDebounce(50*time.Millisecond),
		WithOnSwap(func(s Snapshot) { swappedCh <- s }),
		WithLogger(log.New(io.Discard, "", 0)),
	)
	defer mgr.Stop()

	if err := mgr.Start(context.Background()); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	<-swappedCh // consume initial blue swap

	// Edit configs.txt and verify fsnotify triggers automatic blue -> green reload
	if err := os.WriteFile(configsPath, []byte("trojan://p1@203.0.113.1:443#Initial\ntrojan://p2@203.0.113.2:443#Added\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	select {
	case snap := <-swappedCh:
		if snap.Slot != SlotGreen || len(snap.Nodes) != 2 {
			t.Fatalf("expected auto-reload to SlotGreen with 2 nodes, got: %+v", snap)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for fsnotify hot-reload")
	}
}
