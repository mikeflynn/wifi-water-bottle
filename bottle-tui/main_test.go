package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mikeflynn/wifi-water-bottle/bottle-tui/internal/controlplane"
	"github.com/mikeflynn/wifi-water-bottle/bottle-tui/internal/model"
	"github.com/mikeflynn/wifi-water-bottle/bottle-tui/internal/wigle"
)

func TestRenderLiveLogsRedactsPayloadAndReportsHistoryGap(t *testing.T) {
	events := make(chan controlplane.Event, 1)
	errs := make(chan error, 1)
	events <- controlplane.Event{Event: model.Event{
		Sequence:   4,
		OccurredAt: time.Date(2026, 8, 14, 9, 0, 0, 0, time.UTC),
		Severity:   model.SeverityInfo,
		Source:     "kismet",
		Kind:       "status",
		Payload:    map[string]any{"token": "must-not-print", "state": "running"},
	}}
	close(events)
	errs <- controlplane.ErrResyncRequired
	close(errs)

	var output bytes.Buffer
	if err := renderLiveLogs(context.Background(), &output, events, errs); err != nil {
		t.Fatal(err)
	}
	got := output.String()
	if !strings.Contains(got, "[REDACTED]") || strings.Contains(got, "must-not-print") {
		t.Fatalf("live log did not redact sensitive payload: %s", got)
	}
	if !strings.Contains(got, model.KindHistoryGap) {
		t.Fatalf("live log did not surface history gap: %s", got)
	}
}

// TestWigleUploadCSVInputRefusesWithoutConfirm pins the --confirm gate on the
// .wiglecsv pass-through path. It must never reach network code: if a future
// change reorders the branch so Upload runs before the confirm check, this
// test should fail rather than silently attempting a real WiGLE upload.
func TestWigleUploadCSVInputRefusesWithoutConfirm(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "Kismet-1.wiglecsv")
	csv := "WigleWifi-1.6,appRelease=0.1.0\nMAC,SSID,AuthMode\nde:ad:be:ef:00:01,example,[WPA2]\n"
	if err := os.WriteFile(input, []byte(csv), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	var out, errOut bytes.Buffer
	err := run([]string{"wigle", "upload", "--input", input}, strings.NewReader(""), &out, &errOut)
	if !errors.Is(err, wigle.ErrConfirmationRequired) {
		t.Fatalf("run() error = %v, want wigle.ErrConfirmationRequired", err)
	}
	if strings.Contains(out.String(), "transaction=") {
		t.Fatalf("upload without --confirm must never reach the network path, got output: %s", out.String())
	}
}

func TestControlCapturesRequiresASubcommand(t *testing.T) {
	var out, errOut bytes.Buffer
	if err := run([]string{"control", "captures"}, strings.NewReader(""), &out, &errOut); err == nil {
		t.Fatal("expected an error listing the captures subcommands")
	}
}

func TestControlCapturesFetchRequiresAName(t *testing.T) {
	var out, errOut bytes.Buffer
	err := run([]string{"control", "captures", "fetch"}, strings.NewReader(""), &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "--name") {
		t.Fatalf("error = %v, want it to demand --name", err)
	}
}

// TestControlUpdateRequiresConfirmBeforeTouchingNetwork pins that --confirm
// is checked before anything else in `control update` — no local build, no
// dial to the Pi, no OS keyring lookup. Without this ordering the command
// would either hang on a real credential store or attempt a real build in
// every test run.
func TestControlUpdateRequiresConfirmBeforeTouchingNetwork(t *testing.T) {
	var out, errOut bytes.Buffer
	err := run([]string{"control", "update"}, strings.NewReader(""), &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "--confirm") {
		t.Fatalf("error = %v, want it to demand --confirm", err)
	}
	if out.Len() != 0 {
		t.Errorf("output = %q, want nothing written before --confirm is checked", out.String())
	}
}

// TestControlUpdateWithBinaryFlagSkipsBuildingFromSource pins the
// failure-injection / pre-built-artifact affordance: --binary must read an
// existing file and push it instead of shelling out to `go build`, so it
// must not require a bottle-agent checkout above the working directory at
// all. Run from an isolated directory with no bottle-agent sibling: if the
// command still tried to build, it would fail with "could not locate the
// repo checkout"; instead it must get past that (and fail later, at the
// no-paired-profile credential lookup, since this test has none).
func TestControlUpdateWithBinaryFlagSkipsBuildingFromSource(t *testing.T) {
	isolated := t.TempDir()
	orig, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(orig) })
	if err := os.Chdir(isolated); err != nil {
		t.Fatal(err)
	}
	binaryPath := filepath.Join(isolated, "broken-agent")
	if err := os.WriteFile(binaryPath, []byte("not a real binary"), 0o755); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	err = run([]string{"control", "update", "--confirm", "--binary", binaryPath}, strings.NewReader(""), &out, &errOut)

	if err == nil {
		t.Fatal("expected an error dialing the control plane (no paired profile in this test environment)")
	}
	if strings.Contains(err.Error(), "could not locate the repo checkout") {
		t.Fatalf("error = %v, want it to skip findRepoRoot/release.Build entirely when --binary is given", err)
	}
	if !strings.Contains(out.String(), "broken-agent") {
		t.Errorf("output = %q, want it to name the pushed binary path", out.String())
	}
}

// TestControlUpdateWithBinaryFlagRequiresTheFileToExist pins that a missing
// --binary path fails clearly, before any network activity.
func TestControlUpdateWithBinaryFlagRequiresTheFileToExist(t *testing.T) {
	var out, errOut bytes.Buffer
	err := run([]string{"control", "update", "--confirm", "--binary", filepath.Join(t.TempDir(), "absent")}, strings.NewReader(""), &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "--binary") {
		t.Fatalf("error = %v, want a clear --binary read error", err)
	}
	if out.Len() != 0 {
		t.Errorf("output = %q, want nothing written before the file is read", out.String())
	}
}

// TestUpdateOutcomeErrorFlagsARollback pins the CLI's most important exit
// code: a rollback must make `control update` fail, never look like an
// ordinary successful completion.
func TestUpdateOutcomeErrorFlagsARollback(t *testing.T) {
	err := updateOutcomeError(&controlplane.UpdateOutcome{
		Version: "v2",
		State:   "failed",
		Message: "UPDATE_ROLLED_BACK: staged release failed health checks; prior release restored",
	})
	if err == nil {
		t.Fatal("updateOutcomeError() = nil, want an error for a rollback")
	}
	if !strings.Contains(err.Error(), "UPDATE_ROLLED_BACK") {
		t.Errorf("error = %v, want the rollback message preserved", err)
	}
}

// TestUpdateOutcomeErrorAcceptsSuccess pins that a plain successful
// activation does not get flagged as a failure.
func TestUpdateOutcomeErrorAcceptsSuccess(t *testing.T) {
	if err := updateOutcomeError(&controlplane.UpdateOutcome{Version: "v2", State: "succeeded"}); err != nil {
		t.Errorf("updateOutcomeError() = %v, want nil for a succeeded outcome", err)
	}
}

// TestUpdateOutcomeErrorAcceptsNil pins that an agent that came back with no
// recorded outcome (e.g. an older agent) is not treated as a failure.
func TestUpdateOutcomeErrorAcceptsNil(t *testing.T) {
	if err := updateOutcomeError(nil); err != nil {
		t.Errorf("updateOutcomeError(nil) = %v, want nil", err)
	}
}

func TestFindRepoRootLocatesTheCheckoutFromASubdirectory(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "bottle-agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(root, "bottle-tui")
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
	wantReal, _ := filepath.EvalSymlinks(root)
	gotReal, _ := filepath.EvalSymlinks(got)
	if gotReal != wantReal {
		t.Errorf("findRepoRoot() = %q, want %q", got, root)
	}
}
