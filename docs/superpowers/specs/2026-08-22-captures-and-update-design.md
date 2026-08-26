# Capture retrieval and pushed agent updates

Date: 2026-08-22
Status: approved for planning

Two features that share one missing primitive: moving bulk bytes over the
control plane. Captures move Pi → laptop; agent updates move laptop → Pi.

## Context

The control plane is a JSON-framed typed RPC over TLS 1.3 mTLS at a fixed
`10.77.0.1:7443`. Every payload today is small: status, jobs, events. The one
exception is `op: "tunnel"`, which replies with a JSON acknowledgement and then
hands the raw connection to the Kismet relay for the rest of its life.

Two gaps remain from the previous round of work:

- Kismet in wardrive mode writes `.wiglecsv` files to `/var/lib/kismet/logs/`,
  but there is no way to get them to the laptop without SSH — which the whole
  design otherwise avoids.
- `agent.Handler.Update` is a stub. `lifecycle.Updater` implements digest
  verification, staging, activation and rollback, but nothing produces a
  release for it to consume.

## Goals

1. List and fetch capture files from the Pi over the existing authenticated
   channel, verifying integrity on arrival.
2. Upload a fetched `.wiglecsv` to WiGLE without a conversion step.
3. Replace the update stub with a push from the paired laptop, reusing the
   staged-release machinery, including automatic rollback on a failed health
   check.

## Non-goals

- A signed release feed or public release hosting. The mTLS pairing is the
  trust root; a hosted signed-manifest path can be added later without
  changing what this spec builds.
- Deleting captures from the Pi. Retention stays manual for now: a failed
  transfer must never be able to cost a drive's data.
- Resumable or parallel transfers, delta updates, and updating Kismet itself.

## Transport: raw-stream blobs

Chosen over base64 chunking inside JSON frames (33% overhead, a frame per
chunk) and over a second listening port (violates the one-port-on-the-wire
property). This reuses the pattern `op: "tunnel"` already establishes.

A blob transfer occupies one connection. `Client.request` already dials a
fresh TLS connection per call, so this costs nothing structurally.

### Pi → laptop (`capture_fetch`)

```
client → {"type":"hello","version":"bottle-control/1","client_id":"..."}
server → {"type":"hello_ack","ok":true,...}
client → {"type":"request","id":"...","op":"capture_fetch",
          "payload":{"name":"Kismet-20260822-14-02-11-1.wiglecsv"}}
server → {"type":"response","id":"...","ok":true,
          "payload":{"name":"...","size_bytes":184320,"sha256":"..."}}
server → <exactly size_bytes raw bytes, then close>
```

The client reads exactly `size_bytes`, hashes as it reads, and rejects a digest
mismatch or a short read. After the switch there is no channel for a server
error, which is why `size_bytes` is mandatory: a truncated transfer is
detectable as a short read rather than silently accepted.

Errors before the switch use the normal `ok:false` response.

### Laptop → Pi (`agent_push`)

```
client → {"type":"request","id":"update-...","op":"agent_push","confirm":true,
          "payload":{"version":"v0.2.0-3-gabc1234","size_bytes":9437184,"sha256":"..."}}
server → {"type":"response","id":"...","ok":true}
client → <exactly size_bytes raw bytes>
server → {"type":"response","id":"...","ok":true,"payload":{<job>}}
```

Only the client → server direction goes raw here, so the server can still
reply with a trailing JSON response carrying the job. The server reads exactly
`size_bytes` and no more, rejects a declared size above 256 MiB before reading
anything, and fails the job without staging if the digest does not match.

### Shared properties

- Both directions require a paired client certificate; the existing pairing
  check gates the connection before any op is dispatched.
- Neither direction accepts a path or destination from the client (see below).
- Nothing about a blob is written to the event bus or logs beyond name, size
  and outcome.

## Feature: capture retrieval

### Agent

Two ops:

- `capture_list` → `[{name, size_bytes, modified_at}]` for `*.wiglecsv` in the
  configured Kismet log directory, newest first. Digests are not computed here;
  hashing every file on every listing is wasteful when the fetch header carries
  the digest anyway.
- `capture_fetch` → the blob exchange above.

**Path safety is the security-critical part.** The request carries a bare
filename. The agent rejects any name containing a path separator, any absolute
path, and any name not present in its own current listing, then joins the
survivor with the log directory it was configured with. The client cannot
influence the directory at all — the same rule the tunnel applies to its
destination.

The log directory comes from the same configuration `siteconfig` writes, so
listing and Kismet's `log_prefix` cannot drift apart.

### TUI

An eighth screen, `Captures`: a list of the Pi's capture files with size and
date, arrow/`j`/`k` selection, `f` to fetch the highlighted file. Fetches land
in `~/bottle-captures/` by default, with progress and an explicit digest-verified
result line. A fetched file can be handed straight to the WiGLE screen.

Scripted equivalents:

```sh
go run . control captures list
go run . control captures fetch --name <file> --out ~/bottle-captures
```

### WiGLE path

`bottle-tui wigle upload` and `preview` gain the ability to read a `.wiglecsv`
directly, in addition to the existing portable JSON interchange, selected by
file extension. Upload stays confirmation-gated and unchanged otherwise. This
removes the last manual step between a drive and a WiGLE submission.

## Feature: pushed agent updates

### Release layout and its migration

Today the bootstrap installs `/usr/local/bin/bottle-agent` and the unit's
`ExecStart` points there, while `lifecycle.Host` stages releases under
`/opt/bottle-agent/releases/<version>` and repoints `/opt/bottle-agent/current`.
Nothing connects the two, so activation currently could not change what systemd
runs. The layout becomes:

```
/opt/bottle-agent/releases/<version>/bottle-agent   0755 root:root
/opt/bottle-agent/current -> releases/<version>
/usr/local/bin/bottle-agent -> /opt/bottle-agent/current/bottle-agent
ExecStart=/opt/bottle-agent/current/bottle-agent
```

The `/usr/local/bin` symlink is required, not cosmetic: the provisioning
lifecycle shells out to `bottle-agent configure` by name on `PATH`.

`deploy/bootstrap-pi.sh` and `deploy/pi-bootstrap-remote.sh` install into this
layout, using a `bootstrap` pseudo-version for the first release directory.
Existing Pis migrate by re-running the bootstrap, which is already idempotent;
the remote script removes a pre-existing regular file at
`/usr/local/bin/bottle-agent` before creating the symlink.

### Version identity

The TUI cross-compiles the agent with
`-ldflags "-X main.version=<git describe --tags --always --dirty>"`, falling
back to a UTC timestamp outside a git checkout. The agent reports its version
through `Status`, which is also how the laptop confirms an update took effect.

### Activation must be boot-verified

The existing design cannot work: `host.switchTo` runs
`systemctl restart bottle-agent` and `Updater.Run` calls `HealthCheck`
afterwards — but the process that would run that check is the one systemd just
killed. Nothing survives to detect a bad release or roll it back.

Activation therefore becomes:

1. Stage the pushed payload at `releases/<version>/bottle-agent`, verify its
   digest, mark it executable.
2. Write `/var/lib/bottle-agent/pending-release.json`:
   `{version, previous, job_id, activated_at, attempts: 0}`.
3. Repoint `current` atomically (symlink + rename, as today) and restart.

On every start, before serving, the agent checks for that marker:

- **No marker:** normal start.
- **Marker present with `attempts == 0`:** increment `attempts` and persist it
  *before* running the check, so a crash during verification is not retried
  indefinitely. Run the health check, retrying for up to 60 seconds (Kismet and
  gpsd may still be coming up). On success, delete the marker and publish an
  `update_succeeded` event. On failure, repoint `current` back to `previous`,
  record `UPDATE_ROLLED_BACK` in the job store, delete the marker, and restart —
  the restored binary then starts with no marker and serves normally.
- **Marker present with `attempts > 0`:** verification already ran once and did
  not complete, so do not retry it. Record the update as failed, delete the
  marker, and serve normally on whatever release is currently linked. This is
  what stops a rollback that itself fails from becoming a restart loop.

This survives power loss mid-update and needs no detached helper process.

### Laptop side

`control update` and the TUI Update screen:

1. Cross-compile for linux/arm64.
2. Confirm — retyping the version, matching the existing confirmation gate.
3. Push the blob.
4. Expect the connection to drop; that is the restart, not an error.
5. Poll `Status` every 2 seconds for up to 120 seconds, reporting
   `reconnecting` until the agent answers.
6. Report the outcome from `Status`: the active version, and the result of the
   last update job (`succeeded`, or `UPDATE_ROLLED_BACK` with the message).

`Status` gains `active_release` and a `last_update` summary to make step 6
answerable.

### Reusing lifecycle.Updater

`Updater.Run` currently takes a `ReleaseManifest{Version, URL, SHA256}` and
fetches it. Its internals split into a shared `applyRelease(job, version,
payload)` covering digest check → backup → stage → marker → activate, used by
both the existing manifest path (left intact for a future signed feed) and the
new pushed path. The health-check-and-rollback half moves to the boot-time
verifier described above.

## Security properties to preserve

- One TCP port on the wire, still `10.77.0.1:7443`, still mTLS-gated by the
  pairing allowlist.
- No client-supplied filesystem paths in either direction.
- No arbitrary command execution: `agent_push` accepts a binary that replaces
  the agent, which is a privileged operation by nature — it is gated on the
  same paired client certificate that already authorizes provisioning, plus
  explicit confirmation, plus a digest check before anything is staged.
- Kismet credentials, client keys and WiGLE tokens stay out of logs and events.

## Testing

No Pi, radio or GPS in CI; everything below runs on a dev machine.

**Blob framing:** header round-trip; exact-size read; short read rejected;
digest mismatch rejected; declared size over the cap rejected before any read;
a normal `ok:false` error before the switch still decodes.

**Captures:** listing filters to `.wiglecsv` and sorts newest first; fetch of a
name containing `/`, `..`, or an absolute path is rejected; fetch of a
well-formed name that is not in the listing is rejected; a fetched file's bytes
and digest match the source.

**Update:** a pushed payload with a bad digest never reaches `Stage`; staging
writes the release directory and an executable binary; activation writes the
marker and repoints the symlink; boot verification with a passing health check
clears the marker; with a failing health check it restores `previous` and
records `UPDATE_ROLLED_BACK`; the repeat-marker case does not loop.

**Laptop:** the reconnect poll reports `reconnecting` and then the new version;
a never-returning agent times out with a clear error rather than hanging.

**Hardware procedure** (`docs/pi-provision-update-test.md`) gains: fetch a real
capture and diff it against the file on the Pi; push an update and confirm the
version changes; push a deliberately broken binary and confirm the Pi returns
on the previous release with state, logs, exports and configuration intact.

## Sequencing

1. **Blob transport** — framing helpers on both sides, tested in isolation.
2. **Captures** — list, fetch, path safety, TUI screen, CLI, `.wiglecsv` upload
   input. Self-contained and immediately useful.
3. **Release layout** — unit, bootstrap scripts, `/usr/local/bin` symlink,
   version stamping. No behaviour change yet.
4. **Update** — push op, `applyRelease` refactor, boot verification and
   rollback, laptop reconnect polling, `Status` fields.

Steps 3 and 4 are the only ones that touch the deployed layout, so captures can
ship and be used before any of that lands.

## Open risks

- The boot-time verifier runs before the control plane serves, so a health
  check that hangs delays availability. It is bounded at 60 seconds and the
  service is `Restart=on-failure`, but this is the piece most worth watching on
  real hardware.
- `agent_push` accepts a binary that becomes root-run code on the Pi. That is
  inherent to any update mechanism, and the gate is the paired certificate —
  worth restating in the README's security section rather than leaving implicit.
