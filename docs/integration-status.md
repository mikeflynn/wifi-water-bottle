# Integrated client workflow status

The feature modules are now present in one worktree and build together:

- `bottle-agent/internal/lifecycle`: durable provisioning and signed/digest-verified update jobs.
- `bottle-agent/internal/host`: the real, OS-backed `lifecycle.Host` — shells to `apt-get`/`systemctl`, reads `/etc/os-release`/GPS/radio hardware, manages release directories.
- `bottle-agent/internal/eventbus`: bounded, sequence-numbered, multi-subscriber event store backing `Handler.Events`.
- `bottle-agent/internal/agent`: the concrete `controlplane.Handler`, wiring lifecycle/survey/eventbus together.
- `bottle-agent/internal/captures`: capture listing and strict filename resolution — bare-name gate, listing membership, `EvalSymlinks` parent check, and `O_NOFOLLOW` open, four independent gates on the only path where a remote string reaches the filesystem.
- `bottle-agent/internal/controlplane/blob.go` and `bottle-tui/internal/controlplane/blob.go`: the raw-byte transport layered on the typed RPC — a JSON header, then exactly `size_bytes` bytes, digest-verified as they are read. Implemented once per module because the modules do not import each other; the two copies are byte-identical by design. The same transport carries both capture fetch (Pi to laptop) and `agent_push` (laptop to Pi, capped at 64 MiB).
- `bottle-tui/internal/release`: cross-compiles `bottle-agent` for `linux/arm64` on the laptop, stamping the version from `git describe --tags --always --dirty`, ready for `controlplane.Client.PushRelease` to push.
- `bottle-agent/internal/lifecycle` (`pending.go`, `verify.go`): the pushed-update half of the lifecycle package — a durably-written pending-release marker (temp file + rename + parent-dir fsync) recording the version being activated and the one it replaces, and a boot-time verifier that reads it, health-checks the freshly-started release, and either clears the marker or reactivates the previous release and records `UPDATE_ROLLED_BACK`. Exists because activation restarts the agent, killing the process that would otherwise do the checking; the check has to happen at the *next* start instead.
- `bottle-tui/internal/tui/captures.go`: the Captures screen (list, select, fetch to `~/bottle-captures/` via temp file and rename-on-success).
- `bottle-agent/internal/siteconfig`: the Kismet wardriver configuration written by `bottle-agent configure` — site config, wardrive systemd drop-in, log directory, NetworkManager release, gpsd enablement, and the generated web credentials reported through `Status`.
- `bottle-agent/internal/pki`: local CA and certificate generation used by `bottle-agent setup` — no network round-trip, no external tooling.
- `bottle-agent` (main.go): the runnable service binary plus the `setup` subcommand; see `docs/pi-setup.md`.
- `bottle-agent/internal/tunnel`: fixed-destination Pi-side Kismet loopback relay.
- `bottle-tui/internal/tunnel`: laptop-loopback Kismet listener with TLS 1.3 mTLS requirements.
- `bottle-tui/internal/model`: bounded, redacted, reconnect-aware live-event state.
- `bottle-tui/internal/wigle`: WiGLE CSV v1.6 export and confirmation-gated upload.
- `bottle-tui/internal/provisioncontrol`: confirmation and request-ID guard for typed remote control calls.
- `bottle-agent/internal/controlplane` and `bottle-tui/internal/controlplane`: TLS 1.3 mTLS JSON-framed typed RPC, pairing allowlist, secure keyring profile loading, cursor event subscription, and lifecycle/survey/status dispatch.
- `bottle-tui/internal/tui`: the interactive Bubble Tea operator console (see below), built on the modules above without changing their behavior.

## Interactive TUI

Running `bottle-tui` with no arguments launches an interactive console instead of the one-shot batch commands below. It is the default way to operate the Pi from the laptop; the scripted `control`/`wigle` subcommands remain unchanged for automation and the hardware test procedure.

```sh
cd bottle-tui
go run .
```

Eight screens, switched with `1`-`8`, `]`/`[` (bracket keys always work, even while a text field has focus), or `tab`/`shift+tab` within a form: dashboard, pairing (profile import), provision, update, survey (embeds the live, redacted, resync-aware event viewport, with `p` to pause/scroll-lock), tunnel (Kismet loopback, `t` to start, `c` to close), WiGLE (preview/export/upload, `c` for credential entry, accepting either a `.wiglecsv` or the JSON interchange), and captures (the Pi's capture files with size and date, `↑`/`↓` or `j`/`k` to select, `f` to fetch, `r` to refresh). Provision, update, survey start/stop, and WiGLE upload all route through a single confirm modal before dispatching — provision/update require retyping the request ID or version, matching the confirmation the Pi itself enforces server-side; survey and upload use a yes/no prompt. `?` toggles the key-hint footer, `q`/`ctrl+c` quits (prompting first if a Kismet tunnel is still open).

## Operator sequence (authorized equipment only)

1. One-time per Pi: run `./deploy/bootstrap-pi.sh <user>@<pi>`, or follow the manual path in `docs/pi-setup.md` — install `bottle-agent`, run `bottle-agent setup --profile <name>` (generates the CA/certs and pairs the profile locally, no network round-trip), configure the static `eth0` address and its DHCP server, and import the profile into `bottle-tui`.
2. Connect the dedicated Ethernet link; Pi `eth0` is a static `10.77.0.1/30`, and the laptop takes `10.77.0.2/30` by DHCP from the Pi. Neither side takes a default route from this link: the Pi's connection sets `ipv4.never-default`, and the DHCP offer carries no router or DNS option.
3. Check the typed control-plane readiness, then provision with an explicit confirmation. The Pi must report `preflight`, `backup`, `packages`, `configure`, `services`, `hardware`, `health`, then `complete`. Radio and GPS are gated at `hardware` — after installation, since a bare Pi has no gpsd until `packages` runs — and are re-checked on every attempt rather than checkpointed.
4. Start/stop a survey and consume the cursor-based event stream for live logs and status. Treat a `resync_required` event as a visible history gap, not as a silent reconnect.
5. Start the Kismet tunnel, open its local `http://127.0.0.1:<port>` URL, and close it on exit. Never use a LAN listener or an arbitrary tunnel destination.
6. Preview captures, export WiGLE CSV, and upload only with an explicit confirmation:

   ```sh
   cd bottle-tui
   go run . wigle preview --input capture.json
   go run . wigle export --input capture.json --output capture.wiglecsv
   go run . wigle upload --input capture.json --confirm
   ```

7. Push an update: build (`control update` builds from the local checkout automatically) and confirm. Expect the connection to drop during activation and `bottle-tui` to reconnect and poll `Status` on its own. On any failed post-activation health check, confirm the agent reports `UPDATE_ROLLED_BACK`, reactivates the previous release, and preserves state, logs, exports, and configuration; confirm the CLI exits non-zero for that outcome.

## Laptop operator commands

Pairing happens once, locally on the Pi, via `bottle-agent setup --profile <name>` (see `docs/pi-setup.md`) — it generates the client certificate and calls `OpenPhysicalWindow`/`Pair`/`ClosePhysicalWindow` in-process against the same persistent allowlist file the running agent reads, with no network round-trip. The persistent allowlist is owner-only JSON state; no private key is stored on the Pi. Laptop CA/client material is imported once and then loaded only from the operating-system keychain.

```sh
cd bottle-tui
go run . control profile import --ca pi-ca.pem --cert laptop-cert.pem --key laptop-key.pem --id laptop-profile
go run . control provision --request-id provision-2026-08-14 --confirm
go run . control update --confirm
go run . control survey start --confirm
go run . control logs
go run . control survey stop --confirm
go run . control tunnel --port 2501
```

Provisioning requires a stable request ID and explicit confirmation; update requires explicit confirmation and retyping the built version (there is no request ID — a push builds and stamps its own version each time). The tunnel binds only to `127.0.0.1`; the Pi endpoint is fixed at `10.77.0.1:7443`.

## Current integration gate

The transport is a typed JSON-framed protocol over TLS 1.3 mTLS, and `bottle-agent` is now a real, installable service (`docs/pi-setup.md`): a runnable binary, a systemd unit, a real OS-backed `lifecycle.Host`, an event bus, and local CA/certificate bootstrap. Provision, Survey, capture retrieval, and Update are all fully wired end to end. Update is a push, not a resolve-and-fetch: the laptop builds the agent binary itself, ships it over `agent_push` on the same authenticated connection as everything else, and the Pi stages and boot-verifies it. The older typed `Update(version, channel)` RPC still exists on the wire but its handler (`internal/agent.Handler.Update`) unconditionally errors, pointing callers at `agent_push` instead — there was never a release-publishing/signing pipeline to resolve a (version, channel) pair against, and the push path doesn't need one.

What is **not** verified from a dev machine, and can't be: real `apt-get`/`systemctl` behavior, real GPS/radio detection, a real mTLS handshake against a real Pi, and the pinned `10.77.0.1:7443` listener actually binding (there is no such interface here). `internal/host` is tested for *which* commands it constructs, not their real effect. Do not claim a hardware acceptance result until the `docs/pi-provision-update-test.md` procedure has been run against a physically connected, freshly set-up Pi.

## Automated verification available now

```sh
(cd bottle-agent && go test -race ./... && go vet ./...)
(cd bottle-tui && go test -race ./... && go vet ./... && go build ./...)
git diff --check
```

These tests cover provision idempotency/checkpoint recovery, update digest rejection and rollback, fixed-destination tunnel behavior and local reconnect, live-event buffering/resync/redaction, and WiGLE export plus mocked upload. The physical test procedure remains in `docs/pi-provision-update-test.md` and `docs/kismet-tunnel.md`.
