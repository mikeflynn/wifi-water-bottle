package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/controlplane"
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
	if _, err := startService(p); err == nil || !strings.Contains(err.Error(), "bottle-agent setup") {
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

	_, err := startService(p)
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

// TestStartServiceVerifiesPendingReleaseBeforeServingAndDoesNotAbortStartup
// pins two things: the boot verifier runs before startService reaches the
// listener bind step (a pending marker naming a version that was never
// activated is decided and cleared here), and a failed verification is a
// normal, reportable outcome rather than a reason to refuse to start — the
// function must still get as far as attempting the (sandboxed, doomed)
// mTLS listener bind, exactly like TestStartServiceLoadsValidPKI without a
// marker present.
func TestStartServiceVerifiesPendingReleaseBeforeServingAndDoesNotAbortStartup(t *testing.T) {
	p := testPaths(t)
	var out bytes.Buffer
	if _, err := doSetup(p, "laptop-profile", filepath.Join(t.TempDir(), "profiles"), &out); err != nil {
		t.Fatalf("doSetup() error = %v", err)
	}
	if err := os.MkdirAll(p.stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// host.New() in this sandbox has never activated anything, so
	// ActiveRelease() reports "" — naming any non-empty version here makes
	// the marker one the verifier must reject as never-activated, without
	// needing a real health check (systemctl/network) to be reachable.
	pending := lifecycle.Pending{Version: "v2", JobID: "update-v2"}
	if err := lifecycle.WritePending(p.pendingReleasePath(), pending); err != nil {
		t.Fatalf("WritePending() error = %v", err)
	}

	_, err := startService(p)
	if err == nil || !strings.Contains(err.Error(), "start control plane") {
		t.Fatalf("expected startService to still reach the listener bind step despite a failed verification, got: %v", err)
	}

	if _, statErr := os.Stat(p.pendingReleasePath()); !os.IsNotExist(statErr) {
		t.Fatalf("expected the pending marker to be cleared after verification runs, stat err = %v", statErr)
	}

	jobs, err := lifecycle.NewFileJobs(p.jobsPath())
	if err != nil {
		t.Fatal(err)
	}
	job, ok := jobs.Get("update-v2")
	if !ok || job.State != lifecycle.Failed {
		t.Fatalf("expected job update-v2 to be recorded as Failed by the verifier, got %+v (ok=%v)", job, ok)
	}
}

func TestRunServiceCommandRejectsExtraArgs(t *testing.T) {
	if err := runServiceCommand([]string{"unexpected"}); err == nil {
		t.Fatalf("expected an error for unexpected arguments")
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
