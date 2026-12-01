package library

import (
	"os"
	"path/filepath"
	"testing"
)

// TestNFOWriteRoundTrip: written NFO must parse back with the same values.
func TestNFOWriteRoundTrip(t *testing.T) {
	svc := newTestService(t)
	root := t.TempDir()
	movieDir := filepath.Join(root, "Interstellar (2014)")
	writeFile(t, filepath.Join(movieDir, "Interstellar.2014.mkv"), "data")

	lib, err := svc.CreateLibrary("Films", "movie", "normal", []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ScanLibrary(lib.ID); err != nil {
		t.Fatal(err)
	}
	items, _, _ := svc.ListItems(ListQuery{LibraryID: lib.ID})
	id := items[0].ID
	if err := svc.ApplyScrape(id, ScrapeData{
		Name: "星际穿越", Overview: "穿越虫洞", TmdbID: "123", ImdbID: "tt0816692",
		Year: 2014, PremiereDate: "2014-11-07", Rating: 8.7,
		Genres: []string{"科幻"}, Studios: []string{"传奇影业"},
		People: []ScrapedPerson{{Name: "马修·麦康纳", TmdbID: "11", Role: "Actor", Character: "库珀"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc.WriteNFOForItem(id); err != nil {
		t.Fatal(err)
	}
	nfoPath := filepath.Join(movieDir, "movie.nfo")
	if _, err := os.Stat(nfoPath); err != nil {
		t.Fatalf("movie.nfo not written: %v", err)
	}
	nfo := ParseNFO(nfoPath)
	if nfo == nil {
		t.Fatal("written NFO does not parse")
	}
	if nfo.Title != "星际穿越" || nfo.Plot != "穿越虫洞" || nfo.TmdbID != "123" || nfo.ImdbID != "tt0816692" || nfo.Year != 2014 {
		t.Fatalf("round trip mismatch: %+v", nfo)
	}
	if len(nfo.Genres) != 1 || nfo.Genres[0] != "科幻" || len(nfo.Actors) != 1 || nfo.Actors[0].Name != "马修·麦康纳" || nfo.Actors[0].Character != "库珀" {
		t.Fatalf("genres/actors mismatch: %+v", nfo)
	}

	// Delete the DB-side title, rescan: the written NFO restores it.
	if _, err := svc.db().Exec(`UPDATE items SET name = 'x', overview = '', tmdb_id = '' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ScanLibrary(lib.ID); err != nil {
		t.Fatal(err)
	}
	detail, _ := svc.GetItem(id, 0)
	if detail.Name != "星际穿越" || detail.TmdbID != "123" {
		t.Fatalf("NFO rescan did not restore: %+v", detail.Item)
	}
}
