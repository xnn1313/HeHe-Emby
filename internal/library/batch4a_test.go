package library

import (
	"fmt"
	"testing"
)

// TestBatch4aListItemsBoundedQueries: a 50-item page fully enriched
// (images/tags/files/userdata/parent+series names) must cost a
// bounded number of queries, not ~10 per item (N+1 regression
// guard), and the enrichment must be identical in shape/values.
func TestBatch4aListItemsBoundedQueries(t *testing.T) {
	svc := newTestService(t)
	lib, err := svc.CreateLibrary("Movies", "movie", "normal", []string{t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	db := svc.db()
	// One series+season so episodes exercise parent/series preloads.
	seriesID, err := db.Insert(`INSERT INTO items(library_id, type, name, sort_name, created_at, updated_at)
		VALUES (?, 'series', 'Show', 'show', 1, 1)`, lib.ID)
	if err != nil {
		t.Fatal(err)
	}
	seasonID, err := db.Insert(`INSERT INTO items(library_id, parent_id, series_id, type, name, sort_name, season_number, created_at, updated_at)
		VALUES (?, ?, ?, 'season', 'Season 1', 'season 1', 1, 1, 1)`, lib.ID, seriesID, seriesID)
	if err != nil {
		t.Fatal(err)
	}
	genreID, _ := db.Insert(`INSERT INTO tags(name, kind) VALUES ('Drama', 'genre')`)
	studioID, _ := db.Insert(`INSERT INTO tags(name, kind) VALUES ('StudioX', 'studio')`)
	for i := 0; i < 50; i++ {
		id, err := db.Insert(`INSERT INTO items(library_id, parent_id, series_id, type, name, sort_name, season_number, episode_number, created_at, updated_at)
			VALUES (?, ?, ?, 'episode', ?, ?, 1, ?, ?, ?)`,
			lib.ID, seasonID, seriesID, fmt.Sprintf("Ep %02d", i), fmt.Sprintf("ep %02d", i), i+1, int64(100+i), int64(100+i))
		if err != nil {
			t.Fatal(err)
		}
		db.Exec(`INSERT INTO item_images(item_id, type, path) VALUES (?, 'Primary', ?)`, id, fmt.Sprintf("/img/%d.jpg", id))
		db.Exec(`INSERT INTO item_images(item_id, type, path) VALUES (?, 'Backdrop', ?)`, id, fmt.Sprintf("/img/%d-bg.jpg", id))
		db.Exec(`INSERT INTO item_tags(item_id, tag_id) VALUES (?, ?), (?, ?)`, id, genreID, id, studioID)
		db.Exec(`INSERT INTO item_files(item_id, path, size, mediainfo_json, bitrate) VALUES (?, ?, 100, '{"RunTimeTicks": 36000000000}', 1000)`,
			id, fmt.Sprintf("/m/%d.mkv", id))
		db.Exec(`INSERT INTO item_files(item_id, path, size, mediainfo_json, bitrate) VALUES (?, ?, 50, '{"RunTimeTicks": 1}', 10)`,
			id, fmt.Sprintf("/m/%d-720.mkv", id))
		db.Exec(`INSERT INTO user_data(user_id, item_id, played, favorite, position_ticks, updated_at) VALUES (7, ?, 0, 1, 12345, 999)`, id)
	}
	db.Exec(`INSERT INTO item_images(item_id, type, path) VALUES (?, 'Primary', '/img/series.jpg')`, seriesID)
	db.Exec(`INSERT INTO item_images(item_id, type, path) VALUES (?, 'Backdrop', '/img/season-bg.jpg')`, seasonID)

	db.ResetQueryCount()
	items, total, err := svc.ListItems(ListQuery{ParentID: seasonID, Limit: 50, UserID: 7})
	queries := db.QueryCount()
	if err != nil || total != 50 || len(items) != 50 {
		t.Fatalf("ListItems len=%d total=%d err=%v", len(items), total, err)
	}
	// count + page + ~8 preloads; old code needed 500+.
	if queries > 12 {
		t.Fatalf("50-item page used %d queries, want <= 12 (N+1 regression)", queries)
	}
	it := items[0]
	if !it.HasPrimary || it.ImageTags["Primary"] == "" || it.ImageTags["Backdrop"] == "" {
		t.Fatalf("image tags missing: %+v", it.ImageTags)
	}
	if it.Versions != 2 || it.RunTimeTicks != 36000000000 {
		t.Fatalf("versions/runtime = %d/%d, want 2/36000000000 (best-bitrate file)", it.Versions, it.RunTimeTicks)
	}
	if len(it.GenreItems) != 1 || it.GenreItems[0].Name != "Drama" ||
		len(it.StudioItems) != 1 || it.StudioItems[0].Name != "StudioX" {
		t.Fatalf("tags = %+v / %+v", it.GenreItems, it.StudioItems)
	}
	if it.SeriesName != "Show" || it.SeasonName != "Season 1" {
		t.Fatalf("series/season names = %q/%q", it.SeriesName, it.SeasonName)
	}
	if it.ParentImageTags["Backdrop"] == "" || it.SeriesImageTags["Primary"] == "" {
		t.Fatalf("parent/series tags = %+v / %+v", it.ParentImageTags, it.SeriesImageTags)
	}
	if it.UserData == nil || !it.UserData.Favorite || it.UserData.PositionTicks != 12345 || it.UserData.Played {
		t.Fatalf("userdata = %+v", it.UserData)
	}
	// User with no rows still gets a non-nil zero UserData; anonymous
	// gets nil (DTO distinction preserved).
	items, _, _ = svc.ListItems(ListQuery{ParentID: seasonID, Limit: 1, UserID: 8})
	if items[0].UserData == nil || items[0].UserData.Played || items[0].UserData.PositionTicks != 0 {
		t.Fatalf("empty userdata = %+v, want non-nil zero", items[0].UserData)
	}
	items, _, _ = svc.ListItems(ListQuery{ParentID: seasonID, Limit: 1})
	if items[0].UserData != nil {
		t.Fatalf("anonymous userdata = %+v, want nil", items[0].UserData)
	}
}

// TestBatch4aListLibrariesBoundedQueries: paths/counts/covers for
// many libraries in a bounded number of queries, values unchanged.
func TestBatch4aListLibrariesBoundedQueries(t *testing.T) {
	svc := newTestService(t)
	db := svc.db()
	for i := 0; i < 10; i++ {
		lib, err := svc.CreateLibrary(fmt.Sprintf("Lib %d", i), "movie", "normal",
			[]string{fmt.Sprintf("/data/%d/a", i), fmt.Sprintf("/data/%d/b", i)})
		if err != nil {
			t.Fatal(err)
		}
		id, err := db.Insert(`INSERT INTO items(library_id, type, name, sort_name, created_at, updated_at)
			VALUES (?, 'movie', ?, ?, ?, ?)`, lib.ID, fmt.Sprintf("Film %d", i), "film", int64(100+i), int64(100+i))
		if err != nil {
			t.Fatal(err)
		}
		db.Exec(`INSERT INTO item_images(item_id, type, path) VALUES (?, 'Primary', ?)`, id, fmt.Sprintf("/img/lib%d.jpg", i))
	}
	db.ResetQueryCount()
	libs, err := svc.ListLibraries()
	queries := db.QueryCount()
	if err != nil || len(libs) != 10 {
		t.Fatalf("ListLibraries len=%d err=%v", len(libs), err)
	}
	if queries > 6 {
		t.Fatalf("10 libraries used %d queries, want <= 6 (N+1 regression)", queries)
	}
	for i, l := range libs {
		if l.ItemCount != 1 || len(l.Paths) != 2 || l.CoverItemID == 0 {
			t.Fatalf("lib %d = count %d paths %v cover %d", i, l.ItemCount, l.Paths, l.CoverItemID)
		}
		if l.Paths[0] != fmt.Sprintf("/data/%d/a", i) || l.Paths[1] != fmt.Sprintf("/data/%d/b", i) {
			t.Fatalf("lib %d paths order = %v", i, l.Paths)
		}
	}
}

// TestBatch4aFirstUnwatchedEpisode: S00 specials never block regular
// seasons, played episodes are skipped, one bounded query.
func TestBatch4aFirstUnwatchedEpisode(t *testing.T) {
	svc := newTestService(t)
	lib, err := svc.CreateLibrary("Shows", "series", "normal", []string{t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	db := svc.db()
	seriesID, _ := db.Insert(`INSERT INTO items(library_id, type, name, sort_name, created_at, updated_at)
		VALUES (?, 'series', 'Show', 'show', 1, 1)`, lib.ID)
	mkEp := func(season, ep int, played bool) int64 {
		id, err := db.Insert(`INSERT INTO items(library_id, series_id, type, name, sort_name, season_number, episode_number, created_at, updated_at)
			VALUES (?, ?, 'episode', ?, ?, ?, ?, 1, 1)`, lib.ID, seriesID,
			fmt.Sprintf("S%02dE%02d", season, ep), fmt.Sprintf("s%02de%02d", season, ep), season, ep)
		if err != nil {
			t.Fatal(err)
		}
		if played {
			db.Exec(`INSERT INTO user_data(user_id, item_id, played, updated_at) VALUES (7, ?, 1, 5)`, id)
		}
		return id
	}
	mkEp(0, 1, false) // special, unwatched: must not block S01
	mkEp(1, 1, true)
	want := mkEp(1, 2, false)
	mkEp(1, 3, false)
	db.Exec(`INSERT INTO item_images(item_id, type, path) VALUES (?, 'Primary', '/img/ep.jpg')`, want)

	db.ResetQueryCount()
	it, ud, hasPrimary, err := svc.FirstUnwatchedEpisode(seriesID, 7)
	if err != nil {
		t.Fatal(err)
	}
	if it.ID != want || !hasPrimary || ud == nil || ud.Played {
		t.Fatalf("first unwatched = id %d hasPrimary %v ud %+v, want id %d", it.ID, hasPrimary, ud, want)
	}
	if q := db.QueryCount(); q != 1 {
		t.Fatalf("FirstUnwatchedEpisode used %d queries, want 1", q)
	}
	// Anonymous: UserData nil (GetItem parity).
	if _, ud, _, err := svc.FirstUnwatchedEpisode(seriesID, 0); err != nil || ud != nil {
		t.Fatalf("anonymous ud = %+v err=%v, want nil", ud, err)
	}
}
