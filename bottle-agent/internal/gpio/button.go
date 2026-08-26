package gpio

import (
	"context"
	"sync"
	"time"
)

// Button watches an InputLine and calls onHeld once the line has been
// continuously active for at least hold. A press released before hold
// elapses does not fire; holding again after a release fires again.
type Button struct {
	line   InputLine
	hold   time.Duration
	onHeld func()

	// afterFunc constructs the hold timer. Production uses time.AfterFunc
	// directly (the default set by NewButton); tests substitute a fake that
	// wraps the real callback with a controlled pause, so the exact
	// release-races-the-timer interleaving (see
	// TestButtonReleaseRacingTimerFireDoesNotFireOnHeld) can be forced
	// deterministically. Unlike a test-only hook, this seam is on the real
	// path: Run always calls b.afterFunc to arm the timer, never
	// time.AfterFunc directly.
	afterFunc func(d time.Duration, f func()) *time.Timer
}

func NewButton(line InputLine, hold time.Duration, onHeld func()) *Button {
	return &Button{line: line, hold: hold, onHeld: onHeld, afterFunc: time.AfterFunc}
}

// Run blocks until ctx is done or the underlying line fails.
//
// held tracks whether the line is currently within one continuous
// active-until-inactive press cycle. It does double duty:
//   - While held is true, a further ACTIVE edge is ignored (per the design
//     spec: further edges are ignored until the line goes inactive again),
//     so a duplicate/bouncing rising edge can't re-arm a second timer and
//     fire onHeld twice for what is physically one hold.
//   - held is set false at the START of release handling, before the
//     release path does anything else, and the timer's own callback reads
//     it only after acquiring the same lock. So if a release and the
//     timer's fire race for the lock, whichever gets it first decides the
//     outcome, and there is no window where onHeld can run after the
//     operator has already been recorded as having released: either the
//     callback observes held==true (release hasn't run yet: legitimate
//     fire) or held==false (release already completed: onHeld is skipped).
func (b *Button) Run(ctx context.Context) error {
	var mu sync.Mutex
	var timer *time.Timer
	held := false

	err := b.line.WatchEdges(ctx, func(active bool) {
		mu.Lock()
		defer mu.Unlock()
		if active {
			if held {
				// Duplicate active edge mid-hold: ignored until the line
				// goes inactive, per design.
				return
			}
			held = true
			timer = b.afterFunc(b.hold, func() {
				mu.Lock()
				// FIX 2: also require ctx to still be live, under the same
				// lock as the held read. This narrows — it does not
				// eliminate — the window between ctx being cancelled and
				// Run's post-loop timer.Stop() taking effect: a callback
				// that is already past this lock read when ctx is
				// cancelled a moment later will still fire. See
				// TestButtonSkipsFireWhenContextCancelledBeforeTimerCallbackRuns.
				fire := held && ctx.Err() == nil
				mu.Unlock()
				if !fire {
					return
				}
				// FIX 1: held is derived entirely from edges, so it cannot
				// detect a release edge that the kernel or the delivery
				// goroutine delivers late (or drops). Reconfirm the line's
				// actual current level immediately before firing — this is
				// the only source of truth edges cannot provide. Treat an
				// unconfirmable reading (err != nil) the same as "not
				// active": firing onHeld runs systemctl poweroff, and
				// powering off on a reading we could not verify is the
				// wrong default.
				active, err := b.line.Level()
				if err != nil || !active {
					return
				}
				b.onHeld()
			})
			return
		}
		held = false
		if timer != nil {
			timer.Stop()
			timer = nil
		}
	})

	// If ctx cancellation unblocked WatchEdges while a press was still in
	// flight, an armed-but-unfired timer must not be left ticking: it would
	// fire onHeld (e.g. systemctl poweroff) inside an already-dying
	// process, well after the service was told to stop.
	mu.Lock()
	if timer != nil {
		timer.Stop()
		timer = nil
	}
	mu.Unlock()

	return err
}
