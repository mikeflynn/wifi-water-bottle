package tui

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

// TestUpdateViewReportsEachPhase pins the phase-by-phase narration an
// operator watches while an update runs: built version, the expected
// restart, then the verified outcome.
func TestUpdateViewReportsEachPhase(t *testing.T) {
	m := newUpdateModel(&engine{clients: &clientHolder{}})

	m, _ = m.Update(updateBuiltMsg{version: "v2", size: 9 << 20})
	if !strings.Contains(m.View(), "v2") {
		t.Errorf("view does not show the built version:\n%s", m.View())
	}

	m, _ = m.Update(updatePushedMsg{})
	if !strings.Contains(strings.ToLower(m.View()), "restart") {
		t.Errorf("view does not explain the expected restart:\n%s", m.View())
	}

	m, _ = m.Update(updateVerifiedMsg{version: "v2", state: "succeeded"})
	if !strings.Contains(m.View(), "succeeded") {
		t.Errorf("view does not report the verified outcome:\n%s", m.View())
	}
}

// TestUpdateViewSurfacesARollback pins the single most important thing the
// update screen ever displays: a rollback must be plainly visible, never
// folded into a generic "update finished" message.
func TestUpdateViewSurfacesARollback(t *testing.T) {
	m := newUpdateModel(&engine{clients: &clientHolder{}})
	m, _ = m.Update(updateVerifiedMsg{version: "v2", state: "failed", message: "UPDATE_ROLLED_BACK: staged release failed health checks; prior release restored"})

	if !strings.Contains(m.View(), "UPDATE_ROLLED_BACK") {
		t.Errorf("a rollback must be visible, not swallowed:\n%s", m.View())
	}
}

// TestUpdateViewSurfacesABuildFailure pins that a failed local build (e.g.
// the go toolchain erroring out) is reported inline rather than leaving the
// operator staring at a screen that looks like nothing happened.
func TestUpdateViewSurfacesABuildFailure(t *testing.T) {
	m := newUpdateModel(&engine{clients: &clientHolder{}})
	m, _ = m.Update(updateBuiltMsg{err: errors.New("go build failed: exit status 1")})

	if !strings.Contains(m.View(), "go build failed") {
		t.Errorf("view does not surface the build failure:\n%s", m.View())
	}
}

// TestUpdateViewSurfacesAPushFailure pins that a push rejected by the Pi
// (e.g. digest mismatch, unpaired laptop) is reported, distinct from a
// restart in progress.
func TestUpdateViewSurfacesAPushFailure(t *testing.T) {
	m := newUpdateModel(&engine{clients: &clientHolder{}})
	m, _ = m.Update(updateBuiltMsg{version: "v2", size: 1024})
	m, _ = m.Update(updatePushedMsg{err: errors.New("agent_push rejected")})

	if !strings.Contains(m.View(), "agent_push rejected") {
		t.Errorf("view does not surface the push failure:\n%s", m.View())
	}
	if strings.Contains(strings.ToLower(m.View()), "waiting for it to come back") {
		t.Errorf("a failed push must not claim the agent is restarting:\n%s", m.View())
	}
}

// TestUpdateViewOmitsStrayOutcomeLineOnABareAwaitError pins that a bare
// AwaitRestart error (e.g. a genuine timeout with no recorded outcome)
// does not print an empty "outcome: " line above the real error — there is
// nothing to report beyond the error itself.
func TestUpdateViewOmitsStrayOutcomeLineOnABareAwaitError(t *testing.T) {
	m := newUpdateModel(&engine{clients: &clientHolder{}})
	m, _ = m.Update(updateVerifiedMsg{version: "v2", err: errors.New("agent did not come back on version v2 within 2m0s")})

	view := m.View()
	if strings.Contains(view, "outcome:") {
		t.Errorf("view shows a stray outcome line with nothing to report:\n%s", view)
	}
	if !strings.Contains(view, "agent did not come back") {
		t.Errorf("view does not surface the await error:\n%s", view)
	}
}

// TestUpdateBKeyBuildsAndShowsProgress pins that pressing b starts a build
// and the screen does not sit there looking frozen while it runs.
func TestUpdateBKeyBuildsAndShowsProgress(t *testing.T) {
	m := newUpdateModel(newEngine(t.Context(), AppDeps{}))
	m, cmd := m.Update(keyMsgRune('b'))
	if cmd == nil {
		t.Fatal("expected pressing b to return a build command")
	}
	if m.phase != updatePhaseBuilding {
		t.Fatalf("phase = %v, want updatePhaseBuilding", m.phase)
	}
	if !strings.Contains(strings.ToLower(m.View()), "building") {
		t.Errorf("view does not show build progress:\n%s", m.View())
	}
}

// TestUpdateBKeyIgnoredWhileBusy pins that a second b press mid-build (or
// mid-push, mid-restart) does not kick off a second concurrent build.
func TestUpdateBKeyIgnoredWhileBusy(t *testing.T) {
	m := newUpdateModel(newEngine(t.Context(), AppDeps{}))
	m, _ = m.Update(keyMsgRune('b'))
	m, cmd := m.Update(keyMsgRune('b'))
	if cmd != nil {
		t.Fatal("expected a second b press mid-build to be ignored")
	}
}

// TestUpdateEnterAfterBuildRequestsTypedConfirm pins that submitting a built
// release still goes through the shared typed-confirm modal (retyping the
// version), the same gate provision and the old update flow both use.
func TestUpdateEnterAfterBuildRequestsTypedConfirm(t *testing.T) {
	m := newUpdateModel(newEngine(t.Context(), AppDeps{}))
	m, _ = m.Update(updateBuiltMsg{version: "v2", size: 1024, payload: []byte("binary")})

	m, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("expected enter after a build to request the confirm modal")
	}
	confirmMsg, ok := findRequestConfirmMsg(cmd())
	if !ok {
		t.Fatalf("cmd() did not yield a requestConfirmMsg (possibly nested in a batch)")
	}
	if confirmMsg.confirm.typedGate != "v2" {
		t.Errorf("typedGate = %q, want the built version %q", confirmMsg.confirm.typedGate, "v2")
	}
	// The screen must not jump to "pushing" just because the confirm modal
	// opened — nothing is in flight yet, and doing so is exactly what left
	// a canceled confirm stuck (see TestUpdateCancelingConfirmLeavesScreenReadyToRetry).
	if m.phase != updatePhaseBuilt {
		t.Fatalf("phase = %v, want updatePhaseBuilt (nothing is pushing until the modal is actually confirmed)", m.phase)
	}
}

// TestUpdateCancelingConfirmLeavesScreenReadyToRetry pins the fix for a
// canceled confirm getting the screen stuck showing "pushing release to the
// Pi..." forever: opening the modal (enter, while built) must not itself
// start the push. Confirming does — this test simulates a cancel simply by
// never invoking the onConfirm cmd the modal was handed (exactly what
// happens on esc or a mismatched retype: confirmModel.update never calls
// it) — and checks the screen is still in a state where enter works again.
func TestUpdateCancelingConfirmLeavesScreenReadyToRetry(t *testing.T) {
	m := newUpdateModel(newEngine(t.Context(), AppDeps{}))
	m, _ = m.Update(updateBuiltMsg{version: "v2", size: 1024, payload: []byte("binary")})

	m, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("expected enter to request the confirm modal")
	}
	// Cancel: the onConfirm cmd inside the requestConfirmMsg is never run.

	if m.phase != updatePhaseBuilt {
		t.Fatalf("phase = %v after a canceled confirm, want updatePhaseBuilt", m.phase)
	}
	if strings.Contains(strings.ToLower(m.View()), "pushing") {
		t.Errorf("view claims a push is in progress after a cancel:\n%s", m.View())
	}

	// enter must work again, proving the screen isn't stuck "busy".
	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("expected enter to request the confirm modal again after a cancel")
	}
}

// TestUpdateEnterBeforeABuildIsIgnored pins that there is nothing to confirm
// until a build has produced a version to push.
func TestUpdateEnterBeforeABuildIsIgnored(t *testing.T) {
	m := newUpdateModel(newEngine(t.Context(), AppDeps{}))
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd != nil {
		t.Fatal("expected enter with nothing built yet to do nothing")
	}
}

// findRequestConfirmMsg unwraps a tea.BatchMsg (the "b"/"enter" handlers
// batch requestConfirm or a build/push tea.Cmd together with a spinner tick
// so the screen keeps animating) to find the requestConfirmMsg within.
func findRequestConfirmMsg(msg tea.Msg) (requestConfirmMsg, bool) {
	if c, ok := msg.(requestConfirmMsg); ok {
		return c, true
	}
	batch, ok := msg.(tea.BatchMsg)
	if !ok {
		return requestConfirmMsg{}, false
	}
	for _, cmd := range batch {
		if cmd == nil {
			continue
		}
		if c, ok := findRequestConfirmMsg(cmd()); ok {
			return c, true
		}
	}
	return requestConfirmMsg{}, false
}

func TestFindRepoRootLocatesTheCheckoutFromASubdirectory(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "bottle-agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(root, "bottle-tui", "internal", "tui")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}

	orig, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(orig) })
	if err := os.Chdir(sub); err != nil {
		t.Fatal(err)
	}

	got, err := findRepoRoot()
	if err != nil {
		t.Fatalf("findRepoRoot() error = %v", err)
	}
	// Resolve symlinks (e.g. macOS /tmp -> /private/tmp) before comparing.
	wantReal, _ := filepath.EvalSymlinks(root)
	gotReal, _ := filepath.EvalSymlinks(got)
	if gotReal != wantReal {
		t.Errorf("findRepoRoot() = %q, want %q", got, root)
	}
}

func TestFindRepoRootErrorsWhenThereIsNoBottleAgentAbove(t *testing.T) {
	dir := t.TempDir()
	orig, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(orig) })
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}

	if _, err := findRepoRoot(); err == nil {
		t.Fatal("findRepoRoot() error = nil, want an error with no bottle-agent checkout above")
	}
}
