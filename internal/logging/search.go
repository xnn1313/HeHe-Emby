package logging

// Batch 7: log search with keyword filter and time cursor pagination
// over the ring buffer. Cursor is the UnixNano of the last returned
// entry; pass it back to fetch older entries.

import (
	"strings"
	"time"
)

// SearchQuery filters buffered log entries.
type SearchQuery struct {
	Module  string
	Level   string
	Keyword string    // case-insensitive substring of message
	Before  time.Time // cursor: only entries strictly before this
	Limit   int       // default 100, max 500
}

// SearchResult is one page, newest first.
type SearchResult struct {
	Entries    []Entry `json:"entries"`
	NextCursor int64   `json:"nextCursor,omitempty"` // UnixNano, 0 = no more
}

// Search returns matching entries newest-first.
func (m *Manager) Search(q SearchQuery) SearchResult {
	m.mu.Lock()
	defer m.mu.Unlock()
	limit := q.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	kw := strings.ToLower(q.Keyword)
	var out []Entry
	var next int64
	for i := len(m.ring) - 1; i >= 0; i-- {
		e := m.ring[i]
		if !q.Before.IsZero() && !e.Time.Before(q.Before) {
			continue
		}
		if q.Module != "" && e.Module != q.Module {
			continue
		}
		if q.Level != "" && !strings.EqualFold(e.Level, q.Level) {
			continue
		}
		if kw != "" && !strings.Contains(strings.ToLower(e.Message), kw) {
			continue
		}
		if len(out) == limit {
			next = out[len(out)-1].Time.UnixNano()
			break
		}
		out = append(out, e)
	}
	if out == nil {
		out = []Entry{}
	}
	return SearchResult{Entries: out, NextCursor: next}
}
