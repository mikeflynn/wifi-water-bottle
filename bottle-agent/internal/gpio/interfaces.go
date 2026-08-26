// Package gpio provides hardware-independent power-button and status-LED
// components on top of small interfaces, so their timing/business logic is
// unit-testable without real GPIO hardware. Real, chip-backed
// implementations of these interfaces live in chip_linux.go (Linux-only,
// behind a build tag, since go-gpiocdev only compiles there), with
// chip_other.go standing in as a stub everywhere else.
package gpio

import "context"

// InputLine watches a single GPIO line for level changes.
type InputLine interface {
	// WatchEdges blocks, invoking fn(active) on every level change, until
	// ctx is done or the underlying line fails.
	WatchEdges(ctx context.Context, fn func(active bool)) error

	// Level reports whether the line is active RIGHT NOW, independent of
	// any edge previously delivered through WatchEdges. It exists because
	// edge-derived state can go stale: if a release edge is delivered late
	// (or dropped) by the kernel or the delivery goroutine, a caller that
	// only ever updates its view of the line from edges has no way to
	// notice — it still believes the line is active when physically it is
	// not. Button's hold timer uses Level to reconfirm the line is still
	// active immediately before firing onHeld, because that callback
	// powers the machine off: firing on a stale edge-derived belief, after
	// the operator has already let go, is the failure this method exists
	// to catch. An error return means the current level could not be
	// confirmed, and callers must treat that as "do not fire" rather than
	// assuming either state.
	Level() (active bool, err error)
}

// OutputLine drives a single GPIO line high or low.
type OutputLine interface {
	Set(active bool) error
}
