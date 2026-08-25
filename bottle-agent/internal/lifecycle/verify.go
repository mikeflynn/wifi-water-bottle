package lifecycle

import (
	"errors"
	"fmt"
	"time"
)

// ErrVerificationAbandoned means a pending release was already verified once
// without reaching a conclusion. Retrying would risk a restart loop, so the
// marker is cleared and whatever release is linked keeps running.
var ErrVerificationAbandoned = errors.New("pending release verification abandoned after a prior attempt")

// ErrNoPreviousRelease means a staged release failed its health check but
// there is no prior release recorded to fall back to (the first release ever
// pushed to a Pi, or ActiveRelease() returned "" at activation time).
// Rolling back to "" would resolve to the releases directory itself rather
// than a real release and brick the host, so no rollback is attempted.
var ErrNoPreviousRelease = errors.New("staged release failed verification and there is no previous release to roll back to")

// ErrActivationNeverHappened means the marker names a release that
// host.ActiveRelease() does not agree with. The marker is written before
// Activate() flips the "current" symlink, so power loss in that gap leaves a
// marker for a release that was never actually switched to. Whatever IS
// current is presumably fine — it's what was running before the attempt —
// so this is reported distinctly from a failed health check: nothing ran
// unhealthy, the pushed release simply never took effect.
var ErrActivationNeverHappened = errors.New("pending release marker names a version that was never activated")

// Verifier runs at agent start, before the control plane serves. It is the
// other half of activation: staging and symlink-flipping happen before a
// restart, and this decides whether that release gets to stay. Verification
// can't happen at activation time because activation restarts the agent —
// the process that would run the health check is the one systemd just
// killed — so it has to happen on the next start instead.
type Verifier struct {
	host       Host
	jobs       Jobs
	markerPath string
	window     time.Duration
	interval   time.Duration
	// outcomePath is where record persists the terminal verdict of each
	// pending-release verification, so it's readable after the fact by
	// something that isn't the job store (see Outcome's doc comment for
	// why). Empty means "don't persist" — every existing caller that only
	// cares about the job-store side effect keeps working unchanged.
	outcomePath string
	// clear defaults to ClearPending. It's a field (not a direct call) so
	// tests can make it fail deterministically to pin the invariant that a
	// failure here must never skip an already-decided Rollback.
	clear func(string) error
}

func NewVerifier(host Host, jobs Jobs, markerPath string, window time.Duration, outcomePath string) *Verifier {
	return &Verifier{host: host, jobs: jobs, markerPath: markerPath, window: window, interval: time.Second, outcomePath: outcomePath, clear: ClearPending}
}

func (v *Verifier) VerifyPending() (Pending, error) {
	pending, ok, err := LoadPending(v.markerPath)
	if err != nil || !ok {
		return Pending{}, err
	}

	// The marker is written strictly before Activate() flips the "current"
	// symlink (see ApplyPushed). If power is lost in that gap, the release
	// named here was never switched to: ActiveRelease() still reports
	// whatever was running before. Health-checking that release would pass
	// trivially and — without this check — get reported as the pushed
	// release verifying successfully, when it never even started running.
	// This can only happen with Attempts == 0: an Attempts > 0 marker means
	// a prior boot already got past this check (Activate() must have run,
	// or this same check would have cleared the marker before Attempts was
	// ever persisted), so it's checked ahead of the abandoned-attempt logic.
	if active := v.host.ActiveRelease(); active != pending.Version {
		v.record(pending, Failed, fmt.Sprintf("UPDATE_NOT_ACTIVATED: pending release %s was never activated (currently running %s); release left as-is", pending.Version, active))
		_ = v.clear(v.markerPath)
		return pending, fmt.Errorf("%w: pending release %s, active release %s", ErrActivationNeverHappened, pending.Version, active)
	}

	if pending.Attempts > 0 {
		// Verification already ran once and didn't reach a conclusion
		// (e.g. the watchdog killed the process mid-check). Retrying would
		// risk an endless restart loop, so give up rather than try again or
		// roll back a release that may in fact be fine.
		//
		// One exception: if the health check actually succeeded and only the
		// marker cleanup was interrupted (crash between record() and
		// ClearPending in the success path below), the job already shows
		// Succeeded. Don't downgrade a good result to Failed — just finish
		// the interrupted cleanup.
		if pending.JobID != "" {
			if job, ok := v.jobs.Get(pending.JobID); ok && job.State == Succeeded {
				return pending, v.clear(v.markerPath)
			}
		}
		v.record(pending, Failed, "update verification abandoned; release left as-is")
		_ = v.clear(v.markerPath)
		return pending, fmt.Errorf("%w (version %s)", ErrVerificationAbandoned, pending.Version)
	}

	// Persist the attempt before checking, so a crash mid-check is visible
	// on the next start rather than repeating forever.
	pending.Attempts++
	if err := WritePending(v.markerPath, pending); err != nil {
		return pending, err
	}

	if err := v.healthy(); err != nil {
		if pending.Previous == "" {
			// Nothing recorded to fall back to: rolling back would target
			// the releases directory itself and brick the host, so don't.
			v.record(pending, Failed, fmt.Sprintf("health check failed: %v; no previous release to roll back to, release left as-is", err))
			_ = v.clear(v.markerPath)
			return pending, fmt.Errorf("%w: %v", ErrNoPreviousRelease, err)
		}

		// Rollback ends in a service restart that SIGTERMs this very
		// process, so anything after the call may never run on a real Pi.
		// Record the outcome and clear the marker before calling it, not
		// after — otherwise a successful rollback looks, to the next boot
		// and to the operator's job store, like an abandoned attempt.
		v.record(pending, Failed, "UPDATE_ROLLED_BACK: staged release failed health checks; prior release restored")
		// A failure here must not skip the rollback below: once we've
		// decided to roll back and said so in the job store, Rollback is
		// always attempted, even if clearing the marker itself failed (the
		// same flaky-storage conditions this hardening exists for could
		// cause exactly that). Fold the clear error into what's returned
		// rather than short-circuiting on it.
		clearErr := v.clear(v.markerPath)
		if rollbackErr := v.host.Rollback(pending.Previous); rollbackErr != nil {
			if clearErr != nil {
				// The marker's presence changes what the next boot does, so
				// a clear failure can't be dropped just because rollback
				// also failed: an operator diagnosing a doubly-failed host
				// needs both to predict what a power cycle will do.
				v.record(pending, Failed, fmt.Sprintf("health check failed: %v; rollback failed: %v; clear failed: %v", err, rollbackErr, clearErr))
				return pending, fmt.Errorf("rollback failed: %w; clear failed: %v", rollbackErr, clearErr)
			}
			v.record(pending, Failed, fmt.Sprintf("health check failed: %v; rollback failed: %v", err, rollbackErr))
			return pending, fmt.Errorf("rollback failed: %w", rollbackErr)
		}
		if clearErr != nil {
			return pending, fmt.Errorf("rolled back but failed to clear marker: %w", clearErr)
		}
		return pending, ErrUpdateRolledBack
	}

	v.record(pending, Succeeded, "update activated and verified after restart")
	return pending, v.clear(v.markerPath)
}

// healthy retries within the window: Kismet and gpsd may still be starting
// when the agent comes back up.
func (v *Verifier) healthy() error {
	deadline := time.Now().Add(v.window)
	var err error
	for {
		if err = v.host.HealthCheck(); err == nil {
			return nil
		}
		if !time.Now().Before(deadline) {
			return err
		}
		wait := v.interval
		if remaining := time.Until(deadline); remaining < wait {
			wait = remaining
		}
		if wait <= 0 {
			return err
		}
		time.Sleep(wait)
	}
}

func (v *Verifier) record(pending Pending, state State, message string) {
	// Persisted independently of the job store: the laptop has no reliable
	// way to know which job ID to ask about (JobID is derived from a version
	// string it may not have chosen this boot's marker's), but it always
	// knows to just read the last outcome. Best-effort — a write failure
	// here must not prevent the job-store record below, which is what
	// downstream job-ID-based lookups (and the abandoned-attempt "already
	// succeeded" check) depend on.
	if v.outcomePath != "" {
		_ = writeOutcome(v.outcomePath, Outcome{Version: pending.Version, State: string(state), Message: message})
	}
	if pending.JobID == "" {
		return
	}
	job, ok := v.jobs.Get(pending.JobID)
	if !ok {
		job = Job{ID: pending.JobID, Kind: "update", Completed: map[string]bool{}}
	}
	job.State, job.Phase, job.Message = state, "verify", message
	v.jobs.Put(job)
}
