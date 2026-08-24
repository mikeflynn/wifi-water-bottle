package lifecycle

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestVerifyPendingClearsTheMarkerWhenHealthy(t *testing.T) {
	host := newHost()
	path := filepath.Join(t.TempDir(), "pending.json")
	if err := WritePending(path, Pending{Version: "v2", Previous: "v1", JobID: "update-1"}); err != nil {
		t.Fatal(err)
	}
	jobs := NewMemoryJobs()
	v := NewVerifier(host, jobs, path, time.Second)

	if _, err := v.VerifyPending(); err != nil {
		t.Fatalf("VerifyPending() error = %v", err)
	}

	if _, ok, _ := LoadPending(path); ok {
		t.Error("marker still present after a healthy verification")
	}
	job, _ := jobs.Get("update-1")
	if job.State != Succeeded {
		t.Errorf("job = %#v, want succeeded", job)
	}
	if host.rolledBack != 0 {
		t.Errorf("rolled back %d times on a healthy release", host.rolledBack)
	}
}

func TestVerifyPendingRollsBackWhenUnhealthy(t *testing.T) {
	host := newHost()
	host.healthErr = errors.New("kismet is not active")
	host.active = "v2"
	path := filepath.Join(t.TempDir(), "pending.json")
	if err := WritePending(path, Pending{Version: "v2", Previous: "v1", JobID: "update-1"}); err != nil {
		t.Fatal(err)
	}
	jobs := NewMemoryJobs()
	v := NewVerifier(host, jobs, path, 10*time.Millisecond)

	if _, err := v.VerifyPending(); !errors.Is(err, ErrUpdateRolledBack) {
		t.Fatalf("VerifyPending() error = %v, want ErrUpdateRolledBack", err)
	}

	if host.active != "v1" {
		t.Errorf("active = %q, want the previous release restored", host.active)
	}
	if _, ok, _ := LoadPending(path); ok {
		t.Error("marker must be cleared after rolling back")
	}
	job, _ := jobs.Get("update-1")
	if job.State != Failed || !strings.Contains(job.Message, "UPDATE_ROLLED_BACK") {
		t.Errorf("job = %#v", job)
	}
}

func TestVerifyPendingDoesNotRetryAnAbandonedAttempt(t *testing.T) {
	// A marker that already recorded an attempt means verification ran and
	// did not finish — retrying it forever would be a restart loop.
	host := newHost()
	path := filepath.Join(t.TempDir(), "pending.json")
	if err := WritePending(path, Pending{Version: "v2", Previous: "v1", JobID: "update-1", Attempts: 1}); err != nil {
		t.Fatal(err)
	}
	jobs := NewMemoryJobs()
	v := NewVerifier(host, jobs, path, time.Second)

	if _, err := v.VerifyPending(); !errors.Is(err, ErrVerificationAbandoned) {
		t.Fatalf("VerifyPending() error = %v, want ErrVerificationAbandoned", err)
	}
	if _, ok, _ := LoadPending(path); ok {
		t.Error("marker must be cleared rather than retried")
	}
	if host.rolledBack != 0 {
		t.Error("an abandoned verification must not also roll back")
	}
}

func TestVerifyPendingRecordsTheAttemptBeforeChecking(t *testing.T) {
	host := newHost()
	path := filepath.Join(t.TempDir(), "pending.json")
	if err := WritePending(path, Pending{Version: "v2", Previous: "v1", JobID: "update-1"}); err != nil {
		t.Fatal(err)
	}
	var seen int
	host.healthHook = func() { p, _, _ := LoadPending(path); seen = p.Attempts }
	v := NewVerifier(host, NewMemoryJobs(), path, time.Second)

	if _, err := v.VerifyPending(); err != nil {
		t.Fatal(err)
	}
	if seen != 1 {
		t.Errorf("attempts during the health check = %d, want 1 (persisted before checking)", seen)
	}
}

func TestVerifyPendingIsANoOpWithoutAMarker(t *testing.T) {
	host := newHost()
	v := NewVerifier(host, NewMemoryJobs(), filepath.Join(t.TempDir(), "absent.json"), time.Second)

	if _, err := v.VerifyPending(); err != nil {
		t.Errorf("VerifyPending() error = %v, want nil on a normal start", err)
	}
}
