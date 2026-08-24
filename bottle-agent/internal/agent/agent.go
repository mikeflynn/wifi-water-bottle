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
// It does not yet hold a *lifecycle.Updater: Update() below is a stub. Doing
// real updates requires resolving a (version, channel) pair into a signed
// lifecycle.ReleaseManifest{URL, SHA256}, which needs a release-publishing
// format and hosting story that doesn't exist yet — deliberately out of
// scope for Pi-side bootstrap. lifecycle.Updater is otherwise ready to be
// wired in (see lifecycle.NewUpdater) once that exists.
type Handler struct {
	provisioner *lifecycle.Provisioner
	runner      Runner
	bus         *eventbus.Bus

	mu          sync.Mutex
	surveyState string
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
	read := h.kismetCredentials
	readRelease := h.releaseInfo
	h.mu.Unlock()
	status := controlplane.Status{Ready: true, Survey: survey, Message: "bottle-agent running"}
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

func (h *Handler) Update(ctx context.Context, payload json.RawMessage, confirm bool) (lifecycle.Job, error) {
	if !confirm {
		return lifecycle.Job{}, errors.New("explicit confirmation is required for updates")
	}
	// NOTE: resolving a (version, channel) request into a signed
	// lifecycle.ReleaseManifest{URL, SHA256} is not implemented yet — there
	// is no release-publishing pipeline for it to verify against.
	// lifecycle.Updater (see lifecycle.NewUpdater) is otherwise ready to be
	// wired in once that exists.
	return lifecycle.Job{}, errors.New("update channel resolution is not implemented yet")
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
