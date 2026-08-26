package controlplane

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/mikeflynn/wifi-water-bottle/bottle-tui/internal/provisioncontrol"
)

func TestNewClientRequiresPinnedCredentialsAndFixedPiAddress(t *testing.T) {
	credentials := Credentials{CAPEM: []byte("not pem"), CertificatePEM: []byte("not pem"), PrivateKeyPEM: []byte("not pem"), ClientID: "laptop"}
	if _, err := NewClient("127.0.0.1:7443", credentials); err == nil {
		t.Fatal("accepted arbitrary control-plane address")
	}
	if _, err := NewClient(PiAddress, credentials); err == nil {
		t.Fatal("accepted malformed pinned CA")
	}
}

// selfSignedCert issues a minimal self-signed TLS certificate/key pair for a
// test fixture, mirroring the helper in internal/tunnel's mtls_test.go. It is
// duplicated here (rather than shared) because test helpers are unexported
// and this is a different package.
func selfSignedCert(t *testing.T, ips []net.IP, extUsage x509.ExtKeyUsage) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey() error = %v", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		t.Fatalf("randomSerial() error = %v", err)
	}
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "fixture"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{extUsage},
		BasicConstraintsValid: true,
		IsCA:                  true,
		IPAddresses:           ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("CreateCertificate() error = %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("ParseCertificate() error = %v", err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: cert}
}

func certPool(cert tls.Certificate) *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(cert.Leaf)
	return pool
}

// fakePi is a real TLS 1.3 mTLS listener standing in for the Pi-side agent.
// It performs the hello/hello_ack handshake automatically, decodes exactly
// one request, and hands it to the supplied handler, which is responsible
// for writing the response (and, for blob ops, the raw bytes that follow).
type fakePi struct {
	ln     net.Listener
	client *Client
}

func (s *fakePi) Close() { _ = s.ln.Close() }

func startFakePi(t *testing.T, handle func(req wireMessage, enc *json.Encoder, conn net.Conn)) *fakePi {
	t.Helper()
	serverCert := selfSignedCert(t, []net.IP{net.ParseIP("127.0.0.1")}, x509.ExtKeyUsageServerAuth)
	clientCert := selfSignedCert(t, nil, x509.ExtKeyUsageClientAuth)

	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{serverCert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    certPool(clientCert),
	})
	if err != nil {
		t.Fatalf("tls.Listen() error = %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				tlsConn := conn.(*tls.Conn)
				if err := tlsConn.Handshake(); err != nil {
					return
				}
				dec := json.NewDecoder(tlsConn)
				enc := json.NewEncoder(tlsConn)

				var hello wireMessage
				if err := dec.Decode(&hello); err != nil {
					return
				}
				if err := enc.Encode(wireMessage{Type: "hello_ack", OK: true}); err != nil {
					return
				}

				var req wireMessage
				if err := dec.Decode(&req); err != nil {
					return
				}
				handle(req, enc, tlsConn)
			}(conn)
		}
	}()

	rootCAs := certPool(serverCert)
	tlsConfig := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{clientCert},
		RootCAs:      rootCAs,
		ServerName:   "127.0.0.1",
	}
	client := &Client{address: ln.Addr().String(), clientID: "laptop", tlsConfig: tlsConfig}

	return &fakePi{ln: ln, client: client}
}

// writeBlobResponse writes the response that precedes raw blob bytes without
// a trailing newline. json.Encoder.Encode always appends '\n' after the
// value it writes; if that were used here, the stray '\n' would sit ahead of
// the blob content in the decoder's buffered bytes and blobReader() would
// hand it to ReceiveBlob as if it were the first byte of the file, shifting
// every capture by one byte. Matching what the real agent does (Marshal then
// Write, no Encode) keeps the header and the blob bytes back to back on the
// wire with nothing in between.
func writeBlobResponse(conn net.Conn, msg wireMessage) error {
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	_, err = conn.Write(b)
	return err
}

func TestClientCapturesDecodesTheListing(t *testing.T) {
	srv := startFakePi(t, func(req wireMessage, enc *json.Encoder, conn net.Conn) {
		if req.Op != "capture_list" {
			return
		}
		payload, _ := json.Marshal([]Capture{{Name: "Kismet-1.wiglecsv", SizeBytes: 12}})
		_ = enc.Encode(wireMessage{Type: "response", ID: req.ID, OK: true, Payload: payload})
	})
	defer srv.Close()

	list, err := srv.client.Captures(context.Background())
	if err != nil {
		t.Fatalf("Captures() error = %v", err)
	}
	if len(list) != 1 || list[0].Name != "Kismet-1.wiglecsv" {
		t.Fatalf("Captures() = %#v", list)
	}
}

func TestFetchCaptureVerifiesTheDigest(t *testing.T) {
	body := "rows\n"
	srv := startFakePi(t, func(req wireMessage, enc *json.Encoder, conn net.Conn) {
		if req.Op != "capture_fetch" {
			return
		}
		header, _ := json.Marshal(BlobHeader{Name: "Kismet-1.wiglecsv", SizeBytes: int64(len(body)), SHA256: digestOf([]byte(body))})
		_ = writeBlobResponse(conn, wireMessage{Type: "response", ID: req.ID, OK: true, Payload: header})
		_, _ = conn.Write([]byte(body))
	})
	defer srv.Close()

	var got bytes.Buffer
	if _, err := srv.client.FetchCapture(context.Background(), "Kismet-1.wiglecsv", &got); err != nil {
		t.Fatalf("FetchCapture() error = %v", err)
	}
	if got.String() != body {
		t.Errorf("body = %q, want %q", got.String(), body)
	}
}

func TestFetchCaptureRejectsATamperedStream(t *testing.T) {
	srv := startFakePi(t, func(req wireMessage, enc *json.Encoder, conn net.Conn) {
		if req.Op != "capture_fetch" {
			return
		}
		header, _ := json.Marshal(BlobHeader{Name: "x.wiglecsv", SizeBytes: 5, SHA256: digestOf([]byte("clean"))})
		_ = writeBlobResponse(conn, wireMessage{Type: "response", ID: req.ID, OK: true, Payload: header})
		_, _ = conn.Write([]byte("dirty"))
	})
	defer srv.Close()

	var got bytes.Buffer
	if _, err := srv.client.FetchCapture(context.Background(), "x.wiglecsv", &got); !errors.Is(err, ErrBlobDigestMismatch) {
		t.Fatalf("FetchCapture() error = %v, want ErrBlobDigestMismatch", err)
	}
}

// TestFetchCaptureDoesNotBlockConcurrentStatus pins down that FetchCapture
// does not hold c.mu for the lifetime of the transfer. The fake Pi sends the
// capture_fetch header and then withholds the blob bytes until the test
// closes unblock, so FetchCapture is provably still in flight (blocked
// inside ReceiveBlob's read) for as long as unblock is closed. If the lock
// were reinstated, a concurrent Status call would queue behind that block
// and the select below would hit its timeout branch instead of completing.
func TestFetchCaptureDoesNotBlockConcurrentStatus(t *testing.T) {
	const body = "hello"
	unblock := make(chan struct{})
	headerSent := make(chan struct{})
	srv := startFakePi(t, func(req wireMessage, enc *json.Encoder, conn net.Conn) {
		switch req.Op {
		case "capture_fetch":
			header, _ := json.Marshal(BlobHeader{Name: "x.wiglecsv", SizeBytes: int64(len(body)), SHA256: digestOf([]byte(body))})
			_ = writeBlobResponse(conn, wireMessage{Type: "response", ID: req.ID, OK: true, Payload: header})
			close(headerSent)
			<-unblock
			_, _ = conn.Write([]byte(body))
		case "status":
			payload, _ := json.Marshal(Status{Ready: true})
			_ = enc.Encode(wireMessage{Type: "response", ID: req.ID, OK: true, Payload: payload})
		}
	})
	defer srv.Close()

	fetchDone := make(chan error, 1)
	go func() {
		var got bytes.Buffer
		_, err := srv.client.FetchCapture(context.Background(), "x.wiglecsv", &got)
		fetchDone <- err
	}()

	// Wait for proof the fetch is mid-transfer (header sent, blob bytes
	// withheld) rather than racing a sleep against it.
	select {
	case <-headerSent:
	case <-time.After(5 * time.Second):
		t.Fatal("fake Pi never received the capture_fetch request")
	}

	statusDone := make(chan error, 1)
	go func() {
		_, err := srv.client.Status(context.Background())
		statusDone <- err
	}()

	select {
	case err := <-statusDone:
		if err != nil {
			t.Fatalf("Status() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Status() blocked behind an in-flight FetchCapture")
	}

	close(unblock)
	if err := <-fetchDone; err != nil {
		t.Fatalf("FetchCapture() error = %v", err)
	}
}

// TestFetchCaptureHandlesAHeaderAndLargeBlobWrittenInOneWrite pins down that
// open() does not strand bytes inside a bufio.Reader that only the JSON
// decoder holds a reference to. A fake Pi that writes the no-trailing-newline
// header and a body far bigger than bufio's default 4 KiB buffer in a single
// conn.Write forces most of the blob to land inside whatever buffer the
// decoder reads through — exactly the scenario the real Pi normally avoids by
// writing the header and the blob as two separate Writes, which is why this
// bug was otherwise invisible to every other test in this file.
func TestFetchCaptureHandlesAHeaderAndLargeBlobWrittenInOneWrite(t *testing.T) {
	body := bytes.Repeat([]byte("capture-bytes-"), 2000) // far more than 4 KiB
	srv := startFakePi(t, func(req wireMessage, enc *json.Encoder, conn net.Conn) {
		if req.Op != "capture_fetch" {
			return
		}
		header, err := json.Marshal(wireMessage{
			Type: "response", ID: req.ID, OK: true,
			Payload: mustMarshal(t, BlobHeader{Name: "big.wiglecsv", SizeBytes: int64(len(body)), SHA256: digestOf(body)}),
		})
		if err != nil {
			t.Errorf("marshal header: %v", err)
			return
		}
		// One single Write carrying the header immediately followed by the
		// full blob body, so the header and the blob cannot land in separate
		// reads no matter how the receiver buffers.
		combined := append(header, body...)
		if _, err := conn.Write(combined); err != nil {
			t.Errorf("write combined header+blob: %v", err)
		}
	})
	defer srv.Close()

	var got bytes.Buffer
	if _, err := srv.client.FetchCapture(context.Background(), "big.wiglecsv", &got); err != nil {
		t.Fatalf("FetchCapture() error = %v", err)
	}
	if !bytes.Equal(got.Bytes(), body) {
		t.Fatalf("got %d bytes, want %d bytes matching body", got.Len(), len(body))
	}
}

func TestPushReleaseSendsHeaderThenBytes(t *testing.T) {
	binary := []byte("agent binary")
	var received []byte
	srv := startFakePi(t, func(req wireMessage, enc *json.Encoder, conn net.Conn) {
		if req.Op != "agent_push" {
			return
		}
		var header BlobHeader
		_ = json.Unmarshal(req.Payload, &header)
		_ = enc.Encode(wireMessage{Type: "response", ID: req.ID, OK: true})
		buf := make([]byte, header.SizeBytes)
		_, _ = io.ReadFull(conn, buf)
		received = buf
		body, _ := json.Marshal(provisioncontrol.Job{ID: req.ID, State: "running"})
		_ = enc.Encode(wireMessage{Type: "response", ID: req.ID, OK: true, Payload: body})
	})
	defer srv.Close()

	if _, err := srv.client.PushRelease(context.Background(), "v2", binary); err != nil {
		t.Fatalf("PushRelease() error = %v", err)
	}
	if string(received) != string(binary) {
		t.Errorf("Pi received %q, want %q", received, binary)
	}
}

func TestAwaitRestartReturnsOnceTheVersionMatches(t *testing.T) {
	var calls int
	srv := startFakePi(t, func(req wireMessage, enc *json.Encoder, conn net.Conn) {
		if req.Op != "status" {
			return
		}
		calls++
		version := "v1"
		if calls > 1 {
			version = "v2"
		}
		body, _ := json.Marshal(Status{Ready: true, Version: version, ActiveRelease: version})
		_ = enc.Encode(wireMessage{Type: "response", ID: req.ID, OK: true, Payload: body})
	})
	defer srv.Close()

	status, err := srv.client.AwaitRestart(context.Background(), "v2", "v1", nil, 10*time.Millisecond, 2*time.Second)
	if err != nil {
		t.Fatalf("AwaitRestart() error = %v", err)
	}
	if status.Version != "v2" {
		t.Errorf("status = %#v", status)
	}
}

// TestAwaitRestartReturnsPromptlyOnARollback pins the one case the whole
// update feature exists to report: the Pi comes back on the PREVIOUS
// release (not want) because the pushed release failed its health check
// and was rolled back. ActiveRelease alone would never match want here —
// the agent deliberately did not activate it — so AwaitRestart must also
// recognize a terminal LastUpdate that names want as a conclusive verdict,
// and return promptly rather than waiting out the full timeout only to
// report a generic "did not come back" error that hides UPDATE_ROLLED_BACK.
func TestAwaitRestartReturnsPromptlyOnARollback(t *testing.T) {
	srv := startFakePi(t, func(req wireMessage, enc *json.Encoder, conn net.Conn) {
		if req.Op != "status" {
			return
		}
		body, _ := json.Marshal(Status{
			Ready:         true,
			Version:       "v1",
			ActiveRelease: "v1",
			LastUpdate: &UpdateOutcome{
				Version: "v2",
				State:   "failed",
				Message: "UPDATE_ROLLED_BACK: staged release failed health checks; prior release restored",
			},
		})
		_ = enc.Encode(wireMessage{Type: "response", ID: req.ID, OK: true, Payload: body})
	})
	defer srv.Close()

	start := time.Now()
	status, err := srv.client.AwaitRestart(context.Background(), "v2", "v1", nil, 10*time.Millisecond, 5*time.Second)
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("AwaitRestart() error = %v, want the rollback Status instead", err)
	}
	if status.LastUpdate == nil || !strings.Contains(status.LastUpdate.Message, "UPDATE_ROLLED_BACK") {
		t.Fatalf("status.LastUpdate = %#v, want the rollback outcome preserved", status.LastUpdate)
	}
	if elapsed >= 5*time.Second {
		t.Errorf("AwaitRestart() took %s, want it to return promptly once the rollback is recorded", elapsed)
	}
}

// TestAwaitRestartIgnoresAStaleLastUpdateForADifferentVersion pins the
// subtle failure mode in the rollback fix above: a LastUpdate left over
// from an earlier, unrelated update (naming some other version) must never
// be mistaken for this update's verdict. Only ActiveRelease actually
// reaching want ends the wait here.
func TestAwaitRestartIgnoresAStaleLastUpdateForADifferentVersion(t *testing.T) {
	var calls int
	srv := startFakePi(t, func(req wireMessage, enc *json.Encoder, conn net.Conn) {
		if req.Op != "status" {
			return
		}
		calls++
		active := "v1"
		if calls > 2 {
			active = "v2"
		}
		body, _ := json.Marshal(Status{
			Ready:         true,
			Version:       active,
			ActiveRelease: active,
			// Stale: names an earlier update ("v1-hotfix"), not the "v2"
			// AwaitRestart is waiting for.
			LastUpdate: &UpdateOutcome{Version: "v1-hotfix", State: "failed", Message: "UPDATE_ROLLED_BACK: unrelated"},
		})
		_ = enc.Encode(wireMessage{Type: "response", ID: req.ID, OK: true, Payload: body})
	})
	defer srv.Close()

	status, err := srv.client.AwaitRestart(context.Background(), "v2", "v1", nil, 10*time.Millisecond, 2*time.Second)
	if err != nil {
		t.Fatalf("AwaitRestart() error = %v", err)
	}
	if status.ActiveRelease != "v2" {
		t.Fatalf("status.ActiveRelease = %q, want v2 (stale LastUpdate must not have ended the wait early)", status.ActiveRelease)
	}
	if calls < 3 {
		t.Errorf("calls = %d, want AwaitRestart to have kept polling past the stale LastUpdate", calls)
	}
}

// TestAwaitRestartIgnoresAStaleOutcomeFromASameVersionRetry pins the
// baseline-diff fix: a same-version retry (a real workflow, since `git
// describe --tags --always --dirty` is stable across rebuilds with the same
// uncommitted changes) must not let the PREVIOUS attempt's outcome, still
// sitting on the Pi, be mistaken for the verdict on the NEW push. The fake
// Pi starts by reporting the baseline outcome unchanged (as it would be
// immediately after the retry push, before the new restart happens) and
// only switches to a genuinely new outcome for the same version after a
// few polls.
func TestAwaitRestartIgnoresAStaleOutcomeFromASameVersionRetry(t *testing.T) {
	baseline := &UpdateOutcome{
		Version: "v2",
		State:   "failed",
		Message: "UPDATE_ROLLED_BACK: staged release failed health checks; prior release restored",
	}
	fresh := &UpdateOutcome{
		Version: "v2",
		State:   "failed",
		Message: "UPDATE_ROLLED_BACK: staged release failed health checks; prior release restored (retry)",
	}
	var calls int
	srv := startFakePi(t, func(req wireMessage, enc *json.Encoder, conn net.Conn) {
		if req.Op != "status" {
			return
		}
		calls++
		outcome := baseline
		if calls > 2 {
			outcome = fresh
		}
		body, _ := json.Marshal(Status{Ready: true, Version: "v1", ActiveRelease: "v1", LastUpdate: outcome})
		_ = enc.Encode(wireMessage{Type: "response", ID: req.ID, OK: true, Payload: body})
	})
	defer srv.Close()

	status, err := srv.client.AwaitRestart(context.Background(), "v2", "v1", baseline, 10*time.Millisecond, 2*time.Second)
	if err != nil {
		t.Fatalf("AwaitRestart() error = %v", err)
	}
	if status.LastUpdate == nil || status.LastUpdate.Message != fresh.Message {
		t.Fatalf("status.LastUpdate = %#v, want the fresh retry outcome, not the stale baseline", status.LastUpdate)
	}
	if calls < 3 {
		t.Errorf("calls = %d, want AwaitRestart to have kept polling past the outcome matching the baseline", calls)
	}
}

// TestAwaitRestartDoesNotTreatActiveReleaseAloneAsSuccessOnASameVersionRepush
// pins the fix for a false-success case a same-version, different-digest
// re-push newly makes reachable (see lifecycle.Job.Digest on the agent
// side): when want equals the version that was ALREADY active before this
// push (baselineActive), status.ActiveRelease == want is true from the very
// first poll — the Pi hasn't restarted at all yet, it just happens to still
// be running that version string. Without this fix AwaitRestart would report
// success immediately, and would keep reporting success straight through a
// subsequent rollback to the same version. Only a genuinely NEW terminal
// LastUpdate (via conclusiveOutcome) may end the wait in this case.
func TestAwaitRestartDoesNotTreatActiveReleaseAloneAsSuccessOnASameVersionRepush(t *testing.T) {
	baseline := &UpdateOutcome{Version: "v2", State: "succeeded", Message: "update activated and verified after restart"}
	fresh := &UpdateOutcome{Version: "v2", State: "failed", Message: "UPDATE_ROLLED_BACK: staged release failed health checks; prior release restored"}
	var calls int
	srv := startFakePi(t, func(req wireMessage, enc *json.Encoder, conn net.Conn) {
		if req.Op != "status" {
			return
		}
		calls++
		// ActiveRelease reports "v2" (== want == baselineActive) on every
		// poll, exactly as it would immediately after a same-version re-push
		// before any restart has happened. LastUpdate only becomes the fresh,
		// post-restart outcome after a few polls.
		outcome := baseline
		if calls > 2 {
			outcome = fresh
		}
		body, _ := json.Marshal(Status{Ready: true, Version: "v2", ActiveRelease: "v2", LastUpdate: outcome})
		_ = enc.Encode(wireMessage{Type: "response", ID: req.ID, OK: true, Payload: body})
	})
	defer srv.Close()

	status, err := srv.client.AwaitRestart(context.Background(), "v2", "v2", baseline, 10*time.Millisecond, 2*time.Second)
	if err != nil {
		t.Fatalf("AwaitRestart() error = %v", err)
	}
	if status.LastUpdate == nil || status.LastUpdate.Message != fresh.Message {
		t.Fatalf("status.LastUpdate = %#v, want the fresh rollback outcome, not a premature success off ActiveRelease alone", status.LastUpdate)
	}
	if calls < 3 {
		t.Errorf("calls = %d, want AwaitRestart to have kept polling instead of returning at the first ActiveRelease == want", calls)
	}
}

// TestAwaitRestartStillShortCircuitsOnActiveReleaseForADifferentVersion pins
// that the fix above does not regress the ordinary case: when the pushed
// version genuinely differs from what was running before, ActiveRelease
// reaching want is still sufficient on its own, without waiting for a
// LastUpdate outcome at all.
func TestAwaitRestartStillShortCircuitsOnActiveReleaseForADifferentVersion(t *testing.T) {
	var calls int
	srv := startFakePi(t, func(req wireMessage, enc *json.Encoder, conn net.Conn) {
		if req.Op != "status" {
			return
		}
		calls++
		active := "v1"
		if calls > 1 {
			active = "v2"
		}
		// No LastUpdate at all: this must still succeed on ActiveRelease alone.
		body, _ := json.Marshal(Status{Ready: true, Version: active, ActiveRelease: active})
		_ = enc.Encode(wireMessage{Type: "response", ID: req.ID, OK: true, Payload: body})
	})
	defer srv.Close()

	status, err := srv.client.AwaitRestart(context.Background(), "v2", "v1", nil, 10*time.Millisecond, 2*time.Second)
	if err != nil {
		t.Fatalf("AwaitRestart() error = %v", err)
	}
	if status.ActiveRelease != "v2" {
		t.Fatalf("status.ActiveRelease = %q, want v2", status.ActiveRelease)
	}
}

func TestAwaitRestartTimesOutClearly(t *testing.T) {
	srv := startFakePi(t, func(req wireMessage, enc *json.Encoder, conn net.Conn) {
		if req.Op != "status" {
			return
		}
		body, _ := json.Marshal(Status{Ready: true, Version: "v1", ActiveRelease: "v1"})
		_ = enc.Encode(wireMessage{Type: "response", ID: req.ID, OK: true, Payload: body})
	})
	defer srv.Close()

	_, err := srv.client.AwaitRestart(context.Background(), "v2", "v1", nil, 10*time.Millisecond, 100*time.Millisecond)
	if err == nil {
		t.Fatal("AwaitRestart() error = nil, want a timeout")
	}
	if !strings.Contains(err.Error(), "v2") {
		t.Errorf("error = %v, want it to name the version that never arrived", err)
	}
}

// TestAwaitRestartReturnsPromptlyWhenUnpaired pins down that a non-transient
// Status error (here, the Pi rejecting the laptop as unpaired) short-circuits
// the poll loop instead of being swallowed like a dial failure. The timeout
// passed in is generous specifically so that "returned before it elapsed" is
// a real, deterministic signal that the error was not swallowed — not a
// wall-clock race, since a swallowed error would keep polling for the entire
// 5s and this assertion only requires finishing well before that.
func TestAwaitRestartReturnsPromptlyWhenUnpaired(t *testing.T) {
	srv := startFakePi(t, func(req wireMessage, enc *json.Encoder, conn net.Conn) {
		if req.Op != "status" {
			return
		}
		_ = enc.Encode(wireMessage{Type: "response", ID: req.ID, OK: false, Error: "not_paired"})
	})
	defer srv.Close()

	start := time.Now()
	_, err := srv.client.AwaitRestart(context.Background(), "v2", "v1", nil, 10*time.Millisecond, 5*time.Second)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("AwaitRestart() error = nil, want the unpaired rejection")
	}
	if !errors.Is(err, ErrNotPaired) {
		t.Errorf("error = %v, want it to wrap ErrNotPaired", err)
	}
	if elapsed >= 5*time.Second {
		t.Errorf("AwaitRestart() took %s, want it to return promptly instead of waiting out the timeout", elapsed)
	}
}

// TestPushReleaseStopsAtTheAckWhenTheServerRefuses pins down that a refusal
// at the ack (exactly what the real server sends for an oversized
// declaration or a missing confirmation) makes PushRelease return that error
// without ever writing the blob. The fixture records whatever bytes (if any)
// arrive on the connection after it writes the refusal, so the assertion is
// about observed behaviour — a client bug that streamed the binary into an
// already-refusing connection would show up here — rather than merely the
// presence of an error.
func TestPushReleaseStopsAtTheAckWhenTheServerRefuses(t *testing.T) {
	var afterRefusal []byte
	readDone := make(chan struct{})
	srv := startFakePi(t, func(req wireMessage, enc *json.Encoder, conn net.Conn) {
		if req.Op != "agent_push" {
			return
		}
		_ = enc.Encode(wireMessage{Type: "response", ID: req.ID, OK: false, Error: "declared release size is out of range"})
		_ = conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		buf := make([]byte, 64)
		n, _ := conn.Read(buf)
		afterRefusal = buf[:n]
		close(readDone)
	})
	defer srv.Close()

	_, err := srv.client.PushRelease(context.Background(), "v2", []byte("agent binary"))
	if err == nil {
		t.Fatal("PushRelease() error = nil, want the server's refusal")
	}
	if !strings.Contains(err.Error(), "declared release size is out of range") {
		t.Errorf("error = %v, want it to carry the server's refusal reason", err)
	}

	// Wait for the fixture's own read attempt to finish (it has a 200ms
	// deadline either way) before inspecting afterRefusal, so this assertion
	// reads memory the fixture goroutine is done writing rather than racing
	// it — PushRelease returning is not proof the fixture's Read has
	// returned too.
	select {
	case <-readDone:
	case <-time.After(2 * time.Second):
		t.Fatal("fake Pi's post-refusal read never completed")
	}
	if len(afterRefusal) != 0 {
		t.Errorf("Pi received %d bytes after refusing the push, want none", len(afterRefusal))
	}
}

func mustMarshal(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}
