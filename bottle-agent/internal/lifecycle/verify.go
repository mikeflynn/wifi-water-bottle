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
}

func NewVerifier(host Host, jobs Jobs, markerPath string, window time.Duration) *Verifier {
	return &Verifier{host: host, jobs: jobs, markerPath: markerPath, window: window, interval: time.Second}
}

func (v *Verifier) VerifyPending() (Pending, error) {
	pending, ok, err := LoadPending(v.markerPath)
	if err != nil || !ok {
		return Pending{}, err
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
				return pending, ClearPending(v.markerPath)
			}
		}
		v.record(pending, Failed, "update verification abandoned; release left as-is")
		_ = ClearPending(v.markerPath)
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
			_ = ClearPending(v.markerPath)
			return pending, fmt.Errorf("%w: %v", ErrNoPreviousRelease, err)
		}

		// Rollback ends in a service restart that SIGTERMs this very
		// process, so anything after the call may never run on a real Pi.
		// Record the outcome and clear the marker before calling it, not
		// after — otherwise a successful rollback looks, to the next boot
		// and to the operator's job store, like an abandoned attempt.
		v.record(pending, Failed, "UPDATE_ROLLED_BACK: staged release failed health checks; prior release restored")
		if clearErr := ClearPending(v.markerPath); clearErr != nil {
			return pending, clearErr
		}
		if rollbackErr := v.host.Rollback(pending.Previous); rollbackErr != nil {
			v.record(pending, Failed, fmt.Sprintf("health check failed: %v; rollback failed: %v", err, rollbackErr))
			return pending, fmt.Errorf("rollback failed: %w", rollbackErr)
		}
		return pending, ErrUpdateRolledBack
	}

	v.record(pending, Succeeded, "update activated and verified after restart")
	return pending, ClearPending(v.markerPath)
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
