package gpsd

import (
	"bufio"
	"context"
	"net"
	"sync"
	"testing"
	"time"
)

func startFakeGPSD(t *testing.T, respond func(conn net.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		respond(conn)
	}()
	return ln.Addr().String()
}

func TestFixWatcherReportsFixOnTPVModeThreeOrGreater(t *testing.T) {
	addr := startFakeGPSD(t, func(conn net.Conn) {
		defer conn.Close()
		bufio.NewReader(conn).ReadString('\n') // consume the WATCH command
		conn.Write([]byte(`{"class":"TPV","mode":3}` + "\n"))
		time.Sleep(200 * time.Millisecond)
	})

	fixes := make(chan bool, 4)
	w := NewFixWatcher(addr, func(fix bool) { fixes <- fix })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx)

	select {
	case fix := <-fixes:
		if !fix {
			t.Fatalf("expected first fix report to be true")
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for fix report")
	}
}

func TestFixWatcherSkipsMalformedLines(t *testing.T) {
	addr := startFakeGPSD(t, func(conn net.Conn) {
		defer conn.Close()
		bufio.NewReader(conn).ReadString('\n')
		conn.Write([]byte("not json\n"))
		conn.Write([]byte(`{"class":"TPV","mode":2}` + "\n"))
		time.Sleep(200 * time.Millisecond)
	})

	fixes := make(chan bool, 4)
	w := NewFixWatcher(addr, func(fix bool) { fixes <- fix })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx)

	select {
	case fix := <-fixes:
		if !fix {
			t.Fatalf("expected the valid TPV report to be delivered")
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for fix report")
	}
}

func TestFixWatcherReportsNoFixAfterDisconnectThenReconnects(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	connCount := 0
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			connCount++
			n := connCount
			go func() {
				defer conn.Close()
				bufio.NewReader(conn).ReadString('\n')
				conn.Write([]byte(`{"class":"TPV","mode":3}` + "\n"))
				if n == 1 {
					time.Sleep(20 * time.Millisecond)
					return // close after first report: simulates a dropped connection
				}
				time.Sleep(200 * time.Millisecond)
			}()
		}
	}()

	var fixes []bool
	fixCh := make(chan bool, 8)
	w := NewFixWatcher(ln.Addr().String(), func(fix bool) { fixCh <- fix },
		WithBackoff(func(int) time.Duration { return time.Millisecond }))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx)

	deadline := time.After(2 * time.Second)
	for len(fixes) < 3 {
		select {
		case fix := <-fixCh:
			fixes = append(fixes, fix)
		case <-deadline:
			t.Fatalf("timed out waiting for reconnect sequence, got %v", fixes)
		}
	}

	if fixes[0] != true || fixes[1] != false || fixes[2] != true {
		t.Fatalf("expected [true false true] (fix, disconnect, reconnect-fix), got %v", fixes)
	}
}

// TestFixWatcherBacksOffAfterCleanEOF is CRITICAL finding 1: a gpsd that
// accepts the connection, reads the WATCH command, and then closes the
// socket CLEANLY (io.EOF, scanner.Err() == nil) must still be treated as a
// disconnect that backs off, not as a non-error that skips the backoff
// entirely. Before the fix, Run's `if streamErr != nil` guard let a clean
// close re-dial with zero delay: the reviewer measured ~12k connects/sec.
// Here we use a small but non-zero backoff and assert the reconnect count
// over a fixed window stays bounded (a hot loop would blow through the
// bound by orders of magnitude).
func TestFixWatcherBacksOffAfterCleanEOF(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	var mu sync.Mutex
	connCount := 0
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			connCount++
			mu.Unlock()
			// Read the WATCH command, then close CLEANLY (no error) right
			// away, simulating `systemctl restart gpsd` or gpsd dropping a
			// client while its port keeps accepting.
			bufio.NewReader(conn).ReadString('\n')
			conn.Close()
		}
	}()

	backoff := 20 * time.Millisecond
	w := NewFixWatcher(ln.Addr().String(), func(bool) {},
		WithBackoff(func(int) time.Duration { return backoff }))

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_ = w.Run(ctx)

	// Give the last in-flight connection attempt a moment to settle after
	// the context deadline fires.
	time.Sleep(20 * time.Millisecond)

	mu.Lock()
	got := connCount
	mu.Unlock()

	// With a 20ms backoff over a 300ms window, a correctly-backing-off
	// watcher reconnects on the order of ~15 times. A hot loop (the bug)
	// produces thousands in the same window. 50 is a generous bound that
	// comfortably passes for correct behavior and fails loudly for a hot
	// loop.
	if got > 50 {
		t.Fatalf("expected a bounded number of reconnects after clean EOF (backoff must apply even when streamErr is nil), got %d connections in 300ms", got)
	}
}

// TestFixWatcherReportsNoFixAfterReadStall is IMPORTANT finding 4: if gpsd
// half-opens (USB GPS yanked, gpsd wedged) and stops sending TPV reports
// without closing the socket, scanner.Scan() must not block forever — a read
// deadline needs to expire and be treated as a disconnect, so the LED and
// Status.GPSFix stop reporting a stale "locked" state.
func TestFixWatcherReportsNoFixAfterReadStall(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		bufio.NewReader(conn).ReadString('\n') // consume WATCH
		conn.Write([]byte(`{"class":"TPV","mode":3}` + "\n"))
		// Then go silent forever without closing: a wedged/half-open gpsd.
		time.Sleep(2 * time.Second)
	}()

	fixCh := make(chan bool, 8)
	w := NewFixWatcher(ln.Addr().String(), func(fix bool) { fixCh <- fix },
		WithBackoff(func(int) time.Duration { return time.Millisecond }),
		WithReadTimeout(30*time.Millisecond))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx)

	var fixes []bool
	deadline := time.After(2 * time.Second)
	for len(fixes) < 2 {
		select {
		case fix := <-fixCh:
			fixes = append(fixes, fix)
		case <-deadline:
			t.Fatalf("timed out waiting for the read-stall to be reported as no-fix, got %v", fixes)
		}
	}

	if fixes[0] != true || fixes[1] != false {
		t.Fatalf("expected [true false] (fix, then no-fix once the read deadline expires), got %v", fixes)
	}
}

// TestFixWatcherResetsBackoffOnlyAfterDeliveringAFix is IMPORTANT finding 5:
// a flapping gpsd that accepts and immediately drops the connection (without
// ever sending a TPV report) must NOT reset the backoff counter on the
// dial succeeding — only a connection that actually delivers a report should
// reset it. Otherwise a flapping gpsd never escalates past backoff(0),
// flooding the LED and event bus with a fix-lost/fix-acquired pair every
// cycle.
func TestFixWatcherResetsBackoffOnlyAfterDeliveringAFix(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			// Accept and immediately drop: never deliver a TPV report.
			conn.Close()
		}
	}()

	var mu sync.Mutex
	var gotAttempts []int
	w := NewFixWatcher(ln.Addr().String(), func(bool) {},
		WithBackoff(func(attempt int) time.Duration {
			mu.Lock()
			gotAttempts = append(gotAttempts, attempt)
			mu.Unlock()
			return time.Millisecond
		}))

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_ = w.Run(ctx)

	mu.Lock()
	attempts := append([]int(nil), gotAttempts...)
	mu.Unlock()

	// A watcher that never delivers anything must see a strictly
	// non-decreasing (in fact increasing, until the cap) attempt sequence:
	// 0, 1, 2, 3, ... A watcher that (incorrectly) resets attempt=0 on every
	// successful dial would see 0, 0, 0, 0, ... forever.
	if len(attempts) < 3 {
		t.Fatalf("expected at least 3 backoff calls in the window, got %v", attempts)
	}
	sawEscalation := false
	for _, a := range attempts[1:] {
		if a > 0 {
			sawEscalation = true
			break
		}
	}
	if !sawEscalation {
		t.Fatalf("expected the backoff attempt counter to escalate past 0 for a connection that never delivers a fix, got %v", attempts)
	}
}
