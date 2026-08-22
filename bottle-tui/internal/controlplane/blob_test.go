package controlplane

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
)

func digestOf(payload []byte) string {
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func TestReceiveBlobAcceptsAnExactMatch(t *testing.T) {
	payload := []byte("wardriving capture bytes")
	var got bytes.Buffer

	err := ReceiveBlob(bytes.NewReader(payload), int64(len(payload)), digestOf(payload), &got)
	if err != nil {
		t.Fatalf("ReceiveBlob() error = %v", err)
	}
	if !bytes.Equal(got.Bytes(), payload) {
		t.Errorf("received %q, want %q", got.Bytes(), payload)
	}
}

func TestReceiveBlobRejectsADigestMismatch(t *testing.T) {
	payload := []byte("tampered in flight")
	var got bytes.Buffer

	err := ReceiveBlob(bytes.NewReader(payload), int64(len(payload)), digestOf([]byte("original")), &got)
	if !errors.Is(err, ErrBlobDigestMismatch) {
		t.Fatalf("ReceiveBlob() error = %v, want ErrBlobDigestMismatch", err)
	}
}

func TestReceiveBlobRejectsATruncatedStream(t *testing.T) {
	// After the raw switch there is no error channel, so a short read is the
	// only way a truncated transfer can be detected.
	payload := []byte("half a file")
	var got bytes.Buffer

	err := ReceiveBlob(bytes.NewReader(payload), int64(len(payload))+10, digestOf(payload), &got)
	if !errors.Is(err, ErrBlobShortRead) {
		t.Fatalf("ReceiveBlob() error = %v, want ErrBlobShortRead", err)
	}
}

func TestReceiveBlobStopsAtTheDeclaredSize(t *testing.T) {
	// Trailing bytes on the connection must not be consumed as blob content.
	payload := []byte("exactly this")
	stream := strings.NewReader(string(payload) + "trailing junk")
	var got bytes.Buffer

	if err := ReceiveBlob(stream, int64(len(payload)), digestOf(payload), &got); err != nil {
		t.Fatalf("ReceiveBlob() error = %v", err)
	}
	if got.String() != string(payload) {
		t.Errorf("received %q, want %q", got.String(), payload)
	}
}

func TestSendBlobWritesExactlyTheDeclaredSize(t *testing.T) {
	var sent bytes.Buffer

	if err := SendBlob(&sent, strings.NewReader("abcdefghij"), 10); err != nil {
		t.Fatalf("SendBlob() error = %v", err)
	}
	if sent.String() != "abcdefghij" {
		t.Errorf("sent %q", sent.String())
	}
}

func TestSendBlobFailsWhenTheSourceIsShorterThanDeclared(t *testing.T) {
	var sent bytes.Buffer

	err := SendBlob(&sent, strings.NewReader("short"), 100)
	if !errors.Is(err, ErrBlobShortRead) {
		t.Fatalf("SendBlob() error = %v, want ErrBlobShortRead", err)
	}
}
