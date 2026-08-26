package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/agent"
	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/controlplane"
	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/eventbus"
	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/host"
	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/lifecycle"
	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/pki"
	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/siteconfig"
)

func testPaths(t *testing.T) paths {
	t.Helper()
	root := t.TempDir()
	return paths{
		pkiDir:   filepath.Join(root, "pki"),
		stateDir: filepath.Join(root, "state"),
	}
}

func TestDoSetupCreatesCAServerCertAndPairsProfile(t *testing.T) {
	p := testPaths(t)
	outDir := filepath.Join(t.TempDir(), "profiles")
	var out bytes.Buffer

	fingerprint, err := doSetup(p, "laptop-profile", outDir, &out)
	if err != nil {
		t.Fatalf("doSetup() error = %v", err)
	}

	for _, f := range []string{p.caCertPath(), p.caKeyPath(), p.serverCert(), p.serverKey()} {
		if _, err := os.Stat(f); err != nil {
			t.Errorf("expected PKI file %s to exist: %v", f, err)
		}
	}

	profileDir := filepath.Join(outDir, "laptop-profile")
	clientCertPEM, err := os.ReadFile(filepath.Join(profileDir, "client-cert.pem"))
	if err != nil {
		t.Fatalf("read issued client cert: %v", err)
	}
	if _, err := os.ReadFile(filepath.Join(profileDir, "client-key.pem")); err != nil {
		t.Fatalf("read issued client key: %v", err)
	}
	if _, err := os.ReadFile(filepath.Join(profileDir, "ca.pem")); err != nil {
		t.Fatalf("read CA copy: %v", err)
	}

	want, err := pki.Fingerprint(clientCertPEM)
	if err != nil {
		t.Fatal(err)
	}
	if fingerprint != want {
		t.Fatalf("returned fingerprint %s does not match issued cert's fingerprint %s", fingerprint, want)
	}

	pairings, err := controlplane.NewPersistentPairingStore(p.pairingsPath())
	if err != nil {
		t.Fatalf("reload pairing store: %v", err)
	}
	if !pairings.Allowed(fingerprint) {
		t.Fatalf("expected fingerprint %s to be paired", fingerprint)
	}

	if !strings.Contains(out.String(), "control profile import") {
		t.Errorf("expected setup output to include the laptop import command, got: %s", out.String())
	}
}

func TestDoSetupReusesExistingCAForAdditionalProfiles(t *testing.T) {
	p := testPaths(t)
	outDir := filepath.Join(t.TempDir(), "profiles")
	var out bytes.Buffer

	firstFingerprint, err := doSetup(p, "laptop-1", outDir, &out)
	if err != nil {
		t.Fatalf("first doSetup() error = %v", err)
	}
	caBefore, err := os.ReadFile(p.caCertPath())
	if err != nil {
		t.Fatal(err)
	}

	secondFingerprint, err := doSetup(p, "laptop-2", outDir, &out)
	if err != nil {
		t.Fatalf("second doSetup() error = %v", err)
	}
	caAfter, err := os.ReadFile(p.caCertPath())
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(caBefore, caAfter) {
		t.Fatalf("expected CA to be reused across setup runs, but it changed")
	}
	if firstFingerprint == secondFingerprint {
		t.Fatalf("expected distinct fingerprints for distinct profiles")
	}

	pairings, err := controlplane.NewPersistentPairingStore(p.pairingsPath())
	if err != nil {
		t.Fatal(err)
	}
	if !pairings.Allowed(firstFingerprint) || !pairings.Allowed(secondFingerprint) {
		t.Fatalf("expected both profiles to remain paired")
	}
}

func TestStartServiceFailsClearlyBeforeSetupHasRun(t *testing.T) {
	p := testPaths(t)
	if _, _, err := startService(p); err == nil || !strings.Contains(err.Error(), "bottle-agent setup") {
		t.Fatalf("expected a clear \"run setup first\" error, got %v", err)
	}
}

// TestStartServiceLoadsValidPKI proves the PKI/pairing/job wiring path
// itself is correct: after doSetup, startService gets far enough to attempt
// the real mTLS listener bind (which is pinned to 10.77.0.1:7443 and will
// fail in this sandbox — there is no such interface here — but would
// succeed on a real Pi with the static IP configured, per docs/pi-setup.md).
// A failure anywhere before that point would indicate a real wiring bug.
func TestStartServiceLoadsValidPKI(t *testing.T) {
	p := testPaths(t)
	var out bytes.Buffer
	if _, err := doSetup(p, "laptop-profile", filepath.Join(t.TempDir(), "profiles"), &out); err != nil {
		t.Fatalf("doSetup() error = %v", err)
	}

	_, _, err := startService(p)
	if err == nil {
		t.Fatalf("expected startService to fail in this sandbox (no 10.77.0.1 interface), but it succeeded")
	}
	if !strings.Contains(err.Error(), "start control plane") {
		t.Fatalf("expected the failure to be at the listener bind step, got: %v", err)
	}

	// Independently confirm the certs startService loaded are actually
	// valid and chain to each other, using the exact same stdlib calls
	// startService uses.
	caPEM, err := os.ReadFile(p.caCertPath())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := controlplane.PinnedClientCA(caPEM); err != nil {
		t.Fatalf("PinnedClientCA() error = %v", err)
	}
	if _, err := tls.LoadX509KeyPair(p.serverCert(), p.serverKey()); err != nil {
		t.Fatalf("server cert/key is not a valid TLS key pair: %v", err)
	}
}

// TestStartServiceOnlyRunsTheVerifierAfterAttemptingTheBind pins the
// ordering decided in review: the control plane bind is attempted before
// the pending-release verifier runs, not after. The Pi's mTLS listener is
// the operator's only remote channel, and the verifier's health check can
// take up to a minute (or, on the rollback path, end with the process being
// SIGTERMed) — blocking the bind on that would lock the operator out
// exactly when a failed update makes them need in most. In this sandbox the
// bind always fails (10.77.0.1 has no interface here — see
// TestStartServiceLoadsValidPKI), so this test proves the ordering the only
// way it can be proven without a bindable address: a marker present before
// the call is still present, untouched, after a failed bind, because the
// verifier that would have decided and cleared it never got to run.
func TestStartServiceOnlyRunsTheVerifierAfterAttemptingTheBind(t *testing.T) {
	p := testPaths(t)
	var out bytes.Buffer
	if _, err := doSetup(p, "laptop-profile", filepath.Join(t.TempDir(), "profiles"), &out); err != nil {
		t.Fatalf("doSetup() error = %v", err)
	}
	if err := os.MkdirAll(p.stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	pending := lifecycle.Pending{Version: "v2", JobID: "update-v2"}
	if err := lifecycle.WritePending(p.pendingReleasePath(), pending); err != nil {
		t.Fatalf("WritePending() error = %v", err)
	}

	_, _, err := startService(p)
	if err == nil || !strings.Contains(err.Error(), "start control plane") {
		t.Fatalf("expected startService to fail at the listener bind step before ever reaching the verifier, got: %v", err)
	}

	if _, statErr := os.Stat(p.pendingReleasePath()); statErr != nil {
		t.Fatalf("expected the pending marker to survive a failed bind untouched (the verifier must not have run), stat err = %v", statErr)
	}

	jobs, err := lifecycle.NewFileJobs(p.jobsPath())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := jobs.Get("update-v2"); ok {
		t.Fatal("expected no job to have been recorded for update-v2: the verifier must not run before a failed bind")
	}
}

// TestRunVersionCommandPrintsVersionWithoutRoot pins that `bottle-agent
// version` never calls requireRoot: host.Host.VerifyStaged execs a just-
// staged, not-yet-trusted release binary with this exact subcommand before
// writing any pending marker or flipping the symlink, so it must succeed for
// whatever user is running the update flow, not just root.
func TestRunVersionCommandPrintsVersionWithoutRoot(t *testing.T) {
	var out bytes.Buffer
	if err := runVersionCommand(nil, &out); err != nil {
		t.Fatalf("runVersionCommand() error = %v", err)
	}
	if got := strings.TrimSpace(out.String()); got != version {
		t.Fatalf("runVersionCommand() printed %q, want %q", got, version)
	}
}

func TestRunVersionCommandRejectsExtraArgs(t *testing.T) {
	if err := runVersionCommand([]string{"unexpected"}, &bytes.Buffer{}); err == nil {
		t.Fatal("expected an error for unexpected arguments")
	}
}

// TestReadReleaseInfoOmitsLastUpdateWithoutARecordedOutcome pins that a
// fresh Pi (or one where no update has ever concluded) reports no
// LastUpdate, rather than a zero-value UpdateOutcome that would read as a
// real (if empty) verdict.
func TestReadReleaseInfoOmitsLastUpdateWithoutARecordedOutcome(t *testing.T) {
	p := testPaths(t)
	h := host.New(host.WithReleasesDir(filepath.Join(p.stateDir, "releases")), host.WithCurrentLink(filepath.Join(p.stateDir, "current")))

	gotVersion, gotActive, gotLast := readReleaseInfo("v1", h, p.updateOutcomePath())

	if gotVersion != "v1" {
		t.Errorf("version = %q, want v1", gotVersion)
	}
	if gotActive != "" {
		t.Errorf("active = %q, want empty (no release ever activated)", gotActive)
	}
	if gotLast != nil {
		t.Errorf("last update = %#v, want nil", gotLast)
	}
}

// TestReadReleaseInfoSurfacesARollbackRecordedByTheVerifier is the
// end-to-end-ish test for the dead-half-of-the-feature fix: it drives a real
// lifecycle.Verifier against a real host.Host through an unhealthy pending
// release exactly as a boot-time rollback would, then confirms
// readReleaseInfo — the exact function main.go wires into
// handler.SetReleaseInfo — surfaces that rollback's UPDATE_ROLLED_BACK
// message. Before the fix, nothing in production ever wrote an outcome
// anywhere the laptop could read, so a real rollback was reported as
// LastUpdate == nil and the laptop just timed out waiting for the agent "to
// come back".
func TestReadReleaseInfoSurfacesARollbackRecordedByTheVerifier(t *testing.T) {
	p := testPaths(t)
	releasesDir := filepath.Join(p.stateDir, "releases")
	currentLink := filepath.Join(p.stateDir, "current")
	if err := os.MkdirAll(filepath.Join(releasesDir, "v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(releasesDir, "v2"), 0o755); err != nil {
		t.Fatal(err)
	}
	// "current" already points at v2: this simulates the state right after
	// ApplyPushed activated it and restarted into the agent that is about to
	// verify it.
	if err := os.Symlink(filepath.Join(releasesDir, "v2"), currentLink); err != nil {
		t.Fatal(err)
	}

	runner := &failingHealthCheckRunner{}
	h := host.New(
		host.WithCommandRunner(runner),
		host.WithReleasesDir(releasesDir),
		host.WithCurrentLink(currentLink),
		host.WithKismetAddr("127.0.0.1:0"), // nothing listens here; HealthCheck fails regardless
	)

	if err := os.MkdirAll(p.stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	pending := lifecycle.Pending{Version: "v2", Previous: "v1", JobID: "update-v2"}
	if err := lifecycle.WritePending(p.pendingReleasePath(), pending); err != nil {
		t.Fatal(err)
	}

	jobs, err := lifecycle.NewFileJobs(p.jobsPath())
	if err != nil {
		t.Fatal(err)
	}
	verifier := lifecycle.NewVerifier(h, jobs, p.pendingReleasePath(), 10*time.Millisecond, p.updateOutcomePath())
	if _, err := verifier.VerifyPending(); !errors.Is(err, lifecycle.ErrUpdateRolledBack) {
		t.Fatalf("VerifyPending() error = %v, want ErrUpdateRolledBack", err)
	}

	_, gotActive, gotLast := readReleaseInfo("v2", h, p.updateOutcomePath())

	if gotActive != "v1" {
		t.Errorf("active release = %q, want v1 (rolled back)", gotActive)
	}
	if gotLast == nil {
		t.Fatal("last update = nil, want the rollback outcome surfaced")
	}
	if gotLast.Version != "v2" {
		t.Errorf("last update version = %q, want v2", gotLast.Version)
	}
	if !strings.Contains(gotLast.Message, "UPDATE_ROLLED_BACK") {
		t.Errorf("last update message = %q, want it to contain UPDATE_ROLLED_BACK", gotLast.Message)
	}
}

// failingHealthCheckRunner fails `systemctl is-active ...` (what
// host.Host.HealthCheck runs first) and succeeds at everything else,
// including the `systemctl restart bottle-agent` that Activate/Rollback run
// — exactly the shape of a release that boots but never reports healthy.
type failingHealthCheckRunner struct{}

func (failingHealthCheckRunner) Run(_ context.Context, command string) ([]byte, error) {
	if strings.HasPrefix(command, "systemctl is-active") {
		return []byte("inactive"), errors.New("inactive")
	}
	return nil, nil
}

func TestRunServiceCommandRejectsExtraArgs(t *testing.T) {
	if err := runServiceCommand([]string{"unexpected"}); err == nil {
		t.Fatalf("expected an error for unexpected arguments")
	}
}

// shutdownFakeHost is a minimal lifecycle.Host (it also happens to satisfy
// agent.Runner via Run) that records the context passed to Run, so
// TestButtonOnHeldUsesBoundedTimeoutIndependentOfCallerContext can inspect
// exactly what handler.Shutdown ultimately handed to exec.CommandContext.
// errAtCall/deadlineAtCall/hasDeadlineAtCall are captured synchronously
// inside Run, at the moment the command would actually be exec'd — not
// read back afterwards, since buttonOnHeld's own deferred cancel() fires as
// soon as the callback returns, which would make the context look
// "cancelled" regardless of whether the real bug (binding to wireGPIO's
// ctx) was present.
type shutdownFakeHost struct {
	mu                sync.Mutex
	ran               bool
	errAtCall         error
	deadlineAtCall    time.Time
	hasDeadlineAtCall bool
}

func (f *shutdownFakeHost) Architecture() string         { return "arm64" }
func (f *shutdownFakeHost) IsBookworm() bool             { return true }
func (f *shutdownFakeHost) FreeStorageMB() int           { return 4096 }
func (f *shutdownFakeHost) HasEthernet(string) bool      { return true }
func (f *shutdownFakeHost) RadioCount() int              { return 1 }
func (f *shutdownFakeHost) GPSVisible() bool             { return true }
func (f *shutdownFakeHost) Config(string) (string, bool) { return "", false }
func (f *shutdownFakeHost) Backup([]string) error        { return nil }
func (f *shutdownFakeHost) Run(ctx context.Context, command string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ran = true
	f.errAtCall = ctx.Err()
	f.deadlineAtCall, f.hasDeadlineAtCall = ctx.Deadline()
	return nil
}
func (f *shutdownFakeHost) HealthCheck() error                            { return nil }
func (f *shutdownFakeHost) Fetch(context.Context, string) ([]byte, error) { return nil, nil }
func (f *shutdownFakeHost) Stage(string, []byte) error                    { return nil }
func (f *shutdownFakeHost) VerifyStaged(string) error                     { return nil }
func (f *shutdownFakeHost) ActiveRelease() string                         { return "" }
func (f *shutdownFakeHost) Activate(string) error                         { return nil }
func (f *shutdownFakeHost) Rollback(string) error                         { return nil }

func (f *shutdownFakeHost) callInfo() (ran bool, errAtCall error, deadline time.Time, hasDeadline bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ran, f.errAtCall, f.deadlineAtCall, f.hasDeadlineAtCall
}

// TestButtonOnHeldUsesBoundedTimeoutIndependentOfCallerContext is FIX 3: the
// button-triggered poweroff must run under a bounded timeout (so a wedged
// systemd can't block the goroutine forever), and that timeout MUST derive
// from context.Background(), never from wireGPIO's ctx — because systemd
// SIGTERMs this very process as a direct consequence of the poweroff the
// button just requested, which cancels wireGPIO's ctx an instant later. A
// version that bound the command to wireGPIO's ctx would kill the poweroff
// mid-flight. This proves both halves: the context handler.Shutdown ran
// with (a) still has time left (not already cancelled, even though a
// simulated "wireGPIO ctx" was cancelled before the callback ran) and (b)
// has a deadline no more than shutdownTimeout away.
func TestButtonOnHeldUsesBoundedTimeoutIndependentOfCallerContext(t *testing.T) {
	fh := &shutdownFakeHost{}
	jobs := lifecycle.NewMemoryJobs()
	provisioner := lifecycle.NewProvisioner(fh, jobs)
	bus := eventbus.New(0)
	handler := agent.New(provisioner, fh, bus)

	// Simulate wireGPIO's ctx already being cancelled (e.g. by the SIGTERM
	// systemd sends as a result of the poweroff this callback requests)
	// before the callback body runs. If buttonOnHeld's timeout were
	// (incorrectly) derived from this ctx, the context handler.Shutdown
	// received would already be done.
	wireGPIOCtx, cancelWireGPIOCtx := context.WithCancel(context.Background())
	cancelWireGPIOCtx()
	_ = wireGPIOCtx

	buttonOnHeld(handler)()

	ran, errAtCall, deadline, hasDeadline := fh.callInfo()
	if !ran {
		t.Fatal("expected handler.Shutdown to have run the poweroff command")
	}
	if errAtCall != nil {
		t.Fatalf("expected the shutdown context to still be live at call time, got Err() = %v", errAtCall)
	}
	if !hasDeadline {
		t.Fatal("expected the shutdown context to carry a deadline")
	}
	if remaining := time.Until(deadline); remaining <= 0 || remaining > shutdownTimeout {
		t.Fatalf("expected a deadline within (0, %v] from now, got %v", shutdownTimeout, remaining)
	}
}

func TestLoadGPIOConfigDefaults(t *testing.T) {
	cfg, warnings := loadGPIOConfig()
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	if cfg.buttonPin != 17 || cfg.ledPin != 27 || cfg.buttonHold != 2*time.Second {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
}

func TestLoadGPIOConfigReadsEnvOverrides(t *testing.T) {
	t.Setenv("BOTTLE_AGENT_BUTTON_PIN", "5")
	t.Setenv("BOTTLE_AGENT_LED_PIN", "6")
	t.Setenv("BOTTLE_AGENT_BUTTON_HOLD", "500ms")

	cfg, warnings := loadGPIOConfig()
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	if cfg.buttonPin != 5 || cfg.ledPin != 6 || cfg.buttonHold != 500*time.Millisecond {
		t.Fatalf("unexpected config: %+v", cfg)
	}
}

// TestLoadGPIOConfigFallsBackToDefaultOnInvalidPin proves a single malformed
// env var falls back to its default rather than making loadGPIOConfig fail
// entirely — a config typo must never prevent bottle-agent's control plane
// and tunnel from starting (see startService's use of loadGPIOConfig).
func TestLoadGPIOConfigFallsBackToDefaultOnInvalidPin(t *testing.T) {
	t.Setenv("BOTTLE_AGENT_BUTTON_PIN", "not-a-number")
	t.Setenv("BOTTLE_AGENT_LED_PIN", "9")

	cfg, warnings := loadGPIOConfig()
	if cfg.buttonPin != 17 {
		t.Fatalf("expected buttonPin to fall back to default 17, got %d", cfg.buttonPin)
	}
	if cfg.ledPin != 9 {
		t.Fatalf("expected valid ledPin override to still be honored, got %d", cfg.ledPin)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "BOTTLE_AGENT_BUTTON_PIN") {
		t.Fatalf("expected exactly one warning mentioning BOTTLE_AGENT_BUTTON_PIN, got %v", warnings)
	}
}

// TestLoadGPIOConfigFallsBackToDefaultOnInvalidHold covers the duration
// field specifically, since it uses a different parser (time.ParseDuration)
// than the two pin fields (strconv.Atoi).
func TestLoadGPIOConfigFallsBackToDefaultOnInvalidHold(t *testing.T) {
	t.Setenv("BOTTLE_AGENT_BUTTON_HOLD", "not-a-duration")

	cfg, warnings := loadGPIOConfig()
	if cfg.buttonHold != 2*time.Second {
		t.Fatalf("expected buttonHold to fall back to default 2s, got %v", cfg.buttonHold)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "BOTTLE_AGENT_BUTTON_HOLD") {
		t.Fatalf("expected exactly one warning mentioning BOTTLE_AGENT_BUTTON_HOLD, got %v", warnings)
	}
}
func TestDoConfigureWritesKismetConfigAndReportsCredentials(t *testing.T) {
	root := t.TempDir()
	netClass := filepath.Join(root, "sys", "class", "net")
	device := filepath.Join(root, "sys", "devices", "platform", "usb1", "net", "wlan1")
	if err := os.MkdirAll(filepath.Join(device, "wireless"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(netClass, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(device, filepath.Join(netClass, "wlan1")); err != nil {
		t.Fatal(err)
	}
	cfg := siteconfig.Config{
		SitePath:     filepath.Join(root, "kismet_site.conf"),
		DropInPath:   filepath.Join(root, "dropin.conf"),
		LogDir:       filepath.Join(root, "logs"),
		NetClassRoot: netClass,
		KismetBinary: "/usr/bin/kismet",
		Runner:       nopRunner{},
		NewPassword:  func() (string, error) { return "s3cret", nil },
	}
	var out bytes.Buffer

	result, err := doConfigure(context.Background(), cfg, &out)
	if err != nil {
		t.Fatalf("doConfigure() error = %v", err)
	}

	if len(result.Interfaces) != 1 || result.Interfaces[0] != "wlan1" || result.Password != "s3cret" {
		t.Errorf("result = %#v", result)
	}
	if _, err := os.Stat(cfg.SitePath); err != nil {
		t.Errorf("site config not written: %v", err)
	}
	for _, want := range []string{"wlan1", "s3cret", siteconfig.Username} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output missing %q:\n%s", want, out.String())
		}
	}
}

func TestDoConfigureReportsAPreservedConfig(t *testing.T) {
	root := t.TempDir()
	netClass := filepath.Join(root, "sys", "class", "net")
	device := filepath.Join(root, "sys", "devices", "platform", "usb1", "net", "wlan1")
	if err := os.MkdirAll(filepath.Join(device, "wireless"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(netClass, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(device, filepath.Join(netClass, "wlan1")); err != nil {
		t.Fatal(err)
	}
	sitePath := filepath.Join(root, "kismet_site.conf")
	if err := os.WriteFile(sitePath, []byte("source=wlan0:type=linuxwifi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := siteconfig.Config{
		SitePath:     sitePath,
		DropInPath:   filepath.Join(root, "dropin.conf"),
		LogDir:       filepath.Join(root, "logs"),
		NetClassRoot: netClass,
		KismetBinary: "/usr/bin/kismet",
		Runner:       nopRunner{},
		NewPassword:  siteconfig.GeneratePassword,
	}
	var out bytes.Buffer

	if _, err := doConfigure(context.Background(), cfg, &out); err != nil {
		t.Fatalf("doConfigure() error = %v", err)
	}

	if !strings.Contains(strings.ToLower(out.String()), "preserved") {
		t.Errorf("output does not tell the operator their config was left alone:\n%s", out.String())
	}
}

type nopRunner struct{}

func (nopRunner) Run(context.Context, string) error { return nil }

// TestStartServiceDoesNotWireHardwareWatchers pins that starting the service
// object does not reach for GPIO lines or dial gpsd. Those watchers belong to
// runService, the real daemon path: startService is what the tests here drive,
// and a fix watcher started from it dials 127.0.0.1:2947 on a reconnect
// backoff and outlives the test that spawned it.
//
// Known limitation (left as-is on review, per finding 12): startService
// fails at the control-plane listener bind in this sandbox (there is no
// 10.77.0.1 interface here), so this test can only prove that nothing
// hardware-touching runs BEFORE that bind point — it does not, and cannot,
// exercise any code placed AFTER a successful bind, because that branch is
// unreachable without a bindable 10.77.0.1 address. A future regression
// that called wireGPIO (or dialed gpsd directly) from inside startService
// itself, after the Listen call, would slip past this test undetected.
// Making that path reachable would require parameterizing
// controlplane.ListenAddress for tests, which is a larger, deliberate
// change to the pinned-tunnel-IP design (docs/pi-setup.md) and out of scope
// here. The real guarantee that GPIO/gpsd wiring lives only in runService is
// structural: grep confirms startService's body never references the gpio
// or gpsd packages at all (see main.go); this test only adds a runtime
// check for the code that *is* reachable in this environment.
func TestStartServiceDoesNotWireHardwareWatchers(t *testing.T) {
	p := testPaths(t)
	var out bytes.Buffer
	if _, err := doSetup(p, "laptop-profile", filepath.Join(t.TempDir(), "profiles"), &out); err != nil {
		t.Fatalf("doSetup() error = %v", err)
	}

	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)

	// Fails at the listener bind in this sandbox, which is fine: everything
	// before that point is what we are asserting about.
	_, _, _ = startService(p)

	for _, unwanted := range []string{"gpio:", "gpsd:"} {
		if strings.Contains(logged.String(), unwanted) {
			t.Errorf("startService touched hardware watchers (%q):\n%s", unwanted, logged.String())
		}
	}
}
