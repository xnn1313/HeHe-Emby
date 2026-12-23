package playstate

import (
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
