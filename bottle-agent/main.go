package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/agent"
	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/captures"
	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/controlplane"
	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/eventbus"
	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/gpio"
	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/gpsd"
	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/host"
	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/lifecycle"
	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/pki"
	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/siteconfig"
	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/tunnel"
)

const (
	kismetAddr = "127.0.0.1:2501"

	caValidity     = 10 * 365 * 24 * time.Hour
	serverValidity = 10 * 365 * 24 * time.Hour
	clientValidity = 5 * 365 * 24 * time.Hour
)

// version identifies the running build. It defaults to "dev" for local and
// test builds; release builds set it via -ldflags "-X main.version=...".
var version = "dev"

// paths locates every file bottle-agent reads or writes. defaultPaths()
// points at the real production locations; tests construct a paths value
// pointing at a t.TempDir() instead, so the setup/run wiring logic is
// exercised for real without root or touching a real Pi's filesystem.
type paths struct {
	pkiDir   string
	stateDir string
}

func defaultPaths() paths {
	return paths{
		pkiDir:   envOr("BOTTLE_AGENT_PKI_DIR", "/etc/bottle-agent/pki"),
		stateDir: envOr("BOTTLE_AGENT_STATE_DIR", "/var/lib/bottle-agent"),
	}
}

func (p paths) caCertPath() string   { return filepath.Join(p.pkiDir, "ca.pem") }
func (p paths) caKeyPath() string    { return filepath.Join(p.pkiDir, "ca-key.pem") }
func (p paths) serverCert() string   { return filepath.Join(p.pkiDir, "server-cert.pem") }
func (p paths) serverKey() string    { return filepath.Join(p.pkiDir, "server-key.pem") }
func (p paths) pairingsPath() string { return filepath.Join(p.stateDir, "pairings.json") }
func (p paths) jobsPath() string     { return filepath.Join(p.stateDir, "jobs.json") }
func (p paths) pendingReleasePath() string {
	return filepath.Join(p.stateDir, "pending-release.json")
}
func (p paths) updateOutcomePath() string {
	return filepath.Join(p.stateDir, "last-update.json")
}

func envOr(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return fallback
}

type gpioConfig struct {
	chip       string
	buttonPin  int
	buttonHold time.Duration
	ledPin     int
}

const (
	defaultGPIOChip      = "gpiochip0"
	defaultButtonPin     = 17
	defaultLEDPin        = 27
	defaultButtonHoldStr = "2s"
)

// loadGPIOConfig reads the GPIO env var overrides. A malformed value for a
// given var falls back to that var's default and is logged by the caller
// (via the returned per-field warnings) rather than treated as fatal — a
// typo in one env var must never prevent the rest of bottle-agent (control
// plane, tunnel) from starting. loadGPIOConfig never returns an error; the
// second return value collects human-readable descriptions of any values
// that fell back, for the caller to log.
func loadGPIOConfig() (gpioConfig, []string) {
	var warnings []string

	buttonPin, err := strconv.Atoi(envOr("BOTTLE_AGENT_BUTTON_PIN", strconv.Itoa(defaultButtonPin)))
	if err != nil {
		warnings = append(warnings, fmt.Sprintf("BOTTLE_AGENT_BUTTON_PIN invalid (%v), using default %d", err, defaultButtonPin))
		buttonPin = defaultButtonPin
	}
	ledPin, err := strconv.Atoi(envOr("BOTTLE_AGENT_LED_PIN", strconv.Itoa(defaultLEDPin)))
	if err != nil {
		warnings = append(warnings, fmt.Sprintf("BOTTLE_AGENT_LED_PIN invalid (%v), using default %d", err, defaultLEDPin))
		ledPin = defaultLEDPin
	}
	hold, err := time.ParseDuration(envOr("BOTTLE_AGENT_BUTTON_HOLD", defaultButtonHoldStr))
	if err != nil {
		warnings = append(warnings, fmt.Sprintf("BOTTLE_AGENT_BUTTON_HOLD invalid (%v), using default %s", err, defaultButtonHoldStr))
		hold, _ = time.ParseDuration(defaultButtonHoldStr)
	}
	return gpioConfig{chip: defaultGPIOChip, buttonPin: buttonPin, buttonHold: hold, ledPin: ledPin}, warnings
}

func main() {
	args := os.Args[1:]
	var err error
	switch {
	case len(args) > 0 && args[0] == "setup":
		err = runSetupCommand(args[1:], os.Stdout)
	case len(args) > 0 && args[0] == "configure":
		err = runConfigureCommand(args[1:], os.Stdout)
	case len(args) > 0 && args[0] == "version":
		err = runVersionCommand(args[1:], os.Stdout)
	default:
		err = runServiceCommand(args)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// runVersionCommand prints the build's embedded version and exits 0. It
// deliberately does NOT require root: host.Host.VerifyStaged execs a
// just-pushed, not-yet-activated release binary with exactly this
// subcommand before that release is ever trusted with the pending marker or
// the "current" symlink, and that smoke-run has no reason to need
// privileges a plain version print doesn't.
func runVersionCommand(args []string, out io.Writer) error {
	if len(args) != 0 {
		return errors.New("usage: bottle-agent version")
	}
	fmt.Fprintln(out, version)
	return nil
}

func requireRoot() error {
	if os.Geteuid() != 0 {
		return errors.New("must run as root (writes under /etc/bottle-agent and /var/lib/bottle-agent)")
	}
	return nil
}

// runServiceCommand starts the mTLS control plane and Kismet tunnel relay.
// It expects `bottle-agent setup` to have already been run once.
func runServiceCommand(args []string) error {
	if err := requireRoot(); err != nil {
		return err
	}
	if len(args) != 0 {
		return errors.New("usage: bottle-agent [setup --profile NAME]")
	}
	return runService(defaultPaths(), os.Stdout)
}

func runService(p paths, out io.Writer) error {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	server, handler, err := startService(p)
	if err != nil {
		return err
	}
	defer server.Close()

	// Hardware watchers belong to the real daemon, not to startService: they
	// reach for GPIO lines and dial gpsd on a reconnect backoff, and
	// startService is what the unit tests drive. Wiring them here keeps the
	// tests off the hardware and off the network, and ties the watchers'
	// lifetime to the signal context below.
	gpioCfg, gpioWarnings := loadGPIOConfig()
	for _, w := range gpioWarnings {
		log.Printf("gpio: %s", w)
	}
	wireGPIO(ctx, gpioCfg, handler)

	fmt.Fprintf(out, "bottle-agent listening at %s (Kismet relay -> %s)\n", controlplane.ListenAddress, kismetAddr)

	<-ctx.Done()
	fmt.Fprintln(out, "shutting down")
	return nil
}

// startService performs all the wiring — loading PKI/pairing/job state,
// constructing the handler, and starting the mTLS listener and Kismet relay
// — without blocking, so tests can start it, assert it worked, and Close it
// immediately instead of waiting on an OS signal. It returns the handler so
// runService can attach the GPIO/gpsd watchers, which deliberately do not
// start here (see runService).
func startService(p paths) (*controlplane.Server, *agent.Handler, error) {
	caPEM, err := os.ReadFile(p.caCertPath())
	if err != nil {
		return nil, nil, fmt.Errorf("read CA (run `bottle-agent setup` first): %w", err)
	}
	roots, err := controlplane.PinnedClientCA(caPEM)
	if err != nil {
		return nil, nil, err
	}
	cert, err := tls.LoadX509KeyPair(p.serverCert(), p.serverKey())
	if err != nil {
		return nil, nil, fmt.Errorf("load server certificate (run `bottle-agent setup` first): %w", err)
	}
	tlsConfig := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    roots,
		Certificates: []tls.Certificate{cert},
	}

	pairings, err := controlplane.NewPersistentPairingStore(p.pairingsPath())
	if err != nil {
		return nil, nil, fmt.Errorf("load pairing store: %w", err)
	}

	h := host.New()
	jobs, err := lifecycle.NewFileJobs(p.jobsPath())
	if err != nil {
		return nil, nil, fmt.Errorf("load job store: %w", err)
	}
	provisioner := lifecycle.NewProvisioner(h, jobs)
	bus := eventbus.New(0)
	handler := agent.New(provisioner, h, bus)
	handler.SetUpdater(lifecycle.NewPushUpdater(h, jobs, p.pendingReleasePath()))
	// Read on each Status call, so provisioning a Pi mid-session surfaces the
	// new Kismet login without restarting the service.
	handler.SetKismetCredentials(func() (string, string) {
		return siteconfig.ReadCredentials(siteconfig.DefaultConfig(nil).SitePath)
	})
	handler.SetCaptureStore(captures.Store{Dir: siteconfig.DefaultConfig(nil).LogDir})
	// Read on each Status call, so an activation that lands on disk (and the
	// restart it triggers) surfaces without a further restart of its own,
	// and so a boot-time verification outcome (including a rollback) is
	// visible as soon as the Verifier below has written it.
	handler.SetReleaseInfo(func() (string, string, *controlplane.UpdateOutcome) {
		return readReleaseInfo(version, h, p.updateOutcomePath())
	})

	// The control plane binds and starts serving (in its own goroutine)
	// before the pending-release verifier runs below: it is the operator's
	// only remote channel into the Pi, and a Pi mid-failed-update — the
	// verifier's rollback path SIGTERMs the process — is exactly when that
	// channel matters most. Blocking the bind on a health check that can
	// itself take up to a minute (or never return, on the process being
	// killed out from under it) would leave the operator locked out during
	// the one moment they most need in.
	server, err := controlplane.Listen(controlplane.ListenAddress, tlsConfig, pairings, handler)
	if err != nil {
		return nil, nil, fmt.Errorf("start control plane: %w", err)
	}

	relay, err := tunnel.NewServer(kismetAddr, net.Dial)
	if err != nil {
		server.Close()
		return nil, nil, fmt.Errorf("start Kismet tunnel relay: %w", err)
	}
	server.SetKismetTunnel(relay)

	// A pending marker from an update applied on the previous boot is
	// resolved now that the control plane is already reachable: a
	// rolled-back or abandoned update is a normal, reportable outcome, not
	// a reason to refuse to start the service. Run synchronously (not in a
	// goroutine) so the startup log order still tells the operator what
	// happened, in order, before runService's own "listening at" message.
	verifier := lifecycle.NewVerifier(h, jobs, p.pendingReleasePath(), 60*time.Second, p.updateOutcomePath())
	if pending, err := verifier.VerifyPending(); err != nil {
		fmt.Fprintf(os.Stderr, "pending release %s: %v\n", pending.Version, err)
	}

	return server, handler, nil
}

// readReleaseInfo is what SetReleaseInfo's closure reduces to: the running
// build's version, the currently active release, and the last update
// verdict Verifier.record persisted to outcomePath, if any. Split out as its
// own function (rather than an inline closure) so it's directly testable
// without a bound listener — on a real Pi, the verifier's rollback path
// SIGTERMs the very process running it, so this file is the only way a
// laptop ever learns an update rolled back at all.
func readReleaseInfo(version string, h *host.Host, outcomePath string) (string, string, *controlplane.UpdateOutcome) {
	active := h.ActiveRelease()
	outcome, ok, err := lifecycle.LoadOutcome(outcomePath)
	if err != nil || !ok {
		return version, active, nil
	}
	return version, active, &controlplane.UpdateOutcome{
		Version: outcome.Version,
		State:   outcome.State,
		Message: outcome.Message,
	}
}

func runSetupCommand(args []string, out io.Writer) error {
	if err := requireRoot(); err != nil {
		return err
	}
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	profile := fs.String("profile", "", "name for this laptop profile, e.g. laptop-profile")
	outDir := fs.String("out", "bottle-agent-profiles", "directory (relative to cwd) to write the profile's PEM files into")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *profile == "" {
		return errors.New("setup requires --profile NAME")
	}
	_, err := doSetup(defaultPaths(), *profile, *outDir, out)
	return err
}

// runConfigureCommand is what the provisioning lifecycle's "configure" step
// shells out to. The flags mirror that call site: --preserve-existing keeps a
// site config this agent does not own, and --backup-created is the lifecycle
// asserting it already archived the old configuration.
func runConfigureCommand(args []string, out io.Writer) error {
	if err := requireRoot(); err != nil {
		return err
	}
	fs := flag.NewFlagSet("configure", flag.ContinueOnError)
	preserve := fs.Bool("preserve-existing", false, "leave a Kismet site config this agent did not write untouched")
	backupCreated := fs.Bool("backup-created", false, "the caller has already backed up the existing configuration")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !*preserve && !*backupCreated {
		return errors.New("configure replaces /etc/kismet/kismet_site.conf: pass --preserve-existing, or --backup-created to confirm a backup exists")
	}
	cfg := siteconfig.DefaultConfig(shellRunner{})
	cfg.Overwrite = !*preserve
	_, err := doConfigure(context.Background(), cfg, out)
	return err
}

// doConfigure applies the Kismet wardriver configuration and reports what it
// did, including the web credentials the operator needs for the tunnel.
func doConfigure(ctx context.Context, cfg siteconfig.Config, out io.Writer) (siteconfig.Result, error) {
	result, err := siteconfig.Apply(ctx, cfg)
	if err != nil {
		return result, err
	}
	if result.Preserved {
		fmt.Fprintf(out, "Kismet site config preserved (not written by bottle-agent): %s\n", cfg.SitePath)
	} else {
		fmt.Fprintf(out, "Kismet configured for wardriving: %s\n", cfg.SitePath)
	}
	fmt.Fprintf(out, "  capture radios:    %s\n", strings.Join(result.Interfaces, ", "))
	fmt.Fprintf(out, "  Kismet web login:  %s / %s\n", result.Username, result.Password)
	return result, nil
}

// shellRunner adapts host's sh -c execution to siteconfig.CommandRunner.
type shellRunner struct{}

func (shellRunner) Run(ctx context.Context, command string) error {
	return host.New().Run(ctx, command)
}

// doSetup is the one-time local bootstrap: generate (or reuse) the CA and
// Pi server certificate, issue a new client certificate for the named
// profile, and pair its fingerprint directly into the persistent allowlist
// — no network round-trip, so nothing needs to be exposed for it. It
// returns the new profile's fingerprint for callers (and tests) that want
// to confirm what got paired.
func doSetup(p paths, profile, outDir string, out io.Writer) (fingerprint string, err error) {
	ca, err := loadOrCreateCA(p)
	if err != nil {
		return "", err
	}
	if err := ensureServerCert(p, ca); err != nil {
		return "", err
	}

	clientCertPEM, clientKeyPEM, err := ca.IssueClientCert(profile, clientValidity)
	if err != nil {
		return "", fmt.Errorf("issue client certificate: %w", err)
	}
	fingerprint, err = pki.Fingerprint(clientCertPEM)
	if err != nil {
		return "", err
	}

	pairings, err := controlplane.NewPersistentPairingStore(p.pairingsPath())
	if err != nil {
		return "", fmt.Errorf("load pairing store: %w", err)
	}
	pairings.OpenPhysicalWindow()
	if err := pairings.Pair(fingerprint); err != nil {
		pairings.ClosePhysicalWindow()
		return "", fmt.Errorf("pair profile: %w", err)
	}
	pairings.ClosePhysicalWindow()

	caCertPEM, _, err := ca.EncodePEM()
	if err != nil {
		return "", err
	}
	profileDir := filepath.Join(outDir, profile)
	if err := os.MkdirAll(profileDir, 0o755); err != nil {
		return "", fmt.Errorf("create profile output dir: %w", err)
	}
	files := map[string][]byte{
		"ca.pem":          caCertPEM,
		"client-cert.pem": clientCertPEM,
		"client-key.pem":  clientKeyPEM,
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(profileDir, name), data, 0o600); err != nil {
			return "", fmt.Errorf("write %s: %w", name, err)
		}
	}

	fmt.Fprintf(out, "Profile %q paired (fingerprint %s).\n", profile, fingerprint)
	fmt.Fprintf(out, "Copy these to your laptop, then run:\n\n")
	fmt.Fprintf(out, "  scp -r %s <laptop>:~/\n\n", profileDir)
	fmt.Fprintf(out, "  cd bottle-tui\n")
	fmt.Fprintf(out, "  go run . control profile import --ca %s/ca.pem --cert %s/client-cert.pem --key %s/client-key.pem --id %s\n",
		profile, profile, profile, profile)
	fmt.Fprintf(out, "\nThese files are owned by root; `sudo scp`/`sudo chown` them off as needed.\n")
	return fingerprint, nil
}

func loadOrCreateCA(p paths) (*pki.CA, error) {
	certPEM, certErr := os.ReadFile(p.caCertPath())
	keyPEM, keyErr := os.ReadFile(p.caKeyPath())
	if certErr == nil && keyErr == nil {
		return pki.LoadCA(certPEM, keyPEM)
	}
	ca, err := pki.NewCA("bottle-agent", caValidity)
	if err != nil {
		return nil, fmt.Errorf("generate CA: %w", err)
	}
	certPEM, keyPEM, err = ca.EncodePEM()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(p.pkiDir, 0o700); err != nil {
		return nil, fmt.Errorf("create PKI dir: %w", err)
	}
	if err := os.WriteFile(p.caCertPath(), certPEM, 0o600); err != nil {
		return nil, fmt.Errorf("write CA certificate: %w", err)
	}
	if err := os.WriteFile(p.caKeyPath(), keyPEM, 0o600); err != nil {
		return nil, fmt.Errorf("write CA key: %w", err)
	}
	return ca, nil
}

func ensureServerCert(p paths, ca *pki.CA) error {
	if _, err := os.Stat(p.serverCert()); err == nil {
		return nil
	}
	certPEM, keyPEM, err := ca.IssueServerCert("bottle-agent", []net.IP{net.ParseIP("10.77.0.1")}, serverValidity)
	if err != nil {
		return fmt.Errorf("issue server certificate: %w", err)
	}
	if err := os.WriteFile(p.serverCert(), certPEM, 0o600); err != nil {
		return fmt.Errorf("write server certificate: %w", err)
	}
	if err := os.WriteFile(p.serverKey(), keyPEM, 0o600); err != nil {
		return fmt.Errorf("write server key: %w", err)
	}
	return nil
}

// shutdownTimeout bounds how long the button-triggered poweroff command is
// allowed to run before Shutdown gives up waiting and reports an error,
// rather than blocking its goroutine forever against a wedged systemd. 30s
// is generous for a poweroff to at least get started.
const shutdownTimeout = 30 * time.Second

// buttonOnHeld builds the callback Button fires once the power button has
// been held long enough. Split out of wireGPIO (rather than an inline
// closure there) so it is unit-testable without real GPIO hardware — see
// TestButtonOnHeldUsesBoundedTimeoutIndependentOfCallerContext.
//
// FIX 3: the timeout context here MUST derive from context.Background(),
// NOT from wireGPIO's ctx (which is why this function takes no ctx
// parameter at all). systemd will SIGTERM the whole agent process as a
// direct consequence of the poweroff this callback is about to request,
// which cancels wireGPIO's ctx. Binding the command to that ctx would mean
// the very command that requests the shutdown gets killed by the shutdown
// it requested, mid-flight, the moment systemd reacts. Do not "simplify"
// this by threading ctx through here.
func buttonOnHeld(handler *agent.Handler) func() {
	return func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := handler.Shutdown(shutdownCtx); err != nil {
			log.Printf("gpio: shutdown command failed: %v", err)
		}
	}
}

// wireGPIO starts the power-button and GPS-lock-LED background watchers.
// Missing GPIO hardware (e.g. running off the Pi) is logged and skipped,
// not fatal — the rest of the agent must still start. GPS fix state is
// still tracked via handler.SetGPSFix even if the LED itself is
// unavailable, so Status/events stay accurate.
func wireGPIO(ctx context.Context, cfg gpioConfig, handler *agent.Handler) {
	buttonLine, err := gpio.NewChipInputLine(cfg.chip, cfg.buttonPin)
	if err != nil {
		log.Printf("gpio: power button unavailable: %v", err)
	} else {
		button := gpio.NewButton(buttonLine, cfg.buttonHold, buttonOnHeld(handler))
		go func() {
			if err := button.Run(ctx); err != nil {
				log.Printf("gpio: power button watcher stopped: %v", err)
			}
		}()
	}

	setLED := func(bool) error { return nil }
	ledLine, err := gpio.NewChipOutputLine(cfg.chip, cfg.ledPin)
	if err != nil {
		log.Printf("gpio: GPS-lock LED unavailable: %v", err)
	} else {
		led := gpio.NewLed(ledLine)
		setLED = led.Set
		// The button's input line is released via WatchEdges' own
		// defer-on-ctx-done; the LED's output line has no such built-in
		// lifetime, so it is opened once and, without this, never closed.
		// Tie it to the same ctx as everything else here for consistency.
		if closer, ok := ledLine.(io.Closer); ok {
			go func() {
				<-ctx.Done()
				if err := closer.Close(); err != nil {
					log.Printf("gpio: closing GPS-lock LED line: %v", err)
				}
			}()
		}
	}

	watcher := gpsd.NewFixWatcher(host.DefaultGPSDAddr, func(fix bool) {
		if err := setLED(fix); err != nil {
			log.Printf("gpio: set LED failed: %v", err)
		}
		handler.SetGPSFix(fix)
	})
	go func() {
		if err := watcher.Run(ctx); err != nil {
			log.Printf("gpsd: fix watcher stopped: %v", err)
		}
	}()
}
