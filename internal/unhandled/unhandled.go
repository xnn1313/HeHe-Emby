// Package unhandled counts Emby-compatible routes that clients called but
// this server does not implement yet (in-memory for M0).
package unhandled

import (
	"sort"
	"strconv"
	"strings"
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

// Normalize collapses id-like path segments (numeric, lib-N, long hex)
// to {id} so statistics group by route template, not per item.
func Normalize(route string) string {
	method, path, found := strings.Cut(route, " ")
	if !found {
		method, path = "", route
	}
	segs := strings.Split(path, "/")
	for i, seg := range segs {
		if isIDSegment(seg) {
			segs[i] = "{id}"
		}
	}
	if method == "" {
		return strings.Join(segs, "/")
	}
	return method + " " + strings.Join(segs, "/")
}

func isIDSegment(seg string) bool {
	if seg == "" {
		return false
	}
	if strings.HasPrefix(seg, "lib-") {
		_, err := strconv.ParseInt(seg[4:], 10, 64)
		return err == nil
	}
	if _, err := strconv.ParseInt(seg, 10, 64); err == nil {
		return true
	}
	if len(seg) >= 16 {
		hexish := true
		for _, c := range seg {
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' || c == '-') {
				hexish = false
				break
			}
		}
		return hexish
	}
	return false
}

// Record notes one hit on a route (normalized to its template).
func (t *Tracker) Record(route string) {
	route = Normalize(route)
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.stats) >= 500 {
		if _, ok := t.stats[route]; !ok {
			return // cap: don't grow unbounded on junk paths
		}
	}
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
