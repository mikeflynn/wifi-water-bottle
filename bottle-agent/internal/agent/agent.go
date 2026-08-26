// Package agent wires lifecycle.Provisioner/Updater, survey control, and the
// event bus into a concrete controlplane.Handler.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/captures"
	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/controlplane"
	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/eventbus"
	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/lifecycle"
)

// Runner is the subset of lifecycle.Host used to start/stop the Kismet
// survey; *host.Host already satisfies this.
type Runner interface {
	Run(ctx context.Context, command string) error
}

// Handler implements controlplane.Handler.
//
// Updates arrive as a release binary pushed directly over the control plane
// connection (the agent_push wire op; see PushRelease), not as a signed
// manifest pointing at a URL — there is no release-publishing/hosting story
// for the latter, and none is needed for the former. Update() is the older
// typed-JSON (version, channel) entry point; it is kept only to point
// callers at agent_push instead of resolving anything itself.
type Handler struct {
	provisioner *lifecycle.Provisioner
	runner      Runner
	bus         *eventbus.Bus

	mu          sync.Mutex
	surveyState string
	// gpsFix is the latest GPS lock state reported by the gpsd fix watcher
	// wired in main.go. It is read on Status and drives the dashboard's
	// gps line.
	gpsFix bool
	// updater applies a pushed release. Nil until SetUpdater is called (and
	// in tests that never configure one), in which case PushRelease reports
	// a clear "no updater configured" error rather than a nil-pointer panic.
	updater *lifecycle.Updater
	// kismetCredentials is read on every Status call rather than cached, so
	// provisioning a Pi mid-session surfaces the new login without a restart.
	kismetCredentials func() (username, password string)
	// captureStore is the Kismet log directory this agent serves files from.
	// Zero value means "not configured yet", which lists as empty rather than
	// erroring: a Pi that has never surveyed is a normal state.
	captureStore captures.Store
	// releaseInfo is read on every Status call rather than cached, so an
	// activation that lands on disk surfaces without a restart. It is also
	// how the laptop learns an update's outcome at all: activating a new
	// release restarts the agent mid-request, so the original response
	// never arrives.
	releaseInfo func() (version, active string, last *controlplane.UpdateOutcome)
}

// SetKismetCredentials installs the source of the Kismet web login reported
// by Status. Without it, Status simply reports no credentials.
func (h *Handler) SetKismetCredentials(read func() (string, string)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.kismetCredentials = read
}

// SetUpdater installs the *lifecycle.Updater PushRelease delegates to.
// Without it, PushRelease reports a clear "no updater configured" error.
func (h *Handler) SetUpdater(updater *lifecycle.Updater) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.updater = updater
}

// SetReleaseInfo installs the source of the running version, active release,
// and last update outcome reported by Status. Without it, Status simply
// reports no release info.
func (h *Handler) SetReleaseInfo(read func() (version, active string, last *controlplane.UpdateOutcome)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.releaseInfo = read
}

func New(provisioner *lifecycle.Provisioner, runner Runner, bus *eventbus.Bus) *Handler {
	return &Handler{provisioner: provisioner, runner: runner, bus: bus, surveyState: "idle"}
}

func (h *Handler) Status(context.Context) (controlplane.Status, error) {
	h.mu.Lock()
	survey := h.surveyState
	gpsFix := h.gpsFix
	read := h.kismetCredentials
	readRelease := h.releaseInfo
	h.mu.Unlock()
	status := controlplane.Status{Ready: true, Survey: survey, GPSFix: gpsFix, Message: "bottle-agent running"}
	if read != nil {
		status.KismetUsername, status.KismetPassword = read()
	}
	if readRelease != nil {
		status.Version, status.ActiveRelease, status.LastUpdate = readRelease()
	}
	return status, nil
}

type provisionPayload struct{ RequestID string }

func (h *Handler) Provision(ctx context.Context, payload json.RawMessage, confirm bool) (lifecycle.Job, error) {
	var req provisionPayload
	if err := json.Unmarshal(payload, &req); err != nil {
		return lifecycle.Job{}, fmt.Errorf("decode provision request: %w", err)
	}
	job, err := h.provisioner.Run(ctx, lifecycle.ProvisionRequest{ID: req.RequestID, ConfirmConfigChanges: confirm})
	h.publishJob("provision", req.RequestID, job, err)
	return job, err
}

// Update is the older typed-JSON (version, channel) update entry point. It
// never resolves anything itself: updates are pushed directly as a binary
// over the agent_push wire op (see PushRelease), which this simply directs
// callers to.
func (h *Handler) Update(ctx context.Context, payload json.RawMessage, confirm bool) (lifecycle.Job, error) {
	if !confirm {
		return lifecycle.Job{}, errors.New("explicit confirmation is required for updates")
	}
	return lifecycle.Job{}, errors.New("update by channel/version is not supported; push the release binary via agent_push instead")
}

// PushRelease is the agent_push wire op's handler: it hands a release binary
// received directly over the control plane connection to the configured
// *lifecycle.Updater for staging and activation.
func (h *Handler) PushRelease(ctx context.Context, version, sha256Hex string, payload []byte) (lifecycle.Job, error) {
	h.mu.Lock()
	updater := h.updater
	h.mu.Unlock()
	if updater == nil {
		return lifecycle.Job{}, errors.New("no updater is configured")
	}
	return updater.ApplyPushed(ctx, lifecycle.PushedRelease{
		JobID:   "update-" + version,
		Version: version,
		SHA256:  sha256Hex,
		Payload: payload,
	})
}

func (h *Handler) Survey(ctx context.Context, start bool, confirm bool) error {
	if !confirm {
		return errors.New("explicit confirmation is required for survey control")
	}
	action, command, newState := "stop", "systemctl stop kismet", "idle"
	if start {
		action, command, newState = "start", "systemctl start kismet", "running"
	}
	if err := h.runner.Run(ctx, command); err != nil {
		h.bus.Publish("error", "survey", "survey_"+action+"_error", map[string]any{"error": err.Error()})
		return err
	}
	h.mu.Lock()
	h.surveyState = newState
	h.mu.Unlock()
	h.bus.Publish("info", "survey", "survey_"+action, map[string]any{"state": newState})
	return nil
}

// SetGPSFix records the current GPS fix state and publishes a
// gps_fix_acquired/gps_fix_lost event on each transition. Called by the
// gpsd fix watcher wired in main.go.
func (h *Handler) SetGPSFix(fix bool) {
	h.mu.Lock()
	changed := h.gpsFix != fix
	h.gpsFix = fix
	h.mu.Unlock()
	if !changed {
		return
	}
	kind := "gps_fix_lost"
	if fix {
		kind = "gps_fix_acquired"
	}
	h.bus.Publish("info", "gps", kind, map[string]any{"fix": fix})
}

// Shutdown publishes a power_button_shutdown event, then runs a clean
// poweroff. Called by the GPIO power button watcher wired in main.go.
func (h *Handler) Shutdown(ctx context.Context) error {
	h.bus.Publish("warn", "power", "power_button_shutdown", map[string]any{})
	return h.runner.Run(ctx, "systemctl poweroff")
}

func (h *Handler) Events(ctx context.Context, lastSequence uint64) (<-chan controlplane.Event, error) {
	return h.bus.Subscribe(ctx, lastSequence)
}

// SetCaptureStore installs the directory captures are listed and served from.
func (h *Handler) SetCaptureStore(store captures.Store) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.captureStore = store
}

func (h *Handler) Captures(context.Context) ([]captures.File, error) {
	h.mu.Lock()
	store := h.captureStore
	h.mu.Unlock()
	if store.Dir == "" {
		return nil, nil
	}
	return store.List()
}

func (h *Handler) CaptureOpen(_ context.Context, name string) (io.ReadCloser, captures.File, error) {
	h.mu.Lock()
	store := h.captureStore
	h.mu.Unlock()
	if store.Dir == "" {
		return nil, captures.File{}, errors.New("no capture directory is configured")
	}
	return store.Open(name)
}

func (h *Handler) publishJob(kind, requestID string, job lifecycle.Job, err error) {
	if err != nil {
		h.bus.Publish("error", "lifecycle", kind+"_error", map[string]any{"request_id": requestID, "error": err.Error()})
		return
	}
	severity := "info"
	if job.State == lifecycle.Failed {
		severity = "error"
	}
	h.bus.Publish(severity, "lifecycle", kind+"_"+strings.ToLower(string(job.State)), map[string]any{
		"request_id": job.ID,
		"state":      string(job.State),
		"phase":      job.Phase,
		"message":    job.Message,
	})
}

var _ controlplane.Handler = (*Handler)(nil)
