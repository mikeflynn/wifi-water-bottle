package siteconfig

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type fakeRunner struct {
	commands []string
	err      error
}

func (r *fakeRunner) Run(_ context.Context, command string) error {
	r.commands = append(r.commands, command)
	return r.err
}

// addInterface builds one entry in the fake /sys tree: a device directory on
// the given bus, plus the /sys/class/net symlink pointing at it, mirroring how
// Linux exposes real interfaces. bus is a path fragment such as
// "platform/soc/fe300000.mmcnr/mmc_host" (onboard) or "platform/usb1" (USB).
func addInterface(t *testing.T, root, netClass, bus, iface string, wireless bool) {
	t.Helper()
	device := filepath.Join(root, "sys", "devices", bus, "net", iface)
	if err := os.MkdirAll(device, 0o755); err != nil {
		t.Fatal(err)
	}
	if wireless {
		if err := os.MkdirAll(filepath.Join(device, "wireless"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(netClass, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(device, filepath.Join(netClass, iface)); err != nil {
		t.Fatal(err)
	}
}

// testConfig builds a Config rooted entirely in a temp directory, with one USB
// wireless interface visible, so Apply can be exercised without root or a Pi.
func testConfig(t *testing.T) (Config, *fakeRunner) {
	t.Helper()
	root := t.TempDir()
	netClass := filepath.Join(root, "sys", "class", "net")
	addInterface(t, root, netClass, "platform/scb/fd500000.pcie/0000:00:00.0", "eth0", false)
	addInterface(t, root, netClass, "virtual", "lo", false)
	addInterface(t, root, netClass, "platform/usb1/1-1/1-1:1.0", "wlan1", true)
	runner := &fakeRunner{}
	return Config{
		SitePath:     filepath.Join(root, "etc", "kismet", "kismet_site.conf"),
		DropInPath:   filepath.Join(root, "etc", "systemd", "kismet.service.d", "10-bottle-agent.conf"),
		LogDir:       filepath.Join(root, "var", "lib", "kismet", "logs"),
		NetClassRoot: netClass,
		KismetBinary: "/usr/bin/kismet",
		Runner:       runner,
		NewPassword:  func() (string, error) { return "generated-secret", nil },
	}, runner
}

func readSite(t *testing.T, cfg Config) string {
	t.Helper()
	data, err := os.ReadFile(cfg.SitePath)
	if err != nil {
		t.Fatalf("read site config: %v", err)
	}
	return string(data)
}

func TestApplyWritesWardriveSiteConfig(t *testing.T) {
	cfg, _ := testConfig(t)

	result, err := Apply(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	if result.Preserved {
		t.Error("Preserved = true, want false when no config existed")
	}
	if len(result.Interfaces) != 1 || result.Interfaces[0] != "wlan1" {
		t.Errorf("Interfaces = %#v, want [wlan1]", result.Interfaces)
	}

	site := readSite(t, cfg)
	for _, want := range []string{
		markerLine,
		"source=wlan1:type=linuxwifi",
		"gps=gpsd:host=localhost,port=2947,reconnect=true",
		"httpd_bind_address=127.0.0.1",
		"httpd_port=2501",
		"httpd_username=" + result.Username,
		"httpd_password=generated-secret",
	} {
		if !strings.Contains(site, want) {
			t.Errorf("site config missing %q:\n%s", want, site)
		}
	}
}

func TestApplyWritesSiteConfigReadableOnlyByKismet(t *testing.T) {
	cfg, runner := testConfig(t)

	if _, err := Apply(context.Background(), cfg); err != nil {
		t.Fatalf("Apply() error = %v", err)
	}

	info, err := os.Stat(cfg.SitePath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o640 {
		t.Errorf("site config mode = %o, want 640 (it holds the Kismet password)", perm)
	}
	if !ranCommand(runner, "chgrp kismet "+cfg.SitePath) {
		t.Errorf("expected the site config to be chgrp'd to kismet, ran %#v", runner.commands)
	}
}

func TestApplyPreservesAHandEditedSiteConfig(t *testing.T) {
	cfg, _ := testConfig(t)
	if err := os.MkdirAll(filepath.Dir(cfg.SitePath), 0o755); err != nil {
		t.Fatal(err)
	}
	original := "# mine, do not touch\nsource=wlan0:type=linuxwifi\n"
	if err := os.WriteFile(cfg.SitePath, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}

	result, err := Apply(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	if !result.Preserved {
		t.Error("Preserved = false, want true for a config we did not write")
	}
	if got := readSite(t, cfg); got != original {
		t.Errorf("hand-edited config was modified:\n%s", got)
	}
}

func TestApplyReusesAnAlreadyGeneratedPassword(t *testing.T) {
	cfg, _ := testConfig(t)
	if _, err := Apply(context.Background(), cfg); err != nil {
		t.Fatalf("first Apply() error = %v", err)
	}

	cfg.NewPassword = func() (string, error) { return "rotated-secret", nil }
	result, err := Apply(context.Background(), cfg)
	if err != nil {
		t.Fatalf("second Apply() error = %v", err)
	}

	if result.Password != "generated-secret" {
		t.Errorf("Password = %q, want the original to be reused rather than rotated", result.Password)
	}
	if site := readSite(t, cfg); strings.Contains(site, "rotated-secret") {
		t.Errorf("re-running rotated the password:\n%s", site)
	}
}

func TestApplySelectsWardriveModeViaSystemdDropIn(t *testing.T) {
	cfg, runner := testConfig(t)

	if _, err := Apply(context.Background(), cfg); err != nil {
		t.Fatalf("Apply() error = %v", err)
	}

	data, err := os.ReadFile(cfg.DropInPath)
	if err != nil {
		t.Fatalf("read drop-in: %v", err)
	}
	dropIn := string(data)
	// The bare ExecStart= reset is required, or systemd appends rather than
	// replaces and Kismet is started twice.
	for _, want := range []string{"[Service]", "ExecStart=\n", "--override wardrive", "--no-ncurses"} {
		if !strings.Contains(dropIn, want) {
			t.Errorf("drop-in missing %q:\n%s", want, dropIn)
		}
	}
	if !ranCommand(runner, "systemctl daemon-reload") {
		t.Errorf("drop-in written without reloading systemd, ran %#v", runner.commands)
	}
}

func TestApplyFreesTheRadioAndStartsGPSD(t *testing.T) {
	cfg, runner := testConfig(t)

	if _, err := Apply(context.Background(), cfg); err != nil {
		t.Fatalf("Apply() error = %v", err)
	}

	// NetworkManager owning the radio breaks monitor mode; gpsd must be
	// listening before the provisioning hardware gate dials it.
	for _, want := range []string{
		"nmcli device set wlan1 managed no",
		"systemctl enable --now gpsd.socket",
	} {
		if !ranCommand(runner, want) {
			t.Errorf("expected %q, ran %#v", want, runner.commands)
		}
	}
}

func TestApplyCreatesTheLogDirectory(t *testing.T) {
	cfg, _ := testConfig(t)

	if _, err := Apply(context.Background(), cfg); err != nil {
		t.Fatalf("Apply() error = %v", err)
	}

	info, err := os.Stat(cfg.LogDir)
	if err != nil {
		t.Fatalf("stat log dir: %v", err)
	}
	if !info.IsDir() {
		t.Errorf("%s is not a directory", cfg.LogDir)
	}
}

func TestApplyStillPreparesTheHostWhenPreservingConfig(t *testing.T) {
	// A hand-edited Kismet config must not stop provisioning from doing the
	// rest of its work.
	cfg, runner := testConfig(t)
	if err := os.MkdirAll(filepath.Dir(cfg.SitePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.SitePath, []byte("source=wlan0:type=linuxwifi\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	result, err := Apply(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	if !result.Preserved {
		t.Fatal("Preserved = false, want true")
	}
	if !ranCommand(runner, "systemctl enable --now gpsd.socket") {
		t.Errorf("preserving the config skipped host preparation, ran %#v", runner.commands)
	}
}

func TestApplyFailsWhenNoWirelessInterfaceExists(t *testing.T) {
	cfg, _ := testConfig(t)
	if err := os.Remove(filepath.Join(cfg.NetClassRoot, "wlan1")); err != nil {
		t.Fatal(err)
	}

	if _, err := Apply(context.Background(), cfg); err == nil {
		t.Fatal("Apply() error = nil, want an error when there is no radio to capture with")
	} else if !strings.Contains(err.Error(), "wireless") {
		t.Errorf("error = %v, want it to mention the missing wireless interface", err)
	}
}

func TestApplyOverwritesAHandEditedConfigWhenNotPreserving(t *testing.T) {
	cfg, _ := testConfig(t)
	cfg.Overwrite = true
	if err := os.MkdirAll(filepath.Dir(cfg.SitePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.SitePath, []byte("source=wlan0:type=linuxwifi\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	result, err := Apply(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	if result.Preserved {
		t.Error("Preserved = true, want false when overwriting was requested")
	}
	if site := readSite(t, cfg); !strings.Contains(site, markerLine) {
		t.Errorf("config was not replaced:\n%s", site)
	}
}

func TestReadCredentialsReturnsWhatApplyWrote(t *testing.T) {
	cfg, _ := testConfig(t)
	if _, err := Apply(context.Background(), cfg); err != nil {
		t.Fatalf("Apply() error = %v", err)
	}

	user, password := ReadCredentials(cfg.SitePath)
	if user != Username || password != "generated-secret" {
		t.Errorf("ReadCredentials() = %q/%q, want %q/generated-secret", user, password, Username)
	}
}

func TestReadCredentialsIsEmptyWhenUnconfigured(t *testing.T) {
	if user, password := ReadCredentials(filepath.Join(t.TempDir(), "absent.conf")); user != "" || password != "" {
		t.Errorf("ReadCredentials() = %q/%q, want empty for a Pi that has not been configured", user, password)
	}
}

func ranCommand(r *fakeRunner, want string) bool {
	for _, command := range r.commands {
		if command == want {
			return true
		}
	}
	return false
}

func TestApplyPrefersUSBAdaptersOverTheOnboardRadio(t *testing.T) {
	cfg, _ := testConfig(t)
	root := filepath.Dir(filepath.Dir(filepath.Dir(cfg.NetClassRoot)))
	// The Pi's own radio hangs off the SDIO/mmc bus, not USB.
	addInterface(t, root, cfg.NetClassRoot, "platform/soc/fe300000.mmcnr/mmc_host/mmc1", "wlan0", true)

	result, err := Apply(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Apply() error = %v", err)
	}

	for _, iface := range result.Interfaces {
		if iface == "wlan0" {
			t.Errorf("Interfaces = %#v, want the onboard radio excluded", result.Interfaces)
		}
	}
	if site := readSite(t, cfg); strings.Contains(site, "source=wlan0") {
		t.Errorf("onboard radio configured as a capture source:\n%s", site)
	}
}

func TestApplyConfiguresEveryUSBAdapter(t *testing.T) {
	cfg, _ := testConfig(t)
	root := filepath.Dir(filepath.Dir(filepath.Dir(cfg.NetClassRoot)))
	addInterface(t, root, cfg.NetClassRoot, "platform/usb1/1-2/1-2:1.0", "wlan2", true)
	addInterface(t, root, cfg.NetClassRoot, "platform/usb1/1-3/1-3:1.0", "wlan3", true)

	result, err := Apply(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Apply() error = %v", err)
	}

	if len(result.Interfaces) != 3 {
		t.Fatalf("Interfaces = %#v, want all three USB radios", result.Interfaces)
	}
	site := readSite(t, cfg)
	for i, iface := range []string{"wlan1", "wlan2", "wlan3"} {
		want := fmt.Sprintf("source=%s:type=linuxwifi,name=bottle%d", iface, i)
		if !strings.Contains(site, want) {
			t.Errorf("site config missing %q:\n%s", want, site)
		}
	}
}

func TestApplyFreesEveryCaptureRadioFromNetworkManager(t *testing.T) {
	cfg, runner := testConfig(t)
	root := filepath.Dir(filepath.Dir(filepath.Dir(cfg.NetClassRoot)))
	addInterface(t, root, cfg.NetClassRoot, "platform/usb1/1-2/1-2:1.0", "wlan2", true)

	if _, err := Apply(context.Background(), cfg); err != nil {
		t.Fatalf("Apply() error = %v", err)
	}

	for _, iface := range []string{"wlan1", "wlan2"} {
		if !ranCommand(runner, "nmcli device set "+iface+" managed no") {
			t.Errorf("radio %s left under NetworkManager, ran %#v", iface, runner.commands)
		}
	}
}

func TestApplyFallsBackToTheOnboardRadioWhenNoUSBAdapterIsPresent(t *testing.T) {
	// A minimal build with no USB adapter should still work rather than
	// refusing to configure anything.
	cfg, _ := testConfig(t)
	root := filepath.Dir(filepath.Dir(filepath.Dir(cfg.NetClassRoot)))
	if err := os.Remove(filepath.Join(cfg.NetClassRoot, "wlan1")); err != nil {
		t.Fatal(err)
	}
	addInterface(t, root, cfg.NetClassRoot, "platform/soc/fe300000.mmcnr/mmc_host/mmc1", "wlan0", true)

	result, err := Apply(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	if len(result.Interfaces) != 1 || result.Interfaces[0] != "wlan0" {
		t.Errorf("Interfaces = %#v, want the onboard radio as a fallback", result.Interfaces)
	}
}
