package library

import (
	"path/filepath"
	"testing"
)

// TestRescanKeepsScrape is the M3.1 regression test: after an online scrape,
// a rescan (full + directory-level) must not wipe the scraped metadata;
// NFO values still win over scraped ones; locked items are untouched.
func TestRescanKeepsScrape(t *testing.T) {
	svc := newTestService(t)
	root := t.TempDir()
	movieDir := filepath.Join(root, "Interstellar (2014)")
	writeFile(t, filepath.Join(movieDir, "Interstellar.2014.mkv"), "data")
	showDir := filepath.Join(root, "Dark (2017)", "Season 1")
	writeFile(t, filepath.Join(showDir, "Dark.S01E01.mkv"), "data")

	lib, err := svc.CreateLibrary("All", "mixed", "normal", []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ScanLibrary(lib.ID); err != nil {
		t.Fatal(err)
	}
	items, total, _ := svc.ListItems(ListQuery{LibraryID: lib.ID})
	if total != 2 {
		t.Fatalf("items = %d", total)
	}
	var movieID, showID int64
	for _, it := range items {
		if it.Type == "movie" {
			movieID = it.ID
		} else {
			showID = it.ID
		}
	}

	// Simulate an online scrape.
	if err := svc.ApplyScrape(movieID, ScrapeData{
		Name: "星际穿越", Overview: "穿越虫洞", TmdbID: "123", ImdbID: "tt0816692",
		Year: 2014, PremiereDate: "2014-11-07", Rating: 8.7,
	}); err != nil {
		t.Fatal(err)
	}
	show, _ := svc.GetItem(showID, 0)
	if len(show.Children) != 1 {
		t.Fatalf("seasons = %d", len(show.Children))
	}
	season, _ := svc.GetItem(show.Children[0].ID, 0)
	if len(season.Children) != 1 {
		t.Fatalf("episodes = %d", len(season.Children))
	}
	epID := season.Children[0].ID
	svc.UpdateEpisodeMeta(epID, "秘密", "第一集简介", "2017-12-01")

	// Full rescan + directory-level rescan must keep scraped values.
	if _, err := svc.ScanLibrary(lib.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ScanLibraryPath(lib.ID, movieDir); err != nil {
		t.Fatal(err)
	}
	movie, _ := svc.GetItem(movieID, 0)
	if movie.Name != "星际穿越" || movie.Overview != "穿越虫洞" || movie.TmdbID != "123" || movie.ImdbID != "tt0816692" || movie.Year != 2014 {
		t.Fatalf("scrape wiped by rescan: %+v", movie.Item)
	}
	ep, _ := svc.GetItem(epID, 0)
	if ep.Name != "秘密" || ep.Overview != "第一集简介" {
		t.Fatalf("episode scrape wiped: %+v", ep.Item)
	}

	// NFO still wins over scraped values.
	writeFile(t, filepath.Join(movieDir, "movie.nfo"),
		`<movie><title>NFO标题</title><year>2015</year><plot>NFO简介</plot><uniqueid type="tmdb">999</uniqueid></movie>`)
	if _, err := svc.ScanLibrary(lib.ID); err != nil {
		t.Fatal(err)
	}
	movie, _ = svc.GetItem(movieID, 0)
	if movie.Name != "NFO标题" || movie.Overview != "NFO简介" || movie.Year != 2015 {
		t.Fatalf("NFO did not win: %+v", movie.Item)
	}
	// NFO without imdbid must not clear the scraped imdb id.
	if movie.ImdbID != "tt0816692" {
		t.Fatalf("imdb cleared by NFO: %+v", movie.Item)
	}

	// Locked items are untouched by scans and scrapes.
	if err := svc.SetLocked(movieID, true); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(movieDir, "movie.nfo"),
		`<movie><title>改后标题</title><year>2016</year></movie>`)
	if _, err := svc.ScanLibrary(lib.ID); err != nil {
		t.Fatal(err)
	}
	movie, _ = svc.GetItem(movieID, 0)
	if movie.Name != "NFO标题" || movie.Year != 2015 {
		t.Fatalf("locked item changed by scan: %+v", movie.Item)
	}
	if err := svc.ApplyScrape(movieID, ScrapeData{Name: "不该写入"}); err == nil {
		t.Fatal("ApplyScrape on locked item should fail")
	}
}
