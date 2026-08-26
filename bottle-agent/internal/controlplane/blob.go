// Blob transfer: after a JSON header, the connection carries exactly
// SizeBytes raw bytes. This is the same pattern op:"tunnel" uses to hand
// the connection to the Kismet relay, and it exists because base64 inside
// JSON frames would add a third again to every capture file.
package controlplane

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
)

// BlobHeader is the JSON response that precedes the raw bytes.
type BlobHeader struct {
	Name      string `json:"name"`
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256"`
}

var (
	ErrBlobDigestMismatch = errors.New("blob digest mismatch")
	ErrBlobShortRead      = errors.New("blob stream ended before the declared size")
)

// writeAll writes the whole buffer, looping over partial writes.
//
// io.Writer's contract already requires a non-nil error whenever a writer
// returns n < len(p), and the *tls.Conn these headers actually go to
// conforms — so this loop never iterates in practice. It exists because the
// buffers it guards are JSON headers immediately followed by a raw byte
// stream: a silently truncated header would not fail loudly, it would
// desynchronise the receiver's framing and corrupt whatever followed. That
// is worth not depending on a contract a substituted writer might break.
// io.Copy would only detect the case (io.ErrShortWrite), not complete it.
func writeAll(dst io.Writer, buf []byte) error {
	for written := 0; written < len(buf); {
		n, err := dst.Write(buf[written:])
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		written += n
	}
	return nil
}

// SendBlob copies exactly size bytes from src to dst. A source that runs out
// early is an error rather than a short write, so the receiver's own
// short-read check is never the first thing to notice a bug here.
func SendBlob(dst io.Writer, src io.Reader, size int64) error {
	written, err := io.Copy(dst, io.LimitReader(src, size))
	if err != nil {
		return fmt.Errorf("send blob: %w", err)
	}
	if written != size {
		return fmt.Errorf("send blob: %w (%d of %d bytes)", ErrBlobShortRead, written, size)
	}
	return nil
}

// ReceiveBlob reads exactly size bytes from src into dst, hashing as it goes,
// and refuses to hand back content that does not match wantSHA256. It never
// reads past size, so anything after the blob stays on the connection.
func ReceiveBlob(src io.Reader, size int64, wantSHA256 string, dst io.Writer) error {
	hash := sha256.New()
	read, err := io.Copy(io.MultiWriter(dst, hash), io.LimitReader(src, size))
	if err != nil {
		return fmt.Errorf("receive blob: %w", err)
	}
	if read != size {
		return fmt.Errorf("receive blob: %w (%d of %d bytes)", ErrBlobShortRead, read, size)
	}
	if got := hex.EncodeToString(hash.Sum(nil)); got != wantSHA256 {
		return fmt.Errorf("receive blob: %w", ErrBlobDigestMismatch)
	}
	return nil
}
