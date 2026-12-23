package library

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Batch 4b: transactional scan writes. A failure anywhere in the round
// (here: triggers aborting DELETE and INSERT on item_files) must roll
// back the whole round — no partial additions, no partial deletions.
func TestScanTransactionalRollback(t *testing.T) {
	svc := newTestService(t)
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "Film A 2001.mkv"), "a")
	writeFile(t, filepath.Join(root, "Film B 2002.mkv"), "b")
	lib, err := svc.CreateLibrary("Films", "movie", "normal", []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ScanLibrary(lib.ID); err != nil {
		t.Fatal(err)
	}

	// Round 2 would add C and delete B; abort the DELETE.
	os.Remove(filepath.Join(root, "Film B 2002.mkv"))
	writeFile(t, filepath.Join(root, "Film C 2003.mkv"), "c")
	if _, err := svc.db().Exec(`CREATE TRIGGER fail_delete BEFORE DELETE ON item_files
		BEGIN SELECT RAISE(ABORT, 'boom-delete'); END`); err != nil {
		t.Fatal(err)
	}
	scan, err := svc.ScanLibrary(lib.ID)
	if err == nil || scan.Status != "failed" {
		t.Fatalf("scan = %+v, %v; want failed with error", scan, err)
	}
	items, total, _ := svc.ListItems(ListQuery{LibraryID: lib.ID})
	if total != 2 {
		t.Fatalf("items after rolled-back round = %d, want 2 (A+B, no C)", total)
	}
	for _, it := range items {
		if it.Name == "Film C" {
			t.Fatalf("Film C leaked from rolled-back round: %+v", items)
		}
	}
	var status string
	if err := svc.db().QueryRow(`SELECT status FROM scans ORDER BY id DESC LIMIT 1`).Scan(&status); err != nil || status != "failed" {
		t.Fatalf("scan row status = %q, %v; want failed", status, err)
	}
	svc.db().Exec(`DROP TRIGGER fail_delete`)
	scan, err = svc.ScanLibrary(lib.ID)
	if err != nil || scan.Added != 1 || scan.Removed != 1 {
		t.Fatalf("retry scan = %+v, %v; want added=1 removed=1", scan, err)
	}

	// Round 3: abort an INSERT mid-round; the earlier-sorted addition
	// in the same round must not survive either.
	writeFile(t, filepath.Join(root, "Aaa Film 2004.mkv"), "d")
	writeFile(t, filepath.Join(root, "Zzz BOOM 2005.mkv"), "e")
	if _, err := svc.db().Exec(`CREATE TRIGGER fail_insert BEFORE INSERT ON item_files
		WHEN NEW.path LIKE '%BOOM%' BEGIN SELECT RAISE(ABORT, 'boom-insert'); END`); err != nil {
		t.Fatal(err)
	}
	scan, err = svc.ScanLibrary(lib.ID)
	if err == nil || scan.Status != "failed" {
		t.Fatalf("scan = %+v, %v; want failed with error", scan, err)
	}
	_, total, _ = svc.ListItems(ListQuery{LibraryID: lib.ID})
	if total != 2 {
		t.Fatalf("items after insert-rollback = %d, want 2 (A+C only)", total)
	}
	svc.db().Exec(`DROP TRIGGER fail_insert`)
	scan, err = svc.ScanLibrary(lib.ID)
	if err != nil || scan.Added != 2 {
		t.Fatalf("retry scan = %+v, %v; want added=2", scan, err)
	}
}

// Batch 4b: symlinked dirs/files are followed, cycles and duplicate
// links do not double-count, and a broken media symlink blocks
// deletions (delete protection) until it is removed.
func TestScanSymlinks(t *testing.T) {
	svc := newTestService(t)
	external := t.TempDir()
	writeFile(t, filepath.Join(external, "Show", "Season 1", "Show.S01E01.mkv"), "ep1")
	writeFile(t, filepath.Join(external, "MovieDir", "Movie.2020.mkv"), "m")
	writeFile(t, filepath.Join(external, "loose.mkv"), "loose")
	// Cycle inside the show tree.
	if err := os.Symlink(filepath.Join(external, "Show"),
		filepath.Join(external, "Show", "Season 1", "up")); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	for link, target := range map[string]string{
		"ShowLink":  filepath.Join(external, "Show"),
		"ShowAgain": filepath.Join(external, "Show"), // duplicate link
		"MovieDir":  filepath.Join(external, "MovieDir"),
		"Loose.mkv": filepath.Join(external, "loose.mkv"),
		"Loop":      root, // cycle to the root itself
	} {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	lib, err := svc.CreateLibrary("Mixed", "mixed", "readonly", []string{root})
	if err != nil {
		t.Fatal(err)
	}
	scan, err := svc.ScanLibrary(lib.ID)
	if err != nil || scan.Status != "done" || scan.Added != 3 {
		t.Fatalf("scan = %+v, %v; want done/added=3", scan, err)
	}
	items, total, _ := svc.ListItems(ListQuery{LibraryID: lib.ID})
	if total != 3 {
		t.Fatalf("items = %d (%+v), want 3 (series+movie+loose)", total, items)
	}
	for _, it := range items {
		if it.Type == "series" && it.ChildCount != 1 {
			t.Fatalf("series child count = %d, want 1 season (no dupes)", it.ChildCount)
		}
	}
	scan, err = svc.ScanLibrary(lib.ID)
	if err != nil || scan.Added != 0 || scan.Removed != 0 {
		t.Fatalf("rescan = %+v, %v; want no changes", scan, err)
	}

	// Broken media symlink + a vanished movie: deletions blocked.
	os.Remove(filepath.Join(external, "MovieDir", "Movie.2020.mkv"))
	if err := os.Symlink(filepath.Join(external, "gone.mkv"), filepath.Join(root, "Broken.mkv")); err != nil {
		t.Fatal(err)
	}
	scan, err = svc.ScanLibrary(lib.ID)
	if err != nil || scan.Status != "delete_blocked" || scan.Removed != 0 {
		t.Fatalf("scan = %+v, %v; want delete_blocked/removed=0", scan, err)
	}
	if _, total, _ := svc.ListItems(ListQuery{LibraryID: lib.ID}); total != 3 {
		t.Fatalf("items while delete-blocked = %d, want 3", total)
	}
	// Removing the broken link lets the deletion through.
	os.Remove(filepath.Join(root, "Broken.mkv"))
	scan, err = svc.ScanLibrary(lib.ID)
	if err != nil || scan.Removed != 1 {
		t.Fatalf("scan = %+v, %v; want removed=1", scan, err)
	}
	if _, total, _ := svc.ListItems(ListQuery{LibraryID: lib.ID}); total != 2 {
		t.Fatalf("items after deletion = %d, want 2", total)
	}
}

// Batch 4b: mixed-library grouping is per file — standalone movies are
// not swallowed by a neighbouring show and vice versa.
func TestMixedGrouping(t *testing.T) {
	svc := newTestService(t)
	root := t.TempDir()
	// Movie sharing a folder with a show's seasons.
	writeFile(t, filepath.Join(root, "Franchise", "Standalone Movie 2020.mkv"), "m")
	writeFile(t, filepath.Join(root, "Franchise", "Season 1", "Show.S01E01.mkv"), "e1")
	writeFile(t, filepath.Join(root, "Franchise", "Season 1", "Show.S01E02.mkv"), "e2")
	// Two sibling shows plus a film under one top dir.
	writeFile(t, filepath.Join(root, "Pair", "ShowA", "ShowA.S01E01.mkv"), "a")
	writeFile(t, filepath.Join(root, "Pair", "ShowB", "ShowB.S01E01.mkv"), "b")
	writeFile(t, filepath.Join(root, "Pair", "Film 2018.mkv"), "f")
	// Loose episode at root.
	writeFile(t, filepath.Join(root, "Root Show S01E01.mkv"), "r")
	// tvshow.nfo declares a show: unnumbered file is an episode, but a
	// Movies/ subfolder still holds a standalone movie.
	writeFile(t, filepath.Join(root, "Declared", "tvshow.nfo"),
		`<?xml version="1.0"?><tvshow><title>Declared</title></tvshow>`)
	writeFile(t, filepath.Join(root, "Declared", "01.mkv"), "d1")
	writeFile(t, filepath.Join(root, "Declared", "Movies", "Inner Film 2021.mkv"), "im")

	lib, err := svc.CreateLibrary("Mixed", "mixed", "normal", []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ScanLibrary(lib.ID); err != nil {
		t.Fatal(err)
	}
	items, total, _ := svc.ListItems(ListQuery{LibraryID: lib.ID, Limit: 100})
	if total != 8 {
		t.Fatalf("items = %d (%+v), want 8", total, items)
	}
	byName := map[string]ItemSummary{}
	for _, it := range items {
		byName[it.Name] = it
	}
	for name, typ := range map[string]string{
		"Standalone Movie": "movie", "Franchise": "series",
		"ShowA": "series", "ShowB": "series", "Film": "movie",
		"Root Show": "series", "Declared": "series", "Inner Film": "movie",
	} {
		it, ok := byName[name]
		if !ok || it.Type != typ {
			t.Fatalf("item %q = %+v (found=%v), want type %s; all=%+v", name, it, ok, typ, items)
		}
	}
	// Franchise series has both episodes; Declared has the unnumbered one.
	for name, wantEps := range map[string]int{"Franchise": 2, "Declared": 1} {
		detail, err := svc.GetItem(byName[name].ID, 0)
		if err != nil || len(detail.Children) != 1 {
			t.Fatalf("%s seasons = %+v, %v; want 1", name, detail, err)
		}
		season, err := svc.GetItem(detail.Children[0].ID, 0)
		if err != nil || len(season.Children) != wantEps {
			t.Fatalf("%s episodes = %d, want %d", name, len(season.Children), wantEps)
		}
	}
}

// Batch 4b: extras/trailers/samples/featurettes never become main items.
func TestExtrasExcluded(t *testing.T) {
	svc := newTestService(t)
	root := t.TempDir()
	film := filepath.Join(root, "Film (2020)")
	writeFile(t, filepath.Join(film, "Film.2020.mkv"), "m")
	writeFile(t, filepath.Join(film, "extras", "behind.mkv"), "x")
	writeFile(t, filepath.Join(film, "trailers", "trailer.mkv"), "x")
	writeFile(t, filepath.Join(film, "featurettes", "making.mkv"), "x")
	writeFile(t, filepath.Join(film, "Film.2020-sample.mkv"), "x")
	writeFile(t, filepath.Join(film, "sample.mkv"), "x")
	writeFile(t, filepath.Join(film, "Film.2020.trailer.mkv"), "x")
	show := filepath.Join(root, "Show")
	writeFile(t, filepath.Join(show, "Season 1", "Show.S01E01.mkv"), "e")
	writeFile(t, filepath.Join(show, "Season 1", "Show.S01E01-trailer.mkv"), "x")
	writeFile(t, filepath.Join(show, "Extras", "bonus.mkv"), "x")
	// A series whose title starts with an extras word stays a series.
	writeFile(t, filepath.Join(root, "Trailer Park", "Trailer.Park.Boys.S01E01.mkv"), "e")

	lib, err := svc.CreateLibrary("Mixed", "mixed", "normal", []string{root})
	if err != nil {
		t.Fatal(err)
	}
	scan, err := svc.ScanLibrary(lib.ID)
	if err != nil || scan.Added != 3 {
		t.Fatalf("scan = %+v, %v; want added=3 (film+2 episodes)", scan, err)
	}
	items, total, _ := svc.ListItems(ListQuery{LibraryID: lib.ID})
	if total != 3 {
		t.Fatalf("items = %d (%+v), want 3", total, items)
	}
	for _, it := range items {
		if it.Name == "Film" && it.Versions != 1 {
			t.Fatalf("film versions = %d, want 1 (extras not versions)", it.Versions)
		}
		if it.Name == "Show" {
			detail, _ := svc.GetItem(it.ID, 0)
			season, _ := svc.GetItem(detail.Children[0].ID, 0)
			if len(season.Children) != 1 {
				t.Fatalf("show episodes = %d, want 1", len(season.Children))
			}
		}
	}
	scan, err = svc.ScanLibrary(lib.ID)
	if err != nil || scan.Added != 0 || scan.Removed != 0 {
		t.Fatalf("rescan = %+v, %v; want no changes", scan, err)
	}
}

// Batch 4b: "Season 1" + "第1季" + "S01" + "第一季" merge into one season,
// stably across full and scoped scans.
func TestDuplicateSeasonMerge(t *testing.T) {
	svc := newTestService(t)
	root := t.TempDir()
	show := filepath.Join(root, "Show")
	writeFile(t, filepath.Join(show, "Season 1", "Show.S01E01.mkv"), "1")
	writeFile(t, filepath.Join(show, "第1季", "Show.S01E02.mkv"), "2")
	writeFile(t, filepath.Join(show, "S01", "第3集.mkv"), "3")
	writeFile(t, filepath.Join(show, "第一季", "Show.S01E04.mkv"), "4")
	writeFile(t, filepath.Join(show, "Season 2", "Show.S02E01.mkv"), "5")
	lib, err := svc.CreateLibrary("Shows", "series", "normal", []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ScanLibrary(lib.ID); err != nil {
		t.Fatal(err)
	}
	items, total, _ := svc.ListItems(ListQuery{LibraryID: lib.ID})
	if total != 1 {
		t.Fatalf("items = %d, want 1 series", total)
	}
	detail, _ := svc.GetItem(items[0].ID, 0)
	if len(detail.Children) != 2 {
		t.Fatalf("seasons = %d (%+v), want 2 (merged S1 + S2)", len(detail.Children), detail.Children)
	}
	var s1ID int64
	for _, ch := range detail.Children {
		if ch.SeasonNumber == 1 {
			s1ID = ch.ID
			season, _ := svc.GetItem(ch.ID, 0)
			if len(season.Children) != 4 {
				t.Fatalf("season 1 episodes = %d, want 4", len(season.Children))
			}
		}
	}
	// Scoped scan of one spelling must not spawn a second season 1.
	if _, err := svc.ScanLibraryPath(lib.ID, filepath.Join(show, "第1季")); err != nil {
		t.Fatal(err)
	}
	detail, _ = svc.GetItem(items[0].ID, 0)
	if len(detail.Children) != 2 {
		t.Fatalf("seasons after scoped scan = %d, want 2", len(detail.Children))
	}
	for _, ch := range detail.Children {
		if ch.SeasonNumber == 1 && ch.ID != s1ID {
			t.Fatalf("season 1 id changed %d -> %d, want stable", s1ID, ch.ID)
		}
	}
}

// Batch 4b: .strm content change (same size+mtime) and -mediainfo.json
// change trigger refresh; unchanged files are skipped; touch-only does
// not clear probed mediainfo, size change re-queues probing.
func TestStrmAndMediainfoStaleness(t *testing.T) {
	svc := newTestService(t)
	root := t.TempDir()
	strmPath := filepath.Join(root, "Streamed (2020)", "Streamed.strm")
	writeFile(t, strmPath, "http://example.test/1111\n")
	filmPath := filepath.Join(root, "Film (2021)", "Film.mkv")
	writeFile(t, filmPath, "video-bytes")
	miPath := filepath.Join(root, "Film (2021)", "Film-mediainfo.json")
	writeFile(t, miPath, `{"Bitrate": 1000}`)
	lib, err := svc.CreateLibrary("Films", "movie", "normal", []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ScanLibrary(lib.ID); err != nil {
		t.Fatal(err)
	}
	fileOf := func(name string) ItemFile {
		t.Helper()
		items, _, _ := svc.ListItems(ListQuery{LibraryID: lib.ID})
		for _, it := range items {
			if it.Name == name {
				detail, err := svc.GetItem(it.ID, 0)
				if err != nil || len(detail.Files) != 1 {
					t.Fatalf("%s detail = %+v, %v", name, detail, err)
				}
				return detail.Files[0]
			}
		}
		t.Fatalf("item %q not found in %+v", name, items)
		return ItemFile{}
	}
	if got := fileOf("Streamed").StrmTarget; got != "http://example.test/1111" {
		t.Fatalf("strm target = %q", got)
	}
	if got := fileOf("Film").Bitrate; got != 1000 {
		t.Fatalf("film bitrate = %d, want 1000", got)
	}

	// Same-length .strm rewrite with mtime restored: must still refresh.
	info, _ := os.Stat(strmPath)
	writeFile(t, strmPath, "http://example.test/2222\n")
	os.Chtimes(strmPath, info.ModTime(), info.ModTime())
	scan, err := svc.ScanLibrary(lib.ID)
	if err != nil || scan.Updated != 1 {
		t.Fatalf("scan = %+v, %v; want updated=1 (strm content)", scan, err)
	}
	if got := fileOf("Streamed").StrmTarget; got != "http://example.test/2222" {
		t.Fatalf("strm target after refresh = %q, want .../2222", got)
	}
	// Unchanged rescan: nothing re-read/re-probed.
	scan, err = svc.ScanLibrary(lib.ID)
	if err != nil || scan.Added != 0 || scan.Updated != 0 {
		t.Fatalf("rescan = %+v, %v; want no changes", scan, err)
	}

	// Sidecar change (same size, newer mtime) re-reads mediainfo.
	writeFile(t, miPath, `{"Bitrate": 2000}`)
	later := time.Now().Add(10 * time.Second)
	os.Chtimes(miPath, later, later)
	scan, err = svc.ScanLibrary(lib.ID)
	if err != nil || scan.Updated != 1 {
		t.Fatalf("scan = %+v, %v; want updated=1 (mediainfo sidecar)", scan, err)
	}
	if got := fileOf("Film").Bitrate; got != 2000 {
		t.Fatalf("film bitrate after sidecar change = %d, want 2000", got)
	}

	// Sidecar deleted + video touched (same size): mediainfo preserved,
	// file does not re-enter the probe queue.
	os.Remove(miPath)
	os.Chtimes(filmPath, later, later)
	if _, err := svc.ScanLibrary(lib.ID); err != nil {
		t.Fatal(err)
	}
	if got := fileOf("Film").Bitrate; got != 2000 {
		t.Fatalf("film bitrate after touch = %d, want preserved 2000", got)
	}
	needing, err := svc.FilesNeedingProbe(lib.ID)
	if err != nil || len(needing) != 0 {
		t.Fatalf("FilesNeedingProbe = %+v, %v; want empty", needing, err)
	}

	// Video size change without sidecar: stale mediainfo cleared and
	// the file is queued for re-probe.
	writeFile(t, filmPath, "video-bytes-longer")
	if _, err := svc.ScanLibrary(lib.ID); err != nil {
		t.Fatal(err)
	}
	if got := fileOf("Film").Bitrate; got != 0 {
		t.Fatalf("film bitrate after size change = %d, want cleared 0", got)
	}
	needing, err = svc.FilesNeedingProbe(lib.ID)
	if err != nil || len(needing) != 1 || needing[0].Path != filmPath {
		t.Fatalf("FilesNeedingProbe = %+v, %v; want the film", needing, err)
	}
}

func TestParseSeasonAndExtras(t *testing.T) {
	for name, want := range map[string]int{
		"Season 1": 1, "Season.01": 1, "S01": 1, "s2": 2,
		"第1季": 1, "第一季": 1, "第十二季": 12, "Season 3 (2020)": 3,
		"Specials": 0, "特别篇": 0, "Season": -1, "Extras": -1,
	} {
		if got := ParseSeasonDir(name); got != want {
			t.Errorf("ParseSeasonDir(%q) = %d, want %d", name, got, want)
		}
	}
	for name, want := range map[string][2]int{
		"Show.S01E02.mkv": {1, 2},
		"剧名 第1季第2集.mkv":   {1, 2},
		"剧名 第02集.mkv":     {-1, 2},
		"Show EP03.mkv":   {-1, 3},
		"Movie 2020.mkv":  {-1, -1},
	} {
		s, e := ParseSeasonEpisode(name)
		if s != want[0] || e != want[1] {
			t.Errorf("ParseSeasonEpisode(%q) = (%d,%d), want %v", name, s, e, want)
		}
	}
	for rel, want := range map[string]bool{
		"Film/extras/behind.mkv":                    true,
		"Film/Film-sample.mkv":                      true,
		"Film/sample.mkv":                           true,
		"Show/Season 1/Show.S01E01-trailer.mkv":     true,
		"Show/Season 1/Show.S01E01.mkv":             false,
		"Trailer Park/Trailer.Park.Boys.S01E01.mkv": false,
		"Sample (2020)/Sample.2020.mkv":             false,
		"Film/Film.2020.mkv":                        false,
	} {
		if got := IsExtraFile(filepath.FromSlash(rel)); got != want {
			t.Errorf("IsExtraFile(%q) = %v, want %v", rel, got, want)
		}
	}
}
