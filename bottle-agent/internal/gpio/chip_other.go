//go:build !linux

package gpio

import "errors"

// ErrUnsupportedPlatform is what the constructors report off Linux. The
// caller (wireGPIO in main.go) already treats an unavailable line as
// non-fatal and logs it, so a developer running the agent on a laptop gets
// the same degraded-but-working behaviour as a Pi with nothing wired to the
// header.
var ErrUnsupportedPlatform = errors.New("GPIO character device is Linux-only")

func NewChipInputLine(chip string, offset int) (InputLine, error) {
	return nil, ErrUnsupportedPlatform
}

func NewChipOutputLine(chip string, offset int) (OutputLine, error) {
	return nil, ErrUnsupportedPlatform
}
