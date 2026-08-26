//go:build linux

package gpio

// The GPIO character device is a Linux kernel interface, and go-gpiocdev
// does not compile anywhere else. This file is therefore Linux-only, with
// chip_other.go standing in elsewhere so the agent still builds and its
// tests still run on a developer's machine — which is every machine except
// the Pi. The pure logic in button.go/led.go is platform-independent and
// tested on both.

import (
	"context"
	"fmt"
	"time"

	"github.com/warthog618/go-gpiocdev"
)

// chipInputLine is the real, hardware-backed InputLine.
type chipInputLine struct {
	chip   string
	offset int
}

// inputLineOptions are the request options shared by the construction-time
// probe and the real WatchEdges/Level requests. FIX 4: the probe used to
// request only AsInput/AsActiveLow, while WatchEdges separately requested
// those PLUS WithPullUp, WithBothEdges, WithDebounce and an event handler.
// Bias (WithPullUp) is exactly the kind of option a driver is most likely
// to reject (EOPNOTSUPP is common), so a probe that omits it can succeed
// and have the real request fail later, inside the watcher goroutine,
// after wireGPIO has already logged the button as available — surfacing
// only as an opaque "power button watcher stopped" long after startup.
// Probing with the same line options (minus the event handler and
// debounce, which don't affect whether the request itself is rejected)
// catches an unsupported option at construction, restoring the fail-fast
// intent.
var inputLineOptions = []gpiocdev.LineReqOption{
	gpiocdev.AsInput,
	gpiocdev.WithPullUp,
	gpiocdev.AsActiveLow,
	gpiocdev.WithBothEdges,
}

// NewChipInputLine probes that chip:offset can be requested as an input
// with the same line options WatchEdges relies on (failing fast if the
// chip, line, or one of those options isn't supported), then returns an
// InputLine that opens it for real, with edge detection, inside
// WatchEdges.
func NewChipInputLine(chip string, offset int) (InputLine, error) {
	probe, err := gpiocdev.RequestLine(chip, offset, inputLineOptions...)
	if err != nil {
		return nil, fmt.Errorf("open input line %s:%d: %w", chip, offset, err)
	}
	_ = probe.Close()
	return &chipInputLine{chip: chip, offset: offset}, nil
}

// Level reports the line's current active-low-corrected state: true means
// pressed, matching what WatchEdges reports for a rising edge. It opens its
// own short-lived request with the same base options as the probe/WatchEdges
// (AsInput, WithPullUp, AsActiveLow) so the reported polarity matches, reads
// the value once, and releases the line immediately — WatchEdges' own
// request (when a watch is in progress) is not reused, since sharing it
// would need to reach across the goroutine boundary in WatchEdges below for
// no real benefit; a GPIO character-device value read is cheap. An error
// here must be treated by the caller (Button's hold timer) as "cannot
// confirm the line is still active," not as any particular level, because
// this is what stands between a stale edge-derived belief and firing
// systemctl poweroff after the operator has already let go.
func (c *chipInputLine) Level() (bool, error) {
	line, err := gpiocdev.RequestLine(c.chip, c.offset, gpiocdev.AsInput, gpiocdev.WithPullUp, gpiocdev.AsActiveLow)
	if err != nil {
		return false, fmt.Errorf("open input line %s:%d for level read: %w", c.chip, c.offset, err)
	}
	defer line.Close()
	v, err := line.Value()
	if err != nil {
		return false, fmt.Errorf("read input line %s:%d level: %w", c.chip, c.offset, err)
	}
	return v != 0, nil
}

func (c *chipInputLine) WatchEdges(ctx context.Context, fn func(active bool)) error {
	handler := func(evt gpiocdev.LineEvent) {
		fn(evt.Type == gpiocdev.LineEventRisingEdge)
	}
	// Assumes the button is wired between the GPIO pin and GND: WithPullUp
	// biases the idle line high, and AsActiveLow tells the kernel to report
	// that physically-low (pressed, pulled to GND) state as logically
	// active. So evt.Type == RisingEdge below correctly means "became
	// active" (pressed), not "released". inputLineOptions is the same set
	// NewChipInputLine probes with (see FIX 4 comment there); debounce and
	// the event handler are added on top since they don't affect whether
	// the request itself is accepted.
	opts := append(append([]gpiocdev.LineReqOption{}, inputLineOptions...),
		gpiocdev.WithDebounce(10*time.Millisecond),
		gpiocdev.WithEventHandler(handler),
	)
	line, err := gpiocdev.RequestLine(c.chip, c.offset, opts...)
	if err != nil {
		return fmt.Errorf("watch input line %s:%d: %w", c.chip, c.offset, err)
	}
	defer line.Close()
	<-ctx.Done()
	return nil
}

// chipOutputLine is the real, hardware-backed OutputLine.
type chipOutputLine struct {
	line *gpiocdev.Line
}

// NewChipOutputLine requests chip:offset as an output, initially low.
func NewChipOutputLine(chip string, offset int) (OutputLine, error) {
	line, err := gpiocdev.RequestLine(chip, offset, gpiocdev.AsOutput(0))
	if err != nil {
		return nil, fmt.Errorf("open output line %s:%d: %w", chip, offset, err)
	}
	return &chipOutputLine{line: line}, nil
}

func (o *chipOutputLine) Set(active bool) error {
	v := 0
	if active {
		v = 1
	}
	return o.line.SetValue(v)
}

// Close releases the underlying GPIO line. chipInputLine's line is already
// released via WatchEdges' `defer line.Close()` when ctx is done; the
// output line's caller (wireGPIO in main.go) does the equivalent by type-
// asserting for io.Closer and closing it on ctx-done, so both lines share
// the same request-on-open/release-on-shutdown lifetime instead of the LED
// line being opened once and never explicitly released.
func (o *chipOutputLine) Close() error {
	return o.line.Close()
}
