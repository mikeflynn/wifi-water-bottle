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
	"syscall"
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
// Independent gates, because this is the only place a remote string reaches
// the filesystem: the name must be a bare filename, it must appear in the
// current listing, the opened file must still resolve inside the configured
// directory (which a symlink could otherwise defeat), and the final open
// refuses to follow a symlink at all (which closes the race between the two
// checks above and the open itself).
func (s Store) Open(name string) (io.ReadCloser, File, error) {
	// "." and ".." survive filepath.Base unchanged, so they need naming
	// explicitly — otherwise they fall through to the listing check and
	// report the wrong error.
	//
	// A NUL is rejected here too, explicitly: os.Open would truncate at it,
	// so without this check the name would silently match a shorter real
	// entry instead of failing the way a bogus name should.
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, 0) ||
		name != filepath.Base(name) || strings.ContainsRune(name, os.PathSeparator) || filepath.IsAbs(name) {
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

	// O_NOFOLLOW closes the TOCTOU window between the EvalSymlinks check above
	// and this open: if the final path component became (or already was) a
	// symlink, the kernel refuses it outright instead of following it.
	// Deliberately applied to path (the unresolved, client-derived name),
	// not resolved: the whole point is to reject path if the kernel finds a
	// symlink there at open time, no matter what EvalSymlinks(path) reported
	// a moment earlier — opening resolved instead would silently follow
	// exactly the substitution this is meant to catch.
	handle, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, File{}, fmt.Errorf("open capture %q: %w", name, err)
	}
	return handle, match, nil
}
