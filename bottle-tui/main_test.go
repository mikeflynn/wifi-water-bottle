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
