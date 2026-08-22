// Package siteconfig writes the Kismet configuration that turns a Raspberry Pi
// into the bottle's wardriver: a capture source, gpsd, a loopback-only web
// listener with fixed credentials, and Kismet's own wardrive overlay.
//
// It is what `bottle-agent configure` runs, which is in turn what the
// provisioning lifecycle's "configure" step invokes. Every external touch
// point (filesystem roots, shell commands, password generation) is injectable
// so the whole thing is testable without root or real hardware.
package siteconfig

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// markerLine identifies a site config this package owns. Its presence is the
// entire basis for deciding whether rewriting the file is safe: no marker
// means a human wrote it, and --preserve-existing must leave it alone.
const markerLine = "# managed by bottle-agent configure -- remove this line to take ownership"

// Username is fixed; only the password is generated. Kismet's global
// httpd_username/httpd_password override the per-user ~/.kismet credentials,
// which matters because systemd may run Kismet as a different user than the
// one that set the Pi up.
const Username = "bottle"

// CommandRunner executes a shell command line.
type CommandRunner interface {
	Run(ctx context.Context, command string) error
}

type Config struct {
	SitePath     string
	DropInPath   string
	LogDir       string
	NetClassRoot string
	KismetBinary string
	Runner       CommandRunner
	// NewPassword generates the Kismet web password on first write. Injected
	// so tests are deterministic.
	NewPassword func() (string, error)
	// Overwrite replaces a site config this package does not own. It is the
	// inverse of `configure --preserve-existing`, and off by default so the
	// safe behaviour is the one you get by accident.
	Overwrite bool
}

// Result reports what Apply did, for the operator-facing output and for the
// Status response that hands the credentials to a paired laptop.
type Result struct {
	// Interfaces are the capture radios configured as Kismet sources, in the
	// order they were written.
	Interfaces []string
	Username   string
	Password   string
	// Preserved is true when an existing, human-owned site config was left
	// untouched. The rest of the steps still run.
	Preserved bool
}

// DefaultConfig points at the real Raspberry Pi OS locations.
func DefaultConfig(runner CommandRunner) Config {
	return Config{
		SitePath:     "/etc/kismet/kismet_site.conf",
		DropInPath:   "/etc/systemd/system/kismet.service.d/10-bottle-agent.conf",
		LogDir:       "/var/lib/kismet/logs",
		NetClassRoot: "/sys/class/net",
		KismetBinary: "/usr/bin/kismet",
		Runner:       runner,
		NewPassword:  GeneratePassword,
	}
}

// GeneratePassword returns a random URL-safe password.
func GeneratePassword() (string, error) {
	buf := make([]byte, 18)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate password: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// Apply makes the Pi ready to survey: it writes the Kismet site config and the
// systemd drop-in that selects wardrive mode, creates the log directory, takes
// the capture interface away from NetworkManager, and makes sure gpsd is
// listening. It is idempotent.
func Apply(ctx context.Context, cfg Config) (Result, error) {
	interfaces, err := captureInterfaces(cfg.NetClassRoot)
	if err != nil {
		return Result{}, err
	}
	result := Result{Interfaces: interfaces, Username: Username}

	existing, hadFile := readFile(cfg.SitePath)
	switch {
	case hadFile && !strings.Contains(existing, markerLine) && !cfg.Overwrite:
		// Someone else's file. Leave it exactly as it is.
		result.Preserved = true
		result.Password = valueOf(existing, "httpd_password")
	default:
		// Reusing an already-generated password keeps Apply idempotent: a
		// re-provision must not invalidate the credentials the operator is
		// already using.
		result.Password = valueOf(existing, "httpd_password")
		if result.Password == "" {
			if result.Password, err = cfg.NewPassword(); err != nil {
				return Result{}, err
			}
		}
		if err := writeFile(cfg.SitePath, render(interfaces, result.Password, cfg.LogDir), 0o640); err != nil {
			return Result{}, err
		}
		if err := cfg.Runner.Run(ctx, "chgrp kismet "+cfg.SitePath); err != nil {
			return Result{}, fmt.Errorf("grant Kismet access to its config: %w", err)
		}
	}

	if err := writeFile(cfg.DropInPath, renderDropIn(cfg.KismetBinary), 0o644); err != nil {
		return Result{}, err
	}
	if err := os.MkdirAll(cfg.LogDir, 0o2775); err != nil {
		return Result{}, fmt.Errorf("create log directory: %w", err)
	}
	commands := []string{"chgrp kismet " + cfg.LogDir}
	// NetworkManager will otherwise fight Kismet for the capture radios.
	for _, iface := range interfaces {
		commands = append(commands, "nmcli device set "+iface+" managed no")
	}
	commands = append(commands,
		"systemctl daemon-reload",
		// The provisioning hardware gate proves GPS by dialing gpsd, so it
		// has to be listening before that check runs.
		"systemctl enable --now gpsd.socket",
	)
	for _, command := range commands {
		if err := cfg.Runner.Run(ctx, command); err != nil {
			return Result{}, err
		}
	}
	return result, nil
}

// render builds the site config. Kismet loads kismet_site.conf last, so these
// replace any same-named option from the shipped configs; the wardrive overlay
// is selected separately via --override, which outranks even this file.
func render(interfaces []string, password, logDir string) string {
	lines := []string{
		markerLine,
		"",
		"# Capture sources: every monitor-mode radio detected at provision time.",
	}
	for i, iface := range interfaces {
		lines = append(lines, fmt.Sprintf("source=%s:type=linuxwifi,name=bottle%d", iface, i))
	}
	return strings.Join(append(lines, []string{
		"",
		"# Location comes from gpsd; wardrive mode only logs rows once it has a fix.",
		"gps=gpsd:host=localhost,port=2947,reconnect=true",
		"",
		"# The laptop reaches this only through the agent's authenticated tunnel,",
		"# never over the wire. Binding anything but loopback breaks that boundary.",
		"httpd_bind_address=127.0.0.1",
		"httpd_port=2501",
		"httpd_username=" + Username,
		"httpd_password=" + password,
		"",
		"log_prefix=" + strings.TrimSuffix(logDir, "/") + "/",
		"",
	}...), "\n")
}

// renderDropIn selects Kismet's shipped wardrive overlay. --override outranks
// every config file, so this is unambiguous in a way that an include= line
// inside kismet_site.conf would not be.
func renderDropIn(binary string) string {
	return strings.Join([]string{
		markerLine,
		"[Service]",
		"ExecStart=",
		"ExecStart=" + binary + " --no-ncurses --override wardrive",
		"",
	}, "\n")
}

// captureInterfaces returns the radios to capture with: every USB-attached
// wireless interface, or the remaining wireless interfaces if none is
// USB-attached.
//
// The distinction matters on a Pi, whose onboard radio is a poor capture
// device and is often the Pi's own network. USB adapters are the ones plugged
// in deliberately, so they win whenever any are present; the fallback keeps a
// build with no USB adapter working rather than refusing to configure.
func captureInterfaces(netClassRoot string) ([]string, error) {
	matches, err := filepath.Glob(filepath.Join(netClassRoot, "*", "wireless"))
	if err != nil || len(matches) == 0 {
		return nil, fmt.Errorf("no wireless interface found under %s", netClassRoot)
	}
	sort.Strings(matches)

	var usb, other []string
	for _, match := range matches {
		iface := filepath.Base(filepath.Dir(match))
		if isUSB(filepath.Join(netClassRoot, iface)) {
			usb = append(usb, iface)
			continue
		}
		other = append(other, iface)
	}
	if len(usb) > 0 {
		return usb, nil
	}
	return other, nil
}

// isUSB reports whether a /sys/class/net entry resolves into the USB bus.
// Each entry is a symlink into the device tree, so a USB adapter's real path
// contains a /usb segment while the Pi's onboard radio resolves through the
// SDIO/mmc host instead.
func isUSB(netClassEntry string) bool {
	resolved, err := filepath.EvalSymlinks(netClassEntry)
	if err != nil {
		return false
	}
	for _, segment := range strings.Split(filepath.ToSlash(resolved), "/") {
		if strings.HasPrefix(segment, "usb") {
			return true
		}
	}
	return false
}

func readFile(path string) (string, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	return string(data), true
}

func writeFile(path, content string, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), perm); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	// WriteFile only applies perm when it creates the file; an existing file
	// keeps its old mode, which would leave the password world-readable.
	return os.Chmod(path, perm)
}

// ReadCredentials returns the Kismet web login from a site config, or empty
// strings if the Pi has not been configured yet. The running agent uses it to
// hand the credentials to an authenticated laptop over the control plane.
func ReadCredentials(sitePath string) (username, password string) {
	content, ok := readFile(sitePath)
	if !ok {
		return "", ""
	}
	return valueOf(content, "httpd_username"), valueOf(content, "httpd_password")
}

// valueOf reads a `key=value` line out of a Kismet config.
func valueOf(content, key string) string {
	for _, line := range strings.Split(content, "\n") {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), key+"="); ok {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
