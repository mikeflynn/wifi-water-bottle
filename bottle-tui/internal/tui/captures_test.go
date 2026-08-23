package tui

import (
	"errors"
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
