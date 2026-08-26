# Wifi Water Bottle

A Raspberry Pi wardriving rig that lives inside a water bottle. The Pi runs Kismet and a GPS, is powered by a USB battery pack, and has no network exposure at all except one Ethernet port. You drive/walk around with it, then plug it into your laptop and drive the whole thing from `bottle-tui`, a terminal app on the laptop side.

There is no cloud service, no SSH in the day-to-day path, and no remote shell. The laptop talks to the Pi over a typed, JSON-framed RPC on a TLS 1.3 mTLS socket at a fixed address (`10.77.0.1:7443`), using a client certificate stored in the laptop's OS keychain.

- [Project page on hydrox.fun](https://hydrox.fun/projects/dew-the-wifi/)
- [Printables model](https://www.printables.com/model/1167677-wifi-water-bottle-skeleton) — the STLs are also in [`stl/`](stl/)

## What's in the repo

| Path | What it is |
| --- | --- |
| `bottle-agent/` | The Go service that runs on the Pi: mTLS control plane, provisioning/update lifecycle, event bus, Kismet tunnel relay, local CA (`bottle-agent setup`). |
| `bottle-tui/` | The laptop app: interactive Bubble Tea console (default), plus scripted `control`, `captures`, and `wigle` subcommands. |
| `deploy/` | `bootstrap-pi.sh` (one-command Pi install, run from the laptop), the remote half it runs, the systemd unit, and the dnsmasq config for the direct link. |
| `docs/` | [Pi setup](docs/pi-setup.md), [integration status](docs/integration-status.md), [hardware test procedure](docs/pi-provision-update-test.md), [Kismet tunnel contract](docs/kismet-tunnel.md). |
| `stl/` | Printable base and mount. |

Two Go modules (`bottle-agent`, `bottle-tui`), Go 1.24+. `bottle-agent` has exactly one third-party dependency — `go-gpiocdev`, for the GPIO power button and status LED — and it is confined to Linux-only files behind a build tag, because the GPIO character device is a Linux kernel interface that does not compile anywhere else. Everything else in the agent is standard library, so the agent still builds and its tests still run on a laptop. `bottle-tui` uses Bubble Tea/Lipgloss and `go-keyring`.

---

# Part 1 — Build the wardriver (Pi from scratch)

**Most of this is now automated.** Provisioning installs Kismet and gpsd and writes their configuration for you (`bottle-agent configure`, covered in Part 2), so on a normal build you only need §1.1 and §1.2 here, then jump to Part 2. The rest of this part documents what provisioning does — worth reading if you want different settings, are debugging a step, or would rather set the radio and GPS up yourself before letting the agent take over.

If you do configure Kismet by hand, keep the marker comment out of `/etc/kismet/kismet_site.conf` (or just write your own file): provisioning treats any site config it doesn't recognise as yours and leaves it untouched.

Run this only on equipment and RF environments you're authorized to use.

## 1.1 Hardware

- **Raspberry Pi 4 or 5, arm64.** The provision preflight hard-requires `arm64` and Bookworm.
- **microSD with ≥ 2 GiB free** after the OS install (preflight minimum).
- **One or more USB Wi-Fi adapters that do real monitor mode.** Provisioning configures every USB radio it finds as its own capture source, so three adapters give roughly three times the channel coverage per pass. The Pi's onboard `wlan0` can technically be a Kismet source, but an external USB adapter is what you want — mt7612u/mt7601u (e.g. Alfa AWUS036ACM) and rt2800usb-class adapters work out of the box on Bookworm. Realtek 88xxau parts need out-of-tree drivers; avoid them unless you like DKMS.
- **A USB GPS.** Any u-blox-style USB receiver that gpsd recognizes (shows up as `/dev/ttyACM0` or `/dev/ttyUSB0`). A serial/GPIO HAT works too, with an extra step below.
- **USB battery pack** and a USB breakout, plus the printed base and mount.
- **Optional: a momentary push button and an LED** on the GPIO header. The button (default BCM 17, held 2 seconds) triggers a clean poweroff, so you can shut the bottle down without a laptop; the LED (default BCM 27) lights while gpsd has a fix, so you can tell at a glance whether a drive is actually recording positions. Both are optional — with nothing wired up, the agent logs that they are unavailable and starts normally. Wiring and the env-var overrides are in [docs/pi-setup.md](docs/pi-setup.md).
- **A USB Ethernet adapter for the laptop** if your laptop has no Ethernet port — the day-to-day link is a plain Ethernet cable.

## 1.2 Flash the OS and get SSH

Flash **Raspberry Pi OS Bookworm, 64-bit**. In Raspberry Pi Imager, use "Edit Settings" before writing: set a hostname, enable SSH, set a user, and configure Wi-Fi.

**Use Wi-Fi for this setup session, not Ethernet.** Part 2 reconfigures `eth0` into the dedicated laptop link, which would cut an SSH session arriving over `eth0`.

```sh
ssh <user>@<pi-hostname>.local
sudo apt update && sudo apt full-upgrade -y
```

## 1.3 Install Kismet

Kismet's own repo has current arm64 Bookworm builds; the Debian archive's version lags badly.

```sh
sudo apt install -y ca-certificates wget gnupg
wget -O - https://www.kismetwireless.net/repos/kismet-release.gpg.key --quiet \
  | gpg --dearmor | sudo tee /usr/share/keyrings/kismet-archive-keyring.gpg >/dev/null
echo 'deb [signed-by=/usr/share/keyrings/kismet-archive-keyring.gpg] https://www.kismetwireless.net/repos/apt/release/bookworm bookworm main' \
  | sudo tee /etc/apt/sources.list.d/kismet.list >/dev/null
sudo apt update
sudo apt install -y kismet
```

Say **yes** when the package offers the suid-root capture helper install — that's what lets Kismet run as an unprivileged user while still controlling interfaces. Then add yourself to the `kismet` group and reboot (Linux won't refresh group membership otherwise):

```sh
sudo usermod -aG kismet "$USER"
sudo reboot
```

## 1.4 Install and verify GPS

```sh
sudo apt install -y gpsd gpsd-clients
```

Edit `/etc/default/gpsd`:

```sh
DEVICES="/dev/ttyACM0"        # your receiver; check `ls -l /dev/serial/by-id/`
GPSD_OPTIONS="-n"             # poll without waiting for a client
USBAUTO="true"
```

<details>
<summary>Serial / GPIO HAT receiver instead of USB</summary>

Use `DEVICES="/dev/serial0"`, then free the port from the kernel console: `sudo raspi-config` → Interface Options → Serial Port → login shell **no**, serial hardware **yes**. Reboot.

</details>

The agent's preflight decides "GPS is visible" by dialing **TCP `127.0.0.1:2947`**, so gpsd's socket must actually be listening at boot:

```sh
sudo systemctl enable --now gpsd.socket gpsd
sudo systemctl restart gpsd
cgps -s        # wait for a fix outdoors; ctrl-c to exit
gpspipe -w -n 5
```

If `cgps` shows no device, `gpsd` picked the wrong node — recheck `/dev/serial/by-id/`.

## 1.5 Point Kismet at the radio, the GPS, and loopback only

**`bottle-agent configure` writes exactly this file for you during provisioning** — it's reproduced here so you know what lands on the Pi, and so you can write your own instead.

All overrides go in `/etc/kismet/kismet_site.conf`. Kismet loads it last, so its options replace same-named options from the shipped configs, and package upgrades never touch it.

```sh
sudo tee /etc/kismet/kismet_site.conf >/dev/null <<'EOF'
# --- capture sources: one line per monitor-mode adapter ---
source=wlan1:type=linuxwifi,name=bottle0
source=wlan2:type=linuxwifi,name=bottle1
source=wlan3:type=linuxwifi,name=bottle2

# --- GPS via gpsd ---
gps=gpsd:host=localhost,port=2947,reconnect=true

# --- web/API listener: loopback ONLY ---
# The laptop reaches this through the agent's authenticated tunnel, never
# over the wire. Binding anything but loopback breaks the security model.
httpd_bind_address=127.0.0.1
httpd_port=2501
httpd_username=bottle
httpd_password=<generated>

# --- logging ---
log_prefix=/var/lib/kismet/logs/
EOF

sudo chown root:kismet /etc/kismet/kismet_site.conf && sudo chmod 640 /etc/kismet/kismet_site.conf
sudo mkdir -p /var/lib/kismet/logs
sudo chgrp kismet /var/lib/kismet/logs && sudo chmod 2775 /var/lib/kismet/logs
```

Replace the interface names with your own (`ip link`) — one `source=` line per adapter, since Kismet hops each independently and more radios means more channel coverage per pass. Keep NetworkManager's hands off all of them, or it will fight Kismet for the interfaces:

```sh
for i in wlan1 wlan2 wlan3; do sudo nmcli device set "$i" managed no; done
```

**Which radios provisioning picks:** every USB-attached wireless interface, in `/sys/class/net` order, named `bottle0`, `bottle1`, … The Pi's onboard radio is deliberately excluded whenever at least one USB adapter is present — it's a poor capture device and is often the Pi's own network. On a build with no USB adapter at all, it falls back to whatever wireless interfaces exist, so a minimal rig still works.

**Wardrive mode.** Kismet ships an overlay at `/etc/kismet/kismet_wardrive.conf` that turns off non-AP tracking, most IDS work, packet logging and handshake retention, applies a kernel BPF filter to management+EAPOL frames, drops HT20/HT40/VHT channels so the hop list cycles faster while you're moving — and enables **wiglecsv logging**, writing WiGLE-ready CSV directly, with rows only when GPS has a fix. Select it with `--override wardrive`, which outranks every config file including site conf. Provisioning does this with a systemd drop-in at `/etc/systemd/system/kismet.service.d/10-bottle-agent.conf`; by hand:

```sh
sudo systemctl edit kismet     # [Service] / ExecStart= / ExecStart=/usr/bin/kismet --no-ncurses --override wardrive
```

**Web login.** Kismet normally makes you create a user on first launch and stores it per-user in `~/.kismet/kismet_httpd.conf` — fragile, because systemd may run Kismet as a different user than the one you set up under. The `httpd_username`/`httpd_password` lines above are the global override, which avoids the interactive first run entirely. Provisioning generates the password, keeps the file `0640 root:kismet`, and hands the credentials to your paired laptop over the control plane — the TUI shows them on the tunnel screen.

## 1.6 Make Kismet a systemd service

The agent starts and stops surveys with `systemctl start|stop kismet`, and its health check requires `kismet` to be active **and** reachable on `127.0.0.1:2501`. Check whether the package already gave you a unit:

```sh
systemctl cat kismet
```

If it did, just set the user it runs as (`sudo systemctl edit kismet`, adding `[Service]` / `User=` / `Group=kismet`). If it didn't, install one:

```sh
sudo tee /etc/systemd/system/kismet.service >/dev/null <<'EOF'
[Unit]
Description=Kismet
After=network.target gpsd.socket
Wants=gpsd.socket

[Service]
Type=simple
ExecStart=/usr/bin/kismet --no-ncurses
User=kismet
Group=kismet
Restart=on-failure
RestartSec=5

[Install]
WantedBy=multi-user.target
EOF
sudo systemctl daemon-reload
```

Whether to `systemctl enable kismet` is a real choice: enabled means Kismet captures from boot (good for a battery-powered bottle you just switch on), disabled means capture only starts when you press start in the TUI. The agent's provision step runs `systemctl enable --now bottle-agent kismet`, so provisioning will enable it either way.

Note that provisioning's drop-in sets `ExecStart` for you, so if you write your own unit, leave the binary path where the drop-in expects it (`/usr/bin/kismet`) or edit the drop-in to match.

Verify:

```sh
sudo systemctl start kismet
systemctl is-active kismet
ss -ltnp | grep 2501     # must show 127.0.0.1:2501, never 0.0.0.0
```

At this point the Pi is a working wardriver. Part 2 makes it drivable from the laptop.

---

# Part 2 — Install the agent and pair your laptop

One command from your laptop, at the repo root, while the Pi is still on Wi-Fi:

```sh
./deploy/bootstrap-pi.sh <user>@<pi-hostname>.local
```

That cross-compiles `bottle-agent` for linux/arm64, installs it with its systemd unit, generates a private CA and the Pi's server certificate, issues and pairs a laptop client certificate locally (no network round-trip, nothing to approve remotely), reconfigures `eth0` as `10.77.0.1/30` with dnsmasq handing the laptop `10.77.0.2`, starts the service, then copies the profile back and imports it into your Mac's Keychain.

It needs Go on the laptop and passwordless sudo on the Pi. It's safe to re-run: the binary is upgraded in place, and an existing CA and profile are reused rather than replaced.

Flags worth knowing:

- `--profile NAME` — pair a second laptop. Reuses the CA, just adds a pairing.
- `--iface IFACE` — use something other than `eth0` for the direct link.
- `--skip-import` — copy the profile to `~/NAME` and leave the keychain import to you.

If it reports that it **skipped** the interface step, your SSH session was arriving over `eth0`; everything else installed fine, and it printed the commands to run from a local console.

The manual, step-by-step equivalent — useful for debugging one step — is in [docs/pi-setup.md](docs/pi-setup.md).

**Then provision, from the TUI's Provision screen (or `control provision`).** That's the step that installs Kismet, gpsd and nftables, runs `bottle-agent configure` to write the Kismet wardriver configuration from Part 1 §1.5, enables the services, and verifies the result. Its phases are `preflight → backup → packages → configure → services → hardware → health → complete`:

- `preflight` gates on things that must already be true: arm64, Bookworm, ≥2 GiB free, `eth0` present.
- `backup` archives any existing `kismet.conf`/`config.yaml` first, and won't touch an existing configuration at all without your explicit confirmation.
- `configure` writes `kismet_site.conf` and the wardrive drop-in, frees the radio from NetworkManager, and enables `gpsd.socket`. It preserves a site config it didn't write.
- `hardware` is checked *after* installation, not before — a bare Pi has no gpsd to detect until this run installs it. It re-runs on every retry, so plugging in a missing GPS and re-provisioning with the same request ID just works.

Re-running a request ID that already succeeded returns the original job and installs nothing twice.

**Why `10.77.0.1` is not configurable:** it's baked into the server certificate's SAN and pinned as the client's expected `ServerName`. The laptop's address isn't pinned to anything, which is why DHCP can hand it out and your laptop needs no network configuration at all. The DHCP offer deliberately carries no router and no DNS option, because macOS ranks Ethernet above Wi-Fi and an offer with a gateway would steal your default route the moment you plug the bottle in.

---

# Part 3 — Day to day

Plug the Ethernet cable into your laptop (leave the adapter on DHCP) and run:

```sh
cd bottle-tui
go run .
```

No SSH, no Wi-Fi on the Pi. `bottle-agent` starts on boot via systemd.

## The TUI

Eight screens, switched with `1`–`8`, `]`/`[` (bracket keys work even while a text field has focus), or `tab`/`shift+tab` within a form:

| Screen | What it does |
| --- | --- |
| Dashboard | Connection and agent status, including whether GPS has a fix. |
| Pairing | Import a profile into the OS credential store. |
| Provision | Run the Pi-side provisioning job; shows durable phases. |
| Update | Cross-compiles the agent, pushes it to the Pi, and waits for the boot-verified result. |
| Survey | Start/stop Kismet, with the live redacted event viewport (`p` pauses/scroll-locks). |
| Tunnel | Kismet loopback tunnel — `t` starts, `c` closes. Shows the Pi's Kismet web login beside the URL. |
| WiGLE | Preview / export / upload; `c` opens credential entry. Takes a `.wiglecsv` or the JSON interchange. |
| Captures | The Pi's capture files with size and date — `↑`/`↓` or `j`/`k` to select, `f` to fetch, `r` to refresh. |

Provision, update, survey start/stop, and WiGLE upload all route through a confirm modal. Provision and update require retyping the request ID or version — matching the confirmation the Pi itself enforces server-side. `?` toggles the key hints; `q`/`ctrl+c` quits, prompting first if a tunnel is still open.

## The same thing, scripted

Every TUI action has a non-interactive equivalent, for automation and the hardware test procedure:

```sh
cd bottle-tui
go run . control profile import --ca ca.pem --cert client-cert.pem --key client-key.pem --id laptop-profile
go run . control provision --request-id provision-2026-08-14 --confirm
go run . control survey start --confirm
go run . control logs
go run . control survey stop --confirm
go run . control tunnel --port 2501
go run . control captures list
go run . control captures fetch --name Kismet-20260822-14-02-11-1.wiglecsv
```

Provisioning and updates require a stable request ID; re-running one that already succeeded returns the original job and executes nothing a second time — unless the bytes actually changed (see "Pushing an update" below), in which case it re-applies rather than silently reporting stale success.

`control update` also accepts `--binary <path>` to push an existing built file instead of building from source, going through the exact same `--confirm`, mTLS pairing, and push path as a normal update. It exists for failure-injection and pre-built-artifact testing — see `docs/pi-provision-update-test.md`.

## The Kismet tunnel

`control tunnel` (or `t` on the Tunnel screen) opens a loopback listener on your laptop and relays each browser connection over a fresh authenticated mTLS stream to the Pi, which connects it to its own literal-loopback Kismet. Then open `http://127.0.0.1:2501/`.

The Kismet login is fetched from the Pi with the tunnel's Status call and shown next to the URL — it crosses only the mTLS-authenticated control plane, is held in memory for display, and is never logged or written to the event stream.

This is deliberately not an SSH forward and not a general-purpose tunnel: the destination is pinned at construction time and never taken from the client, the Pi side rejects any Kismet address that isn't a literal loopback, and the laptop side refuses to bind anything but `127.0.0.1`. A busy port fails with `LOCAL_PORT_UNAVAILABLE` rather than silently falling back. Full contract: [docs/kismet-tunnel.md](docs/kismet-tunnel.md).

## Getting captures off the Pi

In wardrive mode Kismet writes `.wiglecsv` files straight to `/var/lib/kismet/logs/` — WiGLE-ready, no conversion. The Captures screen (`8`) lists them newest first with size and date; `f` downloads the selected one to `~/bottle-captures/`. Scripted:

```sh
cd bottle-tui
go run . control captures list
go run . control captures fetch --name Kismet-20260822-14-02-11-1.wiglecsv --out ~/bottle-captures
```

Transfers ride the same authenticated connection as everything else — no SSH, no second port. The Pi sends a header with the file's size and SHA-256, then the raw bytes; the laptop verifies the digest as it reads, writes to a temp file, and renames only after the digest matches. A failed or interrupted transfer therefore never leaves a partial capture where a later upload could pick it up.

The Pi resolves the filename you send against its own listing and refuses anything else: a name containing a path separator, an absolute path, `.`/`..`, an embedded NUL, a name not currently listed, or a symlink — the capture directory comes from the Pi's own configuration and can't be steered from the laptop. Captures are never deleted automatically; prune the Pi's log directory yourself when you want the space back.

## Pushing an update

There is no release feed and no channel to pick. `bottle-tui` builds the update itself, from whatever's checked out on your laptop, and pushes it straight to the Pi:

```sh
cd bottle-tui
go run . control update --confirm
```

or press `b` on the Update screen to build, then `enter` to confirm and push (retyping the version, like provision). What happens:

1. **Build.** The agent is cross-compiled for `linux/arm64` with the version stamped from `git describe --tags --always --dirty` — a dirty checkout ships as dirty, visibly, rather than silently. Because that stamp is identical across rebuilds of the same dirty tree, the Pi tracks the pushed digest, not just the version string: pushing again after further local edits re-applies instead of silently returning the earlier push's cached success.
2. **Push.** The binary crosses the same authenticated mTLS connection as everything else, capped at 64 MiB. The Pi checks a SHA-256 sent alongside it for transfer integrity and stages the release under `/opt/bottle-agent/releases/<version>/`.
3. **Smoke check.** Before anything commits to the new release, the Pi runs the staged binary itself (`<release> version`) and requires only that it actually *start* — a non-zero exit is fine and does not reject it, since an older bottle-agent build that predates this subcommand still executes correctly and is a legitimate release to roll back to. This is what stands between a corrupt or wrong-architecture binary and a bricked Pi: boot verification (step 5) only runs *inside* the new agent process, so a binary that can't even exec would otherwise leave no verifier and no rollback path. A binary that fails to start is rejected immediately — no marker, no symlink flip, no restart, previous release untouched, `Status.LastUpdate` unaffected (it still reflects whichever update last actually concluded). The rejected bytes are left on disk, unstaged, under `/opt/bottle-agent/releases/<version>/` — nothing cleans that up automatically.
4. **Activate.** The Pi writes a pending-release marker, flips the `current` symlink, and restarts. The connection drops here — **that's expected, it's the restart, not a failure** — and `bottle-tui` polls `Status` until the agent reports back.
5. **Boot verification.** The restart kills the very process that would otherwise health-check the new release, so the check runs at the *next* start instead: the agent reads the pending marker, health-checks itself, and either clears the marker and keeps the release, or reactivates the previous release and records `UPDATE_ROLLED_BACK`. Either way `bottle-tui` reports the outcome plainly, and a rollback exits non-zero.

`/usr/local/bin/bottle-agent` keeps pointing into `current` through all of this, which matters beyond convenience: the provisioning lifecycle shells out to `bottle-agent configure` by name through `PATH`, so that symlink resolving correctly is what makes provisioning still work after an update.

## WiGLE export and upload

`bottle-tui` takes either a fetched `.wiglecsv` (passed through byte-for-byte — Kismet already formatted it, and re-emitting it would only risk changing values) or a portable JSON array of Wi-Fi observations (`bssid`, `ssid`, `auth_mode`, `first_seen` as RFC3339, `channel`, `frequency_mhz`, `rssi`, `latitude`, `longitude`, `altitude_meters`, `accuracy_meters`). It validates records, lowercases BSSIDs, preserves supplied UTC timestamps and location metadata, and reports skipped malformed records before doing anything.

```sh
cd bottle-tui
go run . wigle preview --input ~/bottle-captures/Kismet-20260822-14-02-11-1.wiglecsv
go run . wigle preview --input capture.json
go run . wigle export --input capture.json --output capture.wiglecsv
```

Which path runs is decided by the `.wiglecsv` extension, and a file claiming to be CSV must start with WiGLE's `WigleWifi` preamble or it's refused — so a mislabelled file fails loudly instead of being uploaded as garbage.

Output is WiGLE CSV v1.6, Wi-Fi rows only. Cell and Bluetooth rows, RCOIs, and manufacturer IDs are unsupported because the capture interchange has no reliable values for them.

Uploading is external disclosure. Create an API name/token at <https://wigle.net/account>, then store it in the OS credential store (macOS Keychain; Linux Secret Service):

```sh
# Reads two whitespace-delimited values from stdin; neither is written to config or logs.
go run . wigle credentials set
go run . wigle upload --input ~/bottle-captures/Kismet-20260822-14-02-11-1.wiglecsv --confirm
```

Upload cannot happen without `--confirm`. The client posts multipart form data to WiGLE's `/api/v2/file/upload` with HTTP Basic auth, retries only transport failures and HTTP 429/5xx (three attempts, one-second delay), and reports the transaction ID and attempt count. It does not retry other HTTP errors, so accidental duplicate submissions are avoided as far as WiGLE's non-idempotent endpoint allows.

Upload refuses a capture with no observation rows, on either input path. If you capture outside wardrive mode, Kismet ships `kismetdb_to_wiglecsv` for converting a `.kismet` SQLite log.

---

## Security model, briefly

- **One port on the wire.** `bottle-agent` listens only at `10.77.0.1:7443`, TLS 1.3, mutual auth, peer certificate fingerprint checked against a local pairing allowlist. The only other thing on `eth0` is dnsmasq's DHCP on UDP/67, configured with `port=0` so it serves no DNS.
- **No remote shell.** The RPC surface is a fixed set of typed operations: status, provision, update, survey start/stop, event subscription, tunnel, capture list, capture fetch. Privileged work is a narrow list of host operations, not arbitrary commands.
- **No client-supplied paths.** Capture fetch takes a bare filename, resolves it against the Pi's own listing, and opens it with `O_NOFOLLOW` inside the directory the Pi configured. Separators, absolute paths, `.`/`..`, NULs, unlisted names, and symlinks are all refused — the laptop cannot name a file outside the Kismet log directory.
- **Keys live in the keychain.** The laptop's CA, client certificate, and private key are imported once and afterward loaded only from the OS credential store. The Pi holds no laptop private key. Nothing in the tunnel or WiGLE paths logs credentials.
- **Destructive actions are confirmation-gated,** server-side as well as client-side, and provisioning backs up existing config before touching it.
- **`agent_push` installs root-run code, and the trust root is the paired laptop, not a signature.** The SHA-256 sent alongside a pushed binary is transfer *integrity* only — it catches truncation and bit flips — not *authorization*: whoever supplies the bytes also computes the digest, so it proves nothing about who sent them. The thing standing between an attacker and code running as root on the Pi is the mTLS pairing check (only a laptop with a certificate this Pi already trusts can open the connection) plus the explicit confirmation the update flow requires. This is a deliberate choice, not an oversight — for a rig with no cloud service and no fleet, the paired laptop *is* the trust root, and requiring anything more (a signed manifest, a release feed) would need infrastructure this project doesn't have and isn't trying to have. `lifecycle.Updater` still carries the signed-manifest path (`ManifestVerifier`, `ReceiveBlob`'s digest check) for a possible future release feed; the push path deliberately doesn't use it, and is weaker for it, on purpose.

## Known gaps

Honest list of what isn't done:

- **Nothing here has run against real hardware yet.** Capture fetch, the wardriver configuration path, and the pushed-update flow are covered by tests that stand up real TLS 1.3 mTLS connections in-process, but no Pi, radio, or GPS has been in the loop. Run [docs/pi-provision-update-test.md](docs/pi-provision-update-test.md) before trusting any of it on a drive.
- **Hardware behavior is not covered by tests.** `internal/host` is unit-tested for *which* commands it builds, not their real effect — there's no Pi, radio, GPS, or systemd in CI, and the bootstrap shell scripts aren't unit-tested at all. Don't claim a hardware acceptance result until [docs/pi-provision-update-test.md](docs/pi-provision-update-test.md) has been run against a real, freshly set-up Pi.

## Development

```sh
(cd bottle-agent && go test -race ./... && go vet ./...)
(cd bottle-tui  && go test -race ./... && go vet ./... && go build ./...)
```

Tests cover provision idempotency and checkpoint recovery, update digest rejection and rollback, fixed-destination tunnel behavior and reconnect, live-event buffering/resync/redaction, WiGLE export and mocked upload, and the TUI's confirm/dispatch wiring. See [docs/integration-status.md](docs/integration-status.md) for the module-by-module map.
