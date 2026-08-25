# Pi provisioning and update operator test procedure

This procedure exercises the Pi-side lifecycle workflow after the mTLS control-plane and TUI transport are deployed. Run it only on equipment and RF environments you are authorized to administer.

## Preconditions

- Raspberry Pi 4 or 5, 64-bit Raspberry Pi OS Bookworm, arm64.
- `eth0` is configured as a static `10.77.0.1/30`; the laptop takes `10.77.0.2/30` by DHCP from the Pi's dnsmasq. Neither side takes a default route from this link.
- At least 2 GiB free storage; one supported radio and visible GPS hardware.
- `bottle-agent` runs as root, owns `/var/lib/bottle-agent` and `/var/log/bottle-agent`, and its typed control-plane listener is limited to `10.77.0.1:7443` with TLS 1.3 mTLS (not gRPC and not a remote shell).
- Updates are pushed from the laptop, not fetched from a release feed: `bottle-tui` cross-compiles `bottle-agent` for the Pi and ships it over `agent_push` on the same authenticated mTLS connection as everything else, capped at 64 MiB. The SHA-256 sent with it is transfer integrity, not authorization — the mTLS pairing check and explicit confirmation are what actually gate root-run code landing on the Pi. See the README's Security model section.

## Fresh Pi

1. Flash Bookworm 64-bit, then run `./deploy/bootstrap-pi.sh <user>@<pi>` (or the manual equivalent) to install `bottle-agent`, run `bottle-agent setup --profile <name>`, and configure the `eth0` link — see `docs/pi-setup.md`. Boot with Ethernet connected.
2. Import the profile in `bottle-tui` (`control profile import`). Pairing already happened locally during `setup`; there is no separate runtime pairing step.
3. In the TUI, choose `Provision`. Inspect the plan, including package list and proposed config paths, then explicitly confirm.
4. Observe durable phases: `preflight`, `backup`, `packages`, `configure`, `services`, `hardware`, `health`, `complete`.
   Verify `configure` wrote `/etc/kismet/kismet_site.conf` (`0640 root:kismet`) and `/etc/systemd/system/kismet.service.d/10-bottle-agent.conf`, and that `systemctl show kismet -p ExecStart` includes `--override wardrive`.
   With multiple USB adapters attached, verify one `source=` line per USB radio, that the onboard radio is absent, and that each capture radio shows `unmanaged` in `nmcli device status`.
   With the GPS unplugged, verify the job fails at `hardware` — not `preflight` — and that `packages`/`configure` already ran. Plug it in, retry the same request ID, and verify it proceeds without repeating completed checkpoints.
   Verify the TUI's tunnel screen shows the Kismet web login from `Status`, and that the same credentials appear nowhere in `bottle-tui control logs`.
5. Verify `systemctl is-active bottle-agent kismet`; verify Kismet listens only on loopback (`ss -ltnp`); verify `bottle-agent` only listens at `10.77.0.1:7443`; verify owner-only modes for config, credentials, and state. The one other service reachable on `eth0` is dnsmasq's DHCP server on UDP/67 — `port=0` in `deploy/bottle-agent-link.conf` means it must not be listening on TCP/53 or UDP/53.
6. Re-run the same request ID after a deliberate laptop reconnect. It must return the original successful job and execute no installation steps a second time.
7. Fetch a capture. After a survey has produced at least one `.wiglecsv`, run `control captures list` and confirm the file appears with a plausible size and modified date. Fetch it, then `diff` the downloaded copy against the file on the Pi — they must be byte-identical, and the command must report the verified digest. Confirm no `.partial-*` file is left behind in the destination directory. Then attempt `control captures fetch --name ../../etc/passwd` and confirm the Pi refuses it without disclosing a server-side path in the error.
8. Upload path: run `wigle preview` against the fetched `.wiglecsv` and confirm the row count matches the file. Confirm `wigle upload` without `--confirm` refuses. (Only complete the upload itself if you actually intend to disclose that drive to WiGLE.)
9. Push an update. On the Update screen (or `control update --confirm`), build and push. Confirm the connection drops during activation and `bottle-tui` reconnects on its own; confirm `Status` (or the screen's outcome line) reports the new version and no `UPDATE_ROLLED_BACK`. Verify `/usr/local/bin/bottle-agent` still resolves (`readlink -f /usr/local/bin/bottle-agent` should land under the new release's directory) and that `control provision` with the same or a fresh request ID still succeeds — that symlink is what makes `bottle-agent configure` findable on `PATH` during provisioning, so a broken link would surface there first.
10. Push a broken update. Truncate a built binary (e.g. `head -c 1000 bottle-agent > broken-agent`) and push it by whatever means is easiest for a deliberately bad artifact (a small local harness against `agent_push`, or a modified build step that swaps in the truncated file before the push). Confirm the Pi comes back on the **previous** release, not the broken one: `Status.ActiveRelease` matches the prior version, `LastUpdate.State` is `UPDATE_ROLLED_BACK`, and the CLI/TUI reports it and exits non-zero. Confirm state, logs, exports, and configuration are all still present and unchanged — `/var/lib/bottle-agent`, `/var/log/bottle-agent`, fetched captures, and `/etc/kismet/kismet_site.conf`. Re-verify `/usr/local/bin/bottle-agent` still resolves correctly and that provisioning still works after the rollback.

## Already-configured Pi and retry safety

1. Put a recognizable, user-managed value in `/etc/kismet/kismet.conf`.
2. Select `Provision` without confirmation. The job must enter `needs_input`, list `/etc/kismet/kismet.conf`, and perform no command.
3. Confirm. Verify a timestamped backup was created before any configuration work and the user configuration was not silently replaced.
4. Interrupt a provision at a checkpoint (for example, disconnect Ethernet after `packages`). Reconnect and retry with the same request ID. Verify it resumes from the first incomplete checkpoint and retains prior completed checkpoints.
5. Push a release whose declared SHA-256 doesn't match its bytes (corrupt one byte of an otherwise-valid binary after computing the header). Verify the Pi rejects it before staging or activation, and the previously-active release is untouched.
6. Push a truncated/broken binary that passes the digest check for its own (short) bytes but fails to run, or otherwise forces the post-activation health check to fail. Verify the release switches back atomically, `/var/lib/bottle-agent`, exports, logs, credentials, and configuration remain present, the job reports `UPDATE_ROLLED_BACK`, and `bottle-tui control update` exits non-zero for this outcome.

## Automated coverage

From the repository root:

```sh
(cd bottle-agent && go test -race ./... && go vet ./...)
(cd bottle-tui && go test ./... && go vet ./...)
```

The lifecycle tests cover confirmation gating, arm64 preflight, idempotent job retries, persistent job checkpoints, digest rejection before staging, preservation backup, and health-check rollback. The TUI control tests cover explicit confirmation and typed request propagation. Hardware/network validation remains a physical smoke test because Kismet, radios, GPS, systemd, and network namespace semantics are unavailable in unit tests.
