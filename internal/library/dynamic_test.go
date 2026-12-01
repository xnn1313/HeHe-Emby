package library

import (
	"os"
	"path/filepath"
	"testing"

	"hehe-emby/internal/store"
)

func TestDynamicAndMerge(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := NewService(store.NewHolder(st))

	mkLib := func(name, movie string) *Library {
		md := filepath.Join(dir, name)
		os.MkdirAll(filepath.Join(md, movie+" (2020)"), 0o755)
		os.WriteFile(filepath.Join(md, movie+" (2020)", movie+".2020.mkv"), []byte("x"), 0o644)
		lib, err := svc.CreateLibrary(name, "movie", "normal", []string{md})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.ScanLibrary(lib.ID); err != nil {
			t.Fatal(err)
		}
		return lib
	}
	libA := mkLib("A", "Same Film")
	libB := mkLib("B", "Same Film")

	// Give both copies the same TMDB id + rating via scrape-apply.
	for _, lib := range []*Library{libA, libB} {
		items, _, err := svc.ListItems(ListQuery{LibraryID: lib.ID})
		if err != nil || len(items) != 1 {
			t.Fatalf("lib %d items = %v, %v", lib.ID, items, err)
		}
		err = svc.ApplyScrape(items[0].ID, ScrapeData{Name: "Same Film", TmdbID: "42", Rating: 8.5, Year: 2020, Genres: []string{"Drama"}})
		if err != nil {
			t.Fatal(err)
		}
	}

	// Merge: two copies collapse into one with also_in.
	merged, total, err := svc.ListItems(ListQuery{Merge: true, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || len(merged) != 1 || len(merged[0].AlsoIn) != 1 {
		t.Fatalf("merged = %+v total=%d", merged, total)
	}

	// Dynamic library by genre+rating.
	dyn, err := svc.CreateDynamicLibrary("High rated drama", DynamicRules{Genres: []string{"Drama"}, RatingMin: 8})
	if err != nil {
		t.Fatal(err)
	}
	if dyn.ItemCount != 1 {
		t.Fatalf("dynamic count = %d, want 1 (merged)", dyn.ItemCount)
	}
	items, total, err := svc.ListItems(ParseDynamicRulesMust(t, dyn.DynamicRules).ToQuery(0, 10, 0))
	if err != nil || total != 1 || len(items) != 1 {
		t.Fatalf("dynamic items = %v total=%d err=%v", items, total, err)
	}
	// Rules that match nothing.
	none, err := svc.DynamicCount(DynamicRules{RatingMin: 9.9})
	if err != nil || none != 0 {
		t.Fatalf("none = %d, %v", none, err)
	}
}

func ParseDynamicRulesMust(t *testing.T, raw string) DynamicRules {
	t.Helper()
	r, ok := ParseDynamicRules(raw)
	if !ok {
		t.Fatalf("bad rules %q", raw)
	}
	return r
}
