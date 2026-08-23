package tui

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/mikeflynn/wifi-water-bottle/bottle-tui/internal/controlplane"
)

// capturesModel lists Kismet capture files on the Pi and fetches the
// selected one to the laptop.
type capturesModel struct {
	eng      *engine
	files    []controlplane.Capture
	selected int
	fetching bool
	status   string
	err      error
}

func newCapturesModel(eng *engine) capturesModel {
	return capturesModel{eng: eng}
}

// capturesListedMsg carries the result of listing capture files on the Pi.
// files is already newest-first, as returned by the Pi; it is never
// re-sorted here.
type capturesListedMsg struct {
	files []controlplane.Capture
	err   error
}

// captureFetchedMsg reports the outcome of fetching one capture file. On
// success path is the final on-disk location; on failure err is set and no
// file was left behind at path.
type captureFetchedMsg struct {
	name string
	path string
	err  error
}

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

func (m capturesModel) Update(msg tea.Msg) (capturesModel, tea.Cmd) {
	switch msg := msg.(type) {
	case capturesListedMsg:
		m.fetching = false
		m.err = msg.err
		if msg.err != nil {
			return m, nil
		}
		m.files = msg.files
		if m.selected >= len(m.files) {
			m.selected = 0
		}
		return m, nil
	case captureFetchedMsg:
		m.fetching = false
		m.err = msg.err
		if msg.err != nil {
			m.status = ""
			return m, nil
		}
		m.status = msg.path
		return m, nil
	case tea.KeyMsg:
		switch msg.String() {
		case "j":
			if m.selected < len(m.files)-1 {
				m.selected++
			}
			return m, nil
		case "k":
			if m.selected > 0 {
				m.selected--
			}
			return m, nil
		case "r":
			m.fetching = false
			m.err = nil
			return m, fetchCapturesListCmd(m.eng)
		case "f":
			if m.eng.clients.get() == nil || len(m.files) == 0 || m.selected >= len(m.files) {
				return m, nil
			}
			m.fetching = true
			m.err = nil
			m.status = ""
			return m, fetchCaptureCmd(m.eng, m.files[m.selected].Name)
		}
	}
	return m, nil
}

func (m capturesModel) Focused() bool { return false }

func (m capturesModel) View() string {
	out := styleTitle.Render("Captures") + "\n\n"
	out += styleDim.Render("[r] refresh  [f] fetch selected  [j/k] move") + "\n\n"

	if len(m.files) == 0 {
		// Don't stack this hint on top of an error: when a fetch or list
		// attempt has already failed, the error line below says enough on
		// its own and a generic "no captures" line under it would just be
		// noise (or, worse, look like an unrelated second problem).
		if m.err == nil {
			out += styleDim.Render("no captures listed yet — press r to list, or pair a profile first (screen 2) if unpaired")
		}
	} else {
		for i, f := range m.files {
			marker := "  "
			if i == m.selected {
				marker = "> "
			}
			line := fmt.Sprintf("%s%s", marker, f.Name)
			if i == m.selected {
				line = styleLabel.Render(line)
			}
			out += line + "\n"
		}
	}

	if m.fetching {
		out += "\n" + styleWarn.Render("fetching...")
	}
	if m.status != "" {
		out += "\n" + styleSuccess.Render("saved to: "+m.status)
	}
	if m.err != nil {
		out += "\n" + styleError.Render(m.err.Error())
	}
	return out
}
