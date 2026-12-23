// Package playstate tracks in-progress playbacks (shared by the web
// layer and the Telegram bot).
package playstate

import (
	"sync"
	"time"
)

// DefaultTTL is how long a playback entry survives without a progress
// report. Clients that crash without sending Stopped release their
// concurrent-playback slot after this instead of leaking it forever.
const DefaultTTL = 4 * time.Hour

// Entry is one active playback.
type Entry struct {
	UserID    int64     `json:"user_id"`
	UserName  string    `json:"user_name"`
	ItemID    int64     `json:"item_id"`
	ItemName  string    `json:"item_name"`
	SessionID string    `json:"session_id"`
	LastSeen  time.Time `json:"last_seen"`
	// Playback detail reported by the client (batch 5). Zero means
	// not reported; a refresh only overwrites with non-zero values,
	// except Paused, which always takes the latest report.
	BitrateBps    int64     `json:"bitrate_bps"`
	Container     string    `json:"container"`
	PositionTicks int64     `json:"position_ticks"`
	RuntimeTicks  int64     `json:"runtime_ticks"`
	Paused        bool      `json:"paused"`
	StartedAt     time.Time `json:"started_at"`
	Client        string    `json:"client"`
	Device        string    `json:"device"`
}

// Tracker is a concurrency-safe playback registry with TTL expiry.
type Tracker struct {
	mu      sync.Mutex
	playing map[int64]map[string]Entry // userID -> sessionKey -> entry
	// TTL overrides DefaultTTL when > 0 (tests use a short value).
	TTL time.Duration
	now func() time.Time
}

// New builds a tracker.
func New() *Tracker {
	return &Tracker{playing: map[int64]map[string]Entry{}, now: time.Now}
}

func (t *Tracker) ttl() time.Duration {
	if t.TTL > 0 {
		return t.TTL
	}
	return DefaultTTL
}

func (t *Tracker) clock() time.Time {
	if t.now != nil {
		return t.now()
	}
	return time.Now()
}

// pruneLocked drops expired entries. Caller holds mu.
func (t *Tracker) pruneLocked() {
	cutoff := t.clock().Add(-t.ttl())
	for uid, m := range t.playing {
		for k, e := range m {
			if e.LastSeen.Before(cutoff) {
				delete(m, k)
			}
		}
		if len(m) == 0 {
			delete(t.playing, uid)
		}
	}
}

// Track registers or refreshes a playback; false when the user's limit
// is reached by other (non-expired) sessions.
func (t *Tracker) Track(e Entry, maxConcurrent int) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneLocked()
	m := t.playing[e.UserID]
	if m == nil {
		m = map[string]Entry{}
		t.playing[e.UserID] = m
	}
	if existing, exists := m[e.SessionID]; exists {
		existing.LastSeen = t.clock()
		if e.UserName != "" {
			existing.UserName = e.UserName
		}
		if e.ItemID != 0 {
			existing.ItemID = e.ItemID
		}
		if e.ItemName != "" {
			existing.ItemName = e.ItemName
		}
		// Detail fields: non-zero reports overwrite, zero keeps the
		// last reported value (a progress report that omits the
		// container must not blank it). Paused is the exception:
		// bool cannot distinguish "not reported", callers always
		// send it, so the latest report wins. StartedAt is set
		// once and never overwritten by a refresh.
		if e.BitrateBps != 0 {
			existing.BitrateBps = e.BitrateBps
		}
		if e.Container != "" {
			existing.Container = e.Container
		}
		if e.PositionTicks != 0 {
			existing.PositionTicks = e.PositionTicks
		}
		if e.RuntimeTicks != 0 {
			existing.RuntimeTicks = e.RuntimeTicks
		}
		existing.Paused = e.Paused
		if existing.StartedAt.IsZero() && !e.StartedAt.IsZero() {
			existing.StartedAt = e.StartedAt
		}
		if e.Client != "" {
			existing.Client = e.Client
		}
		if e.Device != "" {
			existing.Device = e.Device
		}
		m[e.SessionID] = existing
		return true
	}
	if maxConcurrent > 0 && len(m) >= maxConcurrent {
		return false
	}
	e.LastSeen = t.clock()
	if e.StartedAt.IsZero() {
		e.StartedAt = e.LastSeen
	}
	m[e.SessionID] = e
	return true
}

// Untrack removes a playback.
func (t *Tracker) Untrack(userID int64, sessionID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if m := t.playing[userID]; m != nil {
		delete(m, sessionID)
	}
}

// Counts returns active playback counts per user (expired excluded).
func (t *Tracker) Counts() map[int64]int {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneLocked()
	out := map[int64]int{}
	for uid, m := range t.playing {
		out[uid] = len(m)
	}
	return out
}

// All returns every active playback (expired excluded).
func (t *Tracker) All() []Entry {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneLocked()
	out := []Entry{}
	for _, m := range t.playing {
		for _, e := range m {
			out = append(out, e)
		}
	}
	return out
}
