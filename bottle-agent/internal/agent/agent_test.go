package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/captures"
	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/controlplane"
	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/eventbus"
	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/lifecycle"
)

// fakeHost is a minimal lifecycle.Host satisfying only what Provisioner
// needs for these tests, mirroring the style of lifecycle_test.go's own
// unexported fakeHost (not reusable across packages).
type fakeHost struct{}

func (fakeHost) Architecture() string                          { return "arm64" }
func (fakeHost) IsBookworm() bool                              { return true }
func (fakeHost) FreeStorageMB() int                            { return 4096 }
func (fakeHost) HasEthernet(name string) bool                  { return name == "eth0" }
func (fakeHost) RadioCount() int                               { return 1 }
func (fakeHost) GPSVisible() bool                              { return true }
func (fakeHost) Config(string) (string, bool)                  { return "", false }
func (fakeHost) Backup([]string) error                         { return nil }
func (fakeHost) HealthCheck() error                            { return nil }
func (fakeHost) Fetch(context.Context, string) ([]byte, error) { return nil, nil }
func (fakeHost) Stage(string, []byte) error                    { return nil }
func (fakeHost) VerifyStaged(string) error                     { return nil }
func (fakeHost) ActiveRelease() string                         { return "" }
func (fakeHost) Activate(string) error                         { return nil }
func (fakeHost) Rollback(string) error                         { return nil }

type fakeRunner struct {
	commands []string
	err      error
}

func (r *fakeRunner) Run(_ context.Context, command string) error {
	r.commands = append(r.commands, command)
	return r.err
}

// combinedHost adds Run (promoted from *fakeRunner) to fakeHost so it
// satisfies lifecycle.Host too.
type combinedHost struct {
	fakeHost
	*fakeRunner
}

func newHandler() (*Handler, *fakeRunner, *eventbus.Bus) {
	runner := &fakeRunner{}
	host := combinedHost{fakeRunner: runner}
	jobs := lifecycle.NewMemoryJobs()
	provisioner := lifecycle.NewProvisioner(host, jobs)
	bus := eventbus.New(50)
	return New(provisioner, runner, bus), runner, bus
}

func TestProvisionDecodesPayloadAndPublishesJobEvent(t *testing.T) {
	h, _, bus := newHandler()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := bus.Subscribe(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}

	payload, _ := json.Marshal(struct{ RequestID string }{RequestID: "provision-1"})
	job, err := h.Provision(context.Background(), payload, true)
	if err != nil {
		t.Fatalf("Provision() error = %v", err)
	}
	if job.State != lifecycle.Succeeded {
		t.Fatalf("job state = %s, want Succeeded", job.State)
	}

	select {
	case event := <-ch:
		if event.Kind != "provision_succeeded" {
			t.Fatalf("unexpected event kind: %s", event.Kind)
		}
	default:
		t.Fatalf("expected a published event")
	}
}

func TestProvisionRejectsMalformedPayload(t *testing.T) {
	h, _, _ := newHandler()
	_, err := h.Provision(context.Background(), json.RawMessage(`not-json`), true)
	if err == nil {
		t.Fatalf("expected decode error")
	}
}

// TestUpdateAlwaysRejectsAndConfirmationIsCheckedFirst pins that the
// typed-JSON (version, channel) Update path never succeeds — updates only
// arrive via agent_push now — and that an unconfirmed call is rejected on
// that basis before Update ever looks at whether it would otherwise proceed.
func TestUpdateAlwaysRejectsAndConfirmationIsCheckedFirst(t *testing.T) {
	h, _, _ := newHandler()
	if _, err := h.Update(context.Background(), nil, true); err == nil {
		t.Fatalf("expected Update to always reject; it is no longer a valid entry point for an update")
	}
	_, err := h.Update(context.Background(), nil, false)
	if err == nil {
		t.Fatalf("expected confirmation-required error to take precedence")
	}
	if !strings.Contains(err.Error(), "confirmation") {
		t.Fatalf("expected the unconfirmed-call error to mention confirmation, got: %v", err)
	}
}

// TestUpdateDirectsCallersToAgentPush pins the actual replacement text: the
// old "update channel resolution is not implemented yet" stub message is
// gone, and Update's error concretely names agent_push as where updates now
// go, rather than just failing to contain the word "implemented".
func TestUpdateDirectsCallersToAgentPush(t *testing.T) {
	h, _, _ := newHandler()

	_, err := h.Update(context.Background(), nil, true)
	if err == nil {
		t.Fatal("expected Update to reject")
	}
	if !strings.Contains(err.Error(), "agent_push") {
		t.Fatalf("expected Update's error to name agent_push, got: %v", err)
	}
	if strings.Contains(err.Error(), "not implemented") {
		t.Fatalf("Update still reports the old stub error: %v", err)
	}
}

// TestPushReleaseDelegatesToTheConfiguredUpdater exercises PushRelease's
// happy path end to end through a real *lifecycle.Updater backed by a fake
// host, confirming the handler actually wires the payload through rather
// than merely not returning the old stub text.
func TestPushReleaseDelegatesToTheConfiguredUpdater(t *testing.T) {
	h, _, _ := newHandler()
	markerPath := filepath.Join(t.TempDir(), "pending-release.json")
	jobs := lifecycle.NewMemoryJobs()
	updater := lifecycle.NewPushUpdater(combinedHost{fakeRunner: &fakeRunner{}}, jobs, markerPath)
	h.SetUpdater(updater)

	binary := []byte("agent binary bytes")
	job, err := h.PushRelease(context.Background(), "v2", lifecycle.SHA256(binary), binary)
	if err != nil {
		t.Fatalf("PushRelease() error = %v", err)
	}
	if job.State != lifecycle.Running {
		t.Fatalf("job state = %s, want Running (ApplyPushed returns before activation completes)", job.State)
	}
	if _, err := os.Stat(markerPath); err != nil {
		t.Fatalf("expected a pending marker to be written: %v", err)
	}
}

func TestPushReleaseFailsClearlyWithoutAConfiguredUpdater(t *testing.T) {
	h, _, _ := newHandler()
	if _, err := h.PushRelease(context.Background(), "v2", "deadbeef", []byte("binary")); err == nil {
		t.Fatal("expected an error when no updater is configured")
	}
}

func TestSurveyStartAndStopRunCommandsAndPublishEvents(t *testing.T) {
	h, runner, bus := newHandler()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := bus.Subscribe(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}

	if err := h.Survey(context.Background(), true, true); err != nil {
		t.Fatalf("Survey(start) error = %v", err)
	}
	status, _ := h.Status(context.Background())
	if status.Survey != "running" {
		t.Fatalf("status.Survey = %q, want running", status.Survey)
	}

	if err := h.Survey(context.Background(), false, true); err != nil {
		t.Fatalf("Survey(stop) error = %v", err)
	}
	status, _ = h.Status(context.Background())
	if status.Survey != "idle" {
		t.Fatalf("status.Survey = %q, want idle", status.Survey)
	}

	if len(runner.commands) != 2 || runner.commands[0] != "systemctl start kismet" || runner.commands[1] != "systemctl stop kismet" {
		t.Fatalf("unexpected commands: %#v", runner.commands)
	}

	for i := 0; i < 2; i++ {
		select {
		case <-ch:
		default:
			t.Fatalf("expected %d published survey events", 2)
		}
	}
}

func TestSurveyRequiresConfirmation(t *testing.T) {
	h, runner, _ := newHandler()
	if err := h.Survey(context.Background(), true, false); err == nil {
		t.Fatalf("expected confirmation-required error")
	}
	if len(runner.commands) != 0 {
		t.Fatalf("expected no command to run without confirmation")
	}
}

func TestSetGPSFixPublishesEventOnTransitionAndUpdatesStatus(t *testing.T) {
	h, _, bus := newHandler()
	ctx := context.Background()
	events, err := bus.Subscribe(ctx, 0)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	h.SetGPSFix(true)

	select {
	case e := <-events:
		if e.Kind != "gps_fix_acquired" {
			t.Fatalf("expected gps_fix_acquired, got %s", e.Kind)
		}
	default:
		t.Fatal("expected an event to be published")
	}

	status, err := h.Status(ctx)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if !status.GPSFix {
		t.Fatal("expected Status().GPSFix to be true")
	}
}

func TestSetGPSFixDoesNotRepublishOnNoChange(t *testing.T) {
	h, _, bus := newHandler()
	ctx := context.Background()
	h.SetGPSFix(true)

	events, err := bus.Subscribe(ctx, 1) // after the first (setup) event
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	h.SetGPSFix(true) // no transition, should not publish

	select {
	case e := <-events:
		t.Fatalf("expected no event on unchanged fix state, got %+v", e)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestShutdownPublishesEventAndRunsPoweroff(t *testing.T) {
	h, runner, bus := newHandler()
	ctx := context.Background()
	events, err := bus.Subscribe(ctx, 0)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	if err := h.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}

	if len(runner.commands) != 1 || runner.commands[0] != "systemctl poweroff" {
		t.Fatalf("expected systemctl poweroff to run, got %v", runner.commands)
	}

	select {
	case e := <-events:
		if e.Kind != "power_button_shutdown" {
			t.Fatalf("expected power_button_shutdown, got %s", e.Kind)
		}
	default:
		t.Fatal("expected an event to be published")
	}
}

func TestSurveyPublishesErrorEventOnCommandFailure(t *testing.T) {
	h, runner, bus := newHandler()
	runner.err = errors.New("systemctl failed")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := bus.Subscribe(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}

	if err := h.Survey(context.Background(), true, true); err == nil {
		t.Fatalf("expected Survey to propagate the command error")
	}
	select {
	case event := <-ch:
		if event.Severity != "error" || event.Kind != "survey_start_error" {
			t.Fatalf("unexpected event: %+v", event)
		}
	default:
		t.Fatalf("expected an error event to be published")
	}
}

func TestStatusCarriesKismetCredentialsToPairedLaptops(t *testing.T) {
	h, _, _ := newHandler()
	h.SetKismetCredentials(func() (string, string) { return "bottle", "s3cret" })

	status, err := h.Status(context.Background())
	if err != nil {
		t.Fatalf("Status() error = %v", err)
	}
	if status.KismetUsername != "bottle" || status.KismetPassword != "s3cret" {
		t.Errorf("status = %#v, want the Kismet web login the tunnel needs", status)
	}
}

func TestStatusOmitsKismetCredentialsBeforeConfiguration(t *testing.T) {
	h, _, _ := newHandler()

	status, err := h.Status(context.Background())
	if err != nil {
		t.Fatalf("Status() error = %v", err)
	}
	if status.KismetUsername != "" || status.KismetPassword != "" {
		t.Errorf("status = %#v, want empty credentials on an unconfigured Pi", status)
	}
}

func TestStatusReportsTheRunningVersionAndLastUpdate(t *testing.T) {
	h, _, _ := newHandler()
	h.SetReleaseInfo(func() (string, string, *controlplane.UpdateOutcome) {
		return "v0.2.0", "v0.2.0", &controlplane.UpdateOutcome{Version: "v0.2.0", State: "succeeded", Message: "activated"}
	})

	status, err := h.Status(context.Background())
	if err != nil {
		t.Fatalf("Status() error = %v", err)
	}
	if status.Version != "v0.2.0" || status.ActiveRelease != "v0.2.0" {
		t.Errorf("status = %#v", status)
	}
	if status.LastUpdate == nil || status.LastUpdate.State != "succeeded" {
		t.Errorf("LastUpdate = %#v", status.LastUpdate)
	}
}

func TestStatusOmitsReleaseInfoWhenUnset(t *testing.T) {
	h, _, _ := newHandler()

	status, err := h.Status(context.Background())
	if err != nil {
		t.Fatalf("Status() error = %v", err)
	}
	if status.Version != "" || status.LastUpdate != nil {
		t.Errorf("status = %#v, want empty release info", status)
	}
}

func TestCapturesListsFromTheConfiguredStore(t *testing.T) {
	h, _, _ := newHandler()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Kismet-1.wiglecsv"), []byte("rows"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.SetCaptureStore(captures.Store{Dir: dir})

	files, err := h.Captures(context.Background())
	if err != nil {
		t.Fatalf("Captures() error = %v", err)
	}
	if len(files) != 1 || files[0].Name != "Kismet-1.wiglecsv" {
		t.Fatalf("Captures() = %#v", files)
	}
}

func TestCapturesIsEmptyBeforeAStoreIsConfigured(t *testing.T) {
	h, _, _ := newHandler()

	files, err := h.Captures(context.Background())
	if err != nil {
		t.Fatalf("Captures() error = %v", err)
	}
	if len(files) != 0 {
		t.Errorf("Captures() = %#v, want empty", files)
	}
}

func TestCaptureOpenRefusesAnUnlistedName(t *testing.T) {
	h, _, _ := newHandler()
	h.SetCaptureStore(captures.Store{Dir: t.TempDir()})

	if _, _, err := h.CaptureOpen(context.Background(), "../etc/shadow"); err == nil {
		t.Error("CaptureOpen() error = nil, want a rejection")
	}
}
