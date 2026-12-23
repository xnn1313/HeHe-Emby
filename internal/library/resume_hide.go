package library

// Batch 9: hide-from-continue-watching. Hiding never deletes play
// progress; unhiding restores the entry. Storage: table
// user_hidden_resume(user_id, item_id, hidden_at) created by the
// integrating migration; helpers here are storage-agnostic.

import "sort"

// HiddenResume is one user's hidden item IDs.
type HiddenResume map[int64]bool

// Hide marks an item hidden (idempotent).
func (h HiddenResume) Hide(itemID int64) { h[itemID] = true }

// Unhide restores an item (idempotent).
func (h HiddenResume) Unhide(itemID int64) { delete(h, itemID) }

// IsHidden reports whether the item is hidden.
func (h HiddenResume) IsHidden(itemID int64) bool { return h[itemID] }

// IDs returns hidden IDs sorted, for SQL IN clauses / API output.
func (h HiddenResume) IDs() []int64 {
	out := make([]int64, 0, len(h))
	for id, on := range h {
		if on {
			out = append(out, id)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// FilterSummaries drops hidden items from a resume list while keeping
// order; progress data on the items is untouched.
func (h HiddenResume) FilterSummaries(items []ItemSummary) []ItemSummary {
	if len(h) == 0 {
		return items
	}
	out := items[:0:0]
	for _, it := range items {
		if !h[it.ID] {
			out = append(out, it)
		}
	}
	return out
}

// ResumeHiddenClause is the SQL fragment excluding hidden items.
// Append to the ResumeItemsVisible WHERE clause; binds userID once.
const ResumeHiddenClause = ` AND i.id NOT IN (SELECT item_id FROM user_hidden_resume WHERE user_id = ?)`

// HiddenResumeDDL is the migration statement for the storage table.
const HiddenResumeDDL = `CREATE TABLE IF NOT EXISTS user_hidden_resume (
	user_id INTEGER NOT NULL,
	item_id INTEGER NOT NULL,
	hidden_at INTEGER NOT NULL,
	PRIMARY KEY (user_id, item_id)
)`
