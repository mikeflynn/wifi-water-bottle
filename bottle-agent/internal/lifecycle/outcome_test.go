package lifecycle

import (
	"path/filepath"
	"testing"
)

func TestLoadOutcomeIsANoOpWithoutAFile(t *testing.T) {
	_, ok, err := LoadOutcome(filepath.Join(t.TempDir(), "absent.json"))
	if err != nil {
		t.Fatalf("LoadOutcome() error = %v, want nil for a missing file", err)
	}
	if ok {
		t.Error("LoadOutcome() ok = true, want false for a missing file")
	}
}

func TestWriteOutcomeRoundTrips(t *testing.T) {
	path := filepath.Join(t.TempDir(), "outcome.json")
	want := Outcome{Version: "v2", State: "failed", Message: "UPDATE_ROLLED_BACK: staged release failed health checks; prior release restored"}
	if err := writeOutcome(path, want); err != nil {
		t.Fatalf("writeOutcome() error = %v", err)
	}
	got, ok, err := LoadOutcome(path)
	if err != nil {
		t.Fatalf("LoadOutcome() error = %v", err)
	}
	if !ok {
		t.Fatal("LoadOutcome() ok = false, want true")
	}
	if got != want {
		t.Errorf("LoadOutcome() = %#v, want %#v", got, want)
	}
}
