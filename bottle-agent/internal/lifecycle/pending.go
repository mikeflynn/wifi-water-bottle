package lifecycle

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	return atomicWriteJSON(path, p)
}

// atomicWriteJSON marshals v and writes it to path via a temp file plus
// rename, fsyncing both the file and its parent directory. This is the
// pattern both Pending and Outcome rely on: a power loss or kill mid-write
// must leave the previous file (or none) intact, not truncated, and the
// rename itself must survive a power cut, not just a process crash.
func atomicWriteJSON(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func ClearPending(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("clear pending release: %w", err)
	}
	return nil
}
