package library

import "testing"

func TestHiddenResumeFilter(t *testing.T) {
	h := HiddenResume{}
	h.Hide(2)
	h.Hide(2) // idempotent
	items := []ItemSummary{{Item: Item{ID: 1}}, {Item: Item{ID: 2}}, {Item: Item{ID: 3}}}
	got := h.FilterSummaries(items)
	if len(got) != 2 || got[0].ID != 1 || got[1].ID != 3 {
		t.Fatalf("filtered = %+v", got)
	}
	h.Unhide(2)
	if h.IsHidden(2) || len(h.IDs()) != 0 {
		t.Fatal("unhide failed")
	}
	if len(items) != 3 {
		t.Fatal("original slice mutated")
	}
}
