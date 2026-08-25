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
	host.active = "v2"
	path := filepath.Join(t.TempDir(), "pending.json")
	if err := WritePending(path, Pending{Version: "v2", Previous: "v1", JobID: "update-1"}); err != nil {
		t.Fatal(err)
	}
	jobs := NewMemoryJobs()
	outcomePath := filepath.Join(filepath.Dir(path), "outcome.json")
	v := NewVerifier(host, jobs, path, time.Second, outcomePath)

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
	outcome, ok, err := LoadOutcome(outcomePath)
	if err != nil || !ok {
		t.Fatalf("LoadOutcome() = %#v, %v, %v, want a persisted success outcome", outcome, ok, err)
	}
	if outcome.Version != "v2" || outcome.State != string(Succeeded) {
		t.Errorf("outcome = %#v, want version v2, state succeeded", outcome)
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
	outcomePath := filepath.Join(filepath.Dir(path), "outcome.json")
	v := NewVerifier(host, jobs, path, 10*time.Millisecond, outcomePath)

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
	// This is the crux of the fix: a rollback's verdict must be readable
	// from something other than the job store, because the laptop's
	// conclusiveOutcome check requires a non-nil LastUpdate and previously
	// had no way to ever see one for a real rollback.
	outcome, ok, err := LoadOutcome(outcomePath)
	if err != nil || !ok {
		t.Fatalf("LoadOutcome() = %#v, %v, %v, want a persisted rollback outcome", outcome, ok, err)
	}
	if outcome.Version != "v2" || outcome.State != string(Failed) || !strings.Contains(outcome.Message, "UPDATE_ROLLED_BACK") {
		t.Errorf("outcome = %#v, want version v2, state failed, UPDATE_ROLLED_BACK in message", outcome)
	}
}

func TestVerifyPendingDoesNotRetryAnAbandonedAttempt(t *testing.T) {
	// A marker that already recorded an attempt means verification ran and
	// did not finish — retrying it forever would be a restart loop.
	host := newHost()
	host.active = "v2"
	path := filepath.Join(t.TempDir(), "pending.json")
	if err := WritePending(path, Pending{Version: "v2", Previous: "v1", JobID: "update-1", Attempts: 1}); err != nil {
		t.Fatal(err)
	}
	jobs := NewMemoryJobs()
	v := NewVerifier(host, jobs, path, time.Second, filepath.Join(filepath.Dir(path), "outcome.json"))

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
	host.active = "v2"
	path := filepath.Join(t.TempDir(), "pending.json")
	if err := WritePending(path, Pending{Version: "v2", Previous: "v1", JobID: "update-1"}); err != nil {
		t.Fatal(err)
	}
	var seen int
	host.healthHook = func() { p, _, _ := LoadPending(path); seen = p.Attempts }
	v := NewVerifier(host, NewMemoryJobs(), path, time.Second, filepath.Join(filepath.Dir(path), "outcome.json"))

	if _, err := v.VerifyPending(); err != nil {
		t.Fatal(err)
	}
	if seen != 1 {
		t.Errorf("attempts during the health check = %d, want 1 (persisted before checking)", seen)
	}
}

func TestVerifyPendingIsANoOpWithoutAMarker(t *testing.T) {
	host := newHost()
	v := NewVerifier(host, NewMemoryJobs(), filepath.Join(t.TempDir(), "absent.json"), time.Second, filepath.Join(t.TempDir(), "outcome.json"))

	if _, err := v.VerifyPending(); err != nil {
		t.Errorf("VerifyPending() error = %v, want nil on a normal start", err)
	}
}

func TestVerifyPendingDoesNotRollBackWithNoPreviousRelease(t *testing.T) {
	// Previous is empty for the first release ever pushed to a Pi (and any
	// case where the current symlink was unreadable at activation time).
	// Rollback("") would resolve to the releases directory itself and brick
	// the Pi, so this must not roll back at all.
	host := newHost()
	host.active = "v2"
	host.healthErr = errors.New("kismet is not active")
	path := filepath.Join(t.TempDir(), "pending.json")
	if err := WritePending(path, Pending{Version: "v2", Previous: "", JobID: "update-1"}); err != nil {
		t.Fatal(err)
	}
	jobs := NewMemoryJobs()
	v := NewVerifier(host, jobs, path, 10*time.Millisecond, filepath.Join(filepath.Dir(path), "outcome.json"))

	_, err := v.VerifyPending()
	if err == nil || errors.Is(err, ErrUpdateRolledBack) {
		t.Fatalf("VerifyPending() error = %v, want a non-rollback failure", err)
	}
	if host.rolledBack != 0 {
		t.Errorf("rolled back %d times with no previous release to roll back to", host.rolledBack)
	}
	job, _ := jobs.Get("update-1")
	if job.State != Failed || strings.Contains(job.Message, "UPDATE_ROLLED_BACK") {
		t.Errorf("job = %#v, want failed without falsely claiming a rollback happened", job)
	}
	if _, ok, _ := LoadPending(path); ok {
		t.Error("marker must be cleared even when there is nothing to roll back to")
	}
}

func TestVerifyPendingReportsRollbackFailure(t *testing.T) {
	host := newHost()
	host.active = "v2"
	host.healthErr = errors.New("kismet is not active")
	host.rollbackErr = errors.New("symlink busy")
	path := filepath.Join(t.TempDir(), "pending.json")
	if err := WritePending(path, Pending{Version: "v2", Previous: "v1", JobID: "update-1"}); err != nil {
		t.Fatal(err)
	}
	jobs := NewMemoryJobs()
	v := NewVerifier(host, jobs, path, 10*time.Millisecond, filepath.Join(filepath.Dir(path), "outcome.json"))

	_, err := v.VerifyPending()
	if err == nil || errors.Is(err, ErrUpdateRolledBack) {
		t.Fatalf("VerifyPending() error = %v, want a rollback-failed error", err)
	}
	job, _ := jobs.Get("update-1")
	if job.State != Failed || !strings.Contains(job.Message, "rollback failed") {
		t.Errorf("job = %#v, want it to record the rollback failure", job)
	}
	if _, ok, _ := LoadPending(path); ok {
		t.Error("marker must be cleared even when the rollback itself fails")
	}
}

func TestVerifyPendingRecordsAndClearsBeforeCallingRollback(t *testing.T) {
	// Rollback ends in a service restart that SIGTERMs this very process, so
	// anything scheduled to run after the call may never execute on a real
	// Pi. The job record and the marker clear must happen before Rollback is
	// invoked, not after.
	host := newHost()
	host.healthErr = errors.New("kismet is not active")
	host.active = "v2"
	path := filepath.Join(t.TempDir(), "pending.json")
	if err := WritePending(path, Pending{Version: "v2", Previous: "v1", JobID: "update-1"}); err != nil {
		t.Fatal(err)
	}
	jobs := NewMemoryJobs()
	var sawState State
	var sawMarkerPresent bool
	host.rollbackHook = func() {
		job, _ := jobs.Get("update-1")
		sawState = job.State
		_, ok, _ := LoadPending(path)
		sawMarkerPresent = ok
	}
	v := NewVerifier(host, jobs, path, 10*time.Millisecond, filepath.Join(filepath.Dir(path), "outcome.json"))

	if _, err := v.VerifyPending(); !errors.Is(err, ErrUpdateRolledBack) {
		t.Fatalf("VerifyPending() error = %v, want ErrUpdateRolledBack", err)
	}
	if sawState != Failed {
		t.Errorf("job state at the moment Rollback was called = %s, want Failed", sawState)
	}
	if sawMarkerPresent {
		t.Error("marker was still present when Rollback was called")
	}
}

func TestVerifyPendingStillRollsBackWhenClearingTheMarkerFails(t *testing.T) {
	// Once we've decided to roll back and recorded it in the job store,
	// Rollback must always be attempted — even if clearing the marker fails
	// (the exact flaky-storage conditions this hardening exists for). The
	// old code returned early on a ClearPending error and skipped Rollback
	// entirely, silently leaving the bad release active while the job store
	// falsely claimed it had been restored.
	host := newHost()
	host.healthErr = errors.New("kismet is not active")
	host.active = "v2"
	path := filepath.Join(t.TempDir(), "pending.json")
	if err := WritePending(path, Pending{Version: "v2", Previous: "v1", JobID: "update-1"}); err != nil {
		t.Fatal(err)
	}
	jobs := NewMemoryJobs()
	var rollbackCalled bool
	host.rollbackHook = func() { rollbackCalled = true }
	v := NewVerifier(host, jobs, path, 10*time.Millisecond, filepath.Join(filepath.Dir(path), "outcome.json"))
	v.clear = func(string) error { return errors.New("remove pending.json: read-only file system") }

	_, err := v.VerifyPending()

	if !rollbackCalled {
		t.Fatal("Rollback was not called after clearing the marker failed")
	}
	if host.active != "v1" {
		t.Errorf("active = %q, want the previous release restored despite the clear failure", host.active)
	}
	if err == nil {
		t.Error("VerifyPending() error = nil, want an error surfacing the clear failure")
	}
	job, _ := jobs.Get("update-1")
	if job.State != Failed || !strings.Contains(job.Message, "UPDATE_ROLLED_BACK") {
		t.Errorf("job = %#v, want it to still record the rollback despite the clear failure", job)
	}
}

func TestVerifyPendingReportsBothFailuresWhenClearAndRollbackBothFail(t *testing.T) {
	// When the marker survives (clear failed) AND the release wasn't
	// restored (rollback failed), the next boot's outcome depends on the
	// marker's presence: it takes the abandoned branch instead of retrying.
	// An operator diagnosing a Pi that failed both must see the clear
	// failure, not just the rollback failure, or they can't predict what a
	// power cycle will do.
	host := newHost()
	host.active = "v2"
	host.healthErr = errors.New("kismet is not active")
	host.rollbackErr = errors.New("symlink busy")
	path := filepath.Join(t.TempDir(), "pending.json")
	if err := WritePending(path, Pending{Version: "v2", Previous: "v1", JobID: "update-1"}); err != nil {
		t.Fatal(err)
	}
	jobs := NewMemoryJobs()
	v := NewVerifier(host, jobs, path, 10*time.Millisecond, filepath.Join(filepath.Dir(path), "outcome.json"))
	clearFailure := errors.New("remove pending.json: read-only file system")
	v.clear = func(string) error { return clearFailure }

	_, err := v.VerifyPending()

	if err == nil || !strings.Contains(err.Error(), "read-only file system") || !strings.Contains(err.Error(), "symlink busy") {
		t.Errorf("VerifyPending() error = %v, want it to mention both the clear and rollback failures", err)
	}
	job, _ := jobs.Get("update-1")
	if job.State != Failed || !strings.Contains(job.Message, "read-only file system") || !strings.Contains(job.Message, "symlink busy") {
		t.Errorf("job = %#v, want the message to mention both the clear and rollback failures", job)
	}
}

func TestVerifyPendingDoesNotDowngradeAnAlreadySucceededJob(t *testing.T) {
	// Simulates a crash between recording success and clearing the marker:
	// the marker survives with Attempts=1, but the job already shows
	// Succeeded. The next boot's abandoned-attempt handling must not
	// overwrite that with Failed.
	host := newHost()
	host.active = "v2"
	path := filepath.Join(t.TempDir(), "pending.json")
	if err := WritePending(path, Pending{Version: "v2", Previous: "v1", JobID: "update-1", Attempts: 1}); err != nil {
		t.Fatal(err)
	}
	jobs := NewMemoryJobs()
	jobs.Put(Job{ID: "update-1", Kind: "update", State: Succeeded, Completed: map[string]bool{}})
	v := NewVerifier(host, jobs, path, time.Second, filepath.Join(filepath.Dir(path), "outcome.json"))

	if _, err := v.VerifyPending(); err != nil {
		t.Fatalf("VerifyPending() error = %v, want nil when the job already succeeded", err)
	}
	job, _ := jobs.Get("update-1")
	if job.State != Succeeded {
		t.Errorf("job state = %s, want it to remain Succeeded", job.State)
	}
	if _, ok, _ := LoadPending(path); ok {
		t.Error("marker must still be cleared")
	}
}

// TestVerifyPendingDoesNotClaimSuccessWhenActivationNeverHappened covers the
// gap between WritePending and host.Activate() flipping the symlink: if
// power is lost in that window, the next boot finds a marker naming a
// release that host.ActiveRelease() does not agree with — whatever was
// current before staging is still current, and it wasn't touched by the
// failed activation attempt. A naive health check against that release
// passes trivially (it's the old release; it was fine before), so without a
// mismatch check the operator would be told the pushed release verified
// when it never even started running.
// TestVerifyPendingPersistsOutcomeForEveryTerminalDecision covers the
// remaining terminal paths record() can take beyond success and a clean
// rollback: no-previous-release and abandoned. Each must leave a readable
// Outcome behind, not just a job-store entry, since the job store is keyed
// by a job ID the laptop cannot reliably reconstruct.
func TestVerifyPendingPersistsOutcomeForEveryTerminalDecision(t *testing.T) {
	t.Run("no previous release", func(t *testing.T) {
		host := newHost()
		host.active = "v2"
		host.healthErr = errors.New("kismet is not active")
		path := filepath.Join(t.TempDir(), "pending.json")
		outcomePath := filepath.Join(filepath.Dir(path), "outcome.json")
		if err := WritePending(path, Pending{Version: "v2", Previous: "", JobID: "update-1"}); err != nil {
			t.Fatal(err)
		}
		v := NewVerifier(host, NewMemoryJobs(), path, 10*time.Millisecond, outcomePath)

		if _, err := v.VerifyPending(); !errors.Is(err, ErrNoPreviousRelease) {
			t.Fatalf("VerifyPending() error = %v, want ErrNoPreviousRelease", err)
		}
		outcome, ok, err := LoadOutcome(outcomePath)
		if err != nil || !ok {
			t.Fatalf("LoadOutcome() = %#v, %v, %v, want a persisted outcome", outcome, ok, err)
		}
		if outcome.State != string(Failed) || !strings.Contains(outcome.Message, "no previous release") {
			t.Errorf("outcome = %#v, want failed, mentioning no previous release", outcome)
		}
	})

	t.Run("abandoned attempt", func(t *testing.T) {
		host := newHost()
		host.active = "v2"
		path := filepath.Join(t.TempDir(), "pending.json")
		outcomePath := filepath.Join(filepath.Dir(path), "outcome.json")
		if err := WritePending(path, Pending{Version: "v2", Previous: "v1", JobID: "update-1", Attempts: 1}); err != nil {
			t.Fatal(err)
		}
		v := NewVerifier(host, NewMemoryJobs(), path, time.Second, outcomePath)

		if _, err := v.VerifyPending(); !errors.Is(err, ErrVerificationAbandoned) {
			t.Fatalf("VerifyPending() error = %v, want ErrVerificationAbandoned", err)
		}
		outcome, ok, err := LoadOutcome(outcomePath)
		if err != nil || !ok {
			t.Fatalf("LoadOutcome() = %#v, %v, %v, want a persisted outcome", outcome, ok, err)
		}
		if outcome.State != string(Failed) || !strings.Contains(outcome.Message, "abandoned") {
			t.Errorf("outcome = %#v, want failed, mentioning abandoned", outcome)
		}
	})

	t.Run("activation never happened", func(t *testing.T) {
		host := newHost()
		host.active = "v1"
		path := filepath.Join(t.TempDir(), "pending.json")
		outcomePath := filepath.Join(filepath.Dir(path), "outcome.json")
		if err := WritePending(path, Pending{Version: "v2", Previous: "v1", JobID: "update-1"}); err != nil {
			t.Fatal(err)
		}
		v := NewVerifier(host, NewMemoryJobs(), path, time.Second, outcomePath)

		if _, err := v.VerifyPending(); !errors.Is(err, ErrActivationNeverHappened) {
			t.Fatalf("VerifyPending() error = %v, want ErrActivationNeverHappened", err)
		}
		outcome, ok, err := LoadOutcome(outcomePath)
		if err != nil || !ok {
			t.Fatalf("LoadOutcome() = %#v, %v, %v, want a persisted outcome", outcome, ok, err)
		}
		if outcome.State != string(Failed) || !strings.Contains(outcome.Message, "UPDATE_NOT_ACTIVATED") {
			t.Errorf("outcome = %#v, want failed, mentioning UPDATE_NOT_ACTIVATED", outcome)
		}
	})
}

func TestVerifyPendingDoesNotClaimSuccessWhenActivationNeverHappened(t *testing.T) {
	host := newHost()
	host.active = "v1" // current symlink never got flipped to v2
	path := filepath.Join(t.TempDir(), "pending.json")
	if err := WritePending(path, Pending{Version: "v2", Previous: "v1", JobID: "update-1"}); err != nil {
		t.Fatal(err)
	}
	jobs := NewMemoryJobs()
	v := NewVerifier(host, jobs, path, time.Second, filepath.Join(filepath.Dir(path), "outcome.json"))

	_, err := v.VerifyPending()
	if !errors.Is(err, ErrActivationNeverHappened) {
		t.Fatalf("VerifyPending() error = %v, want ErrActivationNeverHappened", err)
	}
	if host.rolledBack != 0 {
		t.Errorf("rolled back %d times, but nothing was ever activated to roll back from", host.rolledBack)
	}
	if host.active != "v1" {
		t.Errorf("active = %q, want it left alone at the release that was already running", host.active)
	}
	job, _ := jobs.Get("update-1")
	if job.State != Failed {
		t.Errorf("job state = %s, want Failed (not Succeeded — the release never actually ran)", job.State)
	}
	if job.State == Succeeded {
		t.Error("job falsely reports the pushed release verified")
	}
	if !strings.Contains(job.Message, "v2") || !strings.Contains(job.Message, "v1") {
		t.Errorf("job message = %q, want it to name both the pending and the actually-active release so an operator can tell this apart from a failed health check", job.Message)
	}
	if _, ok, _ := LoadPending(path); ok {
		t.Error("marker must be cleared even though activation never happened")
	}
}
