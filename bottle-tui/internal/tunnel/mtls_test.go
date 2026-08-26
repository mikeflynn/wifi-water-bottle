package tunnel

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
	"io"
	"math/big"
	"net"
	"testing"
	"time"
)

// selfSignedCert issues a minimal self-signed TLS certificate/key pair for a
// test fixture. It exists so this package can stand up a real TLS 1.3 mTLS
// connection without importing bottle-agent's internal/pki — the two are
// separate Go modules and cannot share internal packages.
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

// TestOpenYieldsKismetBytesUnaltered drives MTLSStreamOpener.Open against a
// fixture Pi that writes its ack and the fixture's raw bytes in a single
// Write call, deterministically forcing what the real server.go can do for
// real: it hands the connection to the Kismet relay immediately after
// writing the ack, with no round trip gating the two, so the client's
// underlying read is free to see both the ack and Kismet's first bytes at
// once. dec.Decode(&ack) then pulls both into its own private buffer; if
// Open() built the returned stream from the shared reader alone, Kismet's
// bytes would be silently lost. The fixture's first byte is deliberately
// '\n' so a naive check of only the first byte cannot hide an off-by-one:
// the assertion must compare the full received sequence.
func TestOpenYieldsKismetBytesUnaltered(t *testing.T) {
	serverCert := selfSignedCert(t, []net.IP{net.ParseIP("127.0.0.1")}, x509.ExtKeyUsageServerAuth)
	clientCert := selfSignedCert(t, nil, x509.ExtKeyUsageClientAuth)

	fixtureBytes := []byte("\nHTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")

	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{serverCert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    certPool(clientCert),
	})
	if err != nil {
		t.Fatalf("tls.Listen() error = %v", err)
	}
	defer ln.Close()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		tlsConn := conn.(*tls.Conn)
		if err := tlsConn.Handshake(); err != nil {
			return
		}
		dec := json.NewDecoder(tlsConn)
		enc := json.NewEncoder(tlsConn)

		var hello map[string]any
		if err := dec.Decode(&hello); err != nil {
			return
		}
		if err := enc.Encode(map[string]any{"type": "hello_ack", "ok": true}); err != nil {
			return
		}

		var request map[string]any
		if err := dec.Decode(&request); err != nil {
			return
		}
		// The ack is written raw, with no trailing newline, and concatenated
		// with the fixture bytes into a single Write call: this forces them
		// into the same underlying read on the client deterministically,
		// rather than relying on scheduling luck to reproduce what the Pi
		// handing off the connection right after its ack can do for real.
		ackBytes, err := json.Marshal(map[string]any{"type": "response", "ok": true})
		if err != nil {
			return
		}
		wire := append(ackBytes, fixtureBytes...)
		_, _ = tlsConn.Write(wire)
	}()

	rootCAs := certPool(serverCert)
	config := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{clientCert},
		RootCAs:      rootCAs,
	}
	opener, err := NewMTLSStreamOpener(ln.Addr().String(), config)
	if err != nil {
		t.Fatalf("NewMTLSStreamOpener() error = %v", err)
	}

	stream, err := opener.Open(context.Background())
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer stream.Close()

	got := make([]byte, len(fixtureBytes))
	if _, err := io.ReadFull(stream, got); err != nil {
		t.Fatalf("read stream: %v", err)
	}
	if !bytes.Equal(got, fixtureBytes) {
		t.Fatalf("stream bytes = %q, want %q", got, fixtureBytes)
	}
}
