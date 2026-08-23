package controlplane

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/captures"
	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/lifecycle"
	"github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/pki"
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
	if _, err := NewServer("127.0.0.1:7443", &tls.Config{}, p, fakeHandler{}); err == nil {
		t.Fatal("accepted non-fixed endpoint")
	}
	if _, err := NewServer(ListenAddress, &tls.Config{}, p, fakeHandler{}); err == nil {
		t.Fatal("accepted non-mTLS config")
	}
}

func TestDispatchReportsHistoryGapAsResyncRequired(t *testing.T) {
	var wire bytes.Buffer
	enc := &safeEncoder{enc: json.NewEncoder(&wire)}
	s := &Server{handler: gapHandler{}}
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
// requests on.
func newTestConnection(t *testing.T, handler Handler) (*testConnection, func()) {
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
	client, cleanup := newTestConnection(t, &fakeHandler{captureBody: body})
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
	client, cleanup := newTestConnection(t, &fakeHandler{})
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

type fakeHandler struct {
	captures    []captures.File
	captureBody string
}
type gapHandler struct{ fakeHandler }

func (fakeHandler) Status(context.Context) (Status, error) { return Status{}, nil }
func (fakeHandler) Provision(context.Context, json.RawMessage, bool) (lifecycle.Job, error) {
	return lifecycle.Job{}, nil
}
func (fakeHandler) Update(context.Context, json.RawMessage, bool) (lifecycle.Job, error) {
	return lifecycle.Job{}, nil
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
	if h.captureBody == "" {
		return nil, captures.File{}, errors.New("no such capture")
	}
	file := captures.File{Name: name, SizeBytes: int64(len(h.captureBody))}
	return io.NopCloser(strings.NewReader(h.captureBody)), file, nil
}
