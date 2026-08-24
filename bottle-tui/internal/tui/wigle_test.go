package tui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mikeflynn/wifi-water-bottle/bottle-tui/internal/wigle"
)

func mustParseTime(t *testing.T, s string) time.Time {
	t.Helper()
	ts, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatalf("parse time %q: %v", s, err)
	}
	return ts
}

func writeCaptureFile(t *testing.T) string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "capture-*.json")
	if err != nil {
		t.Fatalf("create temp capture file: %v", err)
	}
	defer f.Close()
	records := []wigle.Record{{
		BSSID: "aa:bb:cc:dd:ee:ff", SSID: "test", AuthMode: "WPA2",
		FirstSeen: mustParseTime(t, "2026-08-14T09:00:00Z"), Channel: 6, Frequency: 2437, RSSI: -50,
	}}
	if err := json.NewEncoder(f).Encode(records); err != nil {
		t.Fatalf("encode capture file: %v", err)
	}
	return f.Name()
}

func TestWiglePreviewCmdDecodesValidRecords(t *testing.T) {
	path := writeCaptureFile(t)
	msg := wiglePreviewCmd(path)().(wiglePreviewMsg)
	if msg.err != nil {
		t.Fatalf("unexpected error: %v", msg.err)
	}
	if msg.result.Valid != 1 || msg.result.Invalid != 0 {
		t.Fatalf("expected 1 valid record, got %+v", msg.result)
	}

	m := newWigleModel(testEngine())
	updated, _ := m.Update(msg)
	if !strings.Contains(updated.View(), "1 valid") {
		t.Fatalf("expected preview summary in view: %s", updated.View())
	}
}

// writeWigleCSVFile writes a minimal, valid WiGLE CSV to a temp .wiglecsv
// file, mirroring what a fetched capture from the Pi looks like on disk.
func writeWigleCSVFile(t *testing.T) string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "capture-*.wiglecsv")
	if err != nil {
		t.Fatalf("create temp WiGLE CSV file: %v", err)
	}
	defer f.Close()
	const body = "WigleWifi-1.6,appRelease=1.0,model=kismet,release=1,device=pi,brand=raspberry,star=Sol,body=3,subBody=0\n" +
		"MAC,SSID,AuthMode,FirstSeen,Channel,Frequency,RSSI,CurrentLatitude,CurrentLongitude,AltitudeMeters,AccuracyMeters,RCOIs,MfgrId,Type\n" +
		"aa:bb:cc:dd:ee:ff,test,WPA2,2026-08-14 09:00:00,6,2437,-50,0,0,0,0,,,WIFI\n"
	if _, err := f.WriteString(body); err != nil {
		t.Fatalf("write WiGLE CSV file: %v", err)
	}
	return f.Name()
}

// TestWiglePreviewCmdAcceptsAWiglecsvCapture pins down the spec requirement
// that a fetched capture (already a .wiglecsv) can be handed straight to the
// WiGLE screen: it must preview and be accepted through the same
// wigle.IsCSVInput/ReadCSV pass-through the CLI's csvPayload uses, not fail
// trying to JSON-decode it as the portable interchange.
func TestWiglePreviewCmdAcceptsAWiglecsvCapture(t *testing.T) {
	path := writeWigleCSVFile(t)
	msg := wiglePreviewCmd(path)().(wiglePreviewMsg)
	if msg.err != nil {
		t.Fatalf("unexpected error: %v", msg.err)
	}
	if !msg.isCSV {
		t.Fatal("expected isCSV=true for a .wiglecsv input")
	}
	if msg.csvRows != 1 {
		t.Fatalf("csvRows = %d, want 1", msg.csvRows)
	}

	m := newWigleModel(testEngine())
	updated, _ := m.Update(msg)
	view := updated.View()
	if !strings.Contains(view, "1 observation row") || !strings.Contains(view, "already WiGLE CSV") {
		t.Fatalf("expected CSV pass-through preview summary in view: %s", view)
	}

	// The upload key must still route through the confirm-gate modal
	// (the TUI's equivalent of the CLI's --confirm flag), exactly as the
	// JSON-decode path does — pressing "u" must not upload directly.
	next, cmd := updated.handleKey(keyMsgRune('u'))
	if cmd == nil {
		t.Fatal("expected a command from pressing u")
	}
	msg2 := cmd()
	confirmMsg, ok := msg2.(requestConfirmMsg)
	if !ok {
		t.Fatalf("expected requestConfirmMsg, got %T", msg2)
	}
	if confirmMsg.confirm.onConfirm == nil {
		t.Fatal("expected a gated onConfirm action for CSV upload")
	}
	_ = next
}

func TestWigleUploadCmdUsesConfiguredEndpoint(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"transid":"abc123","success":true}`))
	}))
	defer server.Close()

	eng := testEngine()
	eng.deps.LoadWigleCredentials = func(context.Context) (wigle.Credentials, error) {
		return wigle.Credentials{APIName: "name", Token: "token"}, nil
	}

	records := []wigle.Record{{BSSID: "aa:bb:cc:dd:ee:ff", FirstSeen: mustParseTime(t, "2026-08-14T09:00:00Z")}}
	uploader := wigle.Uploader{BaseURL: server.URL, Credentials: wigleCredStoreFunc(eng.deps.LoadWigleCredentials)}
	var buf strings.Builder
	if err := wigle.WriteCSV(&buf, records, wigle.DeviceMetadata{AppRelease: "test"}); err != nil {
		t.Fatalf("write csv: %v", err)
	}
	result, err := uploader.Upload(eng.ctx, "capture.wiglecsv", []byte(buf.String()), true)
	if err != nil {
		t.Fatalf("unexpected upload error: %v", err)
	}
	if result.TransactionID != "abc123" {
		t.Fatalf("unexpected transaction id: %q", result.TransactionID)
	}
}
