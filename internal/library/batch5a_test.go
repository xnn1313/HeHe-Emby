package library

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Batch 5a: person external IDs — identity by provider id, homonyms,
// dedupe merge, external-id filtering, NFO round-trip.

func seedItem(t *testing.T, svc *Service, name string) int64 {
	t.Helper()
	if _, err := svc.db().Exec(`INSERT INTO libraries(id, name, type) VALUES (1, 'Films', 'movie')
		ON CONFLICT(id) DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	id, err := svc.db().Insert(`INSERT INTO items(library_id, type, name, sort_name) VALUES (1, 'movie', ?, ?)`, name, name)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func linkPerson(t *testing.T, svc *Service, itemID, personID int64, role, character string) {
	t.Helper()
	if _, err := svc.db().Exec(`INSERT INTO item_people(item_id, person_id, role, character_name, sort_order)
		VALUES (?, ?, ?, ?, 0) ON CONFLICT DO NOTHING`, itemID, personID, role, character); err != nil {
		t.Fatal(err)
	}
}

func TestBatch5aUpsertHomonymsAndIDFill(t *testing.T) {
	svc := newTestService(t)

	// Same name, different TMDB ids: two people.
	a, err := svc.UpsertPersonWithProviderIDs("张三", map[string]string{"tmdb": "101"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := svc.UpsertPersonWithProviderIDs("张三", map[string]string{"tmdb": "202", "imdb": "NM0000002"})
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Fatalf("homonyms collapsed into %d", a)
	}
	pb, err := svc.GetPerson(b)
	if err != nil || pb.TmdbID != "202" || pb.ImdbID != "nm0000002" ||
		pb.ProviderIDs["tmdb"] != "202" || pb.ProviderIDs["imdb"] != "nm0000002" {
		t.Fatalf("person b = %+v, %v", pb, err)
	}

	// Re-upsert by IMDb alone (different name spelling) resolves to
	// the same row and fills nothing conflicting.
	again, err := svc.UpsertPersonWithProviderIDs("San Zhang", map[string]string{"imdb": "nm0000002"})
	if err != nil || again != b {
		t.Fatalf("imdb upsert = %d, %v; want %d", again, err, b)
	}
	// Learning a new provider for a known person fills it in.
	if _, err := svc.UpsertPersonWithProviderIDs("张三", map[string]string{"tmdb": "101", "wikidata": "Q123"}); err != nil {
		t.Fatal(err)
	}
	pa, _ := svc.GetPerson(a)
	if pa.ProviderIDs["wikidata"] != "Q123" || pa.ProviderIDs["tmdb"] != "101" {
		t.Fatalf("person a ids = %v", pa.ProviderIDs)
	}
	// A conflicting incoming id never overwrites the stored one.
	if _, err := svc.UpsertPersonWithProviderIDs("张三", map[string]string{"tmdb": "101", "imdb": "nm9999999"}); err != nil {
		t.Fatal(err)
	}
	pa, _ = svc.GetPerson(a)
	if pa.ImdbID != "nm9999999" {
		t.Fatalf("person a imdb = %q, want filled nm9999999", pa.ImdbID)
	}
	people, _ := svc.ListPeople()
	if len(people) != 2 {
		t.Fatalf("people = %d, want 2 homonyms", len(people))
	}
}

func TestBatch5aUpsertMergesSplitIdentity(t *testing.T) {
	svc := newTestService(t)
	item1 := seedItem(t, svc, "Film One")
	item2 := seedItem(t, svc, "Film Two")

	// Split identity: one row knows only TMDB, another only IMDb,
	// a third is a name-only duplicate.
	byTmdb, _ := svc.UpsertPersonWithProviderIDs("Keanu Reeves", map[string]string{"tmdb": "6384"})
	byImdb, _ := svc.UpsertPersonWithProviderIDs("K. Reeves", map[string]string{"imdb": "nm0000206"})
	nameOnly, _ := svc.UpsertPersonWithProviderIDs("Keanu Reeves", nil)
	// nameOnly reuses byTmdb (exact name, no conflict) — make a true
	// name-only row directly to simulate pre-5a data.
	if nameOnly != byTmdb {
		t.Fatalf("name-only upsert = %d, want reuse of %d", nameOnly, byTmdb)
	}
	dupID, err := svc.db().Insert(`INSERT INTO people(name) VALUES ('Keanu Reeves')`)
	if err != nil {
		t.Fatal(err)
	}
	avatar := filepath.Join(t.TempDir(), "6384.jpg")
	os.WriteFile(avatar, []byte("jpg"), 0o644)
	svc.db().Exec(`UPDATE people SET image_path = ? WHERE id = ?`, avatar, byImdb)
	linkPerson(t, svc, item1, byTmdb, "Actor", "Neo")
	linkPerson(t, svc, item2, byImdb, "Actor", "John Wick")
	linkPerson(t, svc, item2, dupID, "Actor", "John Wick")

	// One upsert carrying both ids proves all rows are one person.
	merged, err := svc.UpsertPersonWithProviderIDs("Keanu Reeves",
		map[string]string{"tmdb": "6384", "imdb": "nm0000206"})
	if err != nil {
		t.Fatal(err)
	}
	if merged != byTmdb {
		t.Fatalf("merged into %d, want tmdb row %d", merged, byTmdb)
	}
	people, _ := svc.ListPeople()
	if len(people) != 1 {
		t.Fatalf("people after merge = %+v, want 1", people)
	}
	p := people[0]
	if p.TmdbID != "6384" || p.ImdbID != "nm0000206" || p.ImagePath != avatar {
		t.Fatalf("merged person = %+v, want ids + surviving avatar", p)
	}
	for _, itemID := range []int64{item1, item2} {
		detail, err := svc.GetItem(itemID, 0)
		if err != nil || len(detail.People) != 1 || detail.People[0].ID != byTmdb {
			t.Fatalf("item %d people = %+v, %v", itemID, detail.People, err)
		}
		if detail.People[0].ProviderIDs["imdb"] != "nm0000206" {
			t.Fatalf("item %d person ids = %v", itemID, detail.People[0].ProviderIDs)
		}
	}
}

func TestBatch5aDedupePeople(t *testing.T) {
	svc := newTestService(t)
	item1 := seedItem(t, svc, "Film One")
	item2 := seedItem(t, svc, "Film Two")
	item3 := seedItem(t, svc, "Film Three")

	// Transitive group: A=B by tmdb, B=C by imdb. Plus an unrelated
	// person and a name-only person who must not be touched.
	a, _ := svc.db().Insert(`INSERT INTO people(name, tmdb_id, provider_ids) VALUES ('Actor A', '11', '{"tmdb":"11"}')`)
	b, _ := svc.db().Insert(`INSERT INTO people(name, tmdb_id, imdb_id, provider_ids) VALUES ('Actor A (alt)', '11', 'nm0000011', '{"imdb":"nm0000011","tmdb":"11"}')`)
	c, _ := svc.db().Insert(`INSERT INTO people(name, imdb_id, provider_ids) VALUES ('A. Actor', 'nm0000011', '{"imdb":"nm0000011","wikidata":"Q11"}')`)
	other, _ := svc.db().Insert(`INSERT INTO people(name, tmdb_id, provider_ids) VALUES ('Someone Else', '22', '{"tmdb":"22"}')`)
	nameOnly, _ := svc.db().Insert(`INSERT INTO people(name) VALUES ('Actor A')`)
	avatar := filepath.Join(t.TempDir(), "11.jpg")
	os.WriteFile(avatar, []byte("jpg"), 0o644)
	svc.db().Exec(`UPDATE people SET image_path = ? WHERE id = ?`, avatar, c)
	linkPerson(t, svc, item1, a, "Actor", "Hero")
	linkPerson(t, svc, item2, b, "Actor", "Hero")
	linkPerson(t, svc, item3, c, "Actor", "Hero")
	linkPerson(t, svc, item1, other, "Director", "")
	_ = nameOnly

	merged, err := svc.DedupePeople()
	if err != nil || merged != 2 {
		t.Fatalf("DedupePeople = %d, %v; want 2", merged, err)
	}
	people, _ := svc.ListPeople()
	if len(people) != 3 {
		t.Fatalf("people after dedupe = %+v, want canonical + other + name-only", people)
	}
	canonical, err := svc.PersonByProviderID("imdb", "NM0000011")
	if err != nil {
		t.Fatal(err)
	}
	if canonical.TmdbID != "11" || canonical.ProviderIDs["wikidata"] != "Q11" || canonical.ImagePath != avatar {
		t.Fatalf("canonical = %+v, want union ids + avatar", canonical)
	}
	for _, itemID := range []int64{item1, item2, item3} {
		detail, _ := svc.GetItem(itemID, 0)
		found := false
		for _, p := range detail.People {
			if p.ID == canonical.ID {
				found = true
			}
		}
		if !found {
			t.Fatalf("item %d not repointed to canonical: %+v", itemID, detail.People)
		}
	}
	// Idempotent: a second run merges nothing.
	if merged, err := svc.DedupePeople(); err != nil || merged != 0 {
		t.Fatalf("second dedupe = %d, %v; want 0", merged, err)
	}
}

func TestBatch5aPeopleFilterByExternalID(t *testing.T) {
	svc := newTestService(t)
	item := seedItem(t, svc, "Film")
	keanu, _ := svc.UpsertPersonWithProviderIDs("Keanu Reeves",
		map[string]string{"tmdb": "6384", "imdb": "nm0000206", "wikidata": "Q43416"})
	other, _ := svc.UpsertPersonWithProviderIDs("Other Actor", map[string]string{"tmdb": "777"})
	linkPerson(t, svc, item, keanu, "Actor", "Neo")
	linkPerson(t, svc, item, other, "Actor", "Sidekick")

	for name, ids := range map[string]map[string]string{
		"tmdb":     {"tmdb": "6384"},
		"imdb":     {"imdb": "NM0000206"},
		"wikidata": {"wikidata": "Q43416"},
		"both":     {"tmdb": "6384", "imdb": "nm0000206"},
	} {
		people, total, err := svc.PeopleListFilteredVisible(0, "", ids, nil, 100, 0, nil, false)
		if err != nil || total != 1 || len(people) != 1 || people[0].ID != keanu {
			t.Fatalf("%s filter = %+v total %d err %v", name, people, total, err)
		}
	}
	// Mismatched pair matches nobody (AND semantics).
	_, total, _ := svc.PeopleListFilteredVisible(0, "",
		map[string]string{"tmdb": "6384", "imdb": "nm0000777"}, nil, 100, 0, nil, false)
	if total != 0 {
		t.Fatalf("mismatched pair total = %d, want 0", total)
	}
	// Items filter by person external id.
	items, total, err := svc.ListItems(ListQuery{PersonProviderIDs: map[string]string{"imdb": "nm0000206"}})
	if err != nil || total != 1 || items[0].ID != item {
		t.Fatalf("items by person imdb = %v total %d err %v", items, total, err)
	}
	_, total, _ = svc.ListItems(ListQuery{PersonProviderIDs: map[string]string{"tmdb": "424242"}})
	if total != 0 {
		t.Fatalf("items by unknown person tmdb total = %d, want 0", total)
	}
}

func TestBatch5aNFOPersonRoundTrip(t *testing.T) {
	svc := newTestService(t)
	root := t.TempDir()
	movieDir := filepath.Join(root, "The Matrix (1999)")
	writeFile(t, filepath.Join(movieDir, "The.Matrix.1999.mkv"), "data")
	writeFile(t, filepath.Join(movieDir, "movie.nfo"), `<?xml version="1.0"?>
<movie><title>The Matrix</title><year>1999</year><uniqueid type="tmdb">603</uniqueid>
<actor><name>Keanu Reeves</name><role>Neo</role><type>Actor</type>
<uniqueid type="tmdb">6384</uniqueid><uniqueid type="imdb">nm0000206</uniqueid></actor>
<actor><name>Keanu Reeves</name><role>Neo Double</role><type>Actor</type>
<uniqueid type="tmdb">99999</uniqueid></actor>
<actor><name>Lana Wachowski</name><type>Director</type><tmdbid>9340</tmdbid><imdbid>nm0905154</imdbid></actor>
</movie>`)
	lib, err := svc.CreateLibrary("Films", "movie", "normal", []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ScanLibrary(lib.ID); err != nil {
		t.Fatal(err)
	}
	items, _, _ := svc.ListItems(ListQuery{LibraryID: lib.ID})
	detail, _ := svc.GetItem(items[0].ID, 0)
	if len(detail.People) != 3 {
		t.Fatalf("people = %+v, want 3 (homonyms apart)", detail.People)
	}
	byTmdb := map[string]Person{}
	for _, p := range detail.People {
		byTmdb[p.TmdbID] = p
	}
	if byTmdb["6384"].ImdbID != "nm0000206" || byTmdb["9340"].ImdbID != "nm0905154" {
		t.Fatalf("nfo ids not stored: %+v", detail.People)
	}

	// Write back and re-parse: actor uniqueids must round-trip.
	if err := svc.WriteNFOForItem(items[0].ID); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(movieDir, "movie.nfo"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `<uniqueid type="imdb">nm0000206</uniqueid>`) ||
		!strings.Contains(string(raw), `<uniqueid type="tmdb">6384</uniqueid>`) {
		t.Fatalf("written NFO lacks actor uniqueids:\n%s", raw)
	}
	nfo := ParseNFO(filepath.Join(movieDir, "movie.nfo"))
	if nfo == nil || len(nfo.Actors) != 3 {
		t.Fatalf("re-parsed NFO = %+v", nfo)
	}
	found := false
	for _, a := range nfo.Actors {
		if a.ProviderIDs["tmdb"] == "6384" && a.ProviderIDs["imdb"] == "nm0000206" {
			found = true
		}
	}
	if !found {
		t.Fatalf("round-tripped actors = %+v", nfo.Actors)
	}

	// Rescan keeps the same three people (no duplicates, no merge).
	if _, err := svc.ScanLibrary(lib.ID); err != nil {
		t.Fatal(err)
	}
	people, _ := svc.ListPeople()
	if len(people) != 3 {
		t.Fatalf("people after rescan = %+v, want 3", people)
	}
}
