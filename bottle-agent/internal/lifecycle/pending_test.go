package lifecycle

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPendingRoundTrips(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pending-release.json")
	want := Pending{Version: "v2", Previous: "v1", JobID: "update-1", ActivatedAt: time.Now().UTC().Truncate(time.Second)}

	if err := WritePending(path, want); err != nil {
		t.Fatalf("WritePending() error = %v", err)
	}
	got, ok, err := LoadPending(path)
	if err != nil || !ok {
		t.Fatalf("LoadPending() = %v, %v, %v", got, ok, err)
	}
	if got.Version != want.Version || got.Previous != want.Previous || got.JobID != want.JobID {
		t.Errorf("got %#v, want %#v", got, want)
	}
}

func TestLoadPendingReportsAbsence(t *testing.T) {
	_, ok, err := LoadPending(filepath.Join(t.TempDir(), "absent.json"))
	if err != nil || ok {
		t.Fatalf("LoadPending() = %v, %v, want absent with no error", ok, err)
	}
}

func TestPendingIsOwnerOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pending-release.json")
	if err := WritePending(path, Pending{Version: "v2"}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("mode = %o, want 600", perm)
	}
}

func TestClearPendingIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pending-release.json")
	if err := ClearPending(path); err != nil {
		t.Errorf("ClearPending() on a missing file error = %v, want nil", err)
	}
}
