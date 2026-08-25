package lifecycle

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
)

// Outcome is the last update's terminal verdict, persisted so it survives
// the restart that decided it. Verifier.record writes one at every terminal
// decision (succeeded, rolled back, no-previous-release, abandoned,
// activation-never-happened): the job store alone isn't enough, because the
// laptop has no stable way to know which job ID to ask about — it only
// knows the version it pushed, and this is what main.go's release-info
// reader turns into controlplane.UpdateOutcome for Status.
type Outcome struct {
	Version string `json:"version"`
	State   string `json:"state"`
	Message string `json:"message"`
}

// LoadOutcome reads the last-recorded update outcome. A missing file is not
// an error: it means no update has ever concluded on this Pi.
func LoadOutcome(path string) (Outcome, bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Outcome{}, false, nil
	}
	if err != nil {
		return Outcome{}, false, fmt.Errorf("read update outcome: %w", err)
	}
	var o Outcome
	if err := json.Unmarshal(data, &o); err != nil {
		return Outcome{}, false, fmt.Errorf("decode update outcome: %w", err)
	}
	return o, true, nil
}

// writeOutcome persists o atomically, mirroring WritePending's durability
// guarantees: a crash or power loss mid-write must never corrupt or lose the
// previously recorded outcome.
func writeOutcome(path string, o Outcome) error {
	return atomicWriteJSON(path, o)
}
