// Package lifecycle provides the durable, idempotent provisioning and release-update
// workflow used by bottle-agent. Privileged commands are deliberately represented by
// narrow host operations; the laptop never receives arbitrary shell access.
package lifecycle

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"
)

type State string

const (
	Queued     State = "queued"
	Running    State = "running"
	Succeeded  State = "succeeded"
	Failed     State = "failed"
	NeedsInput State = "needs_input"
)

var (
	ErrDigestMismatch   = errors.New("release digest mismatch")
	ErrUpdateRolledBack = errors.New("update rolled back after failed health check")
)

type Job struct {
	ID           string
	Kind         string
	State        State
	Phase        string
	Message      string
	ChangedPaths []string
	Completed    map[string]bool
	UpdatedAt    time.Time
	// Digest is the SHA-256 of the payload this update job applied (or is
	// applying). It is what genuine idempotency is keyed on for pushed
	// releases: JobID alone is derived from the version string, and `git
	// describe --tags --always --dirty` is identical across rebuilds of a
	// dirty tree, so a same-version re-push is a normal development-loop
	// event, not proof the bytes are unchanged.
	Digest string
}

type Jobs interface {
	Get(id string) (Job, bool)
	Put(Job)
}

type MemoryJobs struct {
	mu   sync.Mutex
	jobs map[string]Job
}

func NewMemoryJobs() *MemoryJobs { return &MemoryJobs{jobs: map[string]Job{}} }
func (m *MemoryJobs) Get(id string) (Job, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[id]
	return cloneJob(j), ok
}
func (m *MemoryJobs) Put(j Job) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j.UpdatedAt = time.Now().UTC()
	m.jobs[j.ID] = cloneJob(j)
}
func cloneJob(j Job) Job {
	j.ChangedPaths = append([]string(nil), j.ChangedPaths...)
	completed := j.Completed
	j.Completed = map[string]bool{}
	for k, v := range completed {
		j.Completed[k] = v
	}
	return j
}

type Host interface {
	Architecture() string
	IsBookworm() bool
	FreeStorageMB() int
	HasEthernet(string) bool
	RadioCount() int
	GPSVisible() bool
	Config(string) (string, bool)
	Backup([]string) error
	Run(context.Context, string) error
	HealthCheck() error
	Fetch(context.Context, string) ([]byte, error)
	Stage(string, []byte) error
	// VerifyStaged smoke-runs a staged release before it is ever activated.
	// It must be called, and must succeed, before applyRelease writes any
	// pending marker or calls Activate: boot verification (Verifier) only
	// runs inside the NEW agent process, so a binary that can't even exec
	// would otherwise leave the Pi with no verifier and no rollback path.
	VerifyStaged(version string) error
	ActiveRelease() string
	Activate(string) error
	Rollback(string) error
}

type ProvisionRequest struct {
	ID                   string
	ConfirmConfigChanges bool
}

type Provisioner struct {
	host Host
	jobs Jobs
}

func NewProvisioner(host Host, jobs Jobs) *Provisioner { return &Provisioner{host: host, jobs: jobs} }

var protectedConfigPaths = []string{"/etc/kismet/kismet.conf", "/etc/bottle-agent/config.yaml"}

func (p *Provisioner) Run(ctx context.Context, req ProvisionRequest) (Job, error) {
	if req.ID == "" {
		return Job{}, errors.New("provision request id is required")
	}
	job, ok := p.jobs.Get(req.ID)
	if !ok {
		job = Job{ID: req.ID, Kind: "provision", State: Queued, Completed: map[string]bool{}}
	}
	if job.State == Succeeded {
		return job, nil
	}
	if err := p.preflight(); err != nil {
		job.State, job.Phase, job.Message = Failed, "preflight", err.Error()
		p.jobs.Put(job)
		return job, nil
	}
	if !job.Completed["backup"] {
		var changed []string
		for _, path := range protectedConfigPaths {
			if _, exists := p.host.Config(path); exists {
				changed = append(changed, path)
			}
		}
		if len(changed) > 0 && !req.ConfirmConfigChanges {
			job.State, job.Phase, job.Message, job.ChangedPaths = NeedsInput, "confirm_config", "existing configuration will be backed up; explicit confirmation required", changed
			p.jobs.Put(job)
			return job, nil
		}
		if err := p.host.Backup(append([]string(nil), protectedConfigPaths...)); err != nil {
			return p.fail(job, "backup", err)
		}
		job.Completed["backup"] = true
	}
	steps := []struct{ checkpoint, command string }{
		{"packages", "apt-get install --yes kismet gpsd nftables"},
		{"configure", "bottle-agent configure --preserve-existing --backup-created"},
		{"services", "systemctl enable --now bottle-agent kismet"},
	}
	for _, step := range steps {
		if job.Completed[step.checkpoint] {
			continue
		}
		job.State, job.Phase = Running, step.checkpoint
		p.jobs.Put(job)
		if err := p.host.Run(ctx, step.command); err != nil {
			return p.fail(job, step.checkpoint, err)
		}
		job.Completed[step.checkpoint] = true
	}
	// The hardware gate is deliberately not a checkpoint: it runs on every
	// attempt, so plugging in a missing GPS or radio and retrying the same
	// request ID re-evaluates it instead of skipping it.
	if err := p.hardware(); err != nil {
		return p.fail(job, "hardware", err)
	}
	if err := p.host.HealthCheck(); err != nil {
		return p.fail(job, "health", err)
	}
	job.Completed["health"], job.State, job.Phase, job.Message = true, Succeeded, "complete", "provisioning completed; mTLS, loopback Kismet, radios, GPS, and service health verified"
	p.jobs.Put(job)
	return job, nil
}

func (p *Provisioner) preflight() error {
	if p.host.Architecture() != "arm64" {
		return fmt.Errorf("unsupported architecture %q: Raspberry Pi arm64 required", p.host.Architecture())
	}
	if !p.host.IsBookworm() {
		return errors.New("Raspberry Pi OS Bookworm is required")
	}
	if p.host.FreeStorageMB() < 2048 {
		return errors.New("at least 2048 MB free storage is required")
	}
	if !p.host.HasEthernet("eth0") {
		return errors.New("required management interface eth0 is unavailable")
	}
	return nil
}

// hardware gates on the capture hardware itself. It runs after the packages
// and configure steps, not in preflight: a bare Pi has no gpsd listening
// until provisioning installs and enables it.
func (p *Provisioner) hardware() error {
	if p.host.RadioCount() == 0 {
		return errors.New("no supported radio is visible")
	}
	if !p.host.GPSVisible() {
		return errors.New("GPS is not visible")
	}
	return nil
}
func (p *Provisioner) fail(job Job, phase string, err error) (Job, error) {
	job.State, job.Phase, job.Message = Failed, phase, err.Error()
	p.jobs.Put(job)
	return job, nil
}

type ReleaseManifest struct{ Version, URL, SHA256 string }
type UpdateRequest struct {
	ID       string
	Manifest ReleaseManifest
}
type ManifestVerifier func(ReleaseManifest) error

type Updater struct {
	host   Host
	jobs   Jobs
	verify ManifestVerifier
	// markerPath is only used by the pushed-release path (ApplyPushed): it is
	// where the Pending trial marker is written before activation, for the
	// Verifier to pick up at the next start. The manifest path leaves it
	// empty and runs its own health check inline instead.
	markerPath string
}

func NewUpdater(host Host, jobs Jobs, verify ManifestVerifier) *Updater {
	return &Updater{host: host, jobs: jobs, verify: verify}
}

// NewPushUpdater builds an Updater for the pushed-release path: a paired
// laptop hands over a binary directly (over the already-authenticated
// connection), rather than a signed manifest pointing at a URL. markerPath is
// where ApplyPushed records the trial Pending marker that Verifier reads at
// the next start.
func NewPushUpdater(host Host, jobs Jobs, markerPath string) *Updater {
	return &Updater{host: host, jobs: jobs, markerPath: markerPath}
}

func (u *Updater) Run(ctx context.Context, req UpdateRequest) (Job, error) {
	if req.ID == "" || req.Manifest.Version == "" || req.Manifest.URL == "" || req.Manifest.SHA256 == "" {
		return Job{}, errors.New("update request requires id and complete manifest")
	}
	if prior, ok := u.jobs.Get(req.ID); ok && prior.State == Succeeded {
		return prior, nil
	}
	job := Job{ID: req.ID, Kind: "update", State: Running, Completed: map[string]bool{}}
	u.jobs.Put(job)
	if u.verify == nil {
		return u.fail(job, "verify_manifest", errors.New("no signed manifest verifier configured"))
	}
	if err := u.verify(req.Manifest); err != nil {
		return u.fail(job, "verify_manifest", err)
	}
	payload, err := u.host.Fetch(ctx, req.Manifest.URL)
	if err != nil {
		return u.fail(job, "download", err)
	}
	if SHA256(payload) != req.Manifest.SHA256 {
		return u.fail(job, "verify_digest", ErrDigestMismatch)
	}
	previous := u.host.ActiveRelease()
	job, err = u.applyRelease(job, req.Manifest.Version, payload, nil)
	if err != nil {
		return job, err
	}
	if err := u.host.HealthCheck(); err != nil {
		if rollbackErr := u.host.Rollback(previous); rollbackErr != nil {
			return u.fail(job, "rollback", fmt.Errorf("health check failed: %w; rollback failed: %v", err, rollbackErr))
		}
		job.State, job.Phase, job.Message = Failed, "rolled_back", "UPDATE_ROLLED_BACK: staged release failed health checks; prior release restored"
		u.jobs.Put(job)
		return job, ErrUpdateRolledBack
	}
	job.State, job.Phase, job.Message = Succeeded, "complete", "update activated after signed-manifest, digest, and health checks"
	u.jobs.Put(job)
	return job, nil
}
func (u *Updater) fail(job Job, phase string, err error) (Job, error) {
	job.State, job.Phase, job.Message = Failed, phase, err.Error()
	u.jobs.Put(job)
	return job, err
}

// applyRelease is the host-effecting middle shared by the manifest path
// (Run) and the pushed-release path (ApplyPushed): back up preserved state,
// stage the payload, then activate. It reports job state through u.fail on
// error, so callers only need to propagate a non-nil error.
//
// The two paths diverge on either side of this: Run gets there via a signed
// manifest and fetch, and follows activation with an inline health check and
// rollback, because it isn't the one being restarted by its own activation.
// ApplyPushed gets there via a digest-checked payload handed over directly,
// and needs to record something (the Pending trial marker) after staging but
// strictly before activation — activation restarts this very process, so
// nothing after the Activate call is guaranteed to run. beforeActivate is the
// hook for that: nil for the manifest path, and the marker write for the
// pushed path.
func (u *Updater) applyRelease(job Job, version string, payload []byte, beforeActivate func(*Job) error) (Job, error) {
	preserved := []string{"/var/lib/bottle-agent", "/var/lib/bottle-agent/exports", "/var/log/bottle-agent", "/etc/bottle-agent/config.yaml"}
	if err := u.host.Backup(preserved); err != nil {
		return u.fail(job, "backup", err)
	}
	if err := u.host.Stage(version, payload); err != nil {
		return u.fail(job, "stage", err)
	}
	// Smoke-run the staged binary before anything commits to it: this is the
	// only gate standing between a corrupt or wrong-architecture push and a
	// bricked Pi, since boot verification only runs inside the process that
	// would replace this one. It must run before beforeActivate (which, on
	// the pushed path, writes the pending marker) and before Activate.
	if err := u.host.VerifyStaged(version); err != nil {
		return u.fail(job, "smoke_test", fmt.Errorf("staged release rejected before activation: %w", err))
	}
	if beforeActivate != nil {
		if err := beforeActivate(&job); err != nil {
			return u.fail(job, "stage", err)
		}
	}
	if err := u.host.Activate(version); err != nil {
		return u.fail(job, "activate", err)
	}
	return job, nil
}

// PushedRelease is a binary handed over by a paired laptop. The mTLS pairing
// is the trust root here; the digest guards the transfer, not the source.
type PushedRelease struct {
	JobID   string
	Version string
	SHA256  string
	Payload []byte
}

// ApplyPushed verifies, stages, marks and activates. It deliberately returns
// while the job is still running: activating restarts this process, so the
// outcome is decided by Verifier.VerifyPending at the next start and reported
// through Status.
func (u *Updater) ApplyPushed(ctx context.Context, r PushedRelease) (Job, error) {
	if r.JobID == "" || r.Version == "" || r.SHA256 == "" || len(r.Payload) == 0 {
		return Job{}, errors.New("pushed release requires job id, version, digest, and payload")
	}
	// A prior Succeeded job with the SAME digest is a true retry: the exact
	// bytes already applied, so redoing the work would be pointless (and, on
	// the pushed path, would restart the agent for nothing). A prior
	// Succeeded job with a DIFFERENT digest is not a retry at all — it's a
	// fresh push that happens to share a version string, which `git describe
	// --tags --always --dirty` produces for every rebuild of a dirty tree.
	// Falling through in that case is what makes re-pushing after further
	// edits actually take effect instead of silently reporting stale success.
	if prior, ok := u.jobs.Get(r.JobID); ok && prior.State == Succeeded && prior.Digest == r.SHA256 {
		return prior, nil
	}
	job := Job{ID: r.JobID, Kind: "update", State: Running, Phase: "verify_digest", Digest: r.SHA256, Completed: map[string]bool{}}
	u.jobs.Put(job)

	if SHA256(r.Payload) != r.SHA256 {
		return u.fail(job, "verify_digest", ErrDigestMismatch)
	}

	previous := u.host.ActiveRelease()
	job, err := u.applyRelease(job, r.Version, r.Payload, func(j *Job) error {
		// The marker must exist before the symlink flips: if power is lost
		// between the two, the next start finds a marker for a release that
		// is not current, verifies it, and reconciles.
		if err := WritePending(u.markerPath, Pending{Version: r.Version, Previous: previous, JobID: r.JobID, ActivatedAt: time.Now().UTC()}); err != nil {
			return err
		}
		j.State, j.Phase, j.Message = Running, "activating", "release staged; restarting to verify"
		u.jobs.Put(*j)
		return nil
	})
	if err != nil {
		if job.Phase == "activate" {
			// The marker was written (beforeActivate ran) but Activate itself
			// failed, so this process is still alive to clean up: nothing is
			// on trial, there's nothing for the next start to verify.
			_ = ClearPending(u.markerPath)
		}
		return job, err
	}
	return job, nil
}

func SHA256(payload []byte) string { sum := sha256.Sum256(payload); return hex.EncodeToString(sum[:]) }
