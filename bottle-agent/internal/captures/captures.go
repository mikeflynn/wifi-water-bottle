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
	// "." and ".." survive filepath.Base unchanged, so they need naming
	// explicitly — otherwise they fall through to the listing check and
	// report the wrong error.
	if name == "" || name == "." || name == ".." ||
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

	handle, err := os.Open(resolved)
	if err != nil {
		return nil, File{}, fmt.Errorf("open capture %q: %w", name, err)
	}
	return handle, match, nil
}
