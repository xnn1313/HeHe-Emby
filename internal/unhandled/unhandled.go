// Package unhandled counts Emby-compatible routes that clients called but
// this server does not implement yet (in-memory for M0).
package unhandled

import (
	"sort"
	"sync"
	"time"
)

// Stat is one unimplemented route's counters.
type Stat struct {
	Route   string    `json:"route"`
	Count   int64     `json:"count"`
	LastHit time.Time `json:"last_hit"`
}

// Tracker records unhandled route hits.
type Tracker struct {
	mu    sync.Mutex
	stats map[string]*Stat
}

// New creates an empty tracker.
func New() *Tracker { return &Tracker{stats: map[string]*Stat{}} }

// Record notes one hit on a route.
func (t *Tracker) Record(route string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	s, ok := t.stats[route]
	if !ok {
		s = &Stat{Route: route}
		t.stats[route] = s
	}
	s.Count++
	s.LastHit = time.Now()
}

// List returns stats sorted by count descending.
func (t *Tracker) List() []Stat {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]Stat, 0, len(t.stats))
	for _, s := range t.stats {
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Count > out[j].Count })
	return out
}
