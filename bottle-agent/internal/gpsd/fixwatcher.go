// Package gpsd is a minimal client for gpsd's JSON protocol, used to watch
// GPS fix status for driving a status LED and the agent's Status.GPSFix
// field.
package gpsd

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"time"
)

const watchCommand = `?WATCH={"enable":true,"json":true}` + "\n"

// FixWatcher connects to gpsd, watches TPV reports, and calls onChange
// whenever the fix state (mode >= 2, i.e. 2D or 3D fix) changes. It
// reconnects with backoff on any connection error and reports "no fix"
// while disconnected.
type FixWatcher struct {
	addr        string
	onChange    func(fix bool)
	backoff     func(attempt int) time.Duration
	readTimeout time.Duration
}

// defaultReadTimeout bounds how long streamFixes will wait for a line from
// gpsd. gpsd emits TPV reports at roughly 1Hz, so 10s gives ample margin
// before treating a half-open/wedged connection as a disconnect.
const defaultReadTimeout = 10 * time.Second

type Option func(*FixWatcher)

// WithBackoff overrides the reconnect backoff schedule (default:
// exponential from 1s, capped at 30s). Tests use this to avoid real
// sleeps.
func WithBackoff(b func(attempt int) time.Duration) Option {
	return func(w *FixWatcher) { w.backoff = b }
}

// WithReadTimeout overrides how long streamFixes waits for a line from
// gpsd before treating the connection as stalled and disconnecting
// (default 10s, matching gpsd's ~1Hz TPV cadence with margin). Tests use
// this to avoid a real 10s wait.
func WithReadTimeout(d time.Duration) Option {
	return func(w *FixWatcher) { w.readTimeout = d }
}

func NewFixWatcher(addr string, onChange func(fix bool), opts ...Option) *FixWatcher {
	w := &FixWatcher{addr: addr, onChange: onChange, backoff: defaultBackoff, readTimeout: defaultReadTimeout}
	for _, opt := range opts {
		opt(w)
	}
	return w
}

func defaultBackoff(attempt int) time.Duration {
	d := time.Second << attempt
	if d <= 0 || d > 30*time.Second {
		d = 30 * time.Second
	}
	return d
}

// Run blocks, reconnecting to gpsd as needed, until ctx is done.
func (w *FixWatcher) Run(ctx context.Context) error {
	lastFix := false
	first := true
	notify := func(fix bool) {
		if first || fix != lastFix {
			lastFix = fix
			first = false
			w.onChange(fix)
		}
	}

	attempt := 0
	for ctx.Err() == nil {
		var d net.Dialer
		conn, err := d.DialContext(ctx, "tcp", w.addr)
		if err != nil {
			notify(false)
			if !sleepCtx(ctx, w.backoff(attempt)) {
				return ctx.Err()
			}
			attempt++
			continue
		}

		delivered, _ := w.streamFixes(ctx, conn, notify)
		conn.Close()
		notify(false)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Only a connection that actually delivered a TPV report resets the
		// backoff counter — a successful DIAL is not enough. A gpsd that
		// accepts and immediately drops the connection every time must keep
		// escalating, not flap the LED/event bus once per second forever.
		if delivered {
			attempt = 0
		}
		// Every connection that ends — whether streamFixes returned an
		// error or a clean nil (the peer closed the socket without a
		// TCP-level error, e.g. `systemctl restart gpsd`) — is a
		// disconnect and must back off before redialing. Skipping the
		// backoff on a nil error turns any clean close into a zero-delay
		// reconnect hot loop.
		if !sleepCtx(ctx, w.backoff(attempt)) {
			return ctx.Err()
		}
		attempt++
	}
	return ctx.Err()
}

// streamFixes reads lines from conn until it fails, the connection is
// stalled (no line within w.readTimeout — gpsd emits TPV at roughly 1Hz, so
// this comfortably survives normal jitter while still catching a
// half-open/wedged connection), or ctx is done. It reports whether it ever
// delivered a TPV report, which Run uses to decide whether this connection
// counts as "healthy" for backoff-reset purposes.
func (w *FixWatcher) streamFixes(ctx context.Context, conn net.Conn, notify func(bool)) (delivered bool, err error) {
	if _, err := conn.Write([]byte(watchCommand)); err != nil {
		return false, err
	}

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			conn.Close()
		case <-done:
		}
	}()

	scanner := bufio.NewScanner(conn)
	for {
		if err := conn.SetReadDeadline(time.Now().Add(w.readTimeout)); err != nil {
			return delivered, err
		}
		if !scanner.Scan() {
			return delivered, scanner.Err()
		}
		var report struct {
			Class string `json:"class"`
			Mode  int    `json:"mode"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &report); err != nil {
			continue
		}
		if report.Class == "TPV" {
			delivered = true
			notify(report.Mode >= 2)
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
