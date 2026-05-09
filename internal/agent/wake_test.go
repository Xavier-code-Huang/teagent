package agent

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

type stubAgent struct {
	name  string
	role  string
	calls int32
}

func (s *stubAgent) Name() string { return s.name }
func (s *stubAgent) Role() string { return s.role }
func (s *stubAgent) Tick(_ context.Context) error {
	atomic.AddInt32(&s.calls, 1)
	return nil
}

// TestLoop_WakeTriggersImmediateTick verifies that sending on the wake channel
// drives a tick well before the safety-net interval would.
func TestLoop_WakeTriggersImmediateTick(t *testing.T) {
	a := &stubAgent{name: "test", role: "dev"}
	wake := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir := t.TempDir()
	done := make(chan struct{})
	// Use a 5s interval (jitter ~500ms) so the test exercises the wake path
	// without waiting for the safety-net ticker to fire.
	go func() {
		Loop(ctx, a, 5*time.Second, time.Minute, dir, wake, nil)
		close(done)
	}()

	// Wait for the initial (post-jitter) tick.
	deadline := time.Now().Add(2 * time.Second)
	for atomic.LoadInt32(&a.calls) < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := atomic.LoadInt32(&a.calls); got < 1 {
		t.Fatalf("initial tick never fired: calls=%d", got)
	}

	before := atomic.LoadInt32(&a.calls)
	wake <- struct{}{}
	deadline = time.Now().Add(time.Second)
	for atomic.LoadInt32(&a.calls) <= before && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := atomic.LoadInt32(&a.calls); got <= before {
		t.Fatalf("wake did not trigger tick within 1s: before=%d after=%d", before, got)
	}

	cancel()
	<-done
}

// TestManager_WakeCoalesce verifies that bursts of WakeRole calls collapse
// into at most a few extra ticks (cap-1 channel coalesces).
func TestManager_WakeCoalesce(t *testing.T) {
	wakes := map[string]chan struct{}{"dev-1": make(chan struct{}, 1)}
	m := &Manager{wakes: wakes}
	for i := 0; i < 100; i++ {
		m.Wake("dev-1")
	}
	// Channel should hold exactly one signal.
	select {
	case <-wakes["dev-1"]:
	default:
		t.Fatalf("expected one buffered wake")
	}
	select {
	case <-wakes["dev-1"]:
		t.Fatalf("expected channel empty after one drain")
	default:
	}
}

// TestManager_WakeUnknownNameNoop guarantees that wake for an unknown agent
// is silently dropped (used by the webhook routing fallback).
func TestManager_WakeUnknownNameNoop(t *testing.T) {
	m := &Manager{wakes: map[string]chan struct{}{}}
	m.Wake("nope") // must not panic
}

// TestLoop_NetDownSkipsTick verifies that when the netOK probe reports false,
// Loop does NOT invoke a.Tick at all (no LLM call, no cooldown burn) and
// resumes once the probe flips back to true.
func TestLoop_NetDownSkipsTick(t *testing.T) {
	a := &stubAgent{name: "test", role: "dev"}
	wake := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir := t.TempDir()

	var netUp atomic.Bool // starts false
	netOK := func() bool { return netUp.Load() }

	done := make(chan struct{})
	go func() {
		Loop(ctx, a, 1*time.Second, time.Minute, dir, wake, netOK)
		close(done)
	}()

	// Wait long enough for the initial post-jitter tick to attempt to fire
	// — it should be skipped because netOK=false.
	time.Sleep(500 * time.Millisecond)
	if got := atomic.LoadInt32(&a.calls); got != 0 {
		t.Fatalf("expected 0 ticks while net down, got %d", got)
	}

	// Flip net up; the short retry timer (60s) won't help in a unit test,
	// but a wake will. Verify wake-after-recovery actually runs Tick.
	netUp.Store(true)
	wake <- struct{}{}
	deadline := time.Now().Add(time.Second)
	for atomic.LoadInt32(&a.calls) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := atomic.LoadInt32(&a.calls); got == 0 {
		t.Fatalf("expected tick after netOK→true + wake, got 0")
	}

	cancel()
	<-done
}
