// Package release cross-compiles the Pi agent binary the laptop then pushes
// over the control plane (see controlplane.Client.PushRelease).
package release

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// versionPattern is the character set a release version is allowed to
// contain. It mirrors deploy/bootstrap-pi.sh's own RELEASE_VERSION check:
// both this and that script's output end up naming a release directory on
// the Pi, and the two must agree on what is safe there.
var versionPattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// Build cross-compiles <repoRoot>/bottle-agent for the Pi (GOOS=linux,
// GOARCH=arm64), embedding a version string into main.version via -ldflags,
// and returns that version alongside the built binary's bytes.
func Build(ctx context.Context, repoRoot string) (version string, payload []byte, err error) {
	agentDir := filepath.Join(repoRoot, "bottle-agent")
	if info, statErr := os.Stat(agentDir); statErr != nil || !info.IsDir() {
		return "", nil, fmt.Errorf("release.Build: %s is not a bottle-agent checkout", repoRoot)
	}

	version = gitDescribe(ctx, repoRoot)

	tmpDir, err := os.MkdirTemp("", "bottle-agent-build-*")
	if err != nil {
		return "", nil, fmt.Errorf("release.Build: %w", err)
	}
	defer os.RemoveAll(tmpDir)
	outputPath := filepath.Join(tmpDir, "bottle-agent")

	cmd := exec.CommandContext(ctx, "go", "build",
		"-ldflags", "-X main.version="+version,
		"-o", outputPath, ".")
	cmd.Dir = agentDir
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH=arm64")
	if out, buildErr := cmd.CombinedOutput(); buildErr != nil {
		return "", nil, fmt.Errorf("release.Build: go build failed: %w\n%s", buildErr, out)
	}

	payload, err = os.ReadFile(outputPath)
	if err != nil {
		return "", nil, fmt.Errorf("release.Build: read built binary: %w", err)
	}
	return version, payload, nil
}

// gitDescribe runs `git describe --tags --always --dirty` from repoRoot,
// falling back to a UTC timestamp outside a git checkout (or when the
// command otherwise fails), then sanitises the result to versionPattern —
// again mirroring deploy/bootstrap-pi.sh, which falls back to a fixed string
// rather than trust `git describe` output verbatim.
func gitDescribe(ctx context.Context, repoRoot string) string {
	cmd := exec.CommandContext(ctx, "git", "describe", "--tags", "--always", "--dirty")
	cmd.Dir = repoRoot
	out, err := cmd.Output()
	v := strings.TrimSpace(string(out))
	if err != nil || v == "" {
		v = time.Now().UTC().Format("20060102T150405Z")
	}
	if !versionPattern.MatchString(v) {
		v = "bootstrap"
	}
	return v
}
