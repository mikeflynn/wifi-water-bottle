// Package controlplane implements the authenticated, typed laptop-to-Pi RPC.
package controlplane

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/mikeflynn/wifi-water-bottle/bottle-tui/internal/model"
	"github.com/mikeflynn/wifi-water-bottle/bottle-tui/internal/provisioncontrol"
	"github.com/mikeflynn/wifi-water-bottle/bottle-tui/internal/tunnel"
)

const PiAddress = "10.77.0.1:7443"
const protocolVersion = "bottle-control/1"

var (
	ErrNotPaired      = errors.New("Pi rejected the laptop profile; pair it during the physical pairing window")
	ErrResyncRequired = errors.New("event history gap requires resync")
)

type Credentials struct {
	CAPEM, CertificatePEM, PrivateKeyPEM []byte
	ClientID                             string
}
type CredentialStore interface {
	Load(context.Context) (Credentials, error)
}

type Status struct {
	Ready   bool   `json:"ready"`
	Survey  string `json:"survey"`
	GPSFix  bool   `json:"gps_fix"`
	Message string `json:"message"`
	// Kismet's web login, supplied by the Pi over the authenticated control
	// plane so the tunnelled UI can be opened without a second credential
	// exchange. Display only — never logged or persisted.
	KismetUsername string `json:"kismet_username,omitempty"`
	KismetPassword string `json:"kismet_password,omitempty"`
	// Version, ActiveRelease, and LastUpdate make an update's outcome
	// observable after the fact: activating a new release restarts the
	// agent, so the laptop's original update request never gets a reply.
	Version       string         `json:"version,omitempty"`
	ActiveRelease string         `json:"active_release,omitempty"`
	LastUpdate    *UpdateOutcome `json:"last_update,omitempty"`
}

// UpdateOutcome is the result of the most recent update attempt, including one
// that rolled back — the laptop cannot see this any other way, because the
// agent restarts mid-update and the original response never arrives.
type UpdateOutcome struct {
	Version string `json:"version"`
	State   string `json:"state"`
	Message string `json:"message"`
}

type Event struct{ model.Event }

type wireMessage struct {
	Type         string          `json:"type"`
	Version      string          `json:"version,omitempty"`
	ID           string          `json:"id,omitempty"`
	Op           string          `json:"op,omitempty"`
	Confirm      bool            `json:"confirm,omitempty"`
	ClientID     string          `json:"client_id,omitempty"`
	LastSequence uint64          `json:"last_sequence,omitempty"`
	OK           bool            `json:"ok,omitempty"`
	Error        string          `json:"error,omitempty"`
	Payload      json.RawMessage `json:"payload,omitempty"`
	Sequence     uint64          `json:"sequence,omitempty"`
	Severity     model.Severity  `json:"severity,omitempty"`
	Source       string          `json:"source,omitempty"`
	Kind         string          `json:"kind,omitempty"`
	OccurredAt   time.Time       `json:"occurred_at,omitempty"`
}

type Client struct {
	address, clientID string
	tlsConfig         *tls.Config
	dialer            net.Dialer
	mu                sync.Mutex
}

func NewClient(address string, credentials Credentials) (*Client, error) {
	if address == "" {
		address = PiAddress
	}
	if address != PiAddress {
		return nil, fmt.Errorf("Pi control plane is fixed at %s", PiAddress)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(credentials.CAPEM) {
		return nil, errors.New("invalid pinned Pi CA PEM")
	}
	cert, err := tls.X509KeyPair(credentials.CertificatePEM, credentials.PrivateKeyPEM)
	if err != nil {
		return nil, fmt.Errorf("invalid client certificate: %w", err)
	}
	if credentials.ClientID == "" {
		return nil, errors.New("client profile ID is required")
	}
	return &Client{address: address, clientID: credentials.ClientID, tlsConfig: &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots, Certificates: []tls.Certificate{cert}, ServerName: "10.77.0.1"}}, nil
}

func (c *Client) open(ctx context.Context) (*rpcConn, error) {
	conn, err := c.dialer.DialContext(ctx, "tcp", c.address)
	if err != nil {
		return nil, fmt.Errorf("connect Pi control plane at %s: %w", c.address, err)
	}
	t := tls.Client(conn, c.tlsConfig)
	if err := t.HandshakeContext(ctx); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("TLS 1.3 mTLS handshake: %w", err)
	}
	buf := bufio.NewReader(t)
	return &rpcConn{conn: t, buf: buf, enc: json.NewEncoder(t), dec: json.NewDecoder(buf)}, nil
}

type rpcConn struct {
	conn net.Conn
	buf  *bufio.Reader
	enc  *json.Encoder
	dec  *json.Decoder
}

func (r *rpcConn) close() { _ = r.conn.Close() }

// blobReader composes anything the JSON decoder has already buffered with the
// rest of the connection. Reading only from the connection would silently
// drop the leading bytes of every blob.
//
// It reads onward through r.buf, not r.conn directly: the bufio.Reader
// wrapping the connection can itself hold up to 4 KiB read ahead of whatever
// the decoder consumed, and reading past dec.Buffered() straight from conn
// would skip those stranded bytes — dec.Buffered() only ever returns what the
// decoder's own token scan has not yet used, not what the underlying
// bufio.Reader pulled from the socket in the same Read.
func (r *rpcConn) blobReader() io.Reader { return io.MultiReader(r.dec.Buffered(), r.buf) }

func (r *rpcConn) call(ctx context.Context, msg wireMessage) (wireMessage, error) {
	if err := r.enc.Encode(msg); err != nil {
		return wireMessage{}, err
	}
	result := make(chan struct {
		m   wireMessage
		err error
	}, 1)
	go func() {
		var m wireMessage
		err := r.dec.Decode(&m)
		result <- struct {
			m   wireMessage
			err error
		}{m, err}
	}()
	select {
	case <-ctx.Done():
		return wireMessage{}, ctx.Err()
	case v := <-result:
		if v.err != nil {
			return wireMessage{}, v.err
		}
		if !v.m.OK {
			if v.m.Error == "not_paired" {
				return wireMessage{}, ErrNotPaired
			}
			return wireMessage{}, errors.New(v.m.Error)
		}
		return v.m, nil
	}
}

func (c *Client) request(ctx context.Context, id, op string, confirm bool, payload any) (wireMessage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r, err := c.open(ctx)
	if err != nil {
		return wireMessage{}, err
	}
	defer r.close()
	if _, err = r.call(ctx, wireMessage{Type: "hello", Version: protocolVersion, ClientID: c.clientID}); err != nil {
		return wireMessage{}, err
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return wireMessage{}, err
	}
	return r.call(ctx, wireMessage{Type: "request", Version: protocolVersion, ID: id, Op: op, Confirm: confirm, Payload: body})
}

func (c *Client) Provision(ctx context.Context, req provisioncontrol.ProvisionRequest) (provisioncontrol.Job, error) {
	m, err := c.request(ctx, req.RequestID, "provision", req.Confirmed, req)
	return decodeJob(m, err)
}
func (c *Client) Update(ctx context.Context, req provisioncontrol.UpdateRequest) (provisioncontrol.Job, error) {
	m, err := c.request(ctx, req.RequestID, "update", req.Confirmed, req)
	return decodeJob(m, err)
}
func decodeJob(m wireMessage, err error) (provisioncontrol.Job, error) {
	if err != nil {
		return provisioncontrol.Job{}, err
	}
	var j provisioncontrol.Job
	if err := json.Unmarshal(m.Payload, &j); err != nil {
		return j, fmt.Errorf("decode job: %w", err)
	}
	return j, nil
}
func (c *Client) Status(ctx context.Context) (Status, error) {
	m, err := c.request(ctx, "status", "status", false, nil)
	if err != nil {
		return Status{}, err
	}
	var s Status
	err = json.Unmarshal(m.Payload, &s)
	return s, err
}
func (c *Client) Survey(ctx context.Context, start bool, confirm bool) error {
	op := "survey_stop"
	if start {
		op = "survey_start"
	}
	_, err := c.request(ctx, op, op, confirm, nil)
	return err
}

// StreamEvents authenticates once and returns a cursor stream. A resync request is
// issued whenever the Pi reports a history gap; gaps are never hidden.
func (c *Client) StreamEvents(ctx context.Context, from uint64) (<-chan Event, <-chan error) {
	out := make(chan Event, 32)
	errs := make(chan error, 1)
	go func() {
		defer close(out)
		defer close(errs)
		r, err := c.open(ctx)
		if err != nil {
			errs <- err
			return
		}
		defer r.close()
		if _, err = r.call(ctx, wireMessage{Type: "hello", Version: protocolVersion, ClientID: c.clientID, LastSequence: from}); err != nil {
			errs <- err
			return
		}
		if err = r.enc.Encode(wireMessage{Type: "request", Version: protocolVersion, Op: "events_subscribe", LastSequence: from}); err != nil {
			errs <- err
			return
		}
		for {
			var m wireMessage
			if err := r.dec.Decode(&m); err != nil {
				if !errors.Is(err, io.EOF) && ctx.Err() == nil {
					errs <- err
				}
				return
			}
			if m.Type == "resync_required" {
				errs <- ErrResyncRequired
				return
			}
			if m.Type != "event" {
				continue
			}
			e := Event{Event: model.Event{Sequence: m.Sequence, OccurredAt: m.OccurredAt, Severity: m.Severity, Source: m.Source, Kind: m.Kind}}
			if len(m.Payload) > 0 {
				_ = json.Unmarshal(m.Payload, &e.Payload)
			}
			select {
			case out <- e:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, errs
}

type Capture struct {
	Name       string    `json:"name"`
	SizeBytes  int64     `json:"size_bytes"`
	ModifiedAt time.Time `json:"modified_at"`
}

func (c *Client) Captures(ctx context.Context) ([]Capture, error) {
	m, err := c.request(ctx, "capture-list", "capture_list", false, nil)
	if err != nil {
		return nil, err
	}
	var list []Capture
	if len(m.Payload) == 0 {
		return nil, nil
	}
	err = json.Unmarshal(m.Payload, &list)
	return list, err
}

// FetchCapture streams one capture into dst, verifying the digest the Pi
// declared in the header. The connection is consumed by the transfer, which
// is why this opens its own rather than reusing request().
//
// Deliberately does not take c.mu: unlike request(), which shares one
// in-flight connection guarded by the lock, open() dials a fresh TLS
// connection per call and c.tlsConfig is never mutated after construction,
// so there is no shared mutable state here for the lock to protect — only
// unrelated calls to serialise, which would otherwise let a large capture
// download freeze status polling (and everything else) for its duration.
//
// ReceiveBlob streams into dst while hashing, so a non-nil error here means
// dst has already received some (tampered or truncated) bytes — treat dst
// as poisoned on error. Callers should write to a temporary destination and
// only promote it to the final path once FetchCapture returns nil.
func (c *Client) FetchCapture(ctx context.Context, name string, dst io.Writer) (BlobHeader, error) {
	r, err := c.open(ctx)
	if err != nil {
		return BlobHeader{}, err
	}
	defer r.close()
	if _, err := r.call(ctx, wireMessage{Type: "hello", Version: protocolVersion, ClientID: c.clientID}); err != nil {
		return BlobHeader{}, err
	}
	body, err := json.Marshal(struct {
		Name string `json:"name"`
	}{Name: name})
	if err != nil {
		return BlobHeader{}, err
	}
	m, err := r.call(ctx, wireMessage{Type: "request", Version: protocolVersion, ID: "capture-fetch", Op: "capture_fetch", Payload: body})
	if err != nil {
		return BlobHeader{}, err
	}
	var header BlobHeader
	if err := json.Unmarshal(m.Payload, &header); err != nil {
		return BlobHeader{}, fmt.Errorf("decode capture header: %w", err)
	}
	if err := ReceiveBlob(r.blobReader(), header.SizeBytes, header.SHA256, dst); err != nil {
		return header, err
	}
	return header, nil
}

// PushRelease hands a built agent binary to the Pi over agent_push, mirroring
// FetchCapture's shape but in the opposite direction: client sends the blob,
// server sends the job back. It deliberately does not take c.mu, for the
// same reason FetchCapture doesn't — a multi-megabyte upload would otherwise
// freeze Status polling (and everything else sharing the lock) for its
// duration, and open() dials its own fresh connection so there is no shared
// mutable state here for the lock to protect.
//
// The request naming this push (version, size, digest) is written with
// json.Marshal plus a raw Write rather than r.enc.Encode, matching the
// tunnel op in tunnel/mtls.go and the agent_push handler's own ack: this
// codebase's convention is that any framed message immediately followed by a
// raw byte stream on the same connection must carry no trailing newline,
// because the Pi does no receiver-side trimming to compensate — a payload
// whose first byte happens to be 0x0A would otherwise be corrupted and hang
// forever waiting on a byte ReceiveBlob already consumed as whitespace.
func (c *Client) PushRelease(ctx context.Context, version string, payload []byte) (provisioncontrol.Job, error) {
	r, err := c.open(ctx)
	if err != nil {
		return provisioncontrol.Job{}, err
	}
	defer r.close()
	if _, err := r.call(ctx, wireMessage{Type: "hello", Version: protocolVersion, ClientID: c.clientID}); err != nil {
		return provisioncontrol.Job{}, err
	}

	header := BlobHeader{SizeBytes: int64(len(payload)), SHA256: sha256Hex(payload)}
	body, err := json.Marshal(struct {
		Version   string `json:"version"`
		SizeBytes int64  `json:"size_bytes"`
		SHA256    string `json:"sha256"`
	}{Version: version, SizeBytes: header.SizeBytes, SHA256: header.SHA256})
	if err != nil {
		return provisioncontrol.Job{}, err
	}
	reqMsg, err := json.Marshal(wireMessage{Type: "request", Version: protocolVersion, ID: "agent-push", Op: "agent_push", Confirm: true, Payload: body})
	if err != nil {
		return provisioncontrol.Job{}, err
	}
	if _, err := r.conn.Write(reqMsg); err != nil {
		return provisioncontrol.Job{}, fmt.Errorf("send agent_push request: %w", err)
	}

	var ack wireMessage
	if err := r.dec.Decode(&ack); err != nil {
		return provisioncontrol.Job{}, fmt.Errorf("read agent_push ack: %w", err)
	}
	if !ack.OK {
		if ack.Error != "" {
			return provisioncontrol.Job{}, errors.New(ack.Error)
		}
		return provisioncontrol.Job{}, errors.New("agent_push rejected")
	}

	if err := SendBlob(r.conn, bytes.NewReader(payload), header.SizeBytes); err != nil {
		return provisioncontrol.Job{}, err
	}

	var final wireMessage
	if err := r.dec.Decode(&final); err != nil {
		return provisioncontrol.Job{}, fmt.Errorf("read agent_push response: %w", err)
	}
	if !final.OK {
		if final.Error != "" {
			return provisioncontrol.Job{}, errors.New(final.Error)
		}
		return provisioncontrol.Job{}, errors.New("agent_push failed")
	}
	var job provisioncontrol.Job
	if err := json.Unmarshal(final.Payload, &job); err != nil {
		return job, fmt.Errorf("decode agent_push job: %w", err)
	}
	return job, nil
}

func sha256Hex(payload []byte) string {
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

// AwaitRestart polls Status until the agent reaches a conclusive answer
// about want, or timeout elapses. "Conclusive" is either of two shapes:
// ActiveRelease == want (the release activated and is running), or
// LastUpdate names want, reports a terminal state, and — critically — is
// not just baseline sitting there unchanged from before this push started.
// See conclusiveOutcome for why the baseline comparison exists and cannot
// be replaced by timestamps.
//
// baseline is the Status.LastUpdate read by the caller immediately before
// calling PushRelease (may be nil if there is no prior update at all). It
// is a parameter, not something AwaitRestart dials for itself, so the
// caller controls exactly when it is captured — it MUST be taken before
// PushRelease, or it cannot do its job of excluding an outcome that was
// already there before this push began.
//
// Activating a pushed release restarts the agent, so the connection dies
// and every dial in between will fail or error out — that is expected
// mid-restart and is swallowed rather than returned. But not every Status
// error means "still restarting": isRestartTransient classifies out the ones
// that cannot possibly resolve by waiting (see its doc comment), and those
// are returned immediately, wrapped so the caller sees the real cause
// instead of a generic timeout once the clock runs out. Cancellation via
// ctx.Done() and a genuine timeout are the only other ways out, and both are
// reported as errors — the timeout error names want so it is never a bare
// "context deadline exceeded" (poll respects ctx already; this loop still
// does not busy-poll). If a class of error is ambiguous, err on treating it
// as transient: guessing wrong that way only costs a slower error, whereas
// guessing wrong the other way aborts a legitimate restart in progress.
// baselineActive is the pre-push ActiveRelease, read at the same moment as
// baseline (the pre-push LastUpdate). It matters for exactly one case: a
// same-version, different-digest re-push (see lifecycle.Job.Digest on the
// agent side, which now makes that a normal re-apply rather than a no-op).
// In that case ActiveRelease already equals want at the very first poll —
// the Pi hasn't restarted yet, it just happened to already be running that
// version string — so treating status.ActiveRelease == want as evidence of
// anything would report success before the push even landed, and would keep
// reporting success straight through a subsequent rollback. When want ==
// baselineActive, only a NEW terminal LastUpdate (via conclusiveOutcome) is
// accepted as evidence; when the version actually differs from what was
// running before, ActiveRelease == want is restored as sufficient, exactly
// as before this fix.
func (c *Client) AwaitRestart(ctx context.Context, want, baselineActive string, baseline *UpdateOutcome, poll, timeout time.Duration) (Status, error) {
	deadline := time.Now().Add(timeout)
	sameVersionRepush := want == baselineActive
	for {
		status, err := c.Status(ctx)
		if err == nil {
			activeMatches := !sameVersionRepush && status.ActiveRelease == want
			if activeMatches || conclusiveOutcome(status, want, baseline) {
				return status, nil
			}
		}
		if err != nil && !isRestartTransient(err) {
			return Status{}, fmt.Errorf("agent did not come back on version %s: %w", want, err)
		}
		if time.Now().After(deadline) {
			return Status{}, fmt.Errorf("agent did not come back on version %s within %s", want, timeout)
		}
		select {
		case <-ctx.Done():
			return Status{}, ctx.Err()
		case <-time.After(poll):
		}
	}
}

// conclusiveOutcome reports whether status.LastUpdate is already a terminal
// verdict about THIS push, even though the agent is not currently running
// want (exactly what a rollback or a never-activated update looks like: the
// agent deliberately comes back on the PREVIOUS release and records why).
//
// Matching on LastUpdate.Version alone is not enough. LastUpdate is
// persisted on the Pi and is never cleared when a new push starts, and
// `git describe --tags --always --dirty` — what release.Build uses to name
// a version — is stable across rebuilds while the checkout has the same
// uncommitted changes. So a real, easy-to-hit workflow is: push, it rolls
// back, fix nothing yet, push again — the retry gets the identical version
// string, and the very first poll after the retry can see the PREVIOUS
// attempt's rollback outcome, before the new restart has even happened.
// The same trap catches a stale "succeeded" outcome while ActiveRelease
// still shows the old release.
//
// The fix is a baseline diff, not a timestamp: baseline is whatever
// LastUpdate already existed right before this push began (nil if there
// was none). An outcome only counts as conclusive if it names want, is
// terminal, AND differs from baseline — comparing the whole struct, since
// State or Message alone could coincidentally match while the other
// differs. Timestamps were deliberately not used for this: a Raspberry Pi
// has no battery-backed clock, so its clock can be arbitrarily wrong
// relative to the laptop's, and any cross-device time comparison here would
// be unreliable in exactly the flaky way this function exists to avoid.
//
// Known residual: if the retried push fails in EXACTLY the same way —
// identical Version, State, and Message as baseline — this cannot tell the
// new failure apart from the old one, and AwaitRestart falls through to a
// generic timeout instead of reporting UPDATE_ROLLED_BACK promptly. That is
// a degraded report (a slow, generic error) of a real failure, not a wrong
// verdict (a false success) — strictly the safer failure mode of the two,
// and not something to "fix" back toward matching on version alone, which
// is exactly the false-positive this function exists to prevent.
func conclusiveOutcome(status Status, want string, baseline *UpdateOutcome) bool {
	if status.LastUpdate == nil || status.LastUpdate.Version != want {
		return false
	}
	switch strings.ToLower(status.LastUpdate.State) {
	case "succeeded", "failed":
	default:
		return false
	}
	if baseline != nil && *status.LastUpdate == *baseline {
		return false
	}
	return true
}

// isRestartTransient reports whether a Status error is the kind that can be
// expected to resolve simply by waiting out an in-progress agent restart —
// dial refusals, connection resets, EOF, and individual poll timeouts, none
// of which say anything about the request itself. It returns false for
// errors that describe the request as invalid regardless of how long the
// caller waits: ErrNotPaired (the laptop's pairing was revoked — no restart
// changes that) and TLS/x509 verification failures (a bad or expired
// certificate — the connection would keep failing verification forever).
// Anything not explicitly recognised here is treated as transient: see
// AwaitRestart's doc comment for why that is the safer direction to guess.
func isRestartTransient(err error) bool {
	if errors.Is(err, ErrNotPaired) {
		return false
	}
	var certErr *tls.CertificateVerificationError
	if errors.As(err, &certErr) {
		return false
	}
	var unknownAuthority x509.UnknownAuthorityError
	if errors.As(err, &unknownAuthority) {
		return false
	}
	var invalidCert x509.CertificateInvalidError
	if errors.As(err, &invalidCert) {
		return false
	}
	var hostnameErr x509.HostnameError
	if errors.As(err, &hostnameErr) {
		return false
	}
	return true
}

func NewMTLSOpener(c *Client) (tunnel.StreamOpener, error) {
	return tunnel.NewMTLSStreamOpener(c.address, c.tlsConfig)
}

var _ provisioncontrol.Client = (*Client)(nil)
