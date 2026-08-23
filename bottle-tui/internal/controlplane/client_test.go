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
	"math/big"
	"net"
	"testing"
	"time"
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
