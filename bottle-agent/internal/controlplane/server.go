// Package controlplane is the Pi-side TLS 1.3 typed RPC endpoint.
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
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/captures"
	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/lifecycle"
	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/tunnel"
)

const ListenAddress = "10.77.0.1:7443"
const protocolVersion = "bottle-control/1"

var ErrEventHistoryGap = errors.New("event history gap")

type Event struct {
	Sequence   uint64         `json:"sequence"`
	OccurredAt time.Time      `json:"occurred_at"`
	Severity   string         `json:"severity"`
	Source     string         `json:"source"`
	Kind       string         `json:"kind"`
	Payload    map[string]any `json:"payload,omitempty"`
}
type Status struct {
	Ready   bool   `json:"ready"`
	Survey  string `json:"survey"`
	GPSFix  bool   `json:"gps_fix"`
	Message string `json:"message"`
	// Kismet's web login, so a paired laptop can open the tunnelled UI
	// without a second credential exchange. It only ever crosses the
	// mTLS-authenticated control plane, and is never published to the event
	// bus or written to logs.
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

type Handler interface {
	Status(context.Context) (Status, error)
	Provision(context.Context, json.RawMessage, bool) (lifecycle.Job, error)
	Update(context.Context, json.RawMessage, bool) (lifecycle.Job, error)
	Survey(context.Context, bool, bool) error
	Events(context.Context, uint64) (<-chan Event, error)
	Captures(context.Context) ([]captures.File, error)
	CaptureOpen(context.Context, string) (io.ReadCloser, captures.File, error)
	// PushRelease is the agent_push wire op's handler: a paired laptop hands
	// over a release binary directly over the already-authenticated
	// connection (see (*Server).handle's "agent_push" case), rather than a
	// signed manifest pointing at a URL.
	PushRelease(ctx context.Context, version, sha256Hex string, payload []byte) (lifecycle.Job, error)
}

type PairingStore struct {
	mu             sync.RWMutex
	allowed        map[string]bool
	physicalWindow bool
	path           string
}

func NewPairingStore() *PairingStore { return &PairingStore{allowed: map[string]bool{}} }
func NewPersistentPairingStore(path string) (*PairingStore, error) {
	p := &PairingStore{allowed: map[string]bool{}, path: path}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return p, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read pairing allowlist: %w", err)
	}
	if err := json.Unmarshal(data, &p.allowed); err != nil {
		return nil, fmt.Errorf("decode pairing allowlist: %w", err)
	}
	return p, nil
}
func (p *PairingStore) OpenPhysicalWindow()  { p.mu.Lock(); p.physicalWindow = true; p.mu.Unlock() }
func (p *PairingStore) ClosePhysicalWindow() { p.mu.Lock(); p.physicalWindow = false; p.mu.Unlock() }
func (p *PairingStore) Pair(clientID string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.physicalWindow {
		return errors.New("physical pairing window is closed")
	}
	if clientID == "" {
		return errors.New("client ID is required")
	}
	p.allowed[clientID] = true
	return p.persistLocked()
}
func (p *PairingStore) Allowed(clientID string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.allowed[clientID]
}
func (p *PairingStore) persistLocked() error {
	if p.path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(p.path), 0700); err != nil {
		return err
	}
	data, err := json.Marshal(p.allowed)
	if err != nil {
		return err
	}
	tmp := p.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, p.path)
}

type Server struct {
	listener  net.Listener
	tlsConfig *tls.Config
	pairings  *PairingStore
	handler   Handler
	tunnel    *tunnel.Server
	closeOnce sync.Once
}
type safeEncoder struct {
	mu   sync.Mutex
	enc  *json.Encoder
	conn io.ReadWriteCloser
}

func (e *safeEncoder) Encode(v any) error { e.mu.Lock(); defer e.mu.Unlock(); return e.enc.Encode(v) }

// encodeNoNewline writes v as JSON with no trailing delimiter. It exists for
// responses that immediately hand the connection off to a raw byte stream
// (capture_fetch's blob): json.Encoder.Encode always appends a newline after
// the value, and that stray byte would land in front of the blob on the
// wire, shifting every byte the receiver reads by one.
func (e *safeEncoder) encodeNoNewline(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return writeAll(e.conn, data)
}

// encodeBlobResponse writes v as JSON with no trailing delimiter, exactly
// like encodeNoNewline, and then writes the raw blob bytes that follow it —
// all under one held lock. A connection with an events_subscribe goroutine
// still running (see the "events_subscribe" case in dispatch) shares this
// same conn/enc pair, and that goroutine calls Encode for every event frame
// it forwards; without holding the lock across the header-plus-blob write,
// an event frame could be interleaved between them, or in the middle of the
// blob itself, corrupting the capture on the wire. It does not call
// encodeNoNewline (which takes the lock itself) to avoid deadlocking here.
func (e *safeEncoder) encodeBlobResponse(v any, src io.Reader, size int64) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := writeAll(e.conn, data); err != nil {
		return err
	}
	return SendBlob(e.conn, src, size)
}

type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

func NewServer(address string, config *tls.Config, pairings *PairingStore, handler Handler) (*Server, error) {
	if address == "" {
		address = ListenAddress
	}
	if address != ListenAddress {
		return nil, fmt.Errorf("control plane is fixed at %s", ListenAddress)
	}
	if config == nil || config.MinVersion < tls.VersionTLS13 || config.ClientAuth != tls.RequireAndVerifyClientCert || config.ClientCAs == nil {
		return nil, errors.New("Pi control plane requires TLS 1.3 mTLS and private client CA")
	}
	if pairings == nil || handler == nil {
		return nil, errors.New("pairing store and handler are required")
	}
	return &Server{tlsConfig: config.Clone(), pairings: pairings, handler: handler}, nil
}
func (s *Server) SetKismetTunnel(relay *tunnel.Server) { s.tunnel = relay }
func (s *Server) ServeListener(listener net.Listener)  { s.listener = listener; go s.serve() }
func Listen(address string, config *tls.Config, pairings *PairingStore, handler Handler) (*Server, error) {
	s, err := NewServer(address, config, pairings, handler)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", address)
	if err != nil {
		return nil, fmt.Errorf("listen control plane on eth0: %w", err)
	}
	s.listener = tls.NewListener(ln, s.tlsConfig)
	go s.serve()
	return s, nil
}
func (s *Server) serve() {
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		go s.handle(conn)
	}
}
func (s *Server) Close() error {
	s.closeOnce.Do(func() {
		if s.listener != nil {
			_ = s.listener.Close()
		}
	})
	return nil
}
func (s *Server) handle(conn net.Conn) {
	defer conn.Close()
	tlsConn, ok := conn.(*tls.Conn)
	if !ok {
		return
	}
	if err := tlsConn.Handshake(); err != nil {
		return
	}
	clientID := certificateID(conn)
	if !s.pairings.Allowed(clientID) {
		writeMessage(conn, wireMessage{Type: "response", OK: false, Error: "not_paired"})
		return
	}
	reader := bufio.NewReader(conn)
	dec := json.NewDecoder(reader)
	stream := &bufferedConn{Conn: conn, reader: reader}
	enc := &safeEncoder{enc: json.NewEncoder(conn), conn: stream}
	var hello wireMessage
	if dec.Decode(&hello) != nil || hello.Type != "hello" || hello.Version != protocolVersion {
		_ = enc.Encode(wireMessage{Type: "response", OK: false, Error: "protocol_version"})
		return
	}
	if err := enc.Encode(wireMessage{Type: "hello_ack", OK: true, Version: protocolVersion}); err != nil {
		return
	}
	for {
		var req wireMessage
		if err := dec.Decode(&req); err != nil {
			return
		}
		if req.Type != "request" {
			continue
		}
		if req.Op == "tunnel" {
			if s.tunnel == nil {
				_ = enc.Encode(wireMessage{Type: "response", ID: req.ID, OK: false, Error: "Kismet tunnel is not configured"})
				return
			}
			if err := enc.encodeNoNewline(wireMessage{Type: "response", ID: req.ID, OK: true}); err != nil {
				return
			}
			// dec may have buffered ahead past the tunnel-select request: if
			// the browser's first bytes landed in the same underlying read
			// as the request (nothing about TCP framing rules that out),
			// they are sitting in dec's own buffer, invisible to reader/
			// stream unless recovered here — the same hazard ReceiveBlob's
			// caller works around for capture_fetch, on the read side
			// instead of the write side.
			handoff := &bufferedConn{Conn: conn, reader: bufio.NewReader(io.MultiReader(dec.Buffered(), reader))}
			_ = s.tunnel.Serve(context.Background(), handoff)
			return
		}
		if req.Op == "capture_fetch" {
			var request struct {
				Name string `json:"name"`
			}
			if err := json.Unmarshal(req.Payload, &request); err != nil {
				_ = enc.Encode(wireMessage{Type: "response", ID: req.ID, OK: false, Error: "decode capture request"})
				return
			}
			reader, file, err := s.handler.CaptureOpen(context.Background(), request.Name)
			if err != nil {
				// err can wrap an *fs.PathError from os.OpenFile or
				// filepath.EvalSymlinks (see captures.Store.Open), which
				// embeds the resolved server-side path. Only the name the
				// client itself supplied is safe to put on the wire; err
				// would go to a server-side log here if bottle-agent had one.
				_ = enc.Encode(wireMessage{Type: "response", ID: req.ID, OK: false, Error: fmt.Sprintf("open capture %q failed", request.Name)})
				return
			}
			defer reader.Close()

			if file.SizeBytes > maxCaptureBytes {
				_ = enc.Encode(wireMessage{Type: "response", ID: req.ID, OK: false, Error: fmt.Sprintf("capture %q is %d bytes, over the %d byte fetch limit", file.Name, file.SizeBytes, maxCaptureBytes)})
				return
			}

			// The digest goes in the header because after the raw switch
			// there is no channel left to report an error on.
			payload, sum, err := hashedCapture(reader, file.SizeBytes)
			if err != nil {
				_ = enc.Encode(wireMessage{Type: "response", ID: req.ID, OK: false, Error: err.Error()})
				return
			}
			header, _ := json.Marshal(BlobHeader{Name: file.Name, SizeBytes: file.SizeBytes, SHA256: sum})
			_ = enc.encodeBlobResponse(wireMessage{Type: "response", ID: req.ID, OK: true, Payload: header}, bytes.NewReader(payload), file.SizeBytes)
			return
		}
		if req.Op == "agent_push" {
			// Trust model: pairing (the mTLS client cert allowlist) plus
			// confirm:true is the entire trust root here, exactly as for
			// every other confirm-gated op. header.SHA256 guards the
			// transfer against corruption/truncation, not the source — an
			// attacker able to reach this op also supplies the digest that
			// is checked against it. This is deliberately weaker than the
			// signed-manifest path (lifecycle.Updater.Run refuses to run
			// without a ManifestVerifier; ApplyPushed has no equivalent),
			// which is judged acceptable for a paired laptop but is a
			// decision, not an oversight.
			var header BlobHeader
			if err := json.Unmarshal(req.Payload, &header); err != nil {
				_ = enc.Encode(wireMessage{Type: "response", ID: req.ID, OK: false, Error: "decode push header"})
				return
			}
			var pushed struct {
				Version string `json:"version"`
			}
			_ = json.Unmarshal(req.Payload, &pushed)
			switch {
			case !req.Confirm:
				_ = enc.Encode(wireMessage{Type: "response", ID: req.ID, OK: false, Error: "explicit confirmation is required for updates"})
				return
			case pushed.Version == "" || header.SHA256 == "":
				_ = enc.Encode(wireMessage{Type: "response", ID: req.ID, OK: false, Error: "push requires version and sha256"})
				return
			case header.SizeBytes <= 0 || header.SizeBytes > maxPushBytes:
				_ = enc.Encode(wireMessage{Type: "response", ID: req.ID, OK: false, Error: "declared release size is out of range"})
				return
			}
			// Unlike capture_fetch's blob (server -> client), the raw bytes
			// here flow client -> server: this ack is the last framed message
			// before the raw handoff, so it must carry no trailing newline,
			// exactly like the tunnel op's ack (see encodeNoNewline's doc
			// comment) — otherwise that stray byte rides in front of the
			// binary and the MultiReader recovery below would see it as the
			// payload's first byte.
			if err := enc.encodeNoNewline(wireMessage{Type: "response", ID: req.ID, OK: true}); err != nil {
				return
			}
			// The decoder buffers ahead, so the first bytes of the binary may
			// already be sitting in its own buffer rather than still on the
			// connection — recovered the same way capture_fetch's receiving
			// side (and the tunnel handoff) has to. Nothing here may assume
			// the client waited for the ack before writing the binary (it
			// isn't required to, and the tunnel case two ops above makes
			// the same assumption this one does): dec.Buffered() and the
			// binary can arrive pipelined in a single read, so this is a
			// bare concatenation with no trimming — a real payload's first
			// byte can legitimately be 0x0A, and stripping it would corrupt
			// the transfer and then hang ReceiveBlob waiting on a byte that
			// already went by.
			var body bytes.Buffer
			source := io.MultiReader(dec.Buffered(), stream)
			if err := ReceiveBlob(source, header.SizeBytes, header.SHA256, &body); err != nil {
				_ = enc.Encode(wireMessage{Type: "response", ID: req.ID, OK: false, Error: err.Error()})
				return
			}
			job, err := s.handler.PushRelease(context.Background(), pushed.Version, header.SHA256, body.Bytes())
			respBody, _ := json.Marshal(job)
			m := wireMessage{Type: "response", ID: req.ID, OK: err == nil, Payload: respBody}
			if err != nil {
				m.Error = err.Error()
			}
			_ = enc.Encode(m)
			return
		}
		if s.dispatch(context.Background(), enc, req) {
			return
		}
	}
}
func (s *Server) dispatch(ctx context.Context, enc *safeEncoder, req wireMessage) bool {
	reply := func(payload any, err error) {
		m := wireMessage{Type: "response", ID: req.ID, OK: err == nil}
		if err != nil {
			m.Error = err.Error()
		} else {
			m.Payload, _ = json.Marshal(payload)
		}
		_ = enc.Encode(m)
	}
	switch req.Op {
	case "status":
		reply(s.handler.Status(ctx))
	case "provision":
		if !req.Confirm {
			reply(nil, errors.New("explicit confirmation is required for provisioning"))
			return false
		}
		reply(s.handler.Provision(ctx, req.Payload, req.Confirm))
	case "update":
		if !req.Confirm {
			reply(nil, errors.New("explicit confirmation is required for updates"))
			return false
		}
		reply(s.handler.Update(ctx, req.Payload, req.Confirm))
	case "survey_start", "survey_stop":
		if !req.Confirm {
			reply(nil, errors.New("explicit confirmation is required for survey control"))
			return false
		}
		reply(nil, s.handler.Survey(ctx, req.Op == "survey_start", req.Confirm))
	case "capture_list":
		reply(s.handler.Captures(ctx))
	case "events_subscribe":
		events, err := s.handler.Events(ctx, req.LastSequence)
		if err != nil {
			if errors.Is(err, ErrEventHistoryGap) {
				_ = enc.Encode(wireMessage{Type: "resync_required", ID: req.ID, Error: ErrEventHistoryGap.Error()})
			} else {
				reply(nil, err)
			}
			return false
		}
		go func() {
			for e := range events {
				payload, _ := json.Marshal(e.Payload)
				_ = enc.Encode(wireMessage{Type: "event", Sequence: e.Sequence, OccurredAt: e.OccurredAt, Severity: e.Severity, Source: e.Source, Kind: e.Kind, Payload: payload})
			}
		}()
	default:
		reply(nil, fmt.Errorf("unsupported typed operation %q", req.Op))
	}
	return false
}

// maxCaptureBytes caps how large a capture hashedCapture will read into
// memory in one go, so a huge .wiglecsv can't OOM the Pi. 256 MiB was
// originally picked to match the release-push direction's cap; that
// direction now has its own, smaller maxPushBytes (see below), so this is
// just the capture-side limit on its own merits.
const maxCaptureBytes = 256 << 20

// maxPushBytes caps how large a pushed release binary the server will accept
// over agent_push. It is refused before any bytes are read (the declared
// size in the header, not the actual transfer, is what's checked). 64 MiB
// comfortably covers a Go agent binary (~15 MB) with headroom, while staying
// well short of 256 MiB, which is buffered wholly in RAM and then doubled
// again during staging — heavy for a Pi.
const maxPushBytes = 64 << 20

// hashedCapture reads a capture into memory so its digest can be sent in the
// header before the bytes. The caller has already refused anything over
// maxCaptureBytes before this is called; the alternative to buffering the
// whole file is reading it twice and risking a change between passes.
func hashedCapture(reader io.Reader, size int64) ([]byte, string, error) {
	payload, err := io.ReadAll(io.LimitReader(reader, size))
	if err != nil {
		return nil, "", fmt.Errorf("read capture: %w", err)
	}
	if int64(len(payload)) != size {
		return nil, "", fmt.Errorf("read capture: %w", ErrBlobShortRead)
	}
	sum := sha256.Sum256(payload)
	return payload, hex.EncodeToString(sum[:]), nil
}
func writeMessage(conn net.Conn, m wireMessage) { _ = json.NewEncoder(conn).Encode(m) }
func certificateID(conn net.Conn) string {
	tlsConn, ok := conn.(*tls.Conn)
	if !ok {
		return ""
	}
	state := tlsConn.ConnectionState()
	if len(state.PeerCertificates) == 0 {
		return ""
	}
	sum := sha256.Sum256(state.PeerCertificates[0].Raw)
	return hex.EncodeToString(sum[:])
}
func PinnedClientCA(pem []byte) (*x509.CertPool, error) {
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, errors.New("invalid client CA PEM")
	}
	return roots, nil
}

type wireMessage struct {
	Type         string          `json:"type"`
	Version      string          `json:"version,omitempty"`
	ID           string          `json:"id,omitempty"`
	Op           string          `json:"op,omitempty"`
	Confirm      bool            `json:"confirm,omitempty"`
	LastSequence uint64          `json:"last_sequence,omitempty"`
	OK           bool            `json:"ok,omitempty"`
	Error        string          `json:"error,omitempty"`
	Payload      json.RawMessage `json:"payload,omitempty"`
	Sequence     uint64          `json:"sequence,omitempty"`
	Severity     string          `json:"severity,omitempty"`
	Source       string          `json:"source,omitempty"`
	Kind         string          `json:"kind,omitempty"`
	OccurredAt   time.Time       `json:"occurred_at,omitempty"`
}
