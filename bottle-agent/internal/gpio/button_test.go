package gpio

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// fakeInputLine lets tests drive simulated button presses/releases. ready
// is closed once WatchEdges has registered fn, so tests don't race the
// goroutine running Run.
type fakeInputLine struct {
	ready chan struct{}
	fn    func(active bool)
}

func newFakeInputLine() *fakeInputLine {
	return &fakeInputLine{ready: make(chan struct{})}
}

func (f *fakeInputLine) WatchEdges(ctx context.Context, fn func(active bool)) error {
	f.fn = fn
	close(f.ready)
	<-ctx.Done()
	return nil
}

func (f *fakeInputLine) press()   { f.fn(true) }
func (f *fakeInputLine) release() { f.fn(false) }

// TestButtonIgnoresDuplicateActiveEdgeAfterFiring is IMPORTANT finding 3:
// the design spec (docs/superpowers/specs/2026-08-17-gpio-power-button-gps-led-design.md)
// says further edges are ignored until the line goes inactive again. The
// buggy version reset `fired = false` on every ACTIVE edge, so a duplicate
// rising edge arriving after onHeld already fired re-armed a second timer
// and fired onHeld a second time for the same, still-held press.
func TestButtonIgnoresDuplicateActiveEdgeAfterFiring(t *testing.T) {
	line := newFakeInputLine()
	var fired int32
	b := NewButton(line, 15*time.Millisecond, func() { atomic.AddInt32(&fired, 1) })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go b.Run(ctx)
	<-line.ready

	line.press()
	time.Sleep(30 * time.Millisecond) // let the hold timer fire once

	line.press() // duplicate active edge; the line never went inactive
	time.Sleep(30 * time.Millisecond)

	if got := atomic.LoadInt32(&fired); got != 1 {
		t.Fatalf("expected onHeld to fire exactly once for one continuous hold despite a duplicate active edge, got %d", got)
	}
}

// TestButtonReleaseRacingTimerFireDoesNotFireOnHeld is IMPORTANT finding 2:
// if the release edge takes the button's mutex at the exact moment the hold
// timer's callback has already started running (and is blocked acquiring
// the same mutex), the original code let the callback proceed anyway,
// running the shutdown action after the operator had, in fact, already let
// go.
//
// This forces that exact interleaving deterministically via Button's real
// afterFunc seam (the same one production uses to arm every hold timer,
// just pointed at time.AfterFunc by default) rather than relying on
// real-time races. The fake below wraps the real callback Run hands it —
// the actual mu.Lock/held-check/onHeld logic under test is entirely
// production code, unmodified — with a pause that lets the test land the
// release edge first. Only the "when do we invoke the real callback" is
// test-controlled; nothing about the mutex/held logic is faked.
func TestButtonReleaseRacingTimerFireDoesNotFireOnHeld(t *testing.T) {
	line := newFakeInputLine()
	var fired int32
	b := NewButton(line, time.Millisecond, func() { atomic.AddInt32(&fired, 1) })

	started := make(chan struct{})
	proceed := make(chan struct{})
	b.afterFunc = func(d time.Duration, f func()) *time.Timer {
		return time.AfterFunc(d, func() {
			close(started) // the timer has genuinely fired
			<-proceed      // held back until the test says go
			f()            // now run the real (unmodified) Run callback
		})
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go b.Run(ctx)
	<-line.ready

	line.press()
	<-started // the hold timer has fired and is blocked before taking the lock

	line.release() // must win the race: acquires the lock first, uncontended
	close(proceed) // now let the timer's real callback proceed and take the lock

	time.Sleep(20 * time.Millisecond)

	if got := atomic.LoadInt32(&fired); got != 0 {
		t.Fatalf("expected onHeld NOT to fire when release wins the race with the timer callback taking the lock, got %d", got)
	}
}

// TestButtonStopsArmedTimerOnContextCancellation is MINOR finding 10: an
// armed-but-not-yet-fired timer must be stopped when WatchEdges returns
// because ctx was cancelled, so a press in the last moments before a
// service stop cannot fire onHeld (e.g. systemctl poweroff) inside an
// already-dying process.
func TestButtonStopsArmedTimerOnContextCancellation(t *testing.T) {
	line := newFakeInputLine()
	var fired int32
	b := NewButton(line, 20*time.Millisecond, func() { atomic.AddInt32(&fired, 1) })

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		b.Run(ctx)
		close(done)
	}()
	<-line.ready

	line.press()
	time.Sleep(5 * time.Millisecond) // well before the 20ms hold elapses
	cancel()
	<-done

	time.Sleep(40 * time.Millisecond) // past when the hold would have fired

	if got := atomic.LoadInt32(&fired); got != 0 {
		t.Fatalf("expected onHeld not to fire after ctx cancellation stopped the pending timer, got %d", got)
	}
}

func TestButtonFiresAfterHeldPastDuration(t *testing.T) {
	line := newFakeInputLine()
	var fired int32
	b := NewButton(line, 30*time.Millisecond, func() { atomic.AddInt32(&fired, 1) })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go b.Run(ctx)
	<-line.ready

	line.press()
	time.Sleep(60 * time.Millisecond)

	if got := atomic.LoadInt32(&fired); got != 1 {
		t.Fatalf("expected onHeld to fire once, got %d", got)
	}
}

// TestButtonDoesNotFireOnShortPress presses and releases back-to-back, with
// no sleep in between, so the release always lands well under the hold
// duration regardless of scheduler timing. The previous version slept 10ms
// against a 50ms hold; a 40ms scheduler stall on a loaded machine would let
// the timer fire before the release arrived, making the test flaky.
func TestButtonDoesNotFireOnShortPress(t *testing.T) {
	line := newFakeInputLine()
	var fired int32
	b := NewButton(line, 50*time.Millisecond, func() { atomic.AddInt32(&fired, 1) })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go b.Run(ctx)
	<-line.ready

	line.press()
	line.release()
	time.Sleep(80 * time.Millisecond)

	if got := atomic.LoadInt32(&fired); got != 0 {
		t.Fatalf("expected onHeld not to fire on short press, got %d", got)
	}
}

func TestButtonFiresAgainAfterReleaseAndReHold(t *testing.T) {
	line := newFakeInputLine()
	var fired int32
	b := NewButton(line, 20*time.Millisecond, func() { atomic.AddInt32(&fired, 1) })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go b.Run(ctx)
	<-line.ready

	line.press()
	time.Sleep(40 * time.Millisecond)
	line.release()
	time.Sleep(10 * time.Millisecond)
	line.press()
	time.Sleep(40 * time.Millisecond)

	if got := atomic.LoadInt32(&fired); got != 2 {
		t.Fatalf("expected onHeld to fire twice, got %d", got)
	}
}
