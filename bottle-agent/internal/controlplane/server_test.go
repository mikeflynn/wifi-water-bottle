package controlplane

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/captures"
	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/lifecycle"
	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/pki"
	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/tunnel"
)

func TestPairingRequiresPhysicalWindowAndPersistsAllowlist(t *testing.T) {
	p := NewPairingStore()
	if err := p.Pair("laptop-cert"); err == nil {
		t.Fatal("pairing succeeded with physical window closed")
	}
	p.OpenPhysicalWindow()
	if err := p.Pair("laptop-cert"); err != nil {
		t.Fatal(err)
	}
	p.ClosePhysicalWindow()
	if !p.Allowed("laptop-cert") {
		t.Fatal("paired profile was not retained")
	}
	if err := p.Pair("another"); err == nil {
		t.Fatal("pairing remained open after physical window closed")
	}
}

func TestPersistentPairingStoreRetainsAllowlistMetadata(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pairings.json")
	p, err := NewPersistentPairingStore(path)
	if err != nil {
		t.Fatal(err)
	}
	p.OpenPhysicalWindow()
	if err := p.Pair("cert-fingerprint"); err != nil {
		t.Fatal(err)
	}
	loaded, err := NewPersistentPairingStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.Allowed("cert-fingerprint") {
		t.Fatal("persisted pairing was not loaded")
	}
}

func TestNewServerRejectsNonFixedAddressAndNonMTLSConfig(t *testing.T) {
	p := NewPairingStore()
	if _, err := NewServer("127.0.0.1:7443", &tls.Config{}, p, &fakeHandler{}); err == nil {
		t.Fatal("accepted non-fixed endpoint")
	}
	if _, err := NewServer(ListenAddress, &tls.Config{}, p, &fakeHandler{}); err == nil {
		t.Fatal("accepted non-mTLS config")
	}
}

func TestDispatchReportsHistoryGapAsResyncRequired(t *testing.T) {
	var wire bytes.Buffer
	enc := &safeEncoder{enc: json.NewEncoder(&wire)}
	s := &Server{handler: &gapHandler{}}
	if s.dispatch(context.Background(), enc, wireMessage{Type: "request", Op: "events_subscribe", LastSequence: 1}) {
		t.Fatal("event subscription unexpectedly switched protocols")
	}
	var message wireMessage
	if err := json.NewDecoder(&wire).Decode(&message); err != nil {
		t.Fatal(err)
	}
	if message.Type != "resync_required" || message.Error != ErrEventHistoryGap.Error() {
		t.Fatalf("unexpected resync message: %+v", message)
	}
}

// testConnection is a real TLS 1.3 mTLS connection to a Server under test,
// past the hello/hello_ack handshake and ready for typed requests.
type testConnection struct {
	conn net.Conn
	enc  *json.Encoder
	dec  *json.Decoder
}

// newTestConnection starts a Server backed by handler on a real TCP
// listener, generates a private CA plus paired server/client certificates
// with the pki package (the same one bottle-agent's own setup step uses),
// dials in with the client certificate, and performs the hello/hello_ack
// exchange so the returned connection is ready for the test to send typed
// requests on. relay may be nil; when set, it is wired in as the Kismet
// tunnel before the listener starts accepting.
func newTestConnection(t *testing.T, handler Handler, relay *tunnel.Server) (*testConnection, func()) {
	t.Helper()

	ca, err := pki.NewCA("test-ca", time.Hour)
	if err != nil {
		t.Fatalf("NewCA() error = %v", err)
	}
	serverCertPEM, serverKeyPEM, err := ca.IssueServerCert("bottle-agent", []net.IP{net.ParseIP("127.0.0.1")}, time.Hour)
	if err != nil {
		t.Fatalf("IssueServerCert() error = %v", err)
	}
	serverCert, err := tls.X509KeyPair(serverCertPEM, serverKeyPEM)
	if err != nil {
		t.Fatalf("X509KeyPair(server) error = %v", err)
	}
	clientCertPEM, clientKeyPEM, err := ca.IssueClientCert("laptop", time.Hour)
	if err != nil {
		t.Fatalf("IssueClientCert() error = %v", err)
	}
	clientCert, err := tls.X509KeyPair(clientCertPEM, clientKeyPEM)
	if err != nil {
		t.Fatalf("X509KeyPair(client) error = %v", err)
	}
	caCertPEM, _, err := ca.EncodePEM()
	if err != nil {
		t.Fatalf("EncodePEM() error = %v", err)
	}
	clientCAs, err := PinnedClientCA(caCertPEM)
	if err != nil {
		t.Fatalf("PinnedClientCA() error = %v", err)
	}

	pairings := NewPairingStore()
	fingerprint, err := pki.Fingerprint(clientCertPEM)
	if err != nil {
		t.Fatalf("Fingerprint() error = %v", err)
	}
	pairings.OpenPhysicalWindow()
	if err := pairings.Pair(fingerprint); err != nil {
		t.Fatalf("Pair() error = %v", err)
	}
	pairings.ClosePhysicalWindow()

	serverTLSConfig := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{serverCert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    clientCAs,
	}
	s, err := NewServer(ListenAddress, serverTLSConfig, pairings, handler)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	if relay != nil {
		s.SetKismetTunnel(relay)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", serverTLSConfig)
	if err != nil {
		t.Fatalf("tls.Listen() error = %v", err)
	}
	s.ServeListener(ln)

	rootCAs, err := PinnedClientCA(caCertPEM)
	if err != nil {
		t.Fatalf("PinnedClientCA() error = %v", err)
	}
	clientTLSConfig := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{clientCert},
		RootCAs:      rootCAs,
	}
	conn, err := tls.Dial("tcp", ln.Addr().String(), clientTLSConfig)
	if err != nil {
		_ = ln.Close()
		t.Fatalf("tls.Dial() error = %v", err)
	}

	enc := json.NewEncoder(conn)
	dec := json.NewDecoder(conn)
	if err := enc.Encode(wireMessage{Type: "hello", Version: protocolVersion}); err != nil {
		t.Fatalf("encode hello: %v", err)
	}
	var ack wireMessage
	if err := dec.Decode(&ack); err != nil {
		t.Fatalf("decode hello_ack: %v", err)
	}
	if ack.Type != "hello_ack" || !ack.OK {
		t.Fatalf("hello_ack = %#v", ack)
	}

	cleanup := func() {
		_ = conn.Close()
		_ = s.Close()
	}
	return &testConnection{conn: conn, enc: enc, dec: dec}, cleanup
}

func TestCaptureFetchStreamsBytesAfterTheHeader(t *testing.T) {
	body := "BSSID,SSID\nde:ad:be:ef:00:01,example\n"
	client, cleanup := newTestConnection(t, &fakeHandler{captureBody: body}, nil)
	defer cleanup()

	if err := client.enc.Encode(wireMessage{Type: "request", Version: protocolVersion, ID: "fetch-1",
		Op: "capture_fetch", Payload: json.RawMessage(`{"name":"Kismet-1.wiglecsv"}`)}); err != nil {
		t.Fatal(err)
	}

	var response wireMessage
	if err := client.dec.Decode(&response); err != nil {
		t.Fatalf("decode header: %v", err)
	}
	if !response.OK {
		t.Fatalf("response = %#v", response)
	}
	var header BlobHeader
	if err := json.Unmarshal(response.Payload, &header); err != nil {
		t.Fatal(err)
	}
	if header.SizeBytes != int64(len(body)) {
		t.Fatalf("SizeBytes = %d, want %d", header.SizeBytes, len(body))
	}

	// The JSON decoder buffers ahead, so bytes of the blob may already be
	// sitting in it. Reading only from the connection would lose them.
	var got bytes.Buffer
	stream := io.MultiReader(client.dec.Buffered(), client.conn)
	if err := ReceiveBlob(stream, header.SizeBytes, header.SHA256, &got); err != nil {
		t.Fatalf("ReceiveBlob() error = %v", err)
	}
	if got.String() != body {
		t.Errorf("body = %q, want %q", got.String(), body)
	}
}

func TestCaptureFetchRejectsAnUnknownName(t *testing.T) {
	client, cleanup := newTestConnection(t, &fakeHandler{}, nil)
	defer cleanup()

	if err := client.enc.Encode(wireMessage{Type: "request", Version: protocolVersion, ID: "fetch-2",
		Op: "capture_fetch", Payload: json.RawMessage(`{"name":"nope.wiglecsv"}`)}); err != nil {
		t.Fatal(err)
	}

	var response wireMessage
	if err := client.dec.Decode(&response); err != nil {
		t.Fatal(err)
	}
	if response.OK {
		t.Error("expected an error response for an unknown capture")
	}
}

// TestTunnelForwardsBrowserBytesToKismetUnaltered drives the real "tunnel"
// wire op against a loopback Kismet fixture, in both directions.
//
// Read side (browser -> Kismet): the Pi's server decodes the tunnel-select
// request with a json.Decoder that pulls whatever is available on the
// socket into its own internal buffer in one read; if the client's
// tunnel-select request and the browser's first bytes land in that same
// read — which TCP is free to do, request and browser bytes both come from
// the same client connection, and nothing in the wire format forbids it —
// an ordinary trailing newline after the request is indistinguishable from
// data and gets silently absorbed along with however many browser bytes
// rode in with it, never reaching the raw stream the server later hands to
// the Kismet relay. Framing must be unambiguous independent of timing, so
// the request is written raw, with no trailing newline, exactly as
// bottle-tui/internal/tunnel/mtls.go now does for the same reason. Forced
// deterministically here by writing the request and the browser's bytes in
// a single Write call.
//
// Write side (Kismet -> browser): the ack the Pi writes for the tunnel op
// is the last framed message before the raw handoff too. If it carries
// json.Encoder's ordinary trailing newline, that byte is indistinguishable
// from the first byte of whatever Kismet sends back, and a client that
// composes io.MultiReader(dec.Buffered(), conn) — the correct way to read
// past a decoded response, per the capture_fetch test — would see it
// prepended to Kismet's bytes. This pins that the ack is written with
// encodeNoNewline, not Encode. The Kismet fixture's first byte is
// deliberately "\n" so an off-by-one can't hide behind a coincidence.
func TestTunnelForwardsBrowserBytesToKismetUnaltered(t *testing.T) {
	kismetLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer kismetLn.Close()

	browserRequest := []byte("\nGET / HTTP/1.1\r\nHost: kismet\r\n\r\n")
	kismetResponse := []byte("\nHTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
	received := make(chan []byte, 1)
	go func() {
		conn, err := kismetLn.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		buf := make([]byte, len(browserRequest))
		if _, err := io.ReadFull(conn, buf); err != nil {
			return
		}
		received <- buf
		_, _ = conn.Write(kismetResponse)
	}()

	relay, err := tunnel.NewServer(kismetLn.Addr().String(), net.Dial)
	if err != nil {
		t.Fatal(err)
	}

	client, cleanup := newTestConnection(t, &fakeHandler{}, relay)
	defer cleanup()

	requestBytes, err := json.Marshal(wireMessage{Type: "request", Version: protocolVersion, ID: "tunnel-1", Op: "tunnel"})
	if err != nil {
		t.Fatal(err)
	}
	// Written in one Write call together with the browser's bytes, so the
	// server's single refill read is guaranteed to see both at once — the
	// same coalescing TCP is free to do on its own, made deterministic.
	wire := append(append([]byte{}, requestBytes...), browserRequest...)
	if _, err := client.conn.Write(wire); err != nil {
		t.Fatal(err)
	}

	var ack wireMessage
	if err := client.dec.Decode(&ack); err != nil {
		t.Fatalf("decode tunnel ack: %v", err)
	}
	if !ack.OK {
		t.Fatalf("ack = %#v", ack)
	}

	select {
	case got := <-received:
		if !bytes.Equal(got, browserRequest) {
			t.Fatalf("kismet received %q, want %q", got, browserRequest)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for kismet to receive the browser's bytes")
	}

	// Whatever the json.Decoder buffered ahead while decoding the ack must
	// be recovered, exactly as the capture_fetch test does for the blob.
	got := make([]byte, len(kismetResponse))
	stream := io.MultiReader(client.dec.Buffered(), client.conn)
	if _, err := io.ReadFull(stream, got); err != nil {
		t.Fatalf("read Kismet's relayed bytes: %v", err)
	}
	if !bytes.Equal(got, kismetResponse) {
		t.Fatalf("relayed bytes = %q, want %q", got, kismetResponse)
	}
}

// TestCaptureFetchIsNotCorruptedByAConcurrentEventSubscription pins down that
// the capture_fetch blob write is serialised against events_subscribe's
// goroutine on the same connection. events_subscribe hands its own goroutine
// a reference to the shared safeEncoder and streams event frames through it
// for as long as the connection lives; capture_fetch runs on the connection's
// main read-loop goroutine. If the blob write does not hold the same lock the
// event goroutine's Encode calls use, an event frame written by io.Copy's
// internal chunking (SendBlob calls conn.Write in ~32 KiB pieces for a large
// blob) can land in the middle of the capture bytes, corrupting it — the
// SHA-256 the header declared would then no longer match what arrives.
func TestCaptureFetchIsNotCorruptedByAConcurrentEventSubscription(t *testing.T) {
	// Bigger than io.Copy's internal 32 KiB buffer, so SendBlob is forced to
	// make several conn.Write calls rather than one — the fixed code holds a
	// single lock across all of them, but a broken implementation gives the
	// event goroutine a window to interleave between two of those writes.
	body := strings.Repeat("wardrive-observation-row\n", 6000) // ~150 KB
	handler := &eventingHandler{fakeHandler: fakeHandler{captureBody: body}, eventCount: 2000, started: make(chan struct{})}
	client, cleanup := newTestConnection(t, handler, nil)
	defer cleanup()

	if err := client.enc.Encode(wireMessage{Type: "request", Version: protocolVersion, ID: "events-1", Op: "events_subscribe"}); err != nil {
		t.Fatal(err)
	}
	// Give the subscription goroutine a head start so events are already in
	// flight by the time the capture_fetch request below is decoded.
	<-handler.started

	if err := client.enc.Encode(wireMessage{Type: "request", Version: protocolVersion, ID: "fetch-1",
		Op: "capture_fetch", Payload: json.RawMessage(`{"name":"Kismet-1.wiglecsv"}`)}); err != nil {
		t.Fatal(err)
	}

	// Frames arriving on the wire are a mix of "event" messages and the one
	// "response" (blob header) message; skip events until the header shows up.
	var header BlobHeader
	for {
		var m wireMessage
		if err := client.dec.Decode(&m); err != nil {
			t.Fatalf("decode frame: %v", err)
		}
		if m.Type == "event" {
			continue
		}
		if m.Type != "response" || m.ID != "fetch-1" || !m.OK {
			t.Fatalf("unexpected frame while waiting for capture header: %+v", m)
		}
		if err := json.Unmarshal(m.Payload, &header); err != nil {
			t.Fatalf("decode header: %v", err)
		}
		break
	}

	var got bytes.Buffer
	stream := io.MultiReader(client.dec.Buffered(), client.conn)
	if err := ReceiveBlob(stream, header.SizeBytes, header.SHA256, &got); err != nil {
		t.Fatalf("ReceiveBlob() error = %v (capture bytes were corrupted by the concurrent event stream)", err)
	}
	if got.String() != body {
		t.Fatalf("capture bytes were altered by the concurrent event stream (got %d bytes, want %d)", got.Len(), len(body))
	}
}

// eventingHandler streams a burst of events continuously while a
// capture_fetch is expected to run concurrently on the same connection.
type eventingHandler struct {
	fakeHandler
	eventCount int
	started    chan struct{}
}

func (h *eventingHandler) Events(ctx context.Context, _ uint64) (<-chan Event, error) {
	out := make(chan Event, 1)
	go func() {
		defer close(out)
		for i := 0; i < h.eventCount; i++ {
			select {
			case out <- Event{Sequence: uint64(i), Kind: "wifi_seen", Source: "kismet"}:
				if i == 0 {
					close(h.started)
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, nil
}

type fakeHandler struct {
	captures            []captures.File
	captureBody         string
	captureSizeOverride int64
	openErr             error
	pushedVersion       string
	pushedPayload       []byte
}
type gapHandler struct{ fakeHandler }

func (fakeHandler) Status(context.Context) (Status, error) { return Status{}, nil }
func (fakeHandler) Provision(context.Context, json.RawMessage, bool) (lifecycle.Job, error) {
	return lifecycle.Job{}, nil
}
func (fakeHandler) Update(context.Context, json.RawMessage, bool) (lifecycle.Job, error) {
	return lifecycle.Job{}, nil
}
func (h *fakeHandler) PushRelease(_ context.Context, version, _ string, payload []byte) (lifecycle.Job, error) {
	h.pushedVersion, h.pushedPayload = version, payload
	return lifecycle.Job{ID: "update-" + version, State: lifecycle.Running, Phase: "activating"}, nil
}
func (fakeHandler) Survey(context.Context, bool, bool) error { return nil }
func (fakeHandler) Events(context.Context, uint64) (<-chan Event, error) {
	return make(chan Event), nil
}
func (gapHandler) Events(context.Context, uint64) (<-chan Event, error) {
	return nil, ErrEventHistoryGap
}
func (h fakeHandler) Captures(context.Context) ([]captures.File, error) { return h.captures, nil }
func (h fakeHandler) CaptureOpen(_ context.Context, name string) (io.ReadCloser, captures.File, error) {
	if h.openErr != nil {
		return nil, captures.File{}, h.openErr
	}
	if h.captureBody == "" {
		return nil, captures.File{}, errors.New("no such capture")
	}
	size := h.captureSizeOverride
	if size == 0 {
		size = int64(len(h.captureBody))
	}
	file := captures.File{Name: name, SizeBytes: size}
	return io.NopCloser(strings.NewReader(h.captureBody)), file, nil
}

// TestCaptureFetchRefusesACaptureOverTheSizeCap pins down that hashedCapture's
// size cap is checked (and refused with a clear error) before any bytes are
// read, using a handler that reports a declared size over maxCaptureBytes
// while backing it with a tiny actual body — if the server read the body
// before checking the cap, this would pass despite the guard being absent,
// since there would be nothing large to OOM on in a test.
func TestCaptureFetchRefusesACaptureOverTheSizeCap(t *testing.T) {
	client, cleanup := newTestConnection(t, &fakeHandler{captureBody: "small", captureSizeOverride: maxCaptureBytes + 1}, nil)
	defer cleanup()

	if err := client.enc.Encode(wireMessage{Type: "request", Version: protocolVersion, ID: "fetch-big",
		Op: "capture_fetch", Payload: json.RawMessage(`{"name":"huge.wiglecsv"}`)}); err != nil {
		t.Fatal(err)
	}
	var response wireMessage
	if err := client.dec.Decode(&response); err != nil {
		t.Fatal(err)
	}
	if response.OK {
		t.Fatal("expected an error response for an oversized capture")
	}
	if response.Error == "" {
		t.Fatal("expected a non-empty refusal message")
	}
}

// TestCaptureFetchScrubsTheServerSidePathFromOpenErrors pins down that a
// CaptureOpen error is not forwarded to the client verbatim: os.OpenFile and
// filepath.EvalSymlinks both produce *fs.PathError values that embed the
// resolved server-side path, and that path must never reach the wire. The
// response should name only what the client itself supplied.
func TestCaptureFetchScrubsTheServerSidePathFromOpenErrors(t *testing.T) {
	const serverPath = "/var/lib/bottle-agent/captures/Kismet-1.wiglecsv"
	client, cleanup := newTestConnection(t, &fakeHandler{openErr: fmt.Errorf("resolve capture %q: %w", "Kismet-1.wiglecsv",
		&fs.PathError{Op: "open", Path: serverPath, Err: errors.New("no such file or directory")})}, nil)
	defer cleanup()

	if err := client.enc.Encode(wireMessage{Type: "request", Version: protocolVersion, ID: "fetch-scrub",
		Op: "capture_fetch", Payload: json.RawMessage(`{"name":"Kismet-1.wiglecsv"}`)}); err != nil {
		t.Fatal(err)
	}
	var response wireMessage
	if err := client.dec.Decode(&response); err != nil {
		t.Fatal(err)
	}
	if response.OK {
		t.Fatal("expected an error response")
	}
	if strings.Contains(response.Error, serverPath) || strings.Contains(response.Error, "/var/lib") {
		t.Fatalf("server-side path leaked into client-facing error: %q", response.Error)
	}
	if !strings.Contains(response.Error, "Kismet-1.wiglecsv") {
		t.Fatalf("expected the client-supplied name in the error, got %q", response.Error)
	}
}

// TestAgentPushRejectsAnOversizedDeclaration pins that a declared size over
// maxPushBytes is refused before any bytes are read off the connection —
// there is no payload attached to this request at all, so a bug that read
// before checking would hang or error rather than reply cleanly.
func TestAgentPushRejectsAnOversizedDeclaration(t *testing.T) {
	client, cleanup := newTestConnection(t, &fakeHandler{}, nil)
	defer cleanup()

	payload, _ := json.Marshal(map[string]any{"version": "v2", "size_bytes": maxPushBytes + 1, "sha256": strings.Repeat("a", 64)})
	if err := client.enc.Encode(wireMessage{Type: "request", Version: protocolVersion, ID: "push-1",
		Op: "agent_push", Confirm: true, Payload: payload}); err != nil {
		t.Fatal(err)
	}

	var response wireMessage
	if err := client.dec.Decode(&response); err != nil {
		t.Fatal(err)
	}
	if response.OK {
		t.Error("expected an oversized push to be refused before any bytes are read")
	}
}

func TestAgentPushRequiresConfirmation(t *testing.T) {
	client, cleanup := newTestConnection(t, &fakeHandler{}, nil)
	defer cleanup()

	payload, _ := json.Marshal(map[string]any{"version": "v2", "size_bytes": 4, "sha256": strings.Repeat("a", 64)})
	if err := client.enc.Encode(wireMessage{Type: "request", Version: protocolVersion, ID: "push-2",
		Op: "agent_push", Confirm: false, Payload: payload}); err != nil {
		t.Fatal(err)
	}

	var response wireMessage
	if err := client.dec.Decode(&response); err != nil {
		t.Fatal(err)
	}
	if response.OK {
		t.Error("expected an unconfirmed push to be refused")
	}
}

// agentPushRequest writes an agent_push request the same way a real client
// must: json.Marshal followed by a raw Write, with no trailing newline. The
// protocol does not require the client to wait for the ack before writing
// the binary (see TestAgentPushToleratesAPipelinedPayloadStartingWith0x0A),
// so nothing about the request framing may leave a stray delimiter byte
// sitting in front of whatever the client writes next.
func agentPushRequest(t *testing.T, conn net.Conn, id, version string, sizeBytes int, sha256Hex string, confirm bool) {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{"version": version, "size_bytes": sizeBytes, "sha256": sha256Hex})
	req, err := json.Marshal(wireMessage{Type: "request", Version: protocolVersion, ID: id,
		Op: "agent_push", Confirm: confirm, Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write(req); err != nil {
		t.Fatal(err)
	}
}

// TestAgentPushStreamsThePayloadToTheHandler pins the full happy path: the
// ack before the raw handoff must carry no trailing newline (or the first
// byte of the binary would be swallowed as if it were JSON whitespace — see
// the tunnel op's own test for why that matters), and the decoder's buffered
// bytes must be recovered via io.MultiReader before reading the rest of the
// binary off the connection, exactly like capture_fetch's receive side. The
// request itself is also written with no trailing newline (see
// agentPushRequest) since the protocol never guarantees the client waits for
// the ack before writing its payload.
func TestAgentPushStreamsThePayloadToTheHandler(t *testing.T) {
	binary := []byte("agent binary bytes")
	handler := &fakeHandler{}
	client, cleanup := newTestConnection(t, handler, nil)
	defer cleanup()

	agentPushRequest(t, client.conn, "push-3", "v2", len(binary), digestOf(binary), true)
	var ack wireMessage
	if err := client.dec.Decode(&ack); err != nil || !ack.OK {
		t.Fatalf("ack = %#v, err = %v", ack, err)
	}
	if _, err := client.conn.Write(binary); err != nil {
		t.Fatal(err)
	}

	var final wireMessage
	if err := client.dec.Decode(&final); err != nil {
		t.Fatalf("decode final response: %v", err)
	}
	if !final.OK {
		t.Fatalf("final = %#v", final)
	}
	if string(handler.pushedPayload) != string(binary) || handler.pushedVersion != "v2" {
		t.Errorf("handler received %q for version %q", handler.pushedPayload, handler.pushedVersion)
	}
}

// TestAgentPushToleratesAPipelinedPayloadStartingWith0x0A is the reviewer's
// regression case for the critical bug in the first version of this op: the
// request (written with no trailing newline, matching the tunnel op's own
// client) is followed immediately, in the same Write call, by a payload
// whose first byte is 0x0A — indistinguishable from JSON whitespace to
// anything that trims leading whitespace off the raw stream. A correct
// implementation must never do that: dec.Buffered() plus the connection are
// simply concatenated, with no trimming, exactly like the tunnel handoff
// (server.go's "tunnel" case) does. Getting this wrong doesn't just corrupt
// the transfer — ReceiveBlob then blocks forever on a byte that was already
// consumed and discarded, hanging the connection and its goroutine with no
// read deadline to save it; a client that never gets a response is the
// signal this test would catch either way.
func TestAgentPushToleratesAPipelinedPayloadStartingWith0x0A(t *testing.T) {
	binary := []byte{0x0A, 'r', 'e', 's', 't', ' ', 'o', 'f', ' ', 'b', 'i', 'n', 'a', 'r', 'y'}
	handler := &fakeHandler{}
	client, cleanup := newTestConnection(t, handler, nil)
	defer cleanup()

	payload, _ := json.Marshal(map[string]any{"version": "v3", "size_bytes": len(binary), "sha256": digestOf(binary)})
	req, err := json.Marshal(wireMessage{Type: "request", Version: protocolVersion, ID: "push-4",
		Op: "agent_push", Confirm: true, Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	// One Write call for request-then-payload: exactly what proves the
	// pipelined case, since separate Write calls could still (by luck of
	// TCP segmentation) land in separate reads on the server side.
	if _, err := client.conn.Write(append(req, binary...)); err != nil {
		t.Fatal(err)
	}

	var ack wireMessage
	if err := client.dec.Decode(&ack); err != nil || !ack.OK {
		t.Fatalf("ack = %#v, err = %v", ack, err)
	}
	var final wireMessage
	if err := client.dec.Decode(&final); err != nil {
		t.Fatalf("decode final response: %v", err)
	}
	if !final.OK {
		t.Fatalf("final = %#v (expected the 0x0A-leading payload to survive intact)", final)
	}
	if string(handler.pushedPayload) != string(binary) {
		t.Errorf("handler received %q, want %q (leading 0x0A byte must not be trimmed)", handler.pushedPayload, binary)
	}
}
