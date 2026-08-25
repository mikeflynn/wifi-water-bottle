package tui

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/spinner"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/mikeflynn/wifi-water-bottle/bottle-tui/internal/controlplane"
	"github.com/mikeflynn/wifi-water-bottle/bottle-tui/internal/release"
)

// updatePhase is where the screen is in the build -> confirm -> push ->
// restart -> verify sequence. Unlike the old channel/version RPC path (whose
// agent-side handler now unconditionally errors — updates are pushed as a
// binary, not requested by name), every step here runs against the laptop
// or the Pi directly, so the screen narrates each one instead of showing a
// single spinner for the whole thing.
type updatePhase int

const (
	updatePhaseIdle updatePhase = iota
	updatePhaseBuilding
	updatePhaseBuilt
	updatePhasePushing
	updatePhaseAwaitingRestart
	updatePhaseVerified
)

type updateModel struct {
	eng     *engine
	spinner spinner.Model
	phase   updatePhase

	version string
	size    int64
	payload []byte

	state   string
	message string
	err     error
}

func newUpdateModel(eng *engine) updateModel {
	s := spinner.New()
	s.Spinner = spinner.Dot
	return updateModel{eng: eng, spinner: s}
}

// updateBuiltMsg reports the outcome of cross-compiling the agent locally.
// payload is carried out of band from the other two fields shown in the
// task brief's sketch (version, size) because it is only ever consumed
// programmatically (staged for the eventual push) — never rendered — and
// keeping it off the visible fields makes that distinction obvious at the
// call sites below.
type updateBuiltMsg struct {
	version string
	size    int64
	payload []byte
	err     error
}

// updatePushStartedMsg marks the moment a push actually begins — i.e. the
// confirm modal was accepted, not merely opened. It is dispatched as the
// first step of a tea.Sequence so the phase only ever moves to
// updatePhasePushing once there is a push in flight to show; that way,
// canceling the confirm modal (esc, or a mismatched retype) never runs this
// step at all and the screen simply stays in updatePhaseBuilt, ready for
// enter to be pressed again.
type updatePushStartedMsg struct{}

// updatePushedMsg reports whether the binary was accepted by the Pi. It is
// deliberately silent about what happens next: PushRelease returning
// successfully means the Pi has the release staged and is about to activate
// it, which restarts the agent process and drops the connection — that is
// expected, not an error, and is reported separately by updateVerifiedMsg
// once the Pi comes back.
//
// baseline is the Status.LastUpdate read immediately before PushRelease was
// called (nil if there was none). It has to travel through this message
// rather than being re-read later: AwaitRestart needs it to tell this
// push's eventual outcome apart from one already sitting on the Pi from an
// earlier attempt — see conclusiveOutcome's doc comment in
// controlplane/client.go for why that distinction matters and why it can't
// be read after the fact.
type updatePushedMsg struct {
	baseline *controlplane.UpdateOutcome
	// baselineActive is the ActiveRelease read at the same moment as
	// baseline, immediately before PushRelease. AwaitRestart needs it to
	// recognize a same-version, different-digest re-push: in that case
	// ActiveRelease already equals the pushed version at the very first
	// poll, before any restart has happened, so it can't be trusted alone.
	baselineActive string
	err            error
}

// updateVerifiedMsg carries the result of waiting for the Pi to come back
// after activating a pushed release: either the new version took over, or
// the health check failed and the Pi rolled back to the previous release.
// message is never summarized or dropped — a rollback's UPDATE_ROLLED_BACK
// message is the one thing this whole screen exists to surface.
type updateVerifiedMsg struct {
	version string
	state   string
	message string
	err     error
}

// findRepoRoot locates the checkout root (the directory containing
// bottle-agent) by walking upward from the working directory. bottle-tui is
// normally run from its own directory, but nothing guarantees that — it
// could be launched from the repo root, or via `go run` from either — so
// this searches instead of assuming the working directory is bottle-tui
// itself.
func findRepoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if info, statErr := os.Stat(filepath.Join(dir, "bottle-agent")); statErr == nil && info.IsDir() {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("could not locate the repo checkout (a bottle-agent directory) above %s", dir)
		}
		dir = parent
	}
}

func buildReleaseCmd(eng *engine) tea.Cmd {
	return func() tea.Msg {
		root, err := findRepoRoot()
		if err != nil {
			return updateBuiltMsg{err: err}
		}
		version, payload, err := release.Build(eng.ctx, root)
		if err != nil {
			return updateBuiltMsg{err: err}
		}
		return updateBuiltMsg{version: version, size: int64(len(payload)), payload: payload}
	}
}

func pushStartedCmd() tea.Msg { return updatePushStartedMsg{} }

func pushReleaseCmd(eng *engine, version string, payload []byte) tea.Cmd {
	return func() tea.Msg {
		client := eng.clients.get()
		if client == nil {
			return updatePushedMsg{err: errors.New("no paired profile loaded")}
		}
		// Read the baseline before PushRelease, not after: it has to reflect
		// whatever LastUpdate already existed BEFORE this push started, so
		// AwaitRestart can tell a genuinely new outcome apart from one this
		// same push just walked in on (e.g. a same-version retry after a
		// prior rollback — see conclusiveOutcome's doc comment).
		baselineStatus, err := client.Status(eng.ctx)
		if err != nil {
			return updatePushedMsg{err: fmt.Errorf("read status before push: %w", err)}
		}
		if _, err := client.PushRelease(eng.ctx, version, payload); err != nil {
			return updatePushedMsg{err: err}
		}
		return updatePushedMsg{baseline: baselineStatus.LastUpdate, baselineActive: baselineStatus.ActiveRelease}
	}
}

func awaitRestartCmd(eng *engine, version, baselineActive string, baseline *controlplane.UpdateOutcome) tea.Cmd {
	return func() tea.Msg {
		client := eng.clients.get()
		if client == nil {
			return updateVerifiedMsg{version: version, err: errors.New("no paired profile loaded")}
		}
		status, err := client.AwaitRestart(eng.ctx, version, baselineActive, baseline, 2*time.Second, 120*time.Second)
		if err != nil {
			return updateVerifiedMsg{version: version, err: err}
		}
		if status.LastUpdate == nil {
			return updateVerifiedMsg{version: status.ActiveRelease, state: "unknown"}
		}
		return updateVerifiedMsg{version: status.ActiveRelease, state: status.LastUpdate.State, message: status.LastUpdate.Message}
	}
}

func (m updateModel) busy() bool {
	return m.phase == updatePhaseBuilding || m.phase == updatePhasePushing || m.phase == updatePhaseAwaitingRestart
}

func (m updateModel) Update(msg tea.Msg) (updateModel, tea.Cmd) {
	switch msg := msg.(type) {
	case updateBuiltMsg:
		m.err = msg.err
		if msg.err != nil {
			m.phase = updatePhaseIdle
			return m, nil
		}
		m.phase = updatePhaseBuilt
		m.version = msg.version
		m.size = msg.size
		m.payload = msg.payload
		return m, nil
	case updatePushStartedMsg:
		m.phase = updatePhasePushing
		m.err = nil
		return m, m.spinner.Tick
	case updatePushedMsg:
		m.err = msg.err
		if msg.err != nil {
			m.phase = updatePhaseBuilt
			return m, nil
		}
		m.phase = updatePhaseAwaitingRestart
		return m, tea.Batch(awaitRestartCmd(m.eng, m.version, msg.baselineActive, msg.baseline), m.spinner.Tick)
	case updateVerifiedMsg:
		m.phase = updatePhaseVerified
		m.version = msg.version
		m.state = msg.state
		m.message = msg.message
		m.err = msg.err
		return m, nil
	case spinner.TickMsg:
		if !m.busy() {
			return m, nil
		}
		var cmd tea.Cmd
		m.spinner, cmd = m.spinner.Update(msg)
		return m, cmd
	case tea.KeyMsg:
		switch msg.String() {
		case "b":
			if m.busy() {
				return m, nil
			}
			m.phase = updatePhaseBuilding
			m.err = nil
			return m, tea.Batch(buildReleaseCmd(m.eng), m.spinner.Tick)
		case "enter":
			if m.phase != updatePhaseBuilt {
				return m, nil
			}
			version, payload := m.version, m.payload
			// Deliberately does not touch m.phase here: it only moves to
			// updatePhasePushing once updatePushStartedMsg fires, which
			// only happens if onConfirm actually runs. Canceling the modal
			// (esc, or a mismatched retype) must leave the screen exactly
			// as it was — still updatePhaseBuilt, ready for enter again —
			// not stuck showing a push that never started.
			c := newTypedConfirm(
				"Confirm update",
				fmt.Sprintf("This activates release %q on the Pi, with automatic rollback if the post-update health check fails. Retype the version to proceed.", version),
				version, true, tea.Sequence(pushStartedCmd, pushReleaseCmd(m.eng, version, payload)),
			)
			return m, requestConfirm(c)
		}
	}
	return m, nil
}

func (m updateModel) Focused() bool { return true }

func (m updateModel) View() string {
	out := styleTitle.Render("Update") + "\n\n"

	if m.version != "" {
		line := styleLabel.Render("version: ") + m.version
		if m.size > 0 {
			line += fmt.Sprintf(" (%s)", formatCaptureSize(m.size))
		}
		out += line + "\n\n"
	}

	switch m.phase {
	case updatePhaseBuilding:
		out += m.spinner.View() + " building agent binary from the local checkout..."
	case updatePhaseBuilt:
		out += styleDim.Render("press enter to confirm and push this release to the Pi (requires retyping the version)")
	case updatePhasePushing:
		out += m.spinner.View() + " pushing release to the Pi..."
	case updatePhaseAwaitingRestart:
		out += styleWarn.Render("pushed — the Pi is restarting to activate the release; the connection dropping now is expected, not an error. waiting for it to come back...")
	case updatePhaseVerified:
		// A bare AwaitRestart error (e.g. a genuine timeout) carries no
		// outcome at all — m.state is empty. Rendering "outcome: " in that
		// case would be a stray, meaningless line sitting above the actual
		// error printed below; skip it entirely when there is nothing to
		// report.
		if m.state != "" {
			out += renderUpdateOutcome(m.state, m.message)
		}
	default:
		out += styleDim.Render("press b to build the agent from the local checkout and stage a release to push")
	}

	if m.err != nil {
		out += "\n\n" + styleError.Render("error: "+m.err.Error())
	}
	return out
}

// renderUpdateOutcome renders the result of an update attempt once the Pi
// has come back after activating (or rolling back) a pushed release. A
// rollback must never be indistinguishable from a plain success: it gets
// the same styleError treatment as an outright failure, and its message —
// which starts with UPDATE_ROLLED_BACK — is always shown in full.
func renderUpdateOutcome(state, message string) string {
	style := updateOutcomeStyle(state, message)
	out := styleLabel.Render("outcome: ") + style.Render(state) + "\n"
	if message != "" {
		out += styleLabel.Render("message: ") + style.Render(message)
	}
	return out
}

// updateOutcomeStyle mirrors renderJob's fail/succeed classification in
// provision.go, plus an explicit check for UPDATE_ROLLED_BACK: state alone
// is "failed" either way, and a rollback must never render less alarmingly
// than any other failure just because the message is what carries the
// detail.
func updateOutcomeStyle(state, message string) lipgloss.Style {
	lower := strings.ToLower(state)
	switch {
	case strings.Contains(message, "UPDATE_ROLLED_BACK"), strings.Contains(lower, "rollback"), strings.Contains(lower, "fail"):
		return styleError
	case strings.Contains(lower, "complete"), strings.Contains(lower, "succeed"):
		return styleSuccess
	default:
		return styleWarn
	}
}
