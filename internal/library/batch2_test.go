package library

import (
	"fmt"
	"testing"
)

// TestBatch2ListQueryClampAndFilters: Limit>500 clamps (not resets),
// filtered TotalRecordCount, multi-type/recursive/user-state filters.
func TestBatch2ListQueryClampAndFilters(t *testing.T) {
	svc := newTestService(t)
	lib, err := svc.CreateLibrary("Big", "movie", "normal", []string{t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	// Insert 150 movies directly (scan would need 150 dirs).
	for i := 0; i < 150; i++ {
		_, err := svc.db().Exec(`INSERT INTO items(library_id, type, name, sort_name, year, path, created_at, updated_at, original_name)
			VALUES (?, 'movie', ?, ?, ?, ?, ?, ?, ?)`,
			lib.ID, fmt.Sprintf("Movie %03d", i), fmt.Sprintf("movie %03d", i),
			2000+i%25, fmt.Sprintf("/m/%d", i), int64(1000+i), int64(1000+i), fmt.Sprintf("Original %03d", i))
		if err != nil {
			t.Fatal(err)
		}
	}
	items, total, err := svc.ListItems(ListQuery{LibraryID: lib.ID, Limit: 9999})
	if err != nil || total != 150 || len(items) != 150 {
		t.Fatalf("clamp: len=%d total=%d err=%v (reset-to-100 regression?)", len(items), total, err)
	}
	// Filtered total: year 2000 appears for i%25==0 -> 6 items.
	items, total, err = svc.ListItems(ListQuery{LibraryID: lib.ID, Years: []int{2000}, Limit: 2})
	if err != nil || total != 6 || len(items) != 2 {
		t.Fatalf("years filter: len=%d total=%d err=%v", len(items), total, err)
	}
	// Original-title search.
	items, total, err = svc.ListItems(ListQuery{LibraryID: lib.ID, Search: "Original 042"})
	if err != nil || total != 1 || items[0].Name != "Movie 042" {
		t.Fatalf("original search: total=%d err=%v", total, err)
	}
	// Sort by created descending + explicit ascending override.
	items, _, _ = svc.ListItems(ListQuery{LibraryID: lib.ID, Sort: "created", Limit: 1})
	if items[0].Name != "Movie 149" {
		t.Fatalf("created desc first = %s", items[0].Name)
	}
	asc := false
	items, _, _ = svc.ListItems(ListQuery{LibraryID: lib.ID, Sort: "created", SortDesc: &asc, Limit: 1})
	if items[0].Name != "Movie 000" {
		t.Fatalf("created asc first = %s", items[0].Name)
	}
	// User-state filter with no user_data rows: unplayed = all, played = none.
	unplayed := false
	_, total, _ = svc.ListItems(ListQuery{LibraryID: lib.ID, UserID: 7, IsPlayed: &unplayed})
	if total != 150 {
		t.Fatalf("unplayed total = %d", total)
	}
	played := true
	_, total, _ = svc.ListItems(ListQuery{LibraryID: lib.ID, UserID: 7, IsPlayed: &played})
	if total != 0 {
		t.Fatalf("played total = %d", total)
	}
}
