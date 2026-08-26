package gpio

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeInputLine lets tests drive simulated button presses/releases. ready
// is closed once WatchEdges has registered fn, so tests don't race the
// goroutine running Run.
//
// level/levelErr back Level(), independent of the edges delivered through
// fn: tests that need to simulate a late or dropped release edge set level
// directly (via setLevel) without calling release(), so Button observes an
// edge history that still says "active" while Level() reports the line has
// actually gone inactive.
type fakeInputLine struct {
	ready chan struct{}
	fn    func(active bool)

	mu       sync.Mutex
	level    bool
	levelErr error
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

func (f *fakeInputLine) Level() (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.level, f.levelErr
}

func (f *fakeInputLine) setLevel(active bool)  { f.mu.Lock(); f.level = active; f.mu.Unlock() }
func (f *fakeInputLine) setLevelErr(err error) { f.mu.Lock(); f.levelErr = err; f.mu.Unlock() }

// press/release update both the edge state Run observes via fn AND the
// level fakeLevel reports, since on real hardware an edge and the line's
// resulting level are never independent — a real release always changes
// what Level() would read. Tests that need to force the edge and level out
// of sync (the whole point of TestButtonLateReleaseEdgeDoesNotFireOnHeld)
// do so explicitly via setLevel instead of calling release().
func (f *fakeInputLine) press() {
	f.setLevel(true)
	f.fn(true)
}
func (f *fakeInputLine) release() {
	f.setLevel(false)
	f.fn(false)
}

var errLevelUnavailable = errors.New("fake: level unavailable")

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

// TestButtonLateReleaseEdgeDoesNotFireOnHeld covers a gap that
// TestButtonReleaseRacingTimerFireDoesNotFireOnHeld does not: held is only
// ever updated from edge callbacks, so if the kernel or the edge-delivery
// goroutine delivers the release edge LATE (after the hold timer has
// already decided to fire), held is still true and nothing in the old code
// could tell the difference between "still genuinely held" and "released,
// but Run doesn't know it yet". Here the physical line has already gone
// inactive (Level() reports false) even though no release edge has
// reached Run at all, simulating exactly that delayed/lost delivery. The
// fix must consult Level() at fire time, not just the edge-derived held
// flag.
func TestButtonLateReleaseEdgeDoesNotFireOnHeld(t *testing.T) {
	line := newFakeInputLine()
	var fired int32
	b := NewButton(line, 15*time.Millisecond, func() { atomic.AddInt32(&fired, 1) })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go b.Run(ctx)
	<-line.ready

	line.press()
	// The physical button has already been released, but (unlike
	// line.release()) no release edge is delivered to Run, simulating a
	// late/dropped edge. held therefore stays true purely because it has
	// no other source of truth.
	line.setLevel(false)
	time.Sleep(30 * time.Millisecond) // let the hold timer fire

	if got := atomic.LoadInt32(&fired); got != 0 {
		t.Fatalf("expected onHeld not to fire when Level() reports the line inactive at fire time even though held (edge-derived) is still true, got %d", got)
	}
}

// TestButtonSkipsFireWhenLevelUnconfirmable covers the "cannot confirm"
// path: if Level() itself errors, the fix must treat that as "do not
// fire" rather than assuming the line is still active. Powering off the
// machine on an unverifiable reading is the wrong default.
func TestButtonSkipsFireWhenLevelUnconfirmable(t *testing.T) {
	line := newFakeInputLine()
	var fired int32
	b := NewButton(line, 15*time.Millisecond, func() { atomic.AddInt32(&fired, 1) })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go b.Run(ctx)
	<-line.ready

	line.press()
	line.setLevelErr(errLevelUnavailable)
	time.Sleep(30 * time.Millisecond)

	if got := atomic.LoadInt32(&fired); got != 0 {
		t.Fatalf("expected onHeld not to fire when Level() errors (unconfirmable), got %d", got)
	}
}

// TestButtonSkipsFireWhenContextCancelledBeforeTimerCallbackRuns is FIX 2:
// there is a genuine window between WatchEdges returning because ctx was
// cancelled and Run's post-loop timer.Stop() taking effect, during which an
// already-fired timer callback can be past its lock read and about to call
// onHeld (e.g. systemctl poweroff) inside a process that has already been
// told to shut down. This narrows that window (by checking ctx.Err() under
// the same lock as the held read) but does not eliminate it: Run's
// timer.Stop() call still races the callback goroutine in the same way it
// always has, just with one more guard in the callback itself.
//
// held stays true throughout (no release edge ever arrives) and Level()
// still reports active, isolating this from the FIX 1 late-release
// scenario: only the ctx-cancellation check should be able to prevent the
// fire here.
func TestButtonSkipsFireWhenContextCancelledBeforeTimerCallbackRuns(t *testing.T) {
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
	done := make(chan struct{})
	go func() {
		b.Run(ctx)
		close(done)
	}()
	<-line.ready

	line.press()
	<-started // the hold timer has fired and is blocked before taking the lock

	cancel() // ctx is done; WatchEdges returns and Run's cleanup runs
	<-done   // Run has returned (its own timer.Stop() already attempted)

	close(proceed) // now let the timer's real callback proceed and take the lock

	time.Sleep(20 * time.Millisecond)

	if got := atomic.LoadInt32(&fired); got != 0 {
		t.Fatalf("expected onHeld NOT to fire once ctx is done, got %d", got)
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
