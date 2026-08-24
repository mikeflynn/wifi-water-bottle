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
