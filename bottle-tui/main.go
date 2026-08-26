package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mikeflynn/wifi-water-bottle/bottle-tui/internal/controlplane"
	"github.com/mikeflynn/wifi-water-bottle/bottle-tui/internal/model"
	"github.com/mikeflynn/wifi-water-bottle/bottle-tui/internal/provisioncontrol"
	"github.com/mikeflynn/wifi-water-bottle/bottle-tui/internal/release"
	"github.com/mikeflynn/wifi-water-bottle/bottle-tui/internal/tunnel"
	"github.com/mikeflynn/wifi-water-bottle/bottle-tui/internal/wigle"
)

func main() {
	if len(os.Args) == 1 {
		if err := runTUI(); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		return
	}
	if err := run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(args []string, in io.Reader, out, errOut io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: bottle-tui <control|wigle> ...")
	}
	if args[0] == "control" {
		return runControl(args[1:], out, errOut)
	}
	if args[0] != "wigle" {
		return errors.New("usage: bottle-tui <control|wigle> ...")
	}
	if len(args) < 2 {
		return errors.New("usage: bottle-tui wigle <preview|export|upload|credentials> ...")
	}
	switch args[1] {
	case "preview":
		input, err := parseInput(args[2:])
		if err != nil {
			return err
		}
		_, rows, isCSV, err := csvPayload(input)
		if err != nil {
			return err
		}
		if isCSV {
			fmt.Fprintf(out, "%s: %d observation row(s), already WiGLE CSV\n", input, rows)
			return nil
		}
		_, preview, err := loadPreview(input)
		if err != nil {
			return err
		}
		printPreview(out, preview)
		return nil
	case "export":
		fs := flag.NewFlagSet("export", flag.ContinueOnError)
		fs.SetOutput(errOut)
		input := fs.String("input", "", "capture JSON file")
		output := fs.String("output", "", "WiGLE CSV destination")
		if err := fs.Parse(args[2:]); err != nil {
			return err
		}
		if *input == "" || *output == "" {
			return errors.New("export requires --input and --output")
		}
		csvBytes, rows, isCSV, err := csvPayload(*input)
		if err != nil {
			return err
		}
		if isCSV {
			if err := os.WriteFile(*output, csvBytes, 0o644); err != nil {
				return err
			}
			fmt.Fprintf(out, "Copied %d observation row(s) to %s (already WiGLE CSV)\n", rows, *output)
			return nil
		}
		_, preview, err := loadPreview(*input)
		if err != nil {
			return err
		}
		printPreview(out, preview)
		if preview.Valid == 0 {
			return errors.New("no valid records to export")
		}
		file, err := os.Create(*output)
		if err != nil {
			return err
		}
		defer file.Close()
		if err = wigle.WriteCSV(file, preview.Records, wigle.DeviceMetadata{AppRelease: "0.1.0", Model: "wifi-water-bottle"}); err != nil {
			return err
		}
		fmt.Fprintf(out, "Exported %d valid record(s) to %s\n", preview.Valid, *output)
		return nil
	case "upload":
		fs := flag.NewFlagSet("upload", flag.ContinueOnError)
		fs.SetOutput(errOut)
		input := fs.String("input", "", "capture JSON file")
		confirm := fs.Bool("confirm", false, "explicitly authorize external WiGLE upload")
		if err := fs.Parse(args[2:]); err != nil {
			return err
		}
		if *input == "" {
			return errors.New("upload requires --input")
		}
		csvBytes, rows, isCSV, err := csvPayload(*input)
		if err != nil {
			return err
		}
		if isCSV {
			fmt.Fprintf(out, "%s: %d observation row(s), already WiGLE CSV\n", *input, rows)
			if !*confirm {
				return wigle.ErrConfirmationRequired
			}
			result, err := (wigle.Uploader{Credentials: wigle.KeyringStore{}}).Upload(context.Background(), filepath.Base(*input), csvBytes, true)
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "WiGLE upload accepted: transaction=%s attempts=%d\n", result.TransactionID, result.Attempts)
			return nil
		}
		_, preview, err := loadPreview(*input)
		if err != nil {
			return err
		}
		printPreview(out, preview)
		if !*confirm {
			return wigle.ErrConfirmationRequired
		}
		if preview.Valid == 0 {
			return errors.New("no valid records to upload")
		}
		var csv strings.Builder
		if err := wigle.WriteCSV(&csv, preview.Records, wigle.DeviceMetadata{AppRelease: "0.1.0", Model: "wifi-water-bottle"}); err != nil {
			return err
		}
		result, err := (wigle.Uploader{Credentials: wigle.KeyringStore{}}).Upload(context.Background(), strings.TrimSuffix(filepath.Base(*input), filepath.Ext(*input))+".wiglecsv", []byte(csv.String()), true)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "WiGLE upload accepted: transaction=%s attempts=%d\n", result.TransactionID, result.Attempts)
		return nil
	case "credentials":
		if len(args) != 3 || args[2] != "set" {
			return errors.New("usage: bottle-tui wigle credentials set (reads API name and token from standard input)")
		}
		var apiName, token string
		fmt.Fprint(out, "WiGLE API name: ")
		if _, err := fmt.Fscan(in, &apiName); err != nil {
			return err
		}
		fmt.Fprint(out, "WiGLE API token: ")
		if _, err := fmt.Fscan(in, &token); err != nil {
			return err
		}
		if err := (wigle.KeyringStore{}).Save(context.Background(), wigle.Credentials{APIName: apiName, Token: token}); err != nil {
			return err
		}
		fmt.Fprintln(out, "WiGLE credentials stored in the operating-system credential store.")
		return nil
	default:
		return fmt.Errorf("unknown wigle command %q", args[1])
	}
}

// findRepoRoot locates the checkout root (the directory containing
// bottle-agent) by walking upward from the working directory, rather than
// assuming bottle-tui is that directory: this binary can be launched from
// the repo root, from bottle-tui itself, or via `go run` from either.
func findRepoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if info, statErr := os.Stat(filepath.Join(dir, "bottle-agent")); statErr == nil && info.IsDir() {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("could not locate the repo checkout (a bottle-agent directory) above %s", dir)
		}
		dir = parent
	}
}

// updateOutcomeError reports whether an update's outcome — read back from
// Status.LastUpdate once AwaitRestart returns — should make `control
// update` exit non-zero. A rollback is a failure by every measure the Pi
// reports it with: State "failed" and a message that starts
// UPDATE_ROLLED_BACK. Either signal alone is enough; this does not require
// both; a nil outcome (an agent that came back but never recorded one) is
// left as success rather than guessed at.
func updateOutcomeError(outcome *controlplane.UpdateOutcome) error {
	if outcome == nil {
		return nil
	}
	if strings.EqualFold(outcome.State, "failed") || strings.Contains(outcome.Message, "UPDATE_ROLLED_BACK") {
		return fmt.Errorf("update failed: %s", outcome.Message)
	}
	return nil
}

// resolveUpdateSource decides what bytes `control update` pushes, and is the
// entire build-vs-read decision for --binary: read the named file when set,
// otherwise cross-compile from source. This is split out from runControl's
// "update" case specifically so it can be tested on its own, without ever
// reaching dialControlPlane — it never touches the network or the OS
// keyring, so it's safe to exercise directly against a real (but harmless,
// unpushed) file on disk.
//
// --binary's version is synthesized (not derived from git) because there is
// no checkout requirement for this path at all — the whole point is to push
// an arbitrary pre-built or deliberately broken artifact, through the exact
// same confirmation and push path as a normal build (no new trust surface).
func resolveUpdateSource(binaryPath string, out io.Writer) (version string, payload []byte, err error) {
	if binaryPath != "" {
		payload, err = os.ReadFile(binaryPath)
		if err != nil {
			return "", nil, fmt.Errorf("read --binary: %w", err)
		}
		version = "manual-" + time.Now().UTC().Format("20060102T150405Z")
		fmt.Fprintf(out, "Pushing pre-built binary %s as version %s (%d bytes)\n", binaryPath, version, len(payload))
		return version, payload, nil
	}
	root, err := findRepoRoot()
	if err != nil {
		return "", nil, err
	}
	version, payload, err = release.Build(context.Background(), root)
	if err != nil {
		return "", nil, err
	}
	fmt.Fprintf(out, "Built %s (%d bytes)\n", version, len(payload))
	return version, payload, nil
}

func dialControlPlane(ctx context.Context) (*controlplane.Client, error) {
	credentials, err := (controlplane.KeyringStore{}).Load(ctx)
	if err != nil {
		return nil, err
	}
	return controlplane.NewClient(controlplane.PiAddress, credentials)
}

func runControl(args []string, out, errOut io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: bottle-tui control <profile|status|provision|update|survey|tunnel>")
	}
	if args[0] == "profile" {
		if len(args) < 2 || args[1] != "import" {
			return errors.New("usage: bottle-tui control profile import --ca FILE --cert FILE --key FILE --id ID")
		}
		fs := flag.NewFlagSet("profile import", flag.ContinueOnError)
		fs.SetOutput(errOut)
		caPath := fs.String("ca", "", "pinned Pi CA PEM file")
		certPath := fs.String("cert", "", "client certificate PEM file")
		keyPath := fs.String("key", "", "client private key PEM file")
		id := fs.String("id", "", "profile ID")
		if err := fs.Parse(args[2:]); err != nil {
			return err
		}
		if *caPath == "" || *certPath == "" || *keyPath == "" || *id == "" {
			return errors.New("profile import requires --ca, --cert, --key, and --id")
		}
		read := func(path string) ([]byte, error) {
			b, err := os.ReadFile(path)
			if err != nil {
				return nil, fmt.Errorf("read profile material: %w", err)
			}
			return b, nil
		}
		ca, err := read(*caPath)
		if err != nil {
			return err
		}
		cert, err := read(*certPath)
		if err != nil {
			return err
		}
		key, err := read(*keyPath)
		if err != nil {
			return err
		}
		if err := (controlplane.KeyringStore{}).Save(context.Background(), controlplane.Credentials{CAPEM: ca, CertificatePEM: cert, PrivateKeyPEM: key, ClientID: *id}); err != nil {
			return err
		}
		fmt.Fprintln(out, "Control-plane profile stored in the operating-system credential store.")
		return nil
	}
	if args[0] == "captures" {
		if len(args) < 2 {
			return errors.New("usage: bottle-tui control captures <list|fetch> ...")
		}
		switch args[1] {
		case "list":
			client, err := dialControlPlane(context.Background())
			if err != nil {
				return err
			}
			files, err := client.Captures(context.Background())
			if err != nil {
				return err
			}
			if len(files) == 0 {
				fmt.Fprintln(out, "no captures on the Pi yet")
				return nil
			}
			for _, f := range files {
				fmt.Fprintf(out, "%s\t%d bytes\t%s\n", f.Name, f.SizeBytes, f.ModifiedAt.Format(time.RFC3339))
			}
			return nil
		case "fetch":
			fs := flag.NewFlagSet("fetch", flag.ContinueOnError)
			fs.SetOutput(errOut)
			name := fs.String("name", "", "capture file name, as reported by `captures list`")
			outDir := fs.String("out", "", "destination directory (default ~/bottle-captures)")
			if err := fs.Parse(args[2:]); err != nil {
				return err
			}
			if *name == "" {
				return errors.New("fetch requires --name (see `control captures list`)")
			}
			client, err := dialControlPlane(context.Background())
			if err != nil {
				return err
			}
			dir := *outDir
			if dir == "" {
				home, err := os.UserHomeDir()
				if err != nil {
					return err
				}
				dir = filepath.Join(home, "bottle-captures")
			}
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return err
			}
			// Temp file first: a failed digest check must never leave a
			// partial capture where a later upload would find it.
			temp, err := os.CreateTemp(dir, ".partial-*")
			if err != nil {
				return err
			}
			// On the success path the temp file has already been os.Rename'd
			// to final below, so this fires as a harmless ENOENT; it only
			// actually removes anything when an error path returns first.
			defer os.Remove(temp.Name())
			header, err := client.FetchCapture(context.Background(), *name, temp)
			if err != nil {
				temp.Close()
				return err
			}
			if err := temp.Close(); err != nil {
				return err
			}
			final := filepath.Join(dir, filepath.Base(*name))
			if err := os.Rename(temp.Name(), final); err != nil {
				return err
			}
			fmt.Fprintf(out, "Fetched %s (%d bytes, sha256 %s verified)\n", final, header.SizeBytes, header.SHA256)
			return nil
		default:
			return fmt.Errorf("unsupported captures subcommand %q", args[1])
		}
	}
	if args[0] == "update" {
		// Flags are validated and the agent is built entirely before dialing
		// the Pi: --confirm requires no network at all, and building the
		// agent needs only the local checkout, not a paired profile. Only
		// the push and restart wait need the control-plane connection.
		fs := flag.NewFlagSet("update", flag.ContinueOnError)
		fs.SetOutput(errOut)
		confirm := fs.Bool("confirm", false, "confirm update")
		binaryPath := fs.String("binary", "", "push this pre-built binary instead of building from source (failure-injection / pre-built-artifact testing; see docs/pi-provision-update-test.md)")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if !*confirm {
			return errors.New("update requires --confirm")
		}
		version, payload, err := resolveUpdateSource(*binaryPath, out)
		if err != nil {
			return err
		}
		client, err := dialControlPlane(context.Background())
		if err != nil {
			return err
		}
		// Baseline must be read before PushRelease: AwaitRestart uses it to
		// tell this push's eventual outcome apart from one already sitting
		// on the Pi from an earlier attempt (see conclusiveOutcome's doc
		// comment in internal/controlplane/client.go).
		baselineStatus, err := client.Status(context.Background())
		if err != nil {
			return err
		}
		if _, err := client.PushRelease(context.Background(), version, payload); err != nil {
			return err
		}
		// A connection drop right after this is the Pi restarting to
		// activate the release, not a failure — AwaitRestart treats it that
		// way and keeps polling.
		fmt.Fprintf(out, "Pushed %s; waiting for the Pi to restart...\n", version)
		status, err := client.AwaitRestart(context.Background(), version, baselineStatus.ActiveRelease, baselineStatus.LastUpdate, 2*time.Second, 120*time.Second)
		if err != nil {
			return err
		}
		if status.LastUpdate == nil {
			fmt.Fprintf(out, "Update outcome unknown: active release is %s\n", status.ActiveRelease)
			return nil
		}
		fmt.Fprintf(out, "Update %s: %s (%s)\n", status.LastUpdate.Version, status.LastUpdate.State, status.LastUpdate.Message)
		return updateOutcomeError(status.LastUpdate)
	}
	client, err := dialControlPlane(context.Background())
	if err != nil {
		return err
	}
	switch args[0] {
	case "status":
		status, err := client.Status(context.Background())
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "Pi ready=%t survey=%s message=%s\n", status.Ready, status.Survey, status.Message)
		return nil
	case "provision":
		fs := flag.NewFlagSet("provision", flag.ContinueOnError)
		fs.SetOutput(errOut)
		id := fs.String("request-id", "", "stable request ID")
		confirm := fs.Bool("confirm", false, "confirm configuration changes")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *id == "" {
			return errors.New("provision requires --request-id")
		}
		job, err := (provisioncontrol.New(client)).Provision(context.Background(), provisioncontrol.ProvisionRequest{RequestID: *id, Confirmed: *confirm})
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "Provision %s: %s (%s)\n", job.ID, job.State, job.Message)
		return nil
	case "survey":
		if len(args) < 2 || (args[1] != "start" && args[1] != "stop") {
			return errors.New("usage: bottle-tui control survey <start|stop> --confirm")
		}
		fs := flag.NewFlagSet("survey", flag.ContinueOnError)
		fs.SetOutput(errOut)
		confirm := fs.Bool("confirm", false, "confirm survey control")
		if err := fs.Parse(args[2:]); err != nil {
			return err
		}
		if err := client.Survey(context.Background(), args[1] == "start", *confirm); err != nil {
			return err
		}
		fmt.Fprintf(out, "Survey %s requested.\n", args[1])
		return nil
	case "logs":
		events, errs := client.StreamEvents(context.Background(), 0)
		return renderLiveLogs(context.Background(), out, events, errs)
	case "tunnel":
		fs := flag.NewFlagSet("tunnel", flag.ContinueOnError)
		fs.SetOutput(errOut)
		port := fs.Int("port", 2501, "local loopback port")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		opener, err := controlplane.NewMTLSOpener(client)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		t, err := tunnel.Start(ctx, *port, opener)
		if err != nil {
			return err
		}
		defer t.Close()
		fmt.Fprintf(out, "Kismet tunnel listening at %s\n", t.URL())
		for {
			select {
			case event, ok := <-t.Events():
				if !ok {
					return nil
				}
				if event.Err != nil {
					fmt.Fprintf(errOut, "tunnel %s: %v\n", event.Status, event.Err)
				} else {
					fmt.Fprintf(out, "tunnel %s: %s\n", event.Status, event.Message)
				}
			case <-time.After(250 * time.Millisecond):
			}
		}
	default:
		return fmt.Errorf("unknown control command %q", args[0])
	}
}

// renderLiveLogs writes a redacted NDJSON event view and preserves explicit
// history-gap markers instead of silently treating them as reconnects.
func renderLiveLogs(ctx context.Context, out io.Writer, events <-chan controlplane.Event, errs <-chan error) error {
	buffer := model.NewBuffer(model.BufferConfig{MaxEvents: 10_000})
	encoder := json.NewEncoder(out)
	for events != nil || errs != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case event, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			if err := buffer.Add(event.Event); err != nil {
				continue
			}
			visible := buffer.Visible()
			if err := encoder.Encode(visible[len(visible)-1]); err != nil {
				return fmt.Errorf("write live log: %w", err)
			}
		case err, ok := <-errs:
			if !ok {
				errs = nil
				continue
			}
			if errors.Is(err, controlplane.ErrResyncRequired) {
				buffer.MarkHistoryGap(err.Error())
				visible := buffer.Visible()
				if err := encoder.Encode(visible[len(visible)-1]); err != nil {
					return fmt.Errorf("write live log history gap: %w", err)
				}
				continue
			}
			if err != nil && !errors.Is(err, context.Canceled) {
				return fmt.Errorf("live log stream: %w", err)
			}
		}
	}
	return nil
}

func parseInput(args []string) (string, error) {
	fs := flag.NewFlagSet("preview", flag.ContinueOnError)
	input := fs.String("input", "", "capture JSON file")
	if err := fs.Parse(args); err != nil {
		return "", err
	}
	if *input == "" {
		return "", errors.New("preview requires --input")
	}
	return *input, nil
}

// csvPayload loads an input that is already WiGLE CSV. Returns ok=false for
// the portable JSON interchange, which continues down the existing path.
// Thin wrapper over wigle.LoadCSVPayload, the helper shared with the TUI's
// WiGLE screen so both surfaces accept a .wiglecsv the same way.
func csvPayload(input string) (payload []byte, rows int, ok bool, err error) {
	return wigle.LoadCSVPayload(input)
}
func loadPreview(path string) ([]wigle.Record, wigle.PreviewResult, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, wigle.PreviewResult{}, err
	}
	defer file.Close()
	records, err := wigle.DecodeRecords(file)
	if err != nil {
		return nil, wigle.PreviewResult{}, err
	}
	return records, wigle.Preview(records), nil
}
func printPreview(out io.Writer, preview wigle.PreviewResult) {
	fmt.Fprintf(out, "Preview: %d valid, %d invalid record(s)\n", preview.Valid, preview.Invalid)
	for _, issue := range preview.Issues {
		fmt.Fprintf(out, "  record %d skipped: %s\n", issue.Index, issue.Reason)
	}
}
