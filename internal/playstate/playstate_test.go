package playstate

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestTrackerTTLExpiryAndRefresh(t *testing.T) {
	tr := New()
	tr.TTL = 60 * time.Millisecond
	if !tr.Track(Entry{UserID: 1, ItemID: 10, SessionID: "a"}, 1) {
		t.Fatal("first track rejected")
	}
	if tr.Track(Entry{UserID: 1, ItemID: 11, SessionID: "b"}, 1) {
		t.Fatal("second track should hit limit 1")
	}
	// Refresh keeps the slot alive past the original TTL.
	time.Sleep(40 * time.Millisecond)
	if !tr.Track(Entry{UserID: 1, ItemID: 10, SessionID: "a"}, 1) {
		t.Fatal("refresh rejected")
	}
	time.Sleep(40 * time.Millisecond)
	if tr.Track(Entry{UserID: 1, ItemID: 11, SessionID: "b"}, 1) {
		t.Fatal("refreshed entry expired too early")
	}
	// No more reports: slot frees after TTL (crashed client).
	time.Sleep(80 * time.Millisecond)
	if !tr.Track(Entry{UserID: 1, ItemID: 11, SessionID: "b"}, 1) {
		t.Fatal("expired entry still holds the slot")
	}
	if got := tr.Counts()[1]; got != 1 {
		t.Fatalf("counts = %d, want 1", got)
	}
	tr.Untrack(1, "b")
	if got := tr.Counts()[1]; got != 0 {
		t.Fatalf("counts after untrack = %d, want 0", got)
	}
}

// Batch 5 detail fields: refresh overwrites with non-zero reports,
// Paused always takes the latest, StartedAt is set once.
func TestTrackerDetailFieldsRefresh(t *testing.T) {
	tr := New()
	start := time.Date(2026, 12, 23, 18, 0, 0, 0, time.UTC)
	if !tr.Track(Entry{
		UserID: 1, UserName: "bob", ItemID: 10, ItemName: "Movie", SessionID: "a",
		BitrateBps: 8_000_000, Container: "mkv", PositionTicks: 100,
		RuntimeTicks: 36_000_000_000, Paused: false, StartedAt: start,
		Client: "VidHub", Device: "iPad",
	}, 0) {
		t.Fatal("first track rejected")
	}
	// Progress report: new position + paused, container/client
	// omitted (zero), a later StartedAt must not replace the first.
	if !tr.Track(Entry{
		UserID: 1, ItemID: 10, SessionID: "a",
		PositionTicks: 200, Paused: true, StartedAt: start.Add(time.Hour),
	}, 0) {
		t.Fatal("refresh rejected")
	}
	all := tr.All()
	if len(all) != 1 {
		t.Fatalf("all = %d entries, want 1", len(all))
	}
	e := all[0]
	if e.PositionTicks != 200 || !e.Paused {
		t.Errorf("position/paused = %d/%v, want 200/true", e.PositionTicks, e.Paused)
	}
	if e.Container != "mkv" || e.Client != "VidHub" || e.Device != "iPad" ||
		e.BitrateBps != 8_000_000 || e.RuntimeTicks != 36_000_000_000 || e.ItemName != "Movie" {
		t.Errorf("zero report blanked detail fields: %+v", e)
	}
	if !e.StartedAt.Equal(start) {
		t.Errorf("StartedAt = %v, want first-set %v", e.StartedAt, start)
	}
	// Unpause + new bitrate/container overwrite.
	if !tr.Track(Entry{
		UserID: 1, ItemID: 10, SessionID: "a",
		BitrateBps: 4_000_000, Container: "mp4", Paused: false,
	}, 0) {
		t.Fatal("second refresh rejected")
	}
	e = tr.All()[0]
	if e.Paused || e.BitrateBps != 4_000_000 || e.Container != "mp4" {
		t.Errorf("latest report not applied: %+v", e)
	}
	if e.PositionTicks != 200 {
		t.Errorf("position = %d, want kept 200", e.PositionTicks)
	}
	// StartedAt auto-stamps on first track when not reported.
	if !tr.Track(Entry{UserID: 2, ItemID: 11, SessionID: "b"}, 0) {
		t.Fatal("track without StartedAt rejected")
	}
	for _, e := range tr.All() {
		if e.SessionID == "b" && e.StartedAt.IsZero() {
			t.Error("StartedAt not stamped on first track")
		}
	}
	// JSON tags are snake_case across the whole entry.
	b, _ := json.Marshal(all[0])
	for _, k := range []string{`"user_id"`, `"item_name"`, `"session_id"`, `"last_seen"`,
		`"bitrate_bps"`, `"container"`, `"position_ticks"`, `"runtime_ticks"`,
		`"paused"`, `"started_at"`, `"client"`, `"device"`} {
		if !strings.Contains(string(b), k) {
			t.Errorf("entry JSON %s missing %s", b, k)
		}
	}
}
