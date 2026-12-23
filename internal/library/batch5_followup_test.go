package library

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Batch-5 follow-up (小八对照): same-source subtitle dedup, mediainfo
// sanitization, AnyProviderIdEquals, refresh id merge, unknown NFO
// providers, person bio/favorite merge, self-check repair, pending
// retry/cancel.

func TestBatch5FollowupSameSourceDedup(t *testing.T) {
	// Same external file via symlink: one entry, gap in indexes.
	dir := t.TempDir()
	movie := filepath.Join(dir, "Film.2020.mkv")
	writeFile(t, movie, "x")
	writeFile(t, filepath.Join(dir, "Film.2020.chi.srt"), "s")
	if err := os.Symlink(filepath.Join(dir, "Film.2020.chi.srt"),
		filepath.Join(dir, "Film.2020.zh.default.srt")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	writeFile(t, filepath.Join(dir, "Film.2020.eng.srt"), "s")
	d := DedupSubtitles(ItemFile{Path: movie})
	if len(d.Hidden) != 1 || d.Hidden[0].Reason != "duplicate_external_file" || !d.Hidden[0].External {
		t.Fatalf("hidden = %+v, want one same-file duplicate", d.Hidden)
	}
	if len(d.External) != 2 {
		t.Fatalf("kept = %+v, want 2", d.External)
	}
	// Kept indexes keep full-list positions (gap where the symlink
	// entry was), and the default flag transfers within the same file.
	keptIdx := map[int]bool{}
	for _, k := range d.External {
		keptIdx[k.Index] = true
	}
	if keptIdx[d.Hidden[0].Index] {
		t.Fatalf("hidden index %d also kept", d.Hidden[0].Index)
	}
	if d.Hidden[0].KeptIndex != d.External[0].Index && d.Hidden[0].KeptIndex != d.External[1].Index {
		t.Fatalf("hidden kept_index = %d, kept = %+v", d.Hidden[0].KeptIndex, d.External)
	}

	// Contaminated mediainfo: external sidecar as container stream
	// hides; genuine embedded same-language track stays.
	f := dedupFile(t, `{"streams":[
		{"index":0,"codec_name":"hevc","codec_type":"video"},
		{"index":1,"codec_name":"subrip","codec_type":"subtitle","disposition":{"default":1},"tags":{"language":"chi"}},
		{"index":2,"codec_name":"subrip","codec_type":"subtitle","filename":"Film.2020.chi.srt","tags":{"language":"chi"}},
		{"index":2,"codec_name":"ass","codec_type":"subtitle","tags":{"language":"eng"}}
	]}`, "Film.2020.chi.srt")
	d = DedupSubtitles(f)
	if len(d.Embedded) != 2 || d.Embedded[0].Index != 1 || d.Embedded[1].Index != 2 {
		t.Fatalf("embedded = %+v, want genuine indexes 1 and 2 (ass)", d.Embedded)
	}
	if len(d.External) != 1 || d.External[0].Index != 3 {
		t.Fatalf("external = %+v, want chi.srt at base 3", d.External)
	}
	if len(d.Hidden) != 1 || d.Hidden[0].Reason != "mediainfo_external_subtitle" ||
		d.Hidden[0].Index != 2 || d.Hidden[0].Occurrence != 0 || d.Hidden[0].KeptIndex != 3 {
		t.Fatalf("hidden = %+v, want contaminated index 2 occurrence 0 kept at 3", d.Hidden)
	}
	if occ := d.HiddenEmbeddedOccurrences(); !occ[2][0] || occ[2][1] {
		t.Fatalf("hidden occurrences = %v", occ)
	}
}

func TestBatch5FollowupSanitizeMediainfo(t *testing.T) {
	raw := `{"streams":[
		{"index":0,"codec_name":"hevc","codec_type":"video"},
		{"index":1,"codec_name":"subrip","codec_type":"subtitle","tags":{"language":"chi"}},
		{"index":2,"codec_name":"subrip","codec_type":"subtitle","filename":"Film.chi.srt","tags":{"language":"chi"}},
		{"index":2,"codec_name":"ass","codec_type":"subtitle","tags":{"language":"eng"}}
	],"format":{"duration":"3600"}}`
	clean, removed := SanitizeMediainfoJSON(raw)
	if removed != 1 {
		t.Fatalf("removed = %d, want 1 (contaminated only; genuine ass index 2 stays); clean=%s", removed, clean)
	}
	if strings.Contains(clean, "Film.chi.srt") || !strings.Contains(clean, `"duration":"3600"`) {
		t.Fatalf("clean = %s", clean)
	}
	// Idempotent: second pass removes nothing, byte-identical.
	clean2, removed2 := SanitizeMediainfoJSON(clean)
	if removed2 != 0 || clean2 != clean {
		t.Fatalf("not idempotent: %d %s vs %s", removed2, clean2, clean)
	}
	// Clean payload untouched verbatim.
	if out, n := SanitizeMediainfoJSON(probeChiEngPgs); n != 0 || out != probeChiEngPgs {
		t.Fatalf("clean payload changed: %d", n)
	}
	// Emby form: external subtitle entries stripped.
	emby := `{"MediaSources":[{"Id":"1","MediaStreams":[
		{"Type":"Video","Index":0},
		{"Type":"Subtitle","Index":1,"IsExternal":false,"DeliveryMethod":"Embed"},
		{"Type":"Subtitle","Index":2,"IsExternal":true,"DeliveryMethod":"External"}
	]}]}`
	clean, removed = SanitizeMediainfoJSON(emby)
	if removed != 1 || strings.Contains(clean, `"Index":2`) {
		t.Fatalf("emby sanitize removed=%d clean=%s", removed, clean)
	}
	if _, n := SanitizeMediainfoJSON(clean); n != 0 {
		t.Fatalf("emby sanitize not idempotent: %d", n)
	}
	// Garbage passes through.
	if out, n := SanitizeMediainfoJSON("not json"); n != 0 || out != "not json" {
		t.Fatalf("garbage changed")
	}
}

func TestBatch5FollowupAnyProviderIDEquals(t *testing.T) {
	refs := ParseAnyProviderIDEquals("imdb.NM0000206, TMDB.123 ,bogus,tvdb.789,imdb.nm0000206,empty.")
	if len(refs) != 3 || refs[0] != (ProviderIDRef{"imdb", "nm0000206"}) ||
		refs[1] != (ProviderIDRef{"tmdb", "123"}) || refs[2] != (ProviderIDRef{"tvdb", "789"}) {
		t.Fatalf("refs = %+v", refs)
	}

	svc := newTestService(t)
	itemID := seedItem(t, svc, "Film")
	actor, _ := svc.UpsertPersonWithProviderIDs("Actor", map[string]string{"tmdb": "11", "imdb": "nm0000206"})
	other, _ := svc.UpsertPersonWithProviderIDs("Other", map[string]string{"tmdb": "22"})
	linkPerson(t, svc, itemID, actor, "Actor", "")
	linkPerson(t, svc, itemID, other, "Actor", "")
	// Item ids incl. tvdb + unknown provider.
	if _, err := svc.db().Exec(`UPDATE items SET tmdb_id='603', imdb_id='tt0133093',
		provider_ids='{"tmdb":"603","imdb":"tt0133093","tvdb":"789","anidb":"42"}' WHERE id=?`, itemID); err != nil {
		t.Fatal(err)
	}

	// People: either form, multi-value OR.
	for _, q := range []string{"imdb.nm0000206", "tmdb.11", "IMDB.NM0000206", "tmdb.999,imdb.nm0000206"} {
		people, total, err := svc.PeopleListFilteredVisible(0, "", nil,
			ParseAnyProviderIDEquals(q), 100, 0, nil, false)
		if err != nil || total != 1 || len(people) != 1 || people[0].ID != actor {
			t.Fatalf("people %q = %v total %d, %v", q, people, total, err)
		}
	}
	// Visibility: restricted to a library the person is not in -> none.
	_, total, err := svc.PeopleListFilteredVisible(0, "", nil,
		ParseAnyProviderIDEquals("tmdb.11"), 100, 0, []int64{999}, true)
	if err != nil || total != 0 {
		t.Fatalf("restricted people total = %d, %v", total, err)
	}
	// Items: own ids incl. tvdb/unknown, OR semantics.
	for _, q := range []string{"tmdb.603", "imdb.tt0133093", "tvdb.789", "anidb.42", "tmdb.1,tvdb.789"} {
		items, total, err := svc.ListItems(ListQuery{
			AnyProviderIDs: ParseAnyProviderIDEquals(q), Limit: 100,
		})
		if err != nil || total != 1 || len(items) != 1 || items[0].ID != itemID {
			t.Fatalf("items %q = %v total %d, %v", q, items, total, err)
		}
		if items[0].ProviderIDs["tvdb"] != "789" || items[0].ProviderIDs["anidb"] != "42" {
			t.Fatalf("item provider ids = %v", items[0].ProviderIDs)
		}
	}
	// PersonIds (internal) still finds the works.
	items, total, err := svc.ListItems(ListQuery{PersonIDs: []int64{actor}, Limit: 100})
	if err != nil || total != 1 || items[0].ID != itemID {
		t.Fatalf("personids items = %v %d %v", items, total, err)
	}
}

func TestBatch5FollowupRefreshKeepsExternalIDs(t *testing.T) {
	svc := newTestService(t)
	itemID := seedItem(t, svc, "Film")
	if err := svc.ApplyScrape(itemID, ScrapeData{
		Name: "Film", TmdbID: "603", ImdbID: "tt0133093",
		ProviderIDs: map[string]string{"tvdb": "789", "anidb": "42"},
	}); err != nil {
		t.Fatal(err)
	}
	// Refresh knowing only TMDB: IMDb/tvdb/unknown survive.
	if err := svc.ApplyScrape(itemID, ScrapeData{Name: "Film", TmdbID: "603"}); err != nil {
		t.Fatal(err)
	}
	detail, err := svc.GetItem(itemID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if detail.ImdbID != "tt0133093" || detail.ProviderIDs["tvdb"] != "789" ||
		detail.ProviderIDs["anidb"] != "42" || detail.ProviderIDs["tmdb"] != "603" {
		t.Fatalf("after tmdb-only refresh ids = %v imdb=%q", detail.ProviderIDs, detail.ImdbID)
	}
	// Person refresh knowing only TMDB keeps IMDb (upsert merge).
	pid, _ := svc.UpsertPersonWithProviderIDs("Actor", map[string]string{"tmdb": "11", "imdb": "nm0000206"})
	again, _ := svc.UpsertPersonWithProviderIDs("Actor", map[string]string{"tmdb": "11"})
	p, _ := svc.GetPerson(pid)
	if again != pid || p.ImdbID != "nm0000206" {
		t.Fatalf("person refresh lost imdb: %+v", p)
	}
}

func TestBatch5FollowupNFOUnknownProviderRoundTrip(t *testing.T) {
	svc := newTestService(t)
	dir := t.TempDir()
	lib, err := svc.CreateLibrary("Films", "movie", "normal", []string{dir})
	if err != nil {
		t.Fatal(err)
	}
	movieDir := filepath.Join(dir, "Film (2020)")
	if err := os.MkdirAll(movieDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(movieDir, "Film.mkv"), "x")
	writeFile(t, filepath.Join(movieDir, "movie.nfo"), `<?xml version="1.0"?>
<movie><title>Film</title>
<uniqueid type="tmdb">603</uniqueid>
<uniqueid type="imdb">tt0133093</uniqueid>
<uniqueid type="tvdb">789</uniqueid>
<uniqueid type="anidb">42</uniqueid>
<actor><name>Actor</name><role>Neo</role>
<uniqueid type="tmdb">11</uniqueid>
<uniqueid type="imdb">nm0000206</uniqueid>
<uniqueid type="kinopoisk">777</uniqueid>
</actor></movie>`)
	if _, err := svc.ScanLibrary(lib.ID); err != nil {
		t.Fatal(err)
	}
	items, total, err := svc.ListItems(ListQuery{LibraryID: lib.ID, Limit: 10})
	if err != nil || total != 1 {
		t.Fatalf("scan items = %v %d %v", items, total, err)
	}
	detail, err := svc.GetItem(items[0].ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if detail.ProviderIDs["tvdb"] != "789" || detail.ProviderIDs["anidb"] != "42" {
		t.Fatalf("item ids after NFO scan = %v", detail.ProviderIDs)
	}
	if len(detail.People) != 1 || detail.People[0].ProviderIDs["kinopoisk"] != "777" {
		t.Fatalf("people after NFO scan = %+v", detail.People)
	}
	// Write back and re-parse: unknown keys survive both levels.
	if err := svc.WriteNFOForItem(detail.ID); err != nil {
		t.Fatal(err)
	}
	nfo := ParseNFO(filepath.Join(movieDir, "movie.nfo"))
	if nfo == nil || nfo.ProviderIDs["anidb"] != "42" || nfo.ProviderIDs["tvdb"] != "789" ||
		nfo.TmdbID != "603" || nfo.ImdbID != "tt0133093" {
		t.Fatalf("nfo round trip = %+v", nfo)
	}
	if len(nfo.Actors) != 1 || nfo.Actors[0].ProviderIDs["kinopoisk"] != "777" ||
		nfo.Actors[0].ProviderIDs["imdb"] != "nm0000206" {
		t.Fatalf("nfo actor round trip = %+v", nfo.Actors)
	}
	// Rescan with a TMDB-only NFO: stored unknown ids are not wiped.
	writeFile(t, filepath.Join(movieDir, "movie.nfo"),
		`<movie><title>Film</title><uniqueid type="tmdb">603</uniqueid></movie>`)
	if _, err := svc.ScanLibrary(lib.ID); err != nil {
		t.Fatal(err)
	}
	detail, _ = svc.GetItem(items[0].ID, 0)
	if detail.ProviderIDs["anidb"] != "42" || detail.ImdbID != "tt0133093" {
		t.Fatalf("rescan wiped ids: %v imdb=%q", detail.ProviderIDs, detail.ImdbID)
	}
}

func TestBatch5FollowupPersonBioAndFavoriteMerge(t *testing.T) {
	svc := newTestService(t)
	a, _ := svc.UpsertPersonWithProviderIDs("Actor", map[string]string{"tmdb": "11"})
	b, _ := svc.UpsertPersonWithProviderIDs("Keanu Reeves", map[string]string{"imdb": "nm0000206"})
	if err := svc.SetPersonBio(b, "1964-09-02", "", "Beirut, Lebanon"); err != nil {
		t.Fatal(err)
	}
	if err := svc.SetPersonFavorite(7, b, true); err != nil {
		t.Fatal(err)
	}
	if err := svc.MergePeople(b, a); err != nil {
		t.Fatal(err)
	}
	p, err := svc.GetPerson(a)
	if err != nil || p.Birthday != "1964-09-02" || p.PlaceOfBirth != "Beirut, Lebanon" ||
		p.ImdbID != "nm0000206" {
		t.Fatalf("merged person = %+v, %v", p, err)
	}
	if !svc.PersonFavorite(7, a) {
		t.Fatalf("favorite lost in merge")
	}
	// Empty bio never overwrites.
	if err := svc.SetPersonBio(a, "", "2099-01-01", ""); err != nil {
		t.Fatal(err)
	}
	p, _ = svc.GetPerson(a)
	if p.Birthday != "1964-09-02" || p.Deathday != "2099-01-01" {
		t.Fatalf("bio after empty-fill = %+v", p)
	}
}

func TestBatch5FollowupSelfCheckRepairAndPending(t *testing.T) {
	svc := newTestService(t)
	dir := t.TempDir()
	lib, err := svc.CreateLibrary("Films", "mixed", "normal", []string{dir})
	if err != nil {
		t.Fatal(err)
	}
	itemID := seedItem(t, svc, "Film")
	_ = lib
	contaminated := `{"streams":[
		{"index":0,"codec_name":"hevc","codec_type":"video"},
		{"index":1,"codec_name":"subrip","codec_type":"subtitle","filename":"Film.chi.srt","tags":{"language":"chi"}}
	]}`
	if _, err := svc.db().Exec(`INSERT INTO item_files(item_id, path, size, mediainfo_json)
		VALUES (?, ?, 10, ?)`, itemID, filepath.Join(dir, "Film.mkv"), contaminated); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "Film.mkv"), "x")
	writeFile(t, filepath.Join(dir, "Film.chi.srt"), "s")

	rep, err := svc.SelfCheck(0)
	if err != nil {
		t.Fatal(err)
	}
	if rep.MediainfoInconsistency.Files != 1 || rep.MediainfoInconsistency.ExternalEntries != 1 {
		t.Fatalf("inconsistency = %+v", rep.MediainfoInconsistency)
	}
	if rep.DuplicateSubtitles.HiddenTracks != 1 {
		t.Fatalf("duplicate = %+v", rep.DuplicateSubtitles)
	}
	// Dry-run counts, writes nothing.
	files, entries, err := svc.RepairMediainfo(0, true)
	if err != nil || files != 1 || entries != 1 {
		t.Fatalf("dry-run = %d %d %v", files, entries, err)
	}
	rep, _ = svc.SelfCheck(0)
	if rep.MediainfoInconsistency.Files != 1 {
		t.Fatalf("dry-run modified data: %+v", rep.MediainfoInconsistency)
	}
	// Repair rewrites; second repair is a no-op (idempotent).
	files, entries, err = svc.RepairMediainfo(0, false)
	if err != nil || files != 1 || entries != 1 {
		t.Fatalf("repair = %d %d %v", files, entries, err)
	}
	rep, _ = svc.SelfCheck(0)
	if rep.MediainfoInconsistency.Files != 0 || rep.DuplicateSubtitles.HiddenTracks != 0 {
		t.Fatalf("after repair inconsistency=%+v dup=%+v", rep.MediainfoInconsistency, rep.DuplicateSubtitles)
	}
	if files, entries, _ := svc.RepairMediainfo(0, false); files != 0 || entries != 0 {
		t.Fatalf("second repair = %d %d, want no-op", files, entries)
	}

	// Pending retry/cancel.
	if _, err := svc.db().Exec(`UPDATE items SET scraped_at=0,
		scrape_candidate_tmdb_id='603', scrape_candidate_name='The Matrix',
		scrape_candidate_score=0.55, scrape_next_retry_at=9999999999 WHERE id=?`, itemID); err != nil {
		t.Fatal(err)
	}
	if err := svc.RetryPendingIdentification(itemID); err != nil {
		t.Fatal(err)
	}
	var nextRetry int64
	svc.db().QueryRow(`SELECT scrape_next_retry_at FROM items WHERE id=?`, itemID).Scan(&nextRetry)
	if nextRetry != 0 {
		t.Fatalf("retry next_retry = %d, want 0", nextRetry)
	}
	if _, total, _ := svc.PendingIdentification(0, 10, 0); total != 1 {
		t.Fatalf("pending after retry total = %d", total)
	}
	if err := svc.DismissPendingIdentification(itemID); err != nil {
		t.Fatal(err)
	}
	if _, total, _ := svc.PendingIdentification(0, 10, 0); total != 0 {
		t.Fatalf("pending after cancel total = %d", total)
	}
}
