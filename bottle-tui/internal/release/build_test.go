package release

import (
	"context"
	"path/filepath"
	"testing"
)

func TestBuildRejectsAMissingRepo(t *testing.T) {
	if _, _, err := Build(context.Background(), filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Fatal("Build() error = nil, want an error when bottle-agent is not there")
	}
}

func TestBuildProducesAVersionAndBinary(t *testing.T) {
	// Uses the real repo root: this is the one place the toolchain itself is
	// under test, and it is fast because the agent has no dependencies.
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	version, payload, err := Build(context.Background(), root)
	if err != nil {
		t.Fatalf("Build() error = %v", err)
	}
	if version == "" {
		t.Error("Build() returned an empty version")
	}
	if len(payload) == 0 {
		t.Error("Build() returned an empty binary")
	}
}
