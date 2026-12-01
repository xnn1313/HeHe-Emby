// Package playstate tracks in-progress playbacks (shared by the web
// layer and the Telegram bot).
package playstate

import "sync"

// Entry is one active playback.
type Entry struct {
	UserID    int64
	UserName  string
	ItemID    int64
	ItemName  string
	SessionID string
}

// Tracker is a concurrency-safe playback registry.
type Tracker struct {
	mu      sync.Mutex
	playing map[int64]map[string]Entry // userID -> sessionKey -> entry
}

// New builds a tracker.
func New() *Tracker {
	return &Tracker{playing: map[int64]map[string]Entry{}}
}

// Track registers a playback; false when the user's limit is reached.
func (t *Tracker) Track(e Entry, maxConcurrent int) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	m := t.playing[e.UserID]
	if m == nil {
		m = map[string]Entry{}
		t.playing[e.UserID] = m
	}
	if _, exists := m[e.SessionID]; exists {
		return true
	}
	if maxConcurrent > 0 && len(m) >= maxConcurrent {
		return false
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

// Counts returns active playback counts per user.
func (t *Tracker) Counts() map[int64]int {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := map[int64]int{}
	for uid, m := range t.playing {
		out[uid] = len(m)
	}
	return out
}

// All returns every active playback.
func (t *Tracker) All() []Entry {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := []Entry{}
	for _, m := range t.playing {
		for _, e := range m {
			out = append(out, e)
		}
	}
	return out
}
