package host

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

type fakeRunner struct {
	commands []string
	output   map[string][]byte
	err      error
}

func (r *fakeRunner) Run(_ context.Context, command string) ([]byte, error) {
	r.commands = append(r.commands, command)
	if r.err != nil {
		return nil, r.err
	}
	if out, ok := r.output[command]; ok {
		return out, nil
	}
	return nil, nil
}

func TestIsBookwormParsesOSRelease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "os-release")
	if err := os.WriteFile(path, []byte("PRETTY_NAME=\"Debian GNU/Linux 12 (bookworm)\"\nVERSION_CODENAME=bookworm\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := New(WithOSReleasePath(path))
	if !h.IsBookworm() {
		t.Fatalf("expected bookworm to be detected")
	}
}

func TestIsBookwormFalseForOtherRelease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "os-release")
	if err := os.WriteFile(path, []byte("VERSION_CODENAME=bullseye\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := New(WithOSReleasePath(path))
	if h.IsBookworm() {
		t.Fatalf("expected non-bookworm release to be rejected")
	}
}

func TestRadioCountCountsWirelessInterfaces(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "wlan0", "wireless"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "eth0"), 0o755); err != nil {
		t.Fatal(err)
	}
	h := New(WithNetClassRoot(root))
	if got := h.RadioCount(); got != 1 {
		t.Fatalf("RadioCount() = %d, want 1", got)
	}
}

func TestGPSVisibleDialsConfiguredAddress(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()
	h := New(WithGPSDAddr(ln.Addr().String()))
	if !h.GPSVisible() {
		t.Fatalf("expected GPSVisible to succeed against a live listener")
	}
	h2 := New(WithGPSDAddr("127.0.0.1:1"))
	if h2.GPSVisible() {
		t.Fatalf("expected GPSVisible to fail against a closed port")
	}
}

func TestConfigReadsExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kismet.conf")
	if err := os.WriteFile(path, []byte("user-managed=true"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := New()
	content, ok := h.Config(path)
	if !ok || content != "user-managed=true" {
		t.Fatalf("Config() = %q, %v", content, ok)
	}
	if _, ok := h.Config(filepath.Join(t.TempDir(), "missing.conf")); ok {
		t.Fatalf("expected missing file to report not-exists")
	}
}

func TestBackupArchivesExistingPathsAndSkipsMissing(t *testing.T) {
	src := t.TempDir()
	present := filepath.Join(src, "config.yaml")
	if err := os.WriteFile(present, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	backupDir := t.TempDir()
	h := New(WithBackupDir(backupDir))
	if err := h.Backup([]string{present, filepath.Join(src, "missing.yaml")}); err != nil {
		t.Fatalf("Backup() error = %v", err)
	}
	entries, err := os.ReadDir(backupDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected exactly one backup archive, got %v (err=%v)", entries, err)
	}
}

func TestRunWrapsCommandFailureWithOutput(t *testing.T) {
	runner := &fakeRunner{err: context.DeadlineExceeded, output: map[string][]byte{}}
	h := New(WithCommandRunner(runner))
	err := h.Run(context.Background(), "apt-get install --yes kismet gpsd nftables")
	if err == nil || !strings.Contains(err.Error(), "apt-get install") {
		t.Fatalf("Run() error = %v", err)
	}
	if len(runner.commands) != 1 || runner.commands[0] != "apt-get install --yes kismet gpsd nftables" {
		t.Fatalf("unexpected commands: %#v", runner.commands)
	}
}

func TestHealthCheckRequiresActiveServicesAndReachableKismet(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()

	runner := &fakeRunner{output: map[string][]byte{
		"systemctl is-active bottle-agent": []byte("active\n"),
		"systemctl is-active kismet":       []byte("active\n"),
	}}
	h := New(WithCommandRunner(runner), WithKismetAddr(ln.Addr().String()))
	if err := h.HealthCheck(); err != nil {
		t.Fatalf("HealthCheck() error = %v", err)
	}

	runner2 := &fakeRunner{output: map[string][]byte{
		"systemctl is-active bottle-agent": []byte("active\n"),
		"systemctl is-active kismet":       []byte("failed\n"),
	}}
	h2 := New(WithCommandRunner(runner2), WithKismetAddr(ln.Addr().String()))
	if err := h2.HealthCheck(); err == nil {
		t.Fatalf("expected HealthCheck to fail when kismet service is not active")
	}
}

func TestStageActivateActiveReleaseRoundTrip(t *testing.T) {
	releasesDir := t.TempDir()
	currentLink := filepath.Join(t.TempDir(), "current")
	runner := &fakeRunner{}
	h := New(WithCommandRunner(runner), WithReleasesDir(releasesDir), WithCurrentLink(currentLink))

	if err := h.Stage("v2", []byte("release-bytes")); err != nil {
		t.Fatalf("Stage() error = %v", err)
	}
	staged := filepath.Join(releasesDir, "v2", "bottle-agent")
	info, err := os.Stat(staged)
	if err != nil {
		t.Fatalf("staged binary missing at %s: %v", staged, err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("staged binary mode = %v, want 0755", info.Mode().Perm())
	}
	// The release directory itself must agree with deploy/pi-bootstrap-remote.sh
	// (which installs releases 0755) rather than the 0700 host.Stage used to
	// create it with; the two disagreeing was a review finding.
	dirInfo, err := os.Stat(filepath.Join(releasesDir, "v2"))
	if err != nil {
		t.Fatalf("stat release dir: %v", err)
	}
	if dirInfo.Mode().Perm() != 0o755 {
		t.Fatalf("release dir mode = %v, want 0755 (matches deploy/pi-bootstrap-remote.sh)", dirInfo.Mode().Perm())
	}
	if err := h.Activate("v2"); err != nil {
		t.Fatalf("Activate() error = %v", err)
	}
	if got := h.ActiveRelease(); got != "v2" {
		t.Fatalf("ActiveRelease() = %q, want v2", got)
	}
	found := false
	for _, cmd := range runner.commands {
		if cmd == "systemctl restart bottle-agent" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected Activate to restart bottle-agent, got commands %#v", runner.commands)
	}

	if err := h.Activate("v3"); err == nil {
		t.Fatalf("expected Activate to fail for an unstaged release")
	}
	if got := h.ActiveRelease(); got != "v2" {
		t.Fatalf("ActiveRelease() after failed activate = %q, want v2 (unchanged)", got)
	}
}

// TestStageRestagingLiveVersionLeavesBinaryIntact pins the same hazard
// deploy/pi-bootstrap-remote.sh guards against: re-staging the version that
// "current" already points at (a retried push, or a re-run job) must not
// write through the live binary in place. Stage must write to a sibling path
// and rename into place, so a re-stage never leaves the file the process
// under "current" is actually running from mid-write.
func TestStageRestagingLiveVersionLeavesBinaryIntact(t *testing.T) {
	releasesDir := t.TempDir()
	currentLink := filepath.Join(t.TempDir(), "current")
	h := New(WithCommandRunner(&fakeRunner{}), WithReleasesDir(releasesDir), WithCurrentLink(currentLink))

	if err := h.Stage("v2", []byte("first bytes")); err != nil {
		t.Fatalf("Stage() error = %v", err)
	}
	if err := h.Activate("v2"); err != nil {
		t.Fatalf("Activate() error = %v", err)
	}
	staged := filepath.Join(releasesDir, "v2", "bottle-agent")

	// Re-stage the same, now-live version.
	if err := h.Stage("v2", []byte("second bytes, same version")); err != nil {
		t.Fatalf("re-Stage() error = %v", err)
	}

	// No leftover sibling temp file from the rename-into-place.
	entries, err := os.ReadDir(filepath.Join(releasesDir, "v2"))
	if err != nil {
		t.Fatalf("ReadDir() error = %v", err)
	}
	for _, e := range entries {
		if e.Name() != "bottle-agent" {
			t.Errorf("unexpected leftover entry in release dir: %s", e.Name())
		}
	}

	got, err := os.ReadFile(staged)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if string(got) != "second bytes, same version" {
		t.Fatalf("staged content = %q, want the re-staged payload", got)
	}
	info, err := os.Stat(staged)
	if err != nil {
		t.Fatalf("Stat() error = %v", err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("staged binary mode = %v, want 0755", info.Mode().Perm())
	}
}

// TestStageFailedRestageLeavesLiveBinaryUntouched forces the write half of
// Stage's write-then-rename to fail (by making the release directory
// unwritable) and asserts the binary that "current" points at survives
// unmodified. This is the actual hazard: a truncated write straight into
// bottle-agent (disk full, process killed mid-write) would corrupt the
// running release with no earlier one to fall back to. Skipped when running
// as root, where directory permission bits don't gate writes.
func TestStageFailedRestageLeavesLiveBinaryUntouched(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory write permission is not enforced for root")
	}
	releasesDir := t.TempDir()
	currentLink := filepath.Join(t.TempDir(), "current")
	h := New(WithCommandRunner(&fakeRunner{}), WithReleasesDir(releasesDir), WithCurrentLink(currentLink))

	if err := h.Stage("v2", []byte("live bytes")); err != nil {
		t.Fatalf("Stage() error = %v", err)
	}
	if err := h.Activate("v2"); err != nil {
		t.Fatalf("Activate() error = %v", err)
	}
	releaseDir := filepath.Join(releasesDir, "v2")
	if err := os.Chmod(releaseDir, 0o555); err != nil {
		t.Fatalf("Chmod() error = %v", err)
	}
	defer os.Chmod(releaseDir, 0o755)

	if err := h.Stage("v2", []byte("corrupt bytes")); err == nil {
		t.Fatal("expected re-Stage to fail while the release dir is read-only")
	}

	if err := os.Chmod(releaseDir, 0o755); err != nil {
		t.Fatalf("Chmod() error = %v", err)
	}
	got, err := os.ReadFile(filepath.Join(releaseDir, "bottle-agent"))
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if string(got) != "live bytes" {
		t.Fatalf("live binary was modified by a failed re-stage: got %q", got)
	}
}

// writeScript writes an executable shell script at dest that exits with the
// given code, echoing "version-ok" first so tests can also assert output is
// captured (helpful for debugging real failures on a Pi).
func writeScript(t *testing.T, dest string, exitCode int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\necho version-ok\nexit " + strconv.Itoa(exitCode) + "\n"
	if err := os.WriteFile(dest, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyStagedAcceptsABinaryThatExitsZero(t *testing.T) {
	releasesDir := t.TempDir()
	h := New(WithReleasesDir(releasesDir))
	writeScript(t, filepath.Join(releasesDir, "v2", "bottle-agent"), 0)

	if err := h.VerifyStaged("v2"); err != nil {
		t.Fatalf("VerifyStaged() error = %v, want nil for a binary that exits 0", err)
	}
}

// TestVerifyStagedAcceptsABinaryThatExitsNonZero pins the fix for rejecting
// every pre-`version`-subcommand agent build: what bricks a Pi is a binary
// that cannot exec at all, not one that runs and returns something other
// than 0. An older bottle-agent build predating this subcommand falls
// through to runServiceCommand for "version" and exits non-zero — that must
// still be accepted as a safe rollback target, since it executed just fine.
func TestVerifyStagedAcceptsABinaryThatExitsNonZero(t *testing.T) {
	releasesDir := t.TempDir()
	h := New(WithReleasesDir(releasesDir))
	writeScript(t, filepath.Join(releasesDir, "v2", "bottle-agent"), 1)

	if err := h.VerifyStaged("v2"); err != nil {
		t.Fatalf("VerifyStaged() error = %v, want nil: the binary executed, it just exited non-zero", err)
	}
}

func TestVerifyStagedRejectsANonExecutableFile(t *testing.T) {
	releasesDir := t.TempDir()
	h := New(WithReleasesDir(releasesDir))
	dest := filepath.Join(releasesDir, "v2", "bottle-agent")
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	// Truncated/garbage bytes with no execute bit and no valid header: this
	// is what a truncated cross-compiled binary looks like on disk.
	if err := os.WriteFile(dest, []byte{0x7f, 0x45, 0x4c, 0x46, 0x01}, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := h.VerifyStaged("v2"); err == nil {
		t.Fatal("VerifyStaged() error = nil, want an error for a non-executable/garbage file")
	}
}

func TestRollbackRejectsEmptyVersion(t *testing.T) {
	// filepath.Join(releasesDir, "") cleans to releasesDir itself, which
	// os.Stat finds happily — that would point "current" at a directory with
	// no binary in it and brick the host. Must be refused outright.
	releasesDir := t.TempDir()
	currentLink := filepath.Join(t.TempDir(), "current")
	runner := &fakeRunner{}
	h := New(WithCommandRunner(runner), WithReleasesDir(releasesDir), WithCurrentLink(currentLink))

	if err := h.Stage("v2", []byte("release-bytes")); err != nil {
		t.Fatalf("Stage() error = %v", err)
	}
	if err := h.Activate("v2"); err != nil {
		t.Fatalf("Activate() error = %v", err)
	}

	if err := h.Rollback(""); err == nil {
		t.Fatal("expected Rollback(\"\") to fail")
	}
	if got := h.ActiveRelease(); got != "v2" {
		t.Fatalf("ActiveRelease() after rejected rollback = %q, want v2 (unchanged)", got)
	}
}
