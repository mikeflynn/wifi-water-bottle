# Capture Retrieval and Pushed Agent Updates Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Let the laptop pull Kismet capture files off the Pi and push a new agent binary to it, both over the existing authenticated control plane.

**Architecture:** One shared transport primitive — after a JSON header, the connection carries raw bytes for exactly the declared length, following the pattern `op: "tunnel"` already uses. Captures stream Pi → laptop; agent binaries stream laptop → Pi, land in a staged release directory, and are verified at the next agent start via a pending-release marker (the restart kills whatever process would otherwise run the health check).

**Tech Stack:** Go 1.24 (`bottle-agent`), Go 1.26 (`bottle-tui`), Bubble Tea/Lipgloss TUI, systemd, TLS 1.3 mTLS.

**Spec:** `docs/superpowers/specs/2026-08-22-captures-and-update-design.md`

## Global Constraints

- `bottle-agent` has **zero third-party dependencies**. Do not add any. Standard library only.
- The control plane stays at exactly one TCP port: `10.77.0.1:7443`, TLS 1.3, `RequireAndVerifyClientCert`, fingerprint checked against the pairing allowlist. Never add a listener.
- Protocol version string is `bottle-control/1` and does not change in this plan.
- No client-supplied filesystem paths, in either direction. Directories come from agent configuration only.
- Declared push size cap: **256 MiB**. Reject before reading a byte.
- Boot verification health-check window: **60 seconds**.
- Laptop reconnect poll after an update: every **2 seconds**, up to **120 seconds**.
- Default laptop capture destination: `~/bottle-captures/`.
- Capture listing covers `*.wiglecsv` only, newest first.
- Never log or publish to the event bus: client keys, WiGLE tokens, Kismet credentials.
- Every task ends green: `go test -race ./... && go vet ./...` in the module(s) touched.
- Tests must run with no Pi, no radio, no GPS, no root.

---

### Task 1: Agent-side blob transport helpers

**Files:**
- Create: `bottle-agent/internal/controlplane/blob.go`
- Create: `bottle-agent/internal/controlplane/blob_test.go`

**Interfaces:**
- Consumes: nothing.
- Produces: `type BlobHeader struct { Name string; SizeBytes int64; SHA256 string }`, `func SendBlob(dst io.Writer, src io.Reader, size int64) error`, `func ReceiveBlob(src io.Reader, size int64, wantSHA256 string, dst io.Writer) error`, `var ErrBlobDigestMismatch`, `var ErrBlobShortRead`.

- [ ] **Step 1: Write the failing test**

```go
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
```

- [ ] **Step 2: Run test to verify it fails**

Run: `cd bottle-agent && go test ./internal/controlplane/ -run TestSendBlob -v`
Expected: build failure — `undefined: SendBlob`, `undefined: ReceiveBlob`, `undefined: ErrBlobDigestMismatch`, `undefined: ErrBlobShortRead`.

- [ ] **Step 3: Write minimal implementation**

```go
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
```

- [ ] **Step 4: Run tests to verify they pass**

Run: `cd bottle-agent && go test -race ./internal/controlplane/ && go vet ./...`
Expected: PASS, vet clean.

- [ ] **Step 5: Commit**

```bash
git add bottle-agent/internal/controlplane/blob.go bottle-agent/internal/controlplane/blob_test.go
git commit -m "feat(agent): add raw-stream blob transport helpers"
```

---

### Task 2: Laptop-side blob transport helpers

The two modules do not import each other, so this is a deliberate second implementation, tested independently. Keep the names identical to reduce the cost of reading both.

**Files:**
- Create: `bottle-tui/internal/controlplane/blob.go`
- Create: `bottle-tui/internal/controlplane/blob_test.go`

**Interfaces:**
- Consumes: nothing.
- Produces: `type BlobHeader struct { Name string; SizeBytes int64; SHA256 string }`, `func SendBlob(dst io.Writer, src io.Reader, size int64) error`, `func ReceiveBlob(src io.Reader, size int64, wantSHA256 string, dst io.Writer) error`, `var ErrBlobDigestMismatch`, `var ErrBlobShortRead`.

- [ ] **Step 1: Write the failing test**

Use the identical test file from Task 1 Step 1, with `package controlplane` unchanged (the laptop package has the same name). Copy it verbatim — the behaviour contract is the same on both sides, and a divergence between them is exactly the bug this duplication risks.

- [ ] **Step 2: Run test to verify it fails**

Run: `cd bottle-tui && go test ./internal/controlplane/ -run TestSendBlob -v`
Expected: build failure — `undefined: SendBlob`.

- [ ] **Step 3: Write minimal implementation**

Copy the implementation from Task 1 Step 3 verbatim into `bottle-tui/internal/controlplane/blob.go`.

- [ ] **Step 4: Run tests to verify they pass**

Run: `cd bottle-tui && go test -race ./internal/controlplane/ && go vet ./...`
Expected: PASS, vet clean.

- [ ] **Step 5: Commit**

```bash
git add bottle-tui/internal/controlplane/blob.go bottle-tui/internal/controlplane/blob_test.go
git commit -m "feat(tui): add raw-stream blob transport helpers"
```

---

### Task 3: Capture listing and path safety

This is the security-critical task: it is the only thing standing between a client-supplied string and the Pi's filesystem.

**Files:**
- Create: `bottle-agent/internal/captures/captures.go`
- Create: `bottle-agent/internal/captures/captures_test.go`

**Interfaces:**
- Consumes: nothing.
- Produces: `type File struct { Name string; SizeBytes int64; ModifiedAt time.Time }`, `type Store struct { Dir string }`, `func (s Store) List() ([]File, error)`, `func (s Store) Open(name string) (io.ReadCloser, File, error)`, `var ErrUnsafeName`, `var ErrNotListed`.

- [ ] **Step 1: Write the failing test**

```go
package captures

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func storeWith(t *testing.T, names ...string) Store {
	t.Helper()
	dir := t.TempDir()
	for i, name := range names {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("row,"+name), 0o644); err != nil {
			t.Fatal(err)
		}
		// Distinct mtimes, oldest first, so ordering is assertable.
		stamp := time.Now().Add(time.Duration(i-len(names)) * time.Hour)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	return Store{Dir: dir}
}

func TestListReturnsOnlyWigleCSVFiles(t *testing.T) {
	store := storeWith(t, "Kismet-1.wiglecsv", "Kismet-1.kismet", "notes.txt")

	files, err := store.List()
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(files) != 1 || files[0].Name != "Kismet-1.wiglecsv" {
		t.Fatalf("List() = %#v, want only the wiglecsv file", files)
	}
	if files[0].SizeBytes == 0 || files[0].ModifiedAt.IsZero() {
		t.Errorf("List() lost file metadata: %#v", files[0])
	}
}

func TestListReturnsNewestFirst(t *testing.T) {
	store := storeWith(t, "Kismet-old.wiglecsv", "Kismet-mid.wiglecsv", "Kismet-new.wiglecsv")

	files, err := store.List()
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	want := []string{"Kismet-new.wiglecsv", "Kismet-mid.wiglecsv", "Kismet-old.wiglecsv"}
	for i, name := range want {
		if files[i].Name != name {
			t.Fatalf("List() = %#v, want %v", files, want)
		}
	}
}

func TestListIsEmptyWhenTheLogDirectoryIsMissing(t *testing.T) {
	// A Pi that has never surveyed is not an error condition.
	store := Store{Dir: filepath.Join(t.TempDir(), "absent")}

	files, err := store.List()
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(files) != 0 {
		t.Errorf("List() = %#v, want empty", files)
	}
}

func TestOpenReadsAListedFile(t *testing.T) {
	store := storeWith(t, "Kismet-1.wiglecsv")

	reader, file, err := store.Open("Kismet-1.wiglecsv")
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer reader.Close()

	content, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "row,Kismet-1.wiglecsv" {
		t.Errorf("content = %q", content)
	}
	if file.SizeBytes != int64(len(content)) {
		t.Errorf("SizeBytes = %d, want %d", file.SizeBytes, len(content))
	}
}

func TestOpenRejectsPathTraversal(t *testing.T) {
	store := storeWith(t, "Kismet-1.wiglecsv")

	for _, name := range []string{
		"../../etc/shadow",
		"sub/Kismet-1.wiglecsv",
		"/etc/passwd",
		"..",
		"",
	} {
		if _, _, err := store.Open(name); !errors.Is(err, ErrUnsafeName) {
			t.Errorf("Open(%q) error = %v, want ErrUnsafeName", name, err)
		}
	}
}

func TestOpenRejectsAWellFormedNameThatIsNotListed(t *testing.T) {
	// Belt and braces: even a name with no separators must be one this store
	// is actually offering, so the client can never probe the directory.
	store := storeWith(t, "Kismet-1.wiglecsv")

	if _, _, err := store.Open("secrets.wiglecsv"); !errors.Is(err, ErrNotListed) {
		t.Errorf("Open() error = %v, want ErrNotListed", err)
	}
}

func TestOpenRejectsASymlinkEscapingTheDirectory(t *testing.T) {
	store := storeWith(t, "Kismet-1.wiglecsv")
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(store.Dir, "escape.wiglecsv")); err != nil {
		t.Fatal(err)
	}

	if _, _, err := store.Open("escape.wiglecsv"); err == nil {
		t.Error("Open() error = nil, want a symlink escaping the log directory to be rejected")
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `cd bottle-agent && go test ./internal/captures/ -v`
Expected: build failure — `undefined: Store`, `undefined: ErrUnsafeName`, `undefined: ErrNotListed`.

- [ ] **Step 3: Write minimal implementation**

```go
// Package captures exposes the Kismet capture logs the Pi has on disk. The
// directory comes from agent configuration; nothing here ever accepts a path
// from a client, only a bare filename that must match something already
// listed.
package captures

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const captureExtension = ".wiglecsv"

var (
	ErrUnsafeName = errors.New("capture name must be a bare filename")
	ErrNotListed  = errors.New("capture is not in the current listing")
)

type File struct {
	Name       string    `json:"name"`
	SizeBytes  int64     `json:"size_bytes"`
	ModifiedAt time.Time `json:"modified_at"`
}

// Store is one directory of capture logs — whatever siteconfig set as
// Kismet's log_prefix.
type Store struct{ Dir string }

// List returns the wiglecsv captures, newest first. A directory that does not
// exist yet is an empty listing, not an error: a Pi that has never surveyed is
// a normal state.
func (s Store) List() ([]File, error) {
	entries, err := os.ReadDir(s.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read capture directory: %w", err)
	}
	var files []File
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), captureExtension) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		files = append(files, File{Name: entry.Name(), SizeBytes: info.Size(), ModifiedAt: info.ModTime().UTC()})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].ModifiedAt.After(files[j].ModifiedAt) })
	return files, nil
}

// Open resolves a client-supplied name against the listing and opens it.
//
// Three independent gates, because this is the only place a remote string
// reaches the filesystem: the name must be a bare filename, it must appear in
// the current listing, and the opened file must still resolve inside the
// configured directory (which a symlink could otherwise defeat).
func (s Store) Open(name string) (io.ReadCloser, File, error) {
	if name == "" || name != filepath.Base(name) || strings.ContainsRune(name, os.PathSeparator) || filepath.IsAbs(name) {
		return nil, File{}, fmt.Errorf("open capture %q: %w", name, ErrUnsafeName)
	}
	listing, err := s.List()
	if err != nil {
		return nil, File{}, err
	}
	var match File
	for _, file := range listing {
		if file.Name == name {
			match = file
			break
		}
	}
	if match.Name == "" {
		return nil, File{}, fmt.Errorf("open capture %q: %w", name, ErrNotListed)
	}

	path := filepath.Join(s.Dir, name)
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, File{}, fmt.Errorf("resolve capture %q: %w", name, err)
	}
	dir, err := filepath.EvalSymlinks(s.Dir)
	if err != nil {
		return nil, File{}, fmt.Errorf("resolve capture directory: %w", err)
	}
	if filepath.Dir(resolved) != dir {
		return nil, File{}, fmt.Errorf("open capture %q: %w", name, ErrUnsafeName)
	}

	handle, err := os.Open(resolved)
	if err != nil {
		return nil, File{}, fmt.Errorf("open capture %q: %w", name, err)
	}
	return handle, match, nil
}
```

- [ ] **Step 4: Run tests to verify they pass**

Run: `cd bottle-agent && go test -race ./internal/captures/ && go vet ./...`
Expected: PASS, vet clean.

- [ ] **Step 5: Commit**

```bash
git add bottle-agent/internal/captures/
git commit -m "feat(agent): list Kismet captures with strict name resolution"
```

---

### Task 4: Wire capture_list and capture_fetch into the control plane

`capture_fetch` must be handled in `Server.handle`, not `Server.dispatch`, because only `handle` holds the raw `stream`. This mirrors how `op: "tunnel"` is handled at `server.go:216-228`.

**Files:**
- Modify: `bottle-agent/internal/controlplane/server.go` (Handler interface ~line 44; `handle` ~line 212; `dispatch` ~line 246)
- Modify: `bottle-agent/internal/controlplane/server_test.go` (the test Handler fake must gain the new methods)
- Modify: `bottle-agent/internal/agent/agent.go`
- Modify: `bottle-agent/internal/agent/agent_test.go`
- Modify: `bottle-agent/main.go` (wire the store)

**Interfaces:**
- Consumes: `captures.Store`, `captures.File`, `SendBlob`, `BlobHeader` from Tasks 1 and 3.
- Produces: `Handler` gains `Captures(context.Context) ([]captures.File, error)` and `CaptureOpen(context.Context, string) (io.ReadCloser, captures.File, error)`; `agent.Handler` gains `SetCaptureStore(captures.Store)`.

- [ ] **Step 1: Write the failing test**

Add to `bottle-agent/internal/agent/agent_test.go`:

```go
func TestCapturesListsFromTheConfiguredStore(t *testing.T) {
	h, _, _ := newHandler()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Kismet-1.wiglecsv"), []byte("rows"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.SetCaptureStore(captures.Store{Dir: dir})

	files, err := h.Captures(context.Background())
	if err != nil {
		t.Fatalf("Captures() error = %v", err)
	}
	if len(files) != 1 || files[0].Name != "Kismet-1.wiglecsv" {
		t.Fatalf("Captures() = %#v", files)
	}
}

func TestCapturesIsEmptyBeforeAStoreIsConfigured(t *testing.T) {
	h, _, _ := newHandler()

	files, err := h.Captures(context.Background())
	if err != nil {
		t.Fatalf("Captures() error = %v", err)
	}
	if len(files) != 0 {
		t.Errorf("Captures() = %#v, want empty", files)
	}
}

func TestCaptureOpenRefusesAnUnlistedName(t *testing.T) {
	h, _, _ := newHandler()
	h.SetCaptureStore(captures.Store{Dir: t.TempDir()})

	if _, _, err := h.CaptureOpen(context.Background(), "../etc/shadow"); err == nil {
		t.Error("CaptureOpen() error = nil, want a rejection")
	}
}
```

Add imports `os`, `path/filepath`, and `github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/captures` to that test file.

- [ ] **Step 2: Run test to verify it fails**

Run: `cd bottle-agent && go test ./internal/agent/ -run TestCapture -v`
Expected: build failure — `h.SetCaptureStore undefined`, `h.Captures undefined`.

- [ ] **Step 3: Write minimal implementation**

In `bottle-agent/internal/agent/agent.go`, add to the `Handler` struct and its methods:

```go
	// captureStore is the Kismet log directory this agent serves files from.
	// Zero value means "not configured yet", which lists as empty rather than
	// erroring: a Pi that has never surveyed is a normal state.
	captureStore captures.Store
```

```go
// SetCaptureStore installs the directory captures are listed and served from.
func (h *Handler) SetCaptureStore(store captures.Store) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.captureStore = store
}

func (h *Handler) Captures(context.Context) ([]captures.File, error) {
	h.mu.Lock()
	store := h.captureStore
	h.mu.Unlock()
	if store.Dir == "" {
		return nil, nil
	}
	return store.List()
}

func (h *Handler) CaptureOpen(_ context.Context, name string) (io.ReadCloser, captures.File, error) {
	h.mu.Lock()
	store := h.captureStore
	h.mu.Unlock()
	if store.Dir == "" {
		return nil, captures.File{}, errors.New("no capture directory is configured")
	}
	return store.Open(name)
}
```

In `bottle-agent/internal/controlplane/server.go`, extend the `Handler` interface:

```go
type Handler interface {
	Status(context.Context) (Status, error)
	Provision(context.Context, json.RawMessage, bool) (lifecycle.Job, error)
	Update(context.Context, json.RawMessage, bool) (lifecycle.Job, error)
	Survey(context.Context, bool, bool) error
	Events(context.Context, uint64) (<-chan Event, error)
	Captures(context.Context) ([]captures.File, error)
	CaptureOpen(context.Context, string) (io.ReadCloser, captures.File, error)
}
```

Add `capture_list` to `dispatch`'s switch:

```go
	case "capture_list":
		reply(s.handler.Captures(ctx))
```

Add `capture_fetch` to `handle`, immediately after the existing `if req.Op == "tunnel"` block, since it also consumes the connection:

```go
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
				_ = enc.Encode(wireMessage{Type: "response", ID: req.ID, OK: false, Error: err.Error()})
				return
			}
			defer reader.Close()

			// The digest goes in the header because after the raw switch
			// there is no channel left to report an error on.
			payload, sum, err := hashedCapture(reader, file.SizeBytes)
			if err != nil {
				_ = enc.Encode(wireMessage{Type: "response", ID: req.ID, OK: false, Error: err.Error()})
				return
			}
			header, _ := json.Marshal(BlobHeader{Name: file.Name, SizeBytes: file.SizeBytes, SHA256: sum})
			if err := enc.Encode(wireMessage{Type: "response", ID: req.ID, OK: true, Payload: header}); err != nil {
				return
			}
			_ = SendBlob(conn, bytes.NewReader(payload), file.SizeBytes)
			return
		}
```

And the helper it uses, in `server.go`:

```go
// hashedCapture reads a capture into memory so its digest can be sent in the
// header before the bytes. Capture files are tens of megabytes at most; the
// alternative is reading the file twice and risking a change between passes.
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
```

Add `bytes` and `github.com/mikeflynn/wifi-water-bottle/bottle-agent/internal/captures` to `server.go` imports.

In `bottle-agent/main.go`, inside `startService`, after `handler.SetKismetCredentials(...)`:

```go
	handler.SetCaptureStore(captures.Store{Dir: siteconfig.DefaultConfig(nil).LogDir})
```

Then update the `Handler` fake in `bottle-agent/internal/controlplane/server_test.go` with the two new methods so the package still builds:

```go
func (h *fakeHandler) Captures(context.Context) ([]captures.File, error) { return h.captures, nil }
func (h *fakeHandler) CaptureOpen(_ context.Context, name string) (io.ReadCloser, captures.File, error) {
	if h.captureBody == "" {
		return nil, captures.File{}, errors.New("no such capture")
	}
	file := captures.File{Name: name, SizeBytes: int64(len(h.captureBody))}
	return io.NopCloser(strings.NewReader(h.captureBody)), file, nil
}
```

adding `captures []captures.File` and `captureBody string` fields to that fake.

- [ ] **Step 4: Run tests to verify they pass**

Run: `cd bottle-agent && go test -race ./... && go vet ./... && GOOS=linux GOARCH=arm64 go build -o /dev/null .`
Expected: PASS, vet clean, cross-compile OK.

- [ ] **Step 5: Commit**

```bash
git add bottle-agent/
git commit -m "feat(agent): serve capture listing and fetch over the control plane"
```

---

### Task 5: End-to-end capture fetch test against a real mTLS server

Task 4's pieces are individually tested; this proves they compose over a real TLS 1.3 mTLS connection, which is where the `json.Decoder` buffering trap lives.

**Files:**
- Modify: `bottle-agent/internal/controlplane/server_test.go`

**Interfaces:**
- Consumes: everything from Tasks 1, 3, 4.
- Produces: nothing new.

- [ ] **Step 1: Write the failing test**

Follow the existing helper in `server_test.go` that starts a server with `ServeListener` and dials it with a paired client certificate (reuse whatever that file already names; do not invent a new harness). The test:

```go
func TestCaptureFetchStreamsBytesAfterTheHeader(t *testing.T) {
	body := "BSSID,SSID\nde:ad:be:ef:00:01,example\n"
	// Start the server with a handler whose CaptureOpen returns body, using
	// the same paired-client harness the other tests in this file use.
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
```

If `server_test.go` has no reusable connection helper, write `newTestConnection(t, handler)` returning a struct with `conn net.Conn`, `enc *json.Encoder`, `dec *json.Decoder` that performs the hello/hello_ack exchange, built from the PKI helpers already in that file.

- [ ] **Step 2: Run test to verify it fails**

Run: `cd bottle-agent && go test ./internal/controlplane/ -run TestCaptureFetch -v`
Expected: FAIL — either the helper does not exist yet, or the fetch path returns something unexpected.

- [ ] **Step 3: Make it pass**

No production change should be needed if Task 4 is correct. If the blob arrives corrupted, the cause is almost certainly the decoder buffering described in the test comment — fix the reader composition, not the test.

- [ ] **Step 4: Run tests to verify they pass**

Run: `cd bottle-agent && go test -race ./internal/controlplane/`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add bottle-agent/internal/controlplane/server_test.go
git commit -m "test(agent): cover capture fetch over a real mTLS connection"
```

---

### Task 6: Laptop client methods for captures

**Files:**
- Modify: `bottle-tui/internal/controlplane/client.go`
- Modify: `bottle-tui/internal/controlplane/client_test.go`

**Interfaces:**
- Consumes: `SendBlob`/`ReceiveBlob`/`BlobHeader` from Task 2.
- Produces: `type Capture struct { Name string; SizeBytes int64; ModifiedAt time.Time }`, `func (c *Client) Captures(ctx context.Context) ([]Capture, error)`, `func (c *Client) FetchCapture(ctx context.Context, name string, dst io.Writer) (BlobHeader, error)`.

- [ ] **Step 1: Write the failing test**

`client_test.go` already stands up a fake Pi-side server for the existing client tests; extend that fixture to answer `capture_list` and `capture_fetch`.

```go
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
		_ = enc.Encode(wireMessage{Type: "response", ID: req.ID, OK: true, Payload: header})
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
		_ = enc.Encode(wireMessage{Type: "response", ID: req.ID, OK: true, Payload: header})
		_, _ = conn.Write([]byte("dirty"))
	})
	defer srv.Close()

	var got bytes.Buffer
	if _, err := srv.client.FetchCapture(context.Background(), "x.wiglecsv", &got); !errors.Is(err, ErrBlobDigestMismatch) {
		t.Fatalf("FetchCapture() error = %v, want ErrBlobDigestMismatch", err)
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `cd bottle-tui && go test ./internal/controlplane/ -run TestFetchCapture -v`
Expected: build failure — `srv.client.FetchCapture undefined`.

- [ ] **Step 3: Write minimal implementation**

In `client.go`, add a blob reader to `rpcConn` and the two client methods:

```go
// blobReader composes anything the JSON decoder has already buffered with the
// rest of the connection. Reading only from the connection would silently
// drop the leading bytes of every blob.
func (r *rpcConn) blobReader() io.Reader { return io.MultiReader(r.dec.Buffered(), r.conn) }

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
func (c *Client) FetchCapture(ctx context.Context, name string, dst io.Writer) (BlobHeader, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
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
```

- [ ] **Step 4: Run tests to verify they pass**

Run: `cd bottle-tui && go test -race ./internal/controlplane/ && go vet ./...`
Expected: PASS, vet clean.

- [ ] **Step 5: Commit**

```bash
git add bottle-tui/internal/controlplane/
git commit -m "feat(tui): fetch captures from the Pi with digest verification"
```

---

### Task 7: WiGLE upload accepts a .wiglecsv directly

Closes the loop: a fetched file goes straight up with no conversion.

**Files:**
- Modify: `bottle-tui/internal/wigle/wigle.go`
- Modify: `bottle-tui/internal/wigle/wigle_test.go`
- Modify: `bottle-tui/main.go` (the `wigle` subcommand's `loadPreview`)

**Interfaces:**
- Consumes: nothing new.
- Produces: `func IsCSVInput(path string) bool`, `func ReadCSV(r io.Reader) ([]byte, int, error)` returning the raw CSV and its data-row count.

- [ ] **Step 1: Write the failing test**

```go
func TestReadCSVCountsDataRows(t *testing.T) {
	csv := "WigleWifi-1.6,appRelease=0.1.0\nMAC,SSID,AuthMode\nde:ad:be:ef:00:01,example,[WPA2]\n"

	payload, rows, err := ReadCSV(strings.NewReader(csv))
	if err != nil {
		t.Fatalf("ReadCSV() error = %v", err)
	}
	if rows != 1 {
		t.Errorf("rows = %d, want 1 (header lines are not observations)", rows)
	}
	if string(payload) != csv {
		t.Error("ReadCSV() must pass the file through unmodified")
	}
}

func TestReadCSVRejectsAFileWithNoObservations(t *testing.T) {
	if _, _, err := ReadCSV(strings.NewReader("WigleWifi-1.6\nMAC,SSID,AuthMode\n")); err == nil {
		t.Error("ReadCSV() error = nil, want an error for a capture with no rows")
	}
}

func TestIsCSVInputRecognisesTheExtension(t *testing.T) {
	if !IsCSVInput("Kismet-1.wiglecsv") || IsCSVInput("capture.json") {
		t.Error("IsCSVInput() must select on the .wiglecsv extension")
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `cd bottle-tui && go test ./internal/wigle/ -run 'TestReadCSV|TestIsCSVInput' -v`
Expected: build failure — `undefined: ReadCSV`.

- [ ] **Step 3: Write minimal implementation**

```go
// IsCSVInput reports whether a path is an already-formed WiGLE CSV, as Kismet
// writes directly in wardrive mode, rather than the portable JSON interchange.
func IsCSVInput(path string) bool {
	return strings.EqualFold(filepath.Ext(path), ".wiglecsv")
}

// ReadCSV passes an existing WiGLE CSV through unmodified and reports how many
// observation rows it carries. Rewriting it would risk changing values Kismet
// already formatted correctly; the count exists so upload can refuse an empty
// capture the same way the JSON path does.
func ReadCSV(r io.Reader) ([]byte, int, error) {
	payload, err := io.ReadAll(r)
	if err != nil {
		return nil, 0, fmt.Errorf("read WiGLE CSV: %w", err)
	}
	lines := strings.Split(strings.TrimRight(string(payload), "\n"), "\n")
	// Line 1 is the WigleWifi version preamble, line 2 the column header.
	rows := len(lines) - 2
	if rows < 1 {
		return nil, 0, errors.New("WiGLE CSV contains no observation rows")
	}
	return payload, rows, nil
}
```

Then in `bottle-tui/main.go`, give the `wigle` command a single branch point so all three subcommands share it:

```go
// csvPayload loads an input that is already WiGLE CSV. Returns ok=false for
// the portable JSON interchange, which continues down the existing path.
func csvPayload(input string) (payload []byte, rows int, ok bool, err error) {
	if !wigle.IsCSVInput(input) {
		return nil, 0, false, nil
	}
	file, err := os.Open(input)
	if err != nil {
		return nil, 0, true, err
	}
	defer file.Close()
	payload, rows, err = wigle.ReadCSV(file)
	return payload, rows, true, err
}
```

`preview` prints `"%s: %d observation row(s), already WiGLE CSV\n"`. `export` copies the bytes to `--output` and says so rather than claiming a conversion. `upload` sends `payload` under `filepath.Base(input)`, still refusing without `--confirm` and still refusing an empty capture. Neither `DecodeRecords`, `Preview`, nor `WriteCSV` runs on this path.

- [ ] **Step 4: Run tests to verify they pass**

Run: `cd bottle-tui && go test -race ./... && go vet ./... && go build ./...`
Expected: PASS, vet clean, build OK.

- [ ] **Step 5: Commit**

```bash
git add bottle-tui/internal/wigle/ bottle-tui/main.go
git commit -m "feat(tui): upload a Kismet .wiglecsv without conversion"
```

---

### Task 8: Captures screen in the TUI

**Files:**
- Create: `bottle-tui/internal/tui/captures.go`
- Create: `bottle-tui/internal/tui/captures_test.go`
- Modify: `bottle-tui/internal/tui/app.go` (screen enum ~line 14-33, sub-model wiring)
- Modify: `bottle-tui/internal/tui/keys.go` (the `[7]key.Binding` array becomes `[8]`)

**Interfaces:**
- Consumes: `controlplane.Capture`, `(*Client).Captures`, `(*Client).FetchCapture` from Task 6.
- Produces: `type capturesModel`, `func newCapturesModel(eng *engine) capturesModel`, messages `capturesListedMsg{files []controlplane.Capture; err error}` and `captureFetchedMsg{name, path string; err error}`.

- [ ] **Step 1: Write the failing test**

```go
package tui

import (
	"strings"
	"testing"

	"github.com/mikeflynn/wifi-water-bottle/bottle-tui/internal/controlplane"
)

func TestCapturesViewListsFilesNewestFirst(t *testing.T) {
	m := newCapturesModel(&engine{clients: &clientHolder{}})
	m, _ = m.Update(capturesListedMsg{files: []controlplane.Capture{
		{Name: "Kismet-new.wiglecsv", SizeBytes: 2048},
		{Name: "Kismet-old.wiglecsv", SizeBytes: 1024},
	}})

	view := m.View()
	if !strings.Contains(view, "Kismet-new.wiglecsv") || !strings.Contains(view, "Kismet-old.wiglecsv") {
		t.Fatalf("view does not list captures:\n%s", view)
	}
	if strings.Index(view, "Kismet-new") > strings.Index(view, "Kismet-old") {
		t.Error("captures must be listed newest first, in the order the Pi returned them")
	}
}

func TestCapturesSelectionMovesWithJAndK(t *testing.T) {
	m := newCapturesModel(&engine{clients: &clientHolder{}})
	m, _ = m.Update(capturesListedMsg{files: []controlplane.Capture{
		{Name: "a.wiglecsv"}, {Name: "b.wiglecsv"},
	}})

	m, _ = m.Update(keyMsgRune('j'))
	if m.selected != 1 {
		t.Fatalf("selected = %d after j, want 1", m.selected)
	}
	m, _ = m.Update(keyMsgRune('k'))
	if m.selected != 0 {
		t.Fatalf("selected = %d after k, want 0", m.selected)
	}
}

func TestCapturesSelectionStopsAtTheEnds(t *testing.T) {
	m := newCapturesModel(&engine{clients: &clientHolder{}})
	m, _ = m.Update(capturesListedMsg{files: []controlplane.Capture{{Name: "only.wiglecsv"}}})

	m, _ = m.Update(keyMsgRune('k'))
	if m.selected != 0 {
		t.Errorf("selected = %d, want 0 (no wrap past the top)", m.selected)
	}
	m, _ = m.Update(keyMsgRune('j'))
	if m.selected != 0 {
		t.Errorf("selected = %d, want 0 (no wrap past the bottom)", m.selected)
	}
}

func TestCapturesReportsAFetchedPath(t *testing.T) {
	m := newCapturesModel(&engine{clients: &clientHolder{}})
	m, _ = m.Update(captureFetchedMsg{name: "Kismet-1.wiglecsv", path: "/home/me/bottle-captures/Kismet-1.wiglecsv"})

	if !strings.Contains(m.View(), "/home/me/bottle-captures/Kismet-1.wiglecsv") {
		t.Errorf("view does not report where the capture landed:\n%s", m.View())
	}
}

func TestCapturesReportsAFetchFailure(t *testing.T) {
	m := newCapturesModel(&engine{clients: &clientHolder{}})
	m, _ = m.Update(captureFetchedMsg{name: "Kismet-1.wiglecsv", err: errors.New("digest mismatch")})

	if !strings.Contains(m.View(), "digest mismatch") {
		t.Errorf("view hides the failure:\n%s", m.View())
	}
}

func TestScreenOrderIncludesCaptures(t *testing.T) {
	if len(screenOrder) != 8 {
		t.Fatalf("screenOrder has %d entries, want 8", len(screenOrder))
	}
	if screenTitles[screenCaptures] != "8:captures" {
		t.Errorf("screenTitles[screenCaptures] = %q", screenTitles[screenCaptures])
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `cd bottle-tui && go test ./internal/tui/ -run TestCaptures -v`
Expected: build failure — `undefined: newCapturesModel`, `undefined: screenCaptures`.

- [ ] **Step 3: Write minimal implementation**

Create `captures.go` following the shape of `tunnel.go`: a model holding `eng`, `files []controlplane.Capture`, `selected int`, `status string`, `err error`; `Update` handling `capturesListedMsg`, `captureFetchedMsg`, and `j`/`k`/`r` (refresh)/`f` (fetch); `View` rendering a list with the selected row marked using the existing `styleLabel`/`styleDim`/`styleSuccess`/`styleError` from `theme.go`. Two commands:

```go
func fetchCapturesListCmd(eng *engine) tea.Cmd {
	return func() tea.Msg {
		client := eng.clients.get()
		if client == nil {
			return capturesListedMsg{err: errors.New("pair a profile first (screen 2)")}
		}
		files, err := client.Captures(eng.ctx)
		return capturesListedMsg{files: files, err: err}
	}
}

// captureDestination is where fetched captures land. It is created on demand
// so a first fetch on a new laptop needs no setup.
func captureDestination() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home, "bottle-captures")
	return dir, os.MkdirAll(dir, 0o700)
}

func fetchCaptureCmd(eng *engine, name string) tea.Cmd {
	return func() tea.Msg {
		client := eng.clients.get()
		if client == nil {
			return captureFetchedMsg{name: name, err: errors.New("pair a profile first (screen 2)")}
		}
		dir, err := captureDestination()
		if err != nil {
			return captureFetchedMsg{name: name, err: err}
		}
		// Write to a temp file first: a failed digest check must never leave
		// a partial file sitting where a later upload would find it.
		temp, err := os.CreateTemp(dir, ".partial-*")
		if err != nil {
			return captureFetchedMsg{name: name, err: err}
		}
		defer os.Remove(temp.Name())
		if _, err := client.FetchCapture(eng.ctx, name, temp); err != nil {
			temp.Close()
			return captureFetchedMsg{name: name, err: err}
		}
		if err := temp.Close(); err != nil {
			return captureFetchedMsg{name: name, err: err}
		}
		final := filepath.Join(dir, filepath.Base(name))
		if err := os.Rename(temp.Name(), final); err != nil {
			return captureFetchedMsg{name: name, err: err}
		}
		return captureFetchedMsg{name: name, path: final}
	}
}
```

In `app.go`, extend the three declarations at lines 14-33 and then follow `screenWigle` through the rest of the file (sub-model field, constructor, key routing, non-key broadcast, view switch) doing the same for `screenCaptures` in each place:

```go
const (
	screenDashboard screen = iota
	screenPairing
	screenProvision
	screenUpdate
	screenSurvey
	screenTunnel
	screenWigle
	screenCaptures
)

var screenOrder = []screen{screenDashboard, screenPairing, screenProvision, screenUpdate, screenSurvey, screenTunnel, screenWigle, screenCaptures}

var screenTitles = map[screen]string{
	screenDashboard: "1:dashboard",
	screenPairing:   "2:pairing",
	screenProvision: "3:provision",
	screenUpdate:    "4:update",
	screenSurvey:    "5:survey",
	screenTunnel:    "6:tunnel",
	screenWigle:     "7:wigle",
	screenCaptures:  "8:captures",
}
```

In `keys.go`: widen `Screen [7]key.Binding` to `[8]` and add `key.NewBinding(key.WithKeys("8"), key.WithHelp("8", "captures"))`.

- [ ] **Step 4: Run tests to verify they pass**

Run: `cd bottle-tui && go test -race ./... && go vet ./... && go build ./...`
Expected: PASS, vet clean, build OK.

- [ ] **Step 5: Commit**

```bash
git add bottle-tui/internal/tui/
git commit -m "feat(tui): add the captures screen"
```

---

### Task 9: control captures CLI

**Files:**
- Modify: `bottle-tui/main.go`
- Modify: `bottle-tui/main_test.go`

**Interfaces:**
- Consumes: `(*Client).Captures`, `(*Client).FetchCapture`.
- Produces: `go run . control captures list`, `go run . control captures fetch --name <file> [--out <dir>]`.

- [ ] **Step 1: Write the failing test**

```go
func TestControlCapturesRequiresASubcommand(t *testing.T) {
	var out, errOut bytes.Buffer
	if err := run([]string{"control", "captures"}, strings.NewReader(""), &out, &errOut); err == nil {
		t.Fatal("expected an error listing the captures subcommands")
	}
}

func TestControlCapturesFetchRequiresAName(t *testing.T) {
	var out, errOut bytes.Buffer
	err := run([]string{"control", "captures", "fetch"}, strings.NewReader(""), &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "--name") {
		t.Fatalf("error = %v, want it to demand --name", err)
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `cd bottle-tui && go test . -run TestControlCaptures -v`
Expected: FAIL — the current `runControl` reports an unsupported operation rather than these messages.

- [ ] **Step 3: Write minimal implementation**

In `runControl`, add a `captures` case ahead of the existing operation switch, mirroring how `profile` is handled at `main.go:149`:

```go
	if args[0] == "captures" {
		if len(args) < 2 {
			return errors.New("usage: bottle-tui control captures <list|fetch> ...")
		}
		client, err := dialControlPlane(context.Background())
		if err != nil {
			return err
		}
		switch args[1] {
		case "list":
			files, err := client.Captures(context.Background())
			if err != nil {
				return err
			}
			if len(files) == 0 {
				fmt.Fprintln(out, "no captures on the Pi yet")
				return nil
			}
			for _, f := range files {
				fmt.Fprintf(out, "%s\t%d bytes\t%s\n", f.Name, f.SizeBytes, f.ModifiedAt.Format(time.RFC3339))
			}
			return nil
		case "fetch":
			fs := flag.NewFlagSet("fetch", flag.ContinueOnError)
			fs.SetOutput(errOut)
			name := fs.String("name", "", "capture file name, as reported by `captures list`")
			outDir := fs.String("out", "", "destination directory (default ~/bottle-captures)")
			if err := fs.Parse(args[2:]); err != nil {
				return err
			}
			if *name == "" {
				return errors.New("fetch requires --name (see `control captures list`)")
			}
			dir := *outDir
			if dir == "" {
				home, err := os.UserHomeDir()
				if err != nil {
					return err
				}
				dir = filepath.Join(home, "bottle-captures")
			}
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return err
			}
			// Temp file first: a failed digest check must never leave a
			// partial capture where a later upload would find it.
			temp, err := os.CreateTemp(dir, ".partial-*")
			if err != nil {
				return err
			}
			defer os.Remove(temp.Name())
			header, err := client.FetchCapture(context.Background(), *name, temp)
			if err != nil {
				temp.Close()
				return err
			}
			if err := temp.Close(); err != nil {
				return err
			}
			final := filepath.Join(dir, filepath.Base(*name))
			if err := os.Rename(temp.Name(), final); err != nil {
				return err
			}
			fmt.Fprintf(out, "Fetched %s (%d bytes, sha256 %s verified)\n", final, header.SizeBytes, header.SHA256)
			return nil
		default:
			return fmt.Errorf("unsupported captures subcommand %q", args[1])
		}
	}
```

`dialControlPlane` is whatever helper the existing `control` cases already use to load the keyring profile and construct a `*controlplane.Client`; reuse it rather than adding a second construction path.

- [ ] **Step 4: Run tests to verify they pass**

Run: `cd bottle-tui && go test -race ./... && go vet ./...`
Expected: PASS, vet clean.

- [ ] **Step 5: Commit**

```bash
git add bottle-tui/main.go bottle-tui/main_test.go
git commit -m "feat(tui): add control captures list and fetch"
```

---

### Task 10: Version stamping and richer Status

Everything after this is the update half. This task changes no behaviour; it makes the outcome of an update observable.

**Files:**
- Modify: `bottle-agent/main.go`
- Modify: `bottle-agent/internal/controlplane/server.go` (the `Status` struct)
- Modify: `bottle-agent/internal/agent/agent.go`
- Modify: `bottle-agent/internal/agent/agent_test.go`
- Modify: `bottle-tui/internal/controlplane/client.go` (the mirrored `Status` struct)

**Interfaces:**
- Consumes: nothing.
- Produces: `var version = "dev"` in `bottle-agent/main.go`; `Status` gains `Version string`, `ActiveRelease string`, `LastUpdate *UpdateOutcome` where `type UpdateOutcome struct { Version, State, Message string }`; `agent.Handler` gains `SetReleaseInfo(func() (version, active string, last *controlplane.UpdateOutcome))`.

- [ ] **Step 1: Write the failing test**

```go
func TestStatusReportsTheRunningVersionAndLastUpdate(t *testing.T) {
	h, _, _ := newHandler()
	h.SetReleaseInfo(func() (string, string, *controlplane.UpdateOutcome) {
		return "v0.2.0", "v0.2.0", &controlplane.UpdateOutcome{Version: "v0.2.0", State: "succeeded", Message: "activated"}
	})

	status, err := h.Status(context.Background())
	if err != nil {
		t.Fatalf("Status() error = %v", err)
	}
	if status.Version != "v0.2.0" || status.ActiveRelease != "v0.2.0" {
		t.Errorf("status = %#v", status)
	}
	if status.LastUpdate == nil || status.LastUpdate.State != "succeeded" {
		t.Errorf("LastUpdate = %#v", status.LastUpdate)
	}
}

func TestStatusOmitsReleaseInfoWhenUnset(t *testing.T) {
	h, _, _ := newHandler()

	status, err := h.Status(context.Background())
	if err != nil {
		t.Fatalf("Status() error = %v", err)
	}
	if status.Version != "" || status.LastUpdate != nil {
		t.Errorf("status = %#v, want empty release info", status)
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `cd bottle-agent && go test ./internal/agent/ -run TestStatusReports -v`
Expected: build failure — `h.SetReleaseInfo undefined`.

- [ ] **Step 3: Write minimal implementation**

Add to `controlplane.Status`:

```go
	Version       string         `json:"version,omitempty"`
	ActiveRelease string         `json:"active_release,omitempty"`
	LastUpdate    *UpdateOutcome `json:"last_update,omitempty"`
```

```go
// UpdateOutcome is the result of the most recent update attempt, including one
// that rolled back — the laptop cannot see this any other way, because the
// agent restarts mid-update and the original response never arrives.
type UpdateOutcome struct {
	Version string `json:"version"`
	State   string `json:"state"`
	Message string `json:"message"`
}
```

Mirror both into `bottle-tui/internal/controlplane/client.go`'s `Status`. Add the `releaseInfo` func field, `SetReleaseInfo`, and the `Status` population to `agent.Handler`, following the `kismetCredentials` pattern already there. In `bottle-agent/main.go` add `var version = "dev"` at package level and wire `handler.SetReleaseInfo` to report it alongside `host.ActiveRelease()`.

- [ ] **Step 4: Run tests to verify they pass**

Run: `cd bottle-agent && go test -race ./... && go vet ./...` and `cd bottle-tui && go test -race ./... && go vet ./...`
Expected: PASS both, vet clean.

- [ ] **Step 5: Commit**

```bash
git add bottle-agent/ bottle-tui/internal/controlplane/client.go
git commit -m "feat: report agent version and last update outcome in Status"
```

---

### Task 11: Move the agent to the release layout

No update mechanism yet — this makes the destination exist. It is the only task that changes deployment, and existing Pis migrate by re-running the bootstrap.

**Files:**
- Modify: `deploy/bottle-agent.service`
- Modify: `deploy/pi-bootstrap-remote.sh`
- Modify: `deploy/bootstrap-pi.sh`
- Modify: `docs/pi-setup.md`

**Interfaces:**
- Consumes: nothing.
- Produces: on-disk layout `/opt/bottle-agent/releases/<version>/bottle-agent`, `/opt/bottle-agent/current -> releases/<version>`, `/usr/local/bin/bottle-agent -> /opt/bottle-agent/current/bottle-agent`.

- [ ] **Step 1: Change the unit**

In `deploy/bottle-agent.service`:

```ini
ExecStart=/opt/bottle-agent/current/bottle-agent
```

Leave `ConditionPathExists=/etc/bottle-agent/pki/server-cert.pem` as is.

- [ ] **Step 2: Install into the layout**

In `deploy/pi-bootstrap-remote.sh`, replace the step that moves the binary to `/usr/local/bin/bottle-agent` with:

```bash
step "Installing the agent binary into the release layout"
RELEASE="${RELEASE_VERSION:-bootstrap}"
install -d -m 0755 "/opt/bottle-agent/releases/$RELEASE"
install -m 0755 "$SRC_DIR/bottle-agent" "/opt/bottle-agent/releases/$RELEASE/bottle-agent"
ln -sfn "/opt/bottle-agent/releases/$RELEASE" /opt/bottle-agent/current.tmp
mv -Tf /opt/bottle-agent/current.tmp /opt/bottle-agent/current
# The provisioning lifecycle shells out to `bottle-agent configure` by name,
# so PATH must resolve to whichever release is current.
rm -f /usr/local/bin/bottle-agent
ln -sfn /opt/bottle-agent/current/bottle-agent /usr/local/bin/bottle-agent
```

`rm -f` before the symlink matters: on an existing Pi that path is a regular file, and `ln -sfn` would not replace it.

In `deploy/bootstrap-pi.sh`, pass the version through by exporting `RELEASE_VERSION` from `git describe --tags --always --dirty 2>/dev/null || echo bootstrap` and adding it to the `ssh` invocation's environment.

- [ ] **Step 3: Verify the scripts parse**

Run: `bash -n deploy/pi-bootstrap-remote.sh && bash -n deploy/bootstrap-pi.sh && shellcheck deploy/*.sh || true`
Expected: no syntax errors. (`shellcheck` may not be installed; the `bash -n` checks are the gate.)

- [ ] **Step 4: Document the migration**

In `docs/pi-setup.md`, add to the manual path and a short "Migrating an existing Pi" note: re-run `./deploy/bootstrap-pi.sh <user>@<pi>`, which replaces the `/usr/local/bin` file with a symlink and rewrites the unit; the CA, pairings and job state are untouched.

- [ ] **Step 5: Commit**

```bash
git add deploy/ docs/pi-setup.md
git commit -m "feat(deploy): install the agent into a versioned release layout"
```

---

### Task 12: Staged activation with a pending-release marker

**Files:**
- Create: `bottle-agent/internal/lifecycle/pending.go`
- Create: `bottle-agent/internal/lifecycle/pending_test.go`

**Interfaces:**
- Consumes: nothing.
- Produces: `type Pending struct { Version, Previous, JobID string; ActivatedAt time.Time; Attempts int }`, `func LoadPending(path string) (Pending, bool, error)`, `func WritePending(path string, p Pending) error`, `func ClearPending(path string) error`.

- [ ] **Step 1: Write the failing test**

```go
package lifecycle

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPendingRoundTrips(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pending-release.json")
	want := Pending{Version: "v2", Previous: "v1", JobID: "update-1", ActivatedAt: time.Now().UTC().Truncate(time.Second)}

	if err := WritePending(path, want); err != nil {
		t.Fatalf("WritePending() error = %v", err)
	}
	got, ok, err := LoadPending(path)
	if err != nil || !ok {
		t.Fatalf("LoadPending() = %v, %v, %v", got, ok, err)
	}
	if got.Version != want.Version || got.Previous != want.Previous || got.JobID != want.JobID {
		t.Errorf("got %#v, want %#v", got, want)
	}
}

func TestLoadPendingReportsAbsence(t *testing.T) {
	_, ok, err := LoadPending(filepath.Join(t.TempDir(), "absent.json"))
	if err != nil || ok {
		t.Fatalf("LoadPending() = %v, %v, want absent with no error", ok, err)
	}
}

func TestPendingIsOwnerOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pending-release.json")
	if err := WritePending(path, Pending{Version: "v2"}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("mode = %o, want 600", perm)
	}
}

func TestClearPendingIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pending-release.json")
	if err := ClearPending(path); err != nil {
		t.Errorf("ClearPending() on a missing file error = %v, want nil", err)
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `cd bottle-agent && go test ./internal/lifecycle/ -run TestPending -v`
Expected: build failure — `undefined: Pending`.

- [ ] **Step 3: Write minimal implementation**

```go
package lifecycle

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"
)

// Pending records a release that has been activated but not yet proven
// healthy. It exists because activation restarts the agent: the process that
// would run the post-activation health check is the one systemd just killed,
// so verification has to happen at the next start instead.
type Pending struct {
	Version     string    `json:"version"`
	Previous    string    `json:"previous"`
	JobID       string    `json:"job_id"`
	ActivatedAt time.Time `json:"activated_at"`
	// Attempts is incremented before verification runs, so a crash during
	// the health check cannot produce an endless restart loop.
	Attempts int `json:"attempts"`
}

func LoadPending(path string) (Pending, bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Pending{}, false, nil
	}
	if err != nil {
		return Pending{}, false, fmt.Errorf("read pending release: %w", err)
	}
	var p Pending
	if err := json.Unmarshal(data, &p); err != nil {
		return Pending{}, false, fmt.Errorf("decode pending release: %w", err)
	}
	return p, true, nil
}

func WritePending(path string, p Pending) error {
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

func ClearPending(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("clear pending release: %w", err)
	}
	return nil
}
```

- [ ] **Step 4: Run tests to verify they pass**

Run: `cd bottle-agent && go test -race ./internal/lifecycle/ && go vet ./...`
Expected: PASS, vet clean.

- [ ] **Step 5: Commit**

```bash
git add bottle-agent/internal/lifecycle/pending.go bottle-agent/internal/lifecycle/pending_test.go
git commit -m "feat(agent): persist a pending-release marker across restarts"
```

---

### Task 13: Boot-time release verification and rollback

**Files:**
- Create: `bottle-agent/internal/lifecycle/verify.go`
- Create: `bottle-agent/internal/lifecycle/verify_test.go`

**Interfaces:**
- Consumes: `Pending`, `LoadPending`, `WritePending`, `ClearPending`, `Host`.
- Produces: `type Verifier struct{...}`, `func NewVerifier(host Host, jobs Jobs, markerPath string, window time.Duration) *Verifier`, `func (v *Verifier) VerifyPending() (Pending, error)`, `var ErrVerificationAbandoned`.

- [ ] **Step 1: Write the failing test**

```go
func TestVerifyPendingClearsTheMarkerWhenHealthy(t *testing.T) {
	host := newHost()
	path := filepath.Join(t.TempDir(), "pending.json")
	if err := WritePending(path, Pending{Version: "v2", Previous: "v1", JobID: "update-1"}); err != nil {
		t.Fatal(err)
	}
	jobs := NewMemoryJobs()
	v := NewVerifier(host, jobs, path, time.Second)

	if _, err := v.VerifyPending(); err != nil {
		t.Fatalf("VerifyPending() error = %v", err)
	}

	if _, ok, _ := LoadPending(path); ok {
		t.Error("marker still present after a healthy verification")
	}
	job, _ := jobs.Get("update-1")
	if job.State != Succeeded {
		t.Errorf("job = %#v, want succeeded", job)
	}
	if host.rolledBack != 0 {
		t.Errorf("rolled back %d times on a healthy release", host.rolledBack)
	}
}

func TestVerifyPendingRollsBackWhenUnhealthy(t *testing.T) {
	host := newHost()
	host.healthErr = errors.New("kismet is not active")
	host.active = "v2"
	path := filepath.Join(t.TempDir(), "pending.json")
	if err := WritePending(path, Pending{Version: "v2", Previous: "v1", JobID: "update-1"}); err != nil {
		t.Fatal(err)
	}
	jobs := NewMemoryJobs()
	v := NewVerifier(host, jobs, path, 10*time.Millisecond)

	if _, err := v.VerifyPending(); !errors.Is(err, ErrUpdateRolledBack) {
		t.Fatalf("VerifyPending() error = %v, want ErrUpdateRolledBack", err)
	}

	if host.active != "v1" {
		t.Errorf("active = %q, want the previous release restored", host.active)
	}
	if _, ok, _ := LoadPending(path); ok {
		t.Error("marker must be cleared after rolling back")
	}
	job, _ := jobs.Get("update-1")
	if job.State != Failed || !strings.Contains(job.Message, "UPDATE_ROLLED_BACK") {
		t.Errorf("job = %#v", job)
	}
}

func TestVerifyPendingDoesNotRetryAnAbandonedAttempt(t *testing.T) {
	// A marker that already recorded an attempt means verification ran and
	// did not finish — retrying it forever would be a restart loop.
	host := newHost()
	path := filepath.Join(t.TempDir(), "pending.json")
	if err := WritePending(path, Pending{Version: "v2", Previous: "v1", JobID: "update-1", Attempts: 1}); err != nil {
		t.Fatal(err)
	}
	jobs := NewMemoryJobs()
	v := NewVerifier(host, jobs, path, time.Second)

	if _, err := v.VerifyPending(); !errors.Is(err, ErrVerificationAbandoned) {
		t.Fatalf("VerifyPending() error = %v, want ErrVerificationAbandoned", err)
	}
	if _, ok, _ := LoadPending(path); ok {
		t.Error("marker must be cleared rather than retried")
	}
	if host.rolledBack != 0 {
		t.Error("an abandoned verification must not also roll back")
	}
}

func TestVerifyPendingRecordsTheAttemptBeforeChecking(t *testing.T) {
	host := newHost()
	path := filepath.Join(t.TempDir(), "pending.json")
	if err := WritePending(path, Pending{Version: "v2", Previous: "v1", JobID: "update-1"}); err != nil {
		t.Fatal(err)
	}
	var seen int
	host.healthHook = func() { p, _, _ := LoadPending(path); seen = p.Attempts }
	v := NewVerifier(host, NewMemoryJobs(), path, time.Second)

	if _, err := v.VerifyPending(); err != nil {
		t.Fatal(err)
	}
	if seen != 1 {
		t.Errorf("attempts during the health check = %d, want 1 (persisted before checking)", seen)
	}
}

func TestVerifyPendingIsANoOpWithoutAMarker(t *testing.T) {
	host := newHost()
	v := NewVerifier(host, NewMemoryJobs(), filepath.Join(t.TempDir(), "absent.json"), time.Second)

	if _, err := v.VerifyPending(); err != nil {
		t.Errorf("VerifyPending() error = %v, want nil on a normal start", err)
	}
}
```

Add `healthHook func()` to `fakeHost` in `lifecycle_test.go` and call it at the top of `HealthCheck()`.

- [ ] **Step 2: Run test to verify it fails**

Run: `cd bottle-agent && go test ./internal/lifecycle/ -run TestVerifyPending -v`
Expected: build failure — `undefined: NewVerifier`.

- [ ] **Step 3: Write minimal implementation**

```go
package lifecycle

import (
	"errors"
	"fmt"
	"time"
)

// ErrVerificationAbandoned means a pending release was already verified once
// without reaching a conclusion. Retrying would risk a restart loop, so the
// marker is cleared and whatever release is linked keeps running.
var ErrVerificationAbandoned = errors.New("pending release verification abandoned after a prior attempt")

// Verifier runs at agent start, before the control plane serves. It is the
// other half of activation: staging and symlink-flipping happen before a
// restart, and this decides whether that release gets to stay.
type Verifier struct {
	host       Host
	jobs       Jobs
	markerPath string
	window     time.Duration
	interval   time.Duration
}

func NewVerifier(host Host, jobs Jobs, markerPath string, window time.Duration) *Verifier {
	return &Verifier{host: host, jobs: jobs, markerPath: markerPath, window: window, interval: time.Second}
}

func (v *Verifier) VerifyPending() (Pending, error) {
	pending, ok, err := LoadPending(v.markerPath)
	if err != nil || !ok {
		return Pending{}, err
	}
	if pending.Attempts > 0 {
		v.record(pending, Failed, "update verification abandoned; release left as-is")
		return pending, fmt.Errorf("%w (version %s)", ErrVerificationAbandoned, pending.Version)
	}

	// Persist the attempt before checking, so a crash mid-check is visible
	// on the next start rather than repeating forever.
	pending.Attempts++
	if err := WritePending(v.markerPath, pending); err != nil {
		return pending, err
	}

	if err := v.healthy(); err != nil {
		if rollbackErr := v.host.Rollback(pending.Previous); rollbackErr != nil {
			v.record(pending, Failed, fmt.Sprintf("health check failed: %v; rollback failed: %v", err, rollbackErr))
			_ = ClearPending(v.markerPath)
			return pending, fmt.Errorf("rollback failed: %w", rollbackErr)
		}
		v.record(pending, Failed, "UPDATE_ROLLED_BACK: staged release failed health checks; prior release restored")
		_ = ClearPending(v.markerPath)
		return pending, ErrUpdateRolledBack
	}

	v.record(pending, Succeeded, "update activated and verified after restart")
	return pending, ClearPending(v.markerPath)
}

// healthy retries within the window: Kismet and gpsd may still be starting
// when the agent comes back up.
func (v *Verifier) healthy() error {
	deadline := time.Now().Add(v.window)
	var err error
	for {
		if err = v.host.HealthCheck(); err == nil {
			return nil
		}
		if time.Now().Add(v.interval).After(deadline) {
			return err
		}
		time.Sleep(v.interval)
	}
}

func (v *Verifier) record(pending Pending, state State, message string) {
	if pending.JobID == "" {
		return
	}
	job, ok := v.jobs.Get(pending.JobID)
	if !ok {
		job = Job{ID: pending.JobID, Kind: "update", Completed: map[string]bool{}}
	}
	job.State, job.Phase, job.Message = state, "verify", message
	v.jobs.Put(job)
}
```

- [ ] **Step 4: Run tests to verify they pass**

Run: `cd bottle-agent && go test -race ./internal/lifecycle/ && go vet ./...`
Expected: PASS, vet clean.

- [ ] **Step 5: Commit**

```bash
git add bottle-agent/internal/lifecycle/verify.go bottle-agent/internal/lifecycle/verify_test.go bottle-agent/internal/lifecycle/lifecycle_test.go
git commit -m "feat(agent): verify a pending release at start and roll back on failure"
```

---

### Task 14: Apply a pushed release

**Files:**
- Modify: `bottle-agent/internal/lifecycle/lifecycle.go`
- Modify: `bottle-agent/internal/lifecycle/lifecycle_test.go`

**Interfaces:**
- Consumes: `Pending`, `WritePending`, `Host.Stage/Activate/ActiveRelease/Backup`.
- Produces: `type PushedRelease struct { JobID, Version, SHA256 string; Payload []byte }`, `func (u *Updater) ApplyPushed(ctx context.Context, r PushedRelease) (Job, error)`, `func NewPushUpdater(host Host, jobs Jobs, markerPath string) *Updater`.

- [ ] **Step 1: Write the failing test**

```go
func TestApplyPushedStagesAndActivatesAfterDigestCheck(t *testing.T) {
	host := newHost()
	host.active = "v1"
	marker := filepath.Join(t.TempDir(), "pending.json")
	u := NewPushUpdater(host, NewMemoryJobs(), marker)
	payload := []byte("new agent binary")

	job, err := u.ApplyPushed(context.Background(), PushedRelease{
		JobID: "update-1", Version: "v2", SHA256: SHA256(payload), Payload: payload,
	})
	if err != nil {
		t.Fatalf("ApplyPushed() error = %v", err)
	}
	if job.State != Running || job.Phase != "activating" {
		t.Errorf("job = %#v, want running/activating (verification happens after restart)", job)
	}
	if len(host.staged) != 1 || host.staged[0] != "v2" {
		t.Errorf("staged = %#v", host.staged)
	}
	if len(host.activated) != 1 || host.activated[0] != "v2" {
		t.Errorf("activated = %#v", host.activated)
	}
	pending, ok, _ := LoadPending(marker)
	if !ok || pending.Version != "v2" || pending.Previous != "v1" || pending.JobID != "update-1" {
		t.Errorf("pending = %#v, ok = %v", pending, ok)
	}
}

func TestApplyPushedRejectsADigestMismatchBeforeStaging(t *testing.T) {
	host := newHost()
	marker := filepath.Join(t.TempDir(), "pending.json")
	u := NewPushUpdater(host, NewMemoryJobs(), marker)

	_, err := u.ApplyPushed(context.Background(), PushedRelease{
		JobID: "update-2", Version: "v2", SHA256: strings.Repeat("0", 64), Payload: []byte("tampered"),
	})
	if !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("ApplyPushed() error = %v, want ErrDigestMismatch", err)
	}
	if len(host.staged) != 0 {
		t.Errorf("staged a payload that failed its digest: %#v", host.staged)
	}
	if _, ok, _ := LoadPending(marker); ok {
		t.Error("wrote a pending marker for a rejected payload")
	}
}

func TestApplyPushedBacksUpStateBeforeActivating(t *testing.T) {
	host := newHost()
	u := NewPushUpdater(host, NewMemoryJobs(), filepath.Join(t.TempDir(), "pending.json"))
	payload := []byte("binary")

	if _, err := u.ApplyPushed(context.Background(), PushedRelease{
		JobID: "update-3", Version: "v2", SHA256: SHA256(payload), Payload: payload,
	}); err != nil {
		t.Fatal(err)
	}

	if len(host.backups) == 0 {
		t.Error("no backup was taken before activation")
	}
}

func TestApplyPushedRequiresACompleteRequest(t *testing.T) {
	u := NewPushUpdater(newHost(), NewMemoryJobs(), filepath.Join(t.TempDir(), "pending.json"))

	for _, req := range []PushedRelease{
		{Version: "v2", SHA256: "x", Payload: []byte("b")},
		{JobID: "u", SHA256: "x", Payload: []byte("b")},
		{JobID: "u", Version: "v2", Payload: []byte("b")},
	} {
		if _, err := u.ApplyPushed(context.Background(), req); err == nil {
			t.Errorf("ApplyPushed(%#v) error = nil, want a validation error", req)
		}
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `cd bottle-agent && go test ./internal/lifecycle/ -run TestApplyPushed -v`
Expected: build failure — `undefined: NewPushUpdater`.

- [ ] **Step 3: Write minimal implementation**

Add a `markerPath` field to `Updater`, the `NewPushUpdater` constructor (leaving `NewUpdater` and the manifest path untouched for a future signed feed), and:

```go
// PushedRelease is a binary handed over by a paired laptop. The mTLS pairing
// is the trust root here; the digest guards the transfer, not the source.
type PushedRelease struct {
	JobID   string
	Version string
	SHA256  string
	Payload []byte
}

// ApplyPushed verifies, stages, marks and activates. It deliberately returns
// while the job is still running: activating restarts this process, so the
// outcome is decided by Verifier.VerifyPending at the next start and reported
// through Status.
func (u *Updater) ApplyPushed(ctx context.Context, r PushedRelease) (Job, error) {
	if r.JobID == "" || r.Version == "" || r.SHA256 == "" || len(r.Payload) == 0 {
		return Job{}, errors.New("pushed release requires job id, version, digest, and payload")
	}
	if prior, ok := u.jobs.Get(r.JobID); ok && prior.State == Succeeded {
		return prior, nil
	}
	job := Job{ID: r.JobID, Kind: "update", State: Running, Phase: "verify_digest", Completed: map[string]bool{}}
	u.jobs.Put(job)

	if SHA256(r.Payload) != r.SHA256 {
		return u.fail(job, "verify_digest", ErrDigestMismatch)
	}
	preserved := []string{"/var/lib/bottle-agent", "/var/lib/bottle-agent/exports", "/var/log/bottle-agent", "/etc/bottle-agent/config.yaml"}
	if err := u.host.Backup(preserved); err != nil {
		return u.fail(job, "backup", err)
	}
	previous := u.host.ActiveRelease()
	if err := u.host.Stage(r.Version, r.Payload); err != nil {
		return u.fail(job, "stage", err)
	}
	// The marker must exist before the symlink flips: if power is lost
	// between the two, the next start finds a marker for a release that is
	// not current, verifies it, and reconciles.
	if err := WritePending(u.markerPath, Pending{Version: r.Version, Previous: previous, JobID: r.JobID, ActivatedAt: time.Now().UTC()}); err != nil {
		return u.fail(job, "stage", err)
	}
	job.State, job.Phase, job.Message = Running, "activating", "release staged; restarting to verify"
	u.jobs.Put(job)
	if err := u.host.Activate(r.Version); err != nil {
		_ = ClearPending(u.markerPath)
		return u.fail(job, "activate", err)
	}
	return job, nil
}
```

Note that `Host.Stage` must write the binary executable for the new layout — update `host.Stage` to write `release.bin` as `bottle-agent` with mode `0o755`, and adjust `host_test.go` accordingly.

**On duplication with the manifest path:** the spec calls for a shared `applyRelease` used by both `Run` (manifest) and `ApplyPushed`. After writing `ApplyPushed`, compare it to `Run`: the backup → stage → activate sequence is common, the digest source and the post-activation half are not. Extract the common middle into an unexported `applyRelease(job Job, version string, payload []byte) (Job, error)` and have both call it. If the extraction leaves either caller contorted, leave them separate and say so in the commit message — a forced abstraction over two callers is worse than the repetition.

- [ ] **Step 4: Run tests to verify they pass**

Run: `cd bottle-agent && go test -race ./... && go vet ./...`
Expected: PASS, vet clean.

- [ ] **Step 5: Commit**

```bash
git add bottle-agent/internal/lifecycle/ bottle-agent/internal/host/
git commit -m "feat(agent): stage and activate a pushed release"
```

---

### Task 15: agent_push op and boot verification wiring

**Files:**
- Modify: `bottle-agent/internal/controlplane/server.go` (`handle`)
- Modify: `bottle-agent/internal/controlplane/server_test.go`
- Modify: `bottle-agent/internal/agent/agent.go` (replace the `Update` stub)
- Modify: `bottle-agent/internal/agent/agent_test.go`
- Modify: `bottle-agent/main.go` (run the verifier before serving)
- Modify: `bottle-agent/main_test.go`

**Interfaces:**
- Consumes: `ReceiveBlob`, `lifecycle.PushedRelease`, `lifecycle.Verifier`.
- Produces: `Handler` gains `PushRelease(ctx context.Context, version, sha256 string, payload []byte) (lifecycle.Job, error)`; wire protocol op `agent_push`.

- [ ] **Step 1: Write the failing test**

In `server_test.go`:

```go
func TestAgentPushRejectsAnOversizedDeclaration(t *testing.T) {
	client, cleanup := newTestConnection(t, &fakeHandler{})
	defer cleanup()

	payload, _ := json.Marshal(map[string]any{"version": "v2", "size_bytes": (256 << 20) + 1, "sha256": strings.Repeat("a", 64)})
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
	client, cleanup := newTestConnection(t, &fakeHandler{})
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

func TestAgentPushStreamsThePayloadToTheHandler(t *testing.T) {
	binary := []byte("agent binary bytes")
	handler := &fakeHandler{}
	client, cleanup := newTestConnection(t, handler)
	defer cleanup()

	payload, _ := json.Marshal(map[string]any{"version": "v2", "size_bytes": len(binary), "sha256": digestOf(binary)})
	if err := client.enc.Encode(wireMessage{Type: "request", Version: protocolVersion, ID: "push-3",
		Op: "agent_push", Confirm: true, Payload: payload}); err != nil {
		t.Fatal(err)
	}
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
```

In `agent_test.go`:

```go
func TestUpdateIsNoLongerAStub(t *testing.T) {
	h, _, _ := newHandler()

	_, err := h.PushRelease(context.Background(), "v2", "deadbeef", []byte("binary"))
	if err != nil && strings.Contains(err.Error(), "not implemented") {
		t.Fatalf("PushRelease still reports the old stub error: %v", err)
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `cd bottle-agent && go test ./internal/controlplane/ ./internal/agent/ -run 'TestAgentPush|TestUpdateIsNoLonger' -v`
Expected: build failure — `undefined: PushRelease`, and no `agent_push` case.

- [ ] **Step 3: Write minimal implementation**

Add to `handle`, alongside the `capture_fetch` block:

```go
		if req.Op == "agent_push" {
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
			if err := enc.Encode(wireMessage{Type: "response", ID: req.ID, OK: true}); err != nil {
				return
			}
			// The decoder buffers ahead, so the first bytes of the binary may
			// already be inside it.
			var payload bytes.Buffer
			source := io.MultiReader(dec.Buffered(), stream)
			if err := ReceiveBlob(source, header.SizeBytes, header.SHA256, &payload); err != nil {
				_ = enc.Encode(wireMessage{Type: "response", ID: req.ID, OK: false, Error: err.Error()})
				return
			}
			job, err := s.handler.PushRelease(context.Background(), pushed.Version, header.SHA256, payload.Bytes())
			body, _ := json.Marshal(job)
			m := wireMessage{Type: "response", ID: req.ID, OK: err == nil, Payload: body}
			if err != nil {
				m.Error = err.Error()
			}
			_ = enc.Encode(m)
			return
		}
```

with `const maxPushBytes = 256 << 20` near the other constants, and `PushRelease` added to the `Handler` interface. The `fakeHandler` in `server_test.go` gains `pushedVersion string`, `pushedPayload []byte`, and:

```go
func (h *fakeHandler) PushRelease(_ context.Context, version, _ string, payload []byte) (lifecycle.Job, error) {
	h.pushedVersion, h.pushedPayload = version, payload
	return lifecycle.Job{ID: "update-" + version, State: lifecycle.Running, Phase: "activating"}, nil
}
```

In `agent.go`, replace the `Update` stub body with a delegation to a `*lifecycle.Updater` created via `NewPushUpdater`, and add:

```go
func (h *Handler) PushRelease(ctx context.Context, version, sha256Hex string, payload []byte) (lifecycle.Job, error) {
	if h.updater == nil {
		return lifecycle.Job{}, errors.New("no updater is configured")
	}
	return h.updater.ApplyPushed(ctx, lifecycle.PushedRelease{
		JobID: "update-" + version, Version: version, SHA256: sha256Hex, Payload: payload,
	})
}
```

Keep `Update` as the typed-JSON entry point that now returns a clear "use agent_push" error rather than the old stub text, and update the doc comment on `Handler` that describes the stub.

In `main.go`, before `controlplane.Listen`, run the verifier and log its outcome:

```go
	verifier := lifecycle.NewVerifier(h, jobs, filepath.Join(p.stateDir, "pending-release.json"), 60*time.Second)
	if pending, err := verifier.VerifyPending(); err != nil {
		// A rolled-back or abandoned update is a normal, reportable outcome,
		// not a reason to refuse to start.
		fmt.Fprintf(os.Stderr, "pending release %s: %v\n", pending.Version, err)
	}
```

- [ ] **Step 4: Run tests to verify they pass**

Run: `cd bottle-agent && go test -race ./... && go vet ./... && GOOS=linux GOARCH=arm64 go build -o /dev/null .`
Expected: PASS, vet clean, cross-compile OK.

- [ ] **Step 5: Commit**

```bash
git add bottle-agent/
git commit -m "feat(agent): accept a pushed release over the control plane"
```

---

### Task 16: Laptop-side push with reconnect polling

**Files:**
- Modify: `bottle-tui/internal/controlplane/client.go`
- Modify: `bottle-tui/internal/controlplane/client_test.go`
- Create: `bottle-tui/internal/release/build.go`
- Create: `bottle-tui/internal/release/build_test.go`

**Interfaces:**
- Consumes: `SendBlob`, `Status`, `UpdateOutcome`.
- Produces: `func (c *Client) PushRelease(ctx context.Context, version string, payload []byte) (provisioncontrol.Job, error)`, `func (c *Client) AwaitRestart(ctx context.Context, want string, poll, timeout time.Duration) (Status, error)`, `func release.Build(ctx context.Context, repoRoot string) (version string, payload []byte, err error)`.

- [ ] **Step 1: Write the failing test**

```go
// bottle-tui/internal/controlplane/client_test.go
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

	status, err := srv.client.AwaitRestart(context.Background(), "v2", 10*time.Millisecond, 2*time.Second)
	if err != nil {
		t.Fatalf("AwaitRestart() error = %v", err)
	}
	if status.Version != "v2" {
		t.Errorf("status = %#v", status)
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

	_, err := srv.client.AwaitRestart(context.Background(), "v2", 10*time.Millisecond, 100*time.Millisecond)
	if err == nil {
		t.Fatal("AwaitRestart() error = nil, want a timeout")
	}
	if !strings.Contains(err.Error(), "v2") {
		t.Errorf("error = %v, want it to name the version that never arrived", err)
	}
}
```

If `client_test.go` has no `startFakePi` helper, write one: a `net.Listener` wrapped in `tls.NewListener` with the same TLS 1.3 mTLS configuration the real server requires, using the PKI helpers already in that package's tests, which performs the hello/hello_ack exchange and then passes each decoded request to the supplied callback. Return a struct exposing `client *Client` and `Close()`.

```go
// bottle-tui/internal/release/build_test.go
func TestBuildRejectsAMissingRepo(t *testing.T) {
	if _, _, err := Build(context.Background(), filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Fatal("Build() error = nil, want an error when bottle-agent is not there")
	}
}

func TestBuildProducesAVersionAndBinary(t *testing.T) {
	// Uses the real repo root: this is the one place the toolchain itself is
	// under test, and it is fast because the agent has no dependencies.
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	version, payload, err := Build(context.Background(), root)
	if err != nil {
		t.Fatalf("Build() error = %v", err)
	}
	if version == "" {
		t.Error("Build() returned an empty version")
	}
	if len(payload) == 0 {
		t.Error("Build() returned an empty binary")
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `cd bottle-tui && go test ./internal/controlplane/ ./internal/release/ -run 'TestPushRelease|TestAwaitRestart|TestBuild' -v`
Expected: build failure — `undefined: PushRelease`, package `release` does not exist.

- [ ] **Step 3: Write minimal implementation**

`release.Build` runs, from `<repoRoot>/bottle-agent`:

```go
version := gitDescribe(ctx, repoRoot) // "git describe --tags --always --dirty", else UTC timestamp
cmd := exec.CommandContext(ctx, "go", "build",
	"-ldflags", "-X main.version="+version,
	"-o", outputPath, ".")
cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH=arm64")
```

then reads the produced file. `PushRelease` follows `FetchCapture`'s shape: open, hello, send the request with `Confirm: true` and a `BlobHeader{SizeBytes, SHA256}` plus `version`, read the ack, `SendBlob` the payload, then decode the final job response. `AwaitRestart` polls `Status` on the given interval until `ActiveRelease == want`, treating dial failures as "still restarting" rather than errors, and returns a timeout error naming the wanted version.

- [ ] **Step 4: Run tests to verify they pass**

Run: `cd bottle-tui && go test -race ./... && go vet ./... && go build ./...`
Expected: PASS, vet clean, build OK.

- [ ] **Step 5: Commit**

```bash
git add bottle-tui/internal/controlplane/ bottle-tui/internal/release/
git commit -m "feat(tui): build and push an agent release, then await the restart"
```

---

### Task 17: Update screen and CLI drive the push

**Files:**
- Modify: `bottle-tui/internal/tui/update.go`
- Modify: `bottle-tui/internal/tui/app_test.go` (or a new `update_test.go`)
- Modify: `bottle-tui/main.go` (the `control update` path)
- Modify: `bottle-tui/main_test.go`

**Interfaces:**
- Consumes: `release.Build`, `(*Client).PushRelease`, `(*Client).AwaitRestart`.
- Produces: no new exported API.

- [ ] **Step 1: Write the failing test**

```go
func TestUpdateViewReportsEachPhase(t *testing.T) {
	m := newUpdateModel(&engine{clients: &clientHolder{}})

	m, _ = m.Update(updateBuiltMsg{version: "v2", size: 9 << 20})
	if !strings.Contains(m.View(), "v2") {
		t.Errorf("view does not show the built version:\n%s", m.View())
	}

	m, _ = m.Update(updatePushedMsg{})
	if !strings.Contains(strings.ToLower(m.View()), "restart") {
		t.Errorf("view does not explain the expected restart:\n%s", m.View())
	}

	m, _ = m.Update(updateVerifiedMsg{version: "v2", state: "succeeded"})
	if !strings.Contains(m.View(), "succeeded") {
		t.Errorf("view does not report the verified outcome:\n%s", m.View())
	}
}

func TestUpdateViewSurfacesARollback(t *testing.T) {
	m := newUpdateModel(&engine{clients: &clientHolder{}})
	m, _ = m.Update(updateVerifiedMsg{version: "v2", state: "failed", message: "UPDATE_ROLLED_BACK: staged release failed health checks; prior release restored"})

	if !strings.Contains(m.View(), "UPDATE_ROLLED_BACK") {
		t.Errorf("a rollback must be visible, not swallowed:\n%s", m.View())
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `cd bottle-tui && go test ./internal/tui/ -run TestUpdateView -v`
Expected: build failure — `undefined: updateBuiltMsg`.

- [ ] **Step 3: Write minimal implementation**

Rework `update.go` around the new flow: `b` builds (`release.Build`), the existing confirm modal still requires retyping the version, then push → `updatePushedMsg` → `AwaitRestart` → `updateVerifiedMsg` carrying `Status.LastUpdate`. Version now comes from the build, so the existing version text input becomes read-only display and the channel input is removed.

```go
type updateBuiltMsg struct {
	version string
	size    int64
	err     error
}
type updatePushedMsg struct{ err error }
type updateVerifiedMsg struct {
	version string
	state   string
	message string
	err     error
}

func buildReleaseCmd(eng *engine) tea.Cmd {
	return func() tea.Msg {
		root, err := os.Getwd() // bottle-tui runs from the repo; Build walks up to the module root
		if err != nil {
			return updateBuiltMsg{err: err}
		}
		version, payload, err := release.Build(eng.ctx, filepath.Dir(root))
		if err != nil {
			return updateBuiltMsg{err: err}
		}
		eng.stageRelease(version, payload) // held in the engine until the confirm modal returns
		return updateBuiltMsg{version: version, size: int64(len(payload))}
	}
}

func awaitRestartCmd(eng *engine, version string) tea.Cmd {
	return func() tea.Msg {
		client := eng.clients.get()
		if client == nil {
			return updateVerifiedMsg{version: version, err: errors.New("no paired profile loaded")}
		}
		status, err := client.AwaitRestart(eng.ctx, version, 2*time.Second, 120*time.Second)
		if err != nil {
			return updateVerifiedMsg{version: version, err: err}
		}
		if status.LastUpdate == nil {
			return updateVerifiedMsg{version: status.ActiveRelease, state: "unknown"}
		}
		return updateVerifiedMsg{version: status.ActiveRelease, state: status.LastUpdate.State, message: status.LastUpdate.Message}
	}
}
```

`View` renders whichever phase the model is in and must never swallow `updateVerifiedMsg.message` — a rollback is the one outcome the operator most needs to see.

In `main.go`, `control update` gains the same sequence: build, require `--confirm`, push, await, print the outcome and exit non-zero on a rollback.

- [ ] **Step 4: Run tests to verify they pass**

Run: `cd bottle-tui && go test -race ./... && go vet ./... && go build ./...`
Expected: PASS, vet clean, build OK.

- [ ] **Step 5: Commit**

```bash
git add bottle-tui/
git commit -m "feat(tui): drive agent updates by pushing a locally built binary"
```

---

### Task 18: Documentation

**Files:**
- Modify: `README.md`
- Modify: `docs/integration-status.md`
- Modify: `docs/pi-provision-update-test.md`
- Modify: `docs/pi-setup.md`

- [ ] **Step 1: Update the README**

- TUI screen table: add `8 Captures`; update the Tunnel/Update rows.
- Day-to-day section: document `control captures list|fetch` and the `~/bottle-captures/` default.
- WiGLE section: replace the "captures still have to be fetched by hand" wording with the fetch → upload flow, keeping the `kismetdb_to_wiglecsv` note for non-wardrive captures.
- Known gaps: remove the update stub and capture-fetch entries; keep the hardware-verification caveat.
- Security model: state plainly that `agent_push` installs root-run code on the Pi, gated on the paired client certificate plus explicit confirmation.

- [ ] **Step 2: Update the working docs**

- `docs/integration-status.md`: add `internal/captures`, `internal/release`, the blob transport, and the boot verifier to the module map; correct the "Update is a stub" paragraph.
- `docs/pi-setup.md`: the release layout and the migration note (from Task 11) plus where captures live.
- `docs/pi-provision-update-test.md`: add hardware steps — fetch a capture and `diff` it against the file on the Pi; push an update and confirm `Status.version` changes; push a deliberately broken binary (e.g. a truncated file) and confirm the Pi comes back on the previous release with state, logs, exports and configuration intact, reporting `UPDATE_ROLLED_BACK`.

- [ ] **Step 3: Verify the whole tree**

Run:
```bash
(cd bottle-agent && go test -race ./... && go vet ./... && GOOS=linux GOARCH=arm64 go build -o /dev/null .)
(cd bottle-tui && go test -race ./... && go vet ./... && go build ./...)
git diff --check
```
Expected: all PASS, vet clean, no whitespace errors.

- [ ] **Step 4: Commit**

```bash
git add README.md docs/
git commit -m "docs: cover capture retrieval and pushed updates"
```

---

## Notes for the executor

- **The `json.Decoder` buffering trap appears three times** (Task 5, Task 6, Task 15). Any time raw bytes follow a JSON message on the same connection, read from `io.MultiReader(dec.Buffered(), conn)`. Reading the connection directly silently drops the first bytes of every transfer, and the symptom is a digest mismatch that looks like corruption.
- **`bottle-agent` must stay dependency-free.** If a task seems to need a library, it does not.
- **Task 11 is the only deployment-affecting change.** Everything before it is safe to ship independently; the Pi needs a bootstrap re-run before Tasks 15-17 can work on hardware.
- Hardware behaviour (real `systemctl`, real radios, real GPS) is never covered by these tests. Do not claim an update or capture-fetch works on hardware until `docs/pi-provision-update-test.md` has been run against the real Pi.
