package lifecycle

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

type fakeHost struct {
	arch         string
	bookworm     bool
	storageMB    int
	ethernet     bool
	radios       int
	gps          bool
	configs      map[string]string
	backups      []string
	commands     []string
	healthErr    error
	healthHook   func()
	payload      []byte
	staged       []string
	active       string
	activated    []string
	activateHook func()
	rolledBack   int
	rollbackHook func()
	rollbackErr  error
}

func (h *fakeHost) Architecture() string              { return h.arch }
func (h *fakeHost) IsBookworm() bool                  { return h.bookworm }
func (h *fakeHost) FreeStorageMB() int                { return h.storageMB }
func (h *fakeHost) HasEthernet(name string) bool      { return h.ethernet && name == "eth0" }
func (h *fakeHost) RadioCount() int                   { return h.radios }
func (h *fakeHost) GPSVisible() bool                  { return h.gps }
func (h *fakeHost) Config(path string) (string, bool) { v, ok := h.configs[path]; return v, ok }
func (h *fakeHost) Backup(paths []string) error       { h.backups = append(h.backups, paths...); return nil }
func (h *fakeHost) Run(_ context.Context, command string) error {
	h.commands = append(h.commands, command)
	return nil
}
func (h *fakeHost) HealthCheck() error {
	if h.healthHook != nil {
		h.healthHook()
	}
	return h.healthErr
}
func (h *fakeHost) Fetch(_ context.Context, _ string) ([]byte, error) { return h.payload, nil }
func (h *fakeHost) Stage(version string, _ []byte) error {
	h.staged = append(h.staged, version)
	return nil
}
func (h *fakeHost) ActiveRelease() string { return h.active }
func (h *fakeHost) Activate(version string) error {
	if h.activateHook != nil {
		h.activateHook()
	}
	h.activated = append(h.activated, version)
	h.active = version
	return nil
}
func (h *fakeHost) Rollback(version string) error {
	if h.rollbackHook != nil {
		h.rollbackHook()
	}
	h.rolledBack++
	if h.rollbackErr != nil {
		return h.rollbackErr
	}
	h.active = version
	return nil
}

func newHost() *fakeHost {
	return &fakeHost{arch: "arm64", bookworm: true, storageMB: 4096, ethernet: true, radios: 1, gps: true, configs: map[string]string{}}
}

func TestProvisionRequiresConfirmationForExistingUserConfig(t *testing.T) {
	host := newHost()
	host.configs["/etc/kismet/kismet.conf"] = "user-managed=true"
	jobs := NewMemoryJobs()
	workflow := NewProvisioner(host, jobs)

	job, err := workflow.Run(context.Background(), ProvisionRequest{ID: "provision-1"})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if job.State != NeedsInput {
		t.Fatalf("state = %s, want %s", job.State, NeedsInput)
	}
	if len(job.ChangedPaths) != 1 || job.ChangedPaths[0] != "/etc/kismet/kismet.conf" {
		t.Fatalf("changed paths = %#v", job.ChangedPaths)
	}
	if len(host.commands) != 0 {
		t.Fatalf("commands executed without confirmation: %#v", host.commands)
	}
}

func TestProvisionIsResumableAndIdempotent(t *testing.T) {
	host := newHost()
	jobs := NewMemoryJobs()
	workflow := NewProvisioner(host, jobs)
	req := ProvisionRequest{ID: "provision-2", ConfirmConfigChanges: true}

	first, err := workflow.Run(context.Background(), req)
	if err != nil {
		t.Fatalf("first Run() error = %v", err)
	}
	if first.State != Succeeded {
		t.Fatalf("first state = %s", first.State)
	}
	commandCount := len(host.commands)
	second, err := workflow.Run(context.Background(), req)
	if err != nil {
		t.Fatalf("second Run() error = %v", err)
	}
	if second.State != Succeeded {
		t.Fatalf("second state = %s", second.State)
	}
	if len(host.commands) != commandCount {
		t.Fatalf("idempotent retry ran commands: %d -> %d", commandCount, len(host.commands))
	}
}

func TestProvisionInstallsPackagesBeforeRequiringGPS(t *testing.T) {
	// A bare Pi has no gpsd until the packages step installs it, so the GPS
	// gate must come after installation rather than in preflight.
	host := newHost()
	host.gps = false
	workflow := NewProvisioner(host, NewMemoryJobs())

	job, err := workflow.Run(context.Background(), ProvisionRequest{ID: "provision-gps", ConfirmConfigChanges: true})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if job.State != Failed || job.Phase != "hardware" {
		t.Fatalf("job state = %s phase = %s, want failed/hardware", job.State, job.Phase)
	}
	if !strings.Contains(job.Message, "GPS") {
		t.Errorf("message = %q, want it to mention GPS", job.Message)
	}
	if len(host.commands) < 3 {
		t.Fatalf("expected packages/configure/services to run before the GPS gate, got %#v", host.commands)
	}
}

func TestProvisionRequiresRadioAfterInstall(t *testing.T) {
	host := newHost()
	host.radios = 0
	workflow := NewProvisioner(host, NewMemoryJobs())

	job, err := workflow.Run(context.Background(), ProvisionRequest{ID: "provision-radio", ConfirmConfigChanges: true})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if job.State != Failed || job.Phase != "hardware" {
		t.Fatalf("job state = %s phase = %s, want failed/hardware", job.State, job.Phase)
	}
	if !strings.Contains(job.Message, "radio") {
		t.Errorf("message = %q, want it to mention the radio", job.Message)
	}
}

func TestProvisionRechecksHardwareOnRetry(t *testing.T) {
	// The hardware gate is a check, not a checkpoint: plugging the GPS in and
	// retrying the same request ID must succeed rather than skip the gate.
	host := newHost()
	host.gps = false
	jobs := NewMemoryJobs()
	workflow := NewProvisioner(host, jobs)
	req := ProvisionRequest{ID: "provision-retry", ConfirmConfigChanges: true}

	if _, err := workflow.Run(context.Background(), req); err != nil {
		t.Fatalf("first Run() error = %v", err)
	}
	host.gps = true

	job, err := workflow.Run(context.Background(), req)
	if err != nil {
		t.Fatalf("second Run() error = %v", err)
	}
	if job.State != Succeeded {
		t.Fatalf("job = %#v, want succeeded once GPS appeared", job)
	}
}

func TestProvisionConfiguresWithTheAgentsOwnSubcommand(t *testing.T) {
	host := newHost()
	workflow := NewProvisioner(host, NewMemoryJobs())

	if _, err := workflow.Run(context.Background(), ProvisionRequest{ID: "provision-cfg", ConfirmConfigChanges: true}); err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	want := "bottle-agent configure --preserve-existing --backup-created"
	for _, command := range host.commands {
		if command == want {
			return
		}
	}
	t.Fatalf("configure step ran %#v, want %q", host.commands, want)
}

func TestProvisionRejectsUnsupportedHardware(t *testing.T) {
	host := newHost()
	host.arch = "amd64"
	workflow := NewProvisioner(host, NewMemoryJobs())
	job, err := workflow.Run(context.Background(), ProvisionRequest{ID: "provision-3", ConfirmConfigChanges: true})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if job.State != Failed || !strings.Contains(job.Message, "arm64") {
		t.Fatalf("job = %#v", job)
	}
}

func TestUpdateRejectsDigestMismatchBeforeStaging(t *testing.T) {
	host := newHost()
	host.payload = []byte("tampered release")
	workflow := NewUpdater(host, NewMemoryJobs(), func(ReleaseManifest) error { return nil })
	_, err := workflow.Run(context.Background(), UpdateRequest{ID: "update-1", Manifest: ReleaseManifest{Version: "v2", URL: "https://updates.example/v2", SHA256: strings.Repeat("0", 64)}})
	if !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("Run() error = %v, want ErrDigestMismatch", err)
	}
	if len(host.staged) != 0 {
		t.Fatalf("staged a corrupt release: %#v", host.staged)
	}
}

func TestUpdateRollsBackWhenHealthCheckFails(t *testing.T) {
	host := newHost()
	host.active = "v1"
	host.payload = []byte("release-v2")
	host.healthErr = errors.New("agent unavailable")
	workflow := NewUpdater(host, NewMemoryJobs(), func(ReleaseManifest) error { return nil })
	_, err := workflow.Run(context.Background(), UpdateRequest{ID: "update-2", Manifest: ReleaseManifest{Version: "v2", URL: "https://updates.example/v2", SHA256: SHA256(host.payload)}})
	if !errors.Is(err, ErrUpdateRolledBack) {
		t.Fatalf("Run() error = %v", err)
	}
	if host.active != "v1" || host.rolledBack != 1 {
		t.Fatalf("rollback = active %q, calls %d", host.active, host.rolledBack)
	}
}

func TestUpdatePreservesStateBeforeActivation(t *testing.T) {
	host := newHost()
	host.active = "v1"
	host.payload = []byte("release-v2")
	workflow := NewUpdater(host, NewMemoryJobs(), func(ReleaseManifest) error { return nil })
	job, err := workflow.Run(context.Background(), UpdateRequest{ID: "update-3", Manifest: ReleaseManifest{Version: "v2", URL: "https://updates.example/v2", SHA256: SHA256(host.payload)}})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if job.State != Succeeded {
		t.Fatalf("state = %s", job.State)
	}
	joined := strings.Join(host.backups, ",")
	for _, path := range []string{"/var/lib/bottle-agent", "/var/log/bottle-agent", "/etc/bottle-agent/config.yaml"} {
		if !strings.Contains(joined, path) {
			t.Errorf("backup paths = %q, missing %s", joined, path)
		}
	}
}

func TestApplyPushedStagesAndActivatesAfterDigestCheck(t *testing.T) {
	host := newHost()
	host.active = "v1"
	marker := filepath.Join(t.TempDir(), "pending.json")
	u := NewPushUpdater(host, NewMemoryJobs(), marker)
	payload := []byte("new agent binary")

	job, err := u.ApplyPushed(context.Background(), PushedRelease{
		JobID: "update-1", Version: "v2", SHA256: SHA256(payload), Payload: payload,
	})
	if err != nil {
		t.Fatalf("ApplyPushed() error = %v", err)
	}
	if job.State != Running || job.Phase != "activating" {
		t.Errorf("job = %#v, want running/activating (verification happens after restart)", job)
	}
	if len(host.staged) != 1 || host.staged[0] != "v2" {
		t.Errorf("staged = %#v", host.staged)
	}
	if len(host.activated) != 1 || host.activated[0] != "v2" {
		t.Errorf("activated = %#v", host.activated)
	}
	pending, ok, _ := LoadPending(marker)
	if !ok || pending.Version != "v2" || pending.Previous != "v1" || pending.JobID != "update-1" {
		t.Errorf("pending = %#v, ok = %v", pending, ok)
	}
}

func TestApplyPushedRejectsADigestMismatchBeforeStaging(t *testing.T) {
	host := newHost()
	marker := filepath.Join(t.TempDir(), "pending.json")
	u := NewPushUpdater(host, NewMemoryJobs(), marker)

	_, err := u.ApplyPushed(context.Background(), PushedRelease{
		JobID: "update-2", Version: "v2", SHA256: strings.Repeat("0", 64), Payload: []byte("tampered"),
	})
	if !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("ApplyPushed() error = %v, want ErrDigestMismatch", err)
	}
	if len(host.staged) != 0 {
		t.Errorf("staged a payload that failed its digest: %#v", host.staged)
	}
	if _, ok, _ := LoadPending(marker); ok {
		t.Error("wrote a pending marker for a rejected payload")
	}
}

func TestApplyPushedBacksUpStateBeforeActivating(t *testing.T) {
	host := newHost()
	u := NewPushUpdater(host, NewMemoryJobs(), filepath.Join(t.TempDir(), "pending.json"))
	payload := []byte("binary")

	if _, err := u.ApplyPushed(context.Background(), PushedRelease{
		JobID: "update-3", Version: "v2", SHA256: SHA256(payload), Payload: payload,
	}); err != nil {
		t.Fatal(err)
	}

	if len(host.backups) == 0 {
		t.Error("no backup was taken before activation")
	}
}

func TestApplyPushedRequiresACompleteRequest(t *testing.T) {
	u := NewPushUpdater(newHost(), NewMemoryJobs(), filepath.Join(t.TempDir(), "pending.json"))

	for _, req := range []PushedRelease{
		{Version: "v2", SHA256: "x", Payload: []byte("b")},
		{JobID: "u", SHA256: "x", Payload: []byte("b")},
		{JobID: "u", Version: "v2", Payload: []byte("b")},
	} {
		if _, err := u.ApplyPushed(context.Background(), req); err == nil {
			t.Errorf("ApplyPushed(%#v) error = nil, want a validation error", req)
		}
	}
}

// TestApplyPushedWritesTheMarkerBeforeActivating pins the ordering guarantee
// itself, rather than just its end state: the marker must already be on disk
// with the right content at the moment Activate is called, not merely by the
// time ApplyPushed returns. If power is lost inside host.Activate (which is
// exactly the restart that can kill this process), the marker must already
// be durable. A reordering inside applyRelease that moved the marker write
// after Activate would not be caught by asserting only the final state, since
// the fake host's Activate always succeeds — this test catches it by
// inspecting the marker from inside the hook Activate runs.
func TestApplyPushedWritesTheMarkerBeforeActivating(t *testing.T) {
	host := newHost()
	host.active = "v1"
	marker := filepath.Join(t.TempDir(), "pending.json")
	u := NewPushUpdater(host, NewMemoryJobs(), marker)
	payload := []byte("new agent binary")

	var sawPending Pending
	var sawOK bool
	host.activateHook = func() {
		sawPending, sawOK, _ = LoadPending(marker)
	}

	if _, err := u.ApplyPushed(context.Background(), PushedRelease{
		JobID: "update-1", Version: "v2", SHA256: SHA256(payload), Payload: payload,
	}); err != nil {
		t.Fatalf("ApplyPushed() error = %v", err)
	}

	if !sawOK {
		t.Fatal("marker was not present at the moment Activate was called")
	}
	if sawPending.Version != "v2" || sawPending.Previous != "v1" || sawPending.JobID != "update-1" {
		t.Errorf("marker seen during Activate = %#v, want version v2, previous v1, job update-1", sawPending)
	}
}
