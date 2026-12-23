package library

import (
	"path/filepath"
	"testing"
	"time"
)

// Batch 5b: subtitle dedup rules, index stability, self-check counts
// from a seeded DB, pending-identification list.

func dedupFile(t *testing.T, mediainfo string, sidecars ...string) ItemFile {
	t.Helper()
	dir := t.TempDir()
	movie := filepath.Join(dir, "Film.2020.mkv")
	writeFile(t, movie, "x")
	for _, name := range sidecars {
		writeFile(t, filepath.Join(dir, name), "sub:"+name)
	}
	return ItemFile{Path: movie, MediainfoJSON: mediainfo}
}

const probeChiEngPgs = `{"streams":[
	{"index":0,"codec_name":"hevc","codec_type":"video","disposition":{"default":1}},
	{"index":1,"codec_name":"aac","codec_type":"audio","disposition":{"default":1},"tags":{"language":"eng"}},
	{"index":2,"codec_name":"subrip","codec_type":"subtitle","disposition":{"default":1},"tags":{"language":"chi"}},
	{"index":3,"codec_name":"subrip","codec_type":"subtitle","tags":{"language":"eng"}},
	{"index":4,"codec_name":"hdmv_pgs_subtitle","codec_type":"subtitle","tags":{"language":"chi"}}
],"format":{"duration":"3600"}}`

// REVERSED (batch-5 follow-up 小八对照): embedded + external same
// language BOTH kept; only same-source duplicates hide.
func TestBatch5bSubtitleDedup(t *testing.T) {
	// Embedded chi subrip (default) + external chi.srt + zh.srt +
	// eng.ass: all distinct sources, nothing hidden. Indexes stable:
	// base = max container index (4) + 1 = 5, externals 5,6,7 in
	// full-list order.
	f := dedupFile(t, probeChiEngPgs, "Film.2020.chi.srt", "Film.2020.zh.srt", "Film.2020.eng.ass")
	d := DedupSubtitles(f)
	if len(d.Hidden) != 0 {
		t.Fatalf("hidden = %+v, want none (embedded+external same language coexist)", d.Hidden)
	}
	if len(d.Embedded) != 3 {
		t.Fatalf("kept embedded = %+v, want 3 (chi, eng, PGS)", d.Embedded)
	}
	if len(d.External) != 3 || d.External[0].Index != 5 || d.External[1].Index != 6 || d.External[2].Index != 7 {
		t.Fatalf("kept external = %+v, want indexes 5,6,7", d.External)
	}
	// Embedded default stays embedded; no transfer to the sidecar,
	// so DefaultSubtitleStreamIndex does not drift to the external.
	if d.External[0].EffectiveDefault {
		t.Fatalf("external chi.srt wrongly inherited embedded default: %+v", d.External[0])
	}
	full := SubtitlesForFile(f.Path)
	base := ExternalSubtitleBase(f)
	for _, kept := range d.External {
		if full[kept.Index-base].Path != kept.Path {
			t.Fatalf("kept index %d does not decode to %s in full list", kept.Index, kept.Path)
		}
	}
}

func TestBatch5bSubtitleDedupGuards(t *testing.T) {
	probe := func(sub string) string {
		return `{"streams":[
			{"index":0,"codec_name":"hevc","codec_type":"video"},
			{"index":1,"codec_name":"subrip","codec_type":"subtitle",` + sub + `}
		]}`
	}
	// Every language/format/title/forced/SDH combination now keeps
	// both tracks: none of these are same-source duplicates.
	cases := []struct {
		name      string
		mediainfo string
		sidecars  []string
	}{
		{"variant hans vs hant", probe(`"tags":{"language":"chi","title":"繁體中文"}`), []string{"Film.2020.chs.srt"}},
		{"variant same hans", probe(`"tags":{"language":"chi","title":"简体中文"}`), []string{"Film.2020.chs.srt"}},
		{"title conflict", probe(`"tags":{"language":"chi","title":"双语版"}`), []string{"Film.2020.chi.完整版.srt"}},
		{"external titled embedded untitled", probe(`"tags":{"language":"chi"}`), []string{"Film.2020.chi.双语.srt"}},
		{"forced both", probe(`"disposition":{"forced":1},"tags":{"language":"chi"}`), []string{"Film.2020.chi.forced.srt"}},
		{"sdh both", probe(`"disposition":{"hearing_impaired":1},"tags":{"language":"chi"}`), []string{"Film.2020.chi.sdh.srt"}},
		{"unknown language both", probe(`"tags":{}`), []string{"Film.2020.srt"}},
		{"cross format external", "", []string{"Film.2020.chi.srt", "Film.2020.chi.ass"}},
		{"ass vs ssa external", "", []string{"Film.2020.chi.ass", "Film.2020.chi.ssa"}},
		{"chi vs zh external", "", []string{"Film.2020.chi.srt", "Film.2020.zh.srt"}},
		{"no sidecar only embedded", probe(`"tags":{"language":"chi"}`), nil},
		{"no embedded only external", "", []string{"Film.2020.chi.srt"}},
		{"multi language multi format", probeChiEngPgs,
			[]string{"Film.2020.chi.srt", "Film.2020.eng.srt", "Film.2020.jpn.ass", "Film.2020.chi.forced.srt"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := DedupSubtitles(dedupFile(t, tc.mediainfo, tc.sidecars...))
			if len(d.Hidden) != 0 {
				t.Fatalf("hidden = %+v, want none", d.Hidden)
			}
			if len(d.External) != len(tc.sidecars) {
				t.Fatalf("kept external = %d, want %d", len(d.External), len(tc.sidecars))
			}
		})
	}

	// Sidecar token parsing: title + sdh.
	subs := SubtitlesForFile(dedupFile(t, "", "Film.2020.chi.双语.sdh.srt").Path)
	if len(subs) != 1 || subs[0].Language != "chi" || subs[0].Title != "双语" || !subs[0].IsHearingImpaired {
		t.Fatalf("parsed subtitle = %+v", subs)
	}
}

func TestBatch5bSelfCheckAndPending(t *testing.T) {
	svc := newTestService(t)
	dir := t.TempDir()
	lib, err := svc.CreateLibrary("Films", "mixed", "normal", []string{dir})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	exec := func(q string, args ...any) int64 {
		t.Helper()
		res, err := svc.db().Exec(q, args...)
		if err != nil {
			t.Fatalf("seed %q: %v", q, err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	item := func(name, typ string, scrapedAt int64) int64 {
		return exec(`INSERT INTO items(library_id, type, name, scraped_at, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?)`, lib.ID, typ, name, scrapedAt, now, now)
	}
	file := func(itemID int64, path, mediainfo string) {
		exec(`INSERT INTO item_files(item_id, path, size, mtime, mediainfo_json)
			VALUES (?, ?, 10, ?, ?)`, itemID, path, now, mediainfo)
	}

	// A: matched, mediainfo contaminated with the external chi.srt
	// mixed in as a container stream (same-source duplicate).
	a := item("A", "movie", now)
	aPath := filepath.Join(dir, "A.mkv")
	writeFile(t, aPath, "x")
	writeFile(t, filepath.Join(dir, "A.chi.srt"), "s")
	file(a, aPath, `{"streams":[
		{"index":0,"codec_name":"hevc","codec_type":"video"},
		{"index":1,"codec_name":"subrip","codec_type":"subtitle","tags":{"language":"chi"}},
		{"index":2,"codec_name":"subrip","codec_type":"subtitle","filename":"A.chi.srt","tags":{"language":"chi"}}
	]}`)
	// B: low-confidence candidate, backoff waiting, missing mediainfo.
	b := item("B", "movie", 0)
	bPath := filepath.Join(dir, "B.mkv")
	writeFile(t, bPath, "x")
	file(b, bPath, "")
	exec(`UPDATE items SET scrape_candidate_tmdb_id='603', scrape_candidate_name='The Matrix',
		scrape_candidate_score=0.55, scrape_attempts=2, scrape_next_retry_at=? WHERE id=?`, now+3600, b)
	// F: second candidate, higher score (pending order check).
	fItem := item("F", "series", 0)
	fPath := filepath.Join(dir, "F.mkv")
	writeFile(t, fPath, "x")
	file(fItem, fPath, `{"streams":[]}`)
	exec(`UPDATE items SET scrape_candidate_tmdb_id='1396', scrape_candidate_name='Breaking Bad',
		scrape_candidate_score=0.58, scrape_next_retry_at=? WHERE id=?`, now+3600, fItem)
	// C: unmatched, due, file missing on disk.
	c := item("C", "movie", 0)
	file(c, filepath.Join(dir, "gone.mkv"), `{"streams":[]}`)
	// D: matched movie with no files.
	item("D", "movie", now)
	// E: episode with dangling parent/series (FK off to seed).
	svc.db().DB.SetMaxOpenConns(1)
	exec(`PRAGMA foreign_keys=OFF`)
	e := exec(`INSERT INTO items(library_id, parent_id, series_id, type, name, scraped_at, created_at, updated_at)
		VALUES (?, 99901, 99902, 'episode', 'E', ?, ?, ?)`, lib.ID, now, now, now)
	exec(`PRAGMA foreign_keys=ON`)
	ePath := filepath.Join(dir, "E.mkv")
	writeFile(t, ePath, "x")
	file(e, ePath, `{"streams":[]}`)

	rep, err := svc.SelfCheck(0)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Totals.Libraries != 1 || rep.Totals.Items != 6 || rep.Totals.Files != 5 {
		t.Fatalf("totals = %+v", rep.Totals)
	}
	if rep.DuplicateSubtitles.HiddenTracks != 1 || rep.DuplicateSubtitles.FilesAffected != 1 ||
		len(rep.DuplicateSubtitles.Examples) != 1 || rep.DuplicateSubtitles.Examples[0].ItemID != a {
		t.Fatalf("duplicate subtitles = %+v", rep.DuplicateSubtitles)
	}
	if rep.MissingMediainfo.Files != 1 || len(rep.MissingMediainfo.Examples) != 1 ||
		rep.MissingMediainfo.Examples[0].ItemID != b {
		t.Fatalf("missing mediainfo = %+v", rep.MissingMediainfo)
	}
	if rep.Scrape.Unmatched != 3 || rep.Scrape.PendingDue != 1 || rep.Scrape.WaitingBackoff != 2 ||
		rep.Scrape.LowConfidencePending != 2 || rep.Scrape.Matched != 2 {
		t.Fatalf("scrape counts = %+v", rep.Scrape)
	}
	o := rep.Orphans
	if o.MissingFiles != 1 || o.ItemsWithMissingFiles != 1 || o.ItemsWithNoFiles != 1 ||
		o.ParentMissing != 1 || o.SeriesMissing != 1 || o.LibraryMissing != 0 {
		t.Fatalf("orphans = %+v", o)
	}
	issues := map[string]bool{}
	for _, ex := range o.Examples {
		issues[ex.Issue] = true
	}
	for _, want := range []string{"missing_file", "no_files", "parent_missing", "series_missing"} {
		if !issues[want] {
			t.Fatalf("orphan examples missing %q: %+v", want, o.Examples)
		}
	}

	// Library-scoped report agrees; unknown library is empty, not error.
	repLib, err := svc.SelfCheck(lib.ID)
	if err != nil || repLib.Totals.Items != 6 || repLib.Scrape.LowConfidencePending != 2 {
		t.Fatalf("scoped self-check = %+v, %v", repLib, err)
	}
	repNone, err := svc.SelfCheck(424242)
	if err != nil || repNone.Totals.Items != 0 || repNone.DuplicateSubtitles.HiddenTracks != 0 {
		t.Fatalf("empty-library self-check = %+v, %v", repNone, err)
	}

	// Pending identification: best score first, candidate data intact.
	pending, total, err := svc.PendingIdentification(0, 50, 0)
	if err != nil || total != 2 || len(pending) != 2 {
		t.Fatalf("pending = %d/%d, %v", len(pending), total, err)
	}
	if pending[0].ID != fItem || pending[1].ID != b {
		t.Fatalf("pending order = %d,%d want F,B (score desc)", pending[0].ID, pending[1].ID)
	}
	if pending[1].ScrapeCandidateTmdbID != "603" || pending[1].ScrapeCandidateName != "The Matrix" ||
		pending[1].LibraryName != "Films" || pending[1].ScrapeAttempts != 2 {
		t.Fatalf("pending candidate = %+v", pending[1])
	}
	page, total, err := svc.PendingIdentification(0, 1, 1)
	if err != nil || total != 2 || len(page) != 1 || page[0].ID != b {
		t.Fatalf("pending page = %+v total %d, %v", page, total, err)
	}
}
