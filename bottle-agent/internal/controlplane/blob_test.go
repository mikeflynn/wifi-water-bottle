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

// shortWriter accepts at most one byte per call and reports no error, which
// violates io.Writer's contract (a conforming writer must return an error
// whenever it writes less than it was given). A *tls.Conn does conform, so
// this cannot happen on the wire today — the point is that the header write
// must not silently truncate if a non-conforming writer is ever substituted.
type shortWriter struct {
	written []byte
	calls   int
}

func (w *shortWriter) Write(p []byte) (int, error) {
	w.calls++
	if len(p) == 0 {
		return 0, nil
	}
	w.written = append(w.written, p[0])
	return 1, nil
}

func TestWriteAllCompletesAShortWritingWriter(t *testing.T) {
	w := &shortWriter{}
	header := []byte(`{"name":"capture.wiglecsv","size_bytes":42}`)

	if err := writeAll(w, header); err != nil {
		t.Fatalf("writeAll() error = %v", err)
	}
	if string(w.written) != string(header) {
		t.Errorf("wrote %q, want %q", w.written, header)
	}
	if w.calls < len(header) {
		t.Errorf("calls = %d, want at least %d — writeAll must keep going after a partial write", w.calls, len(header))
	}
}

func TestWriteAllReportsAWriteError(t *testing.T) {
	if err := writeAll(failingWriter{}, []byte("header")); err == nil {
		t.Fatal("writeAll() error = nil, want the underlying write error")
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("connection reset") }
