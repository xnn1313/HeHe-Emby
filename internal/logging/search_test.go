package logging

import (
	"testing"
	"time"
)

func TestSearchKeywordAndCursor(t *testing.T) {
	m := New("info", nil)
	base := time.Unix(1000, 0)
	for i := 0; i < 5; i++ {
		msg := "scan done"
		if i%2 == 0 {
			msg = "scrape failed"
		}
		m.ring = append(m.ring, Entry{Time: base.Add(time.Duration(i) * time.Second), Level: "INFO", Module: "library", Message: msg})
	}
	r := m.Search(SearchQuery{Keyword: "FAILED", Limit: 2})
	if len(r.Entries) != 2 || r.NextCursor == 0 {
		t.Fatalf("page1 = %+v", r)
	}
	r2 := m.Search(SearchQuery{Keyword: "failed", Before: time.Unix(0, r.NextCursor), Limit: 2})
	if len(r2.Entries) != 1 || r2.NextCursor != 0 {
		t.Fatalf("page2 = %+v", r2)
	}
	if got := m.Search(SearchQuery{Module: "nope"}); len(got.Entries) != 0 {
		t.Fatalf("module filter = %+v", got)
	}
}
