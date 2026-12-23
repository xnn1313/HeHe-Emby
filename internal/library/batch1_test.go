package library

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBatch1ResumeCountsSimilarCover(t *testing.T) {
	svc := newTestService(t)
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "Alpha (2020)", "Alpha.2020.mkv"), "v")
	writeFile(t, filepath.Join(root, "Alpha (2020)", "movie.nfo"),
		`<movie><title>Alpha</title><year>2020</year><genre>Drama</genre></movie>`)
	writeJPEG(t, filepath.Join(root, "Alpha (2020)", "poster.jpg"), 60, 90)
	writeFile(t, filepath.Join(root, "Beta (2021)", "Beta.2021.mkv"), "v")
	writeFile(t, filepath.Join(root, "Beta (2021)", "movie.nfo"),
		`<movie><title>Beta</title><year>2021</year><genre>Drama</genre></movie>`)
	writeFile(t, filepath.Join(root, "Show (2022)", "Season 1", "Show.S01E01.mkv"), "e1")
	writeFile(t, filepath.Join(root, "Show (2022)", "Season 1", "Show.S01E02.mkv"), "e2")
	writeFile(t, filepath.Join(root, "Show (2022)", "Season 0", "Show.S00E01.mkv"), "sp")

	lib, err := svc.CreateLibrary("Mix", "mixed", "normal", []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ScanLibrary(lib.ID); err != nil {
		t.Fatal(err)
	}

	// Cover: library card must find a cover item (added_at bug).
	libs, err := svc.ListLibraries()
	if err != nil || len(libs) != 1 || libs[0].CoverItemID == 0 {
		t.Fatalf("cover item = %+v, %v", libs, err)
	}

	counts, err := svc.ItemCounts()
	if err != nil || counts["movie"] != 2 || counts["series"] != 1 || counts["episode"] != 3 || counts["season"] != 2 {
		t.Fatalf("counts = %v, %v", counts, err)
	}

	items, _, _ := svc.ListItems(ListQuery{LibraryID: lib.ID, Limit: 50})
	byName := map[string]ItemSummary{}
	for _, it := range items {
		byName[it.Name] = it
	}
	alpha, show := byName["Alpha"], byName["Show"]
	if alpha.ID == 0 || show.ID == 0 {
		t.Fatalf("items = %+v", items)
	}

	// Similar: Beta shares Drama with Alpha; Alpha itself excluded.
	similar, err := svc.SimilarItems(alpha.ID, 1, 10)
	if err != nil || len(similar) != 1 || similar[0].Name != "Beta" {
		t.Fatalf("similar = %+v, %v", similar, err)
	}

	// Resume includes episodes (progress lives on the episode).
	detail, err := svc.GetItem(show.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	var ep1ID int64
	for _, season := range detail.Children {
		if season.SeasonNumber != 1 {
			continue
		}
		sd, _ := svc.GetItem(season.ID, 1)
		for _, ep := range sd.Children {
			if ep.EpisodeNumber == 1 {
				ep1ID = ep.ID
			}
		}
	}
	if ep1ID == 0 {
		t.Fatal("episode 1 not found")
	}
	pos := int64(12345)
	if _, err := svc.SetUserData(1, ep1ID, nil, nil, &pos); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SetUserData(1, alpha.ID, nil, nil, &pos); err != nil {
		t.Fatal(err)
	}
	resume, err := svc.ResumeItems(1, 50)
	if err != nil || len(resume) != 2 {
		t.Fatalf("resume = %+v, %v; want movie+episode", resume, err)
	}
	types := map[string]bool{}
	for _, r := range resume {
		types[r.Type] = true
	}
	if !types["movie"] || !types["episode"] {
		t.Fatalf("resume types = %v", types)
	}

	// NextUp: after ep1 played, next is S01E02, never the S00 special.
	played := true
	if _, err := svc.SetUserData(1, ep1ID, &played, nil, nil); err != nil {
		t.Fatal(err)
	}
	next, err := svc.NextUpItems(1, 50)
	if err != nil || len(next) != 1 || next[0].SeasonNumber != 1 || next[0].EpisodeNumber != 2 {
		t.Fatalf("nextup = %+v, %v; want S01E02", next, err)
	}
}

func TestBatch1DeleteProtectionUnreachableRoot(t *testing.T) {
	svc := newTestService(t)
	root1, root2 := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(root1, "One (2020)", "One.mkv"), "v")
	writeFile(t, filepath.Join(root2, "Two (2020)", "Two.mkv"), "v")
	lib, err := svc.CreateLibrary("TwoRoots", "movie", "normal", []string{root1, root2})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ScanLibrary(lib.ID); err != nil {
		t.Fatal(err)
	}
	if _, total, _ := svc.ListItems(ListQuery{LibraryID: lib.ID}); total != 2 {
		t.Fatalf("total = %d, want 2", total)
	}

	// Simulate a dropped mount: root2 disappears entirely.
	gone := root2 + "-gone"
	if err := os.Rename(root2, gone); err != nil {
		t.Fatal(err)
	}
	scan, err := svc.ScanLibrary(lib.ID)
	if err != nil {
		t.Fatal(err)
	}
	if scan.Status != "delete_blocked" || scan.Removed != 0 {
		t.Fatalf("scan = %+v, want delete_blocked/removed=0", scan)
	}
	if _, total, _ := svc.ListItems(ListQuery{LibraryID: lib.ID}); total != 2 {
		t.Fatalf("items after dropped mount = %d, want 2 (no deletion)", total)
	}

	// Mount back, file genuinely deleted: removal proceeds.
	if err := os.Rename(gone, root2); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root2, "Two (2020)", "Two.mkv")); err != nil {
		t.Fatal(err)
	}
	scan, err = svc.ScanLibrary(lib.ID)
	if err != nil {
		t.Fatal(err)
	}
	if scan.Status != "done" || scan.Removed != 1 {
		t.Fatalf("scan = %+v, want done/removed=1", scan)
	}
	if _, total, _ := svc.ListItems(ListQuery{LibraryID: lib.ID}); total != 1 {
		t.Fatalf("total after real delete = %d, want 1", total)
	}
}

func TestBatch1SubtitleOrderingAndLanguage(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "Film.2020.mkv")
	writeFile(t, base, "v")
	writeFile(t, filepath.Join(dir, "Film.2020.en.forced.srt"), "x")
	writeFile(t, filepath.Join(dir, "Film.2020.en.srt"), "x")
	writeFile(t, filepath.Join(dir, "Film.2020.chs.default.srt"), "x")
	subs := SubtitlesForFile(base)
	if len(subs) != 3 {
		t.Fatalf("subs = %+v", subs)
	}
	// Language order, forced last within language; chs stays chs, default flagged.
	if subs[0].Language != "chs" || !subs[0].IsDefault {
		t.Fatalf("subs[0] = %+v, want chs default", subs[0])
	}
	if subs[1].Language != "eng" || subs[1].IsForced {
		t.Fatalf("subs[1] = %+v, want eng", subs[1])
	}
	if subs[2].Language != "eng" || !subs[2].IsForced {
		t.Fatalf("subs[2] = %+v, want eng forced", subs[2])
	}
}
