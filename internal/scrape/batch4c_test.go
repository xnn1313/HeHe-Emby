package scrape

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hehe-emby/internal/library"
)

// Batch 4c: match confidence threshold, unmatched backoff, episode
// backfill, bounded worker pool + queue counts. Fake TMDB throughout.

func fakeProvider(t *testing.T, mux *http.ServeMux) {
	t.Helper()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	t.Setenv("HEHE_TMDB_BASE_URL", srv.URL)
	t.Setenv("HEHE_TMDB_IMAGE_BASE", srv.URL)
}

func scanOne(t *testing.T, lib *library.Service, name, typ, media string) library.Item {
	t.Helper()
	lb, err := lib.CreateLibrary(name, typ, "normal", []string{media})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.ScanLibrary(lb.ID); err != nil {
		t.Fatal(err)
	}
	items, total, err := lib.ListItems(library.ListQuery{LibraryID: lb.ID})
	if err != nil || total != 1 {
		t.Fatalf("items total=%d err=%v", total, err)
	}
	return items[0].Item
}

func TestBatch4cLowConfidenceNotApplied(t *testing.T) {
	var detailCalls atomic.Int64
	mux := http.NewServeMux()
	// Same title, wrong year (remake): must not auto-apply.
	mux.HandleFunc("/search/movie", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"results":[{"id":999,"title":"Remake Film","original_title":"Remake Film","release_date":"1990-05-01","vote_average":7.0}]}`)
	})
	mux.HandleFunc("/movie/999", func(w http.ResponseWriter, r *http.Request) {
		detailCalls.Add(1)
		fmt.Fprint(w, `{"id":999,"title":"Remake Film","overview":"old","release_date":"1990-05-01","vote_average":7.0,"genres":[],"production_companies":[],"credits":{"cast":[],"crew":[]}}`)
	})
	mux.HandleFunc("/movie/999/images", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"posters":[],"backdrops":[]}`)
	})
	fakeProvider(t, mux)
	svc, lib, _ := setupScrape(t)
	fixed := time.Now().Truncate(time.Second)
	svc.now = func() time.Time { return fixed }

	media := t.TempDir()
	writeFile(t, filepath.Join(media, "Remake Film (2020)", "remake.mkv"), "data")
	it := scanOne(t, lib, "Films", "movie", media)

	res, err := svc.ScrapeItem(it.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Matched || !res.NeedsReview || res.CandidateTmdbID != "999" {
		t.Fatalf("res = %+v", res)
	}
	if res.Score >= DefaultMatchThreshold {
		t.Fatalf("score %v should be below threshold", res.Score)
	}
	if detailCalls.Load() != 0 {
		t.Fatal("details fetched for low-confidence candidate")
	}
	detail, _ := lib.GetItem(it.ID, 0)
	if detail.TmdbID != "" || detail.ScrapedAt != 0 || detail.Name != "Remake Film" {
		t.Fatalf("item was modified: %+v", detail.Item)
	}
	if detail.ScrapeCandidateTmdbID != "999" || detail.ScrapeCandidateName != "Remake Film" || detail.ScrapeCandidateScore != res.Score {
		t.Fatalf("candidate not recorded: %+v", detail.Item)
	}
	if detail.ScrapeAttempts != 1 || detail.ScrapeNextRetryAt != fixed.Add(time.Hour).Unix() {
		t.Fatalf("backoff = attempts %d next %d, want 1 / %d", detail.ScrapeAttempts, detail.ScrapeNextRetryAt, fixed.Add(time.Hour).Unix())
	}
	counts, err := lib.ScrapeCounts(detail.LibraryID)
	if err != nil || counts.NeedsReview != 1 || counts.Waiting != 1 || counts.Pending != 0 {
		t.Fatalf("counts = %+v err=%v", counts, err)
	}

	// Exact-id identify applies directly and clears review/backoff state.
	res, err = svc.IdentifyApply(it.ID, 999)
	if err != nil || !res.Matched || res.TmdbID != "999" {
		t.Fatalf("identify res=%+v err=%v", res, err)
	}
	detail, _ = lib.GetItem(it.ID, 0)
	if detail.ScrapeCandidateTmdbID != "" || detail.ScrapeAttempts != 0 || detail.ScrapeNextRetryAt != 0 {
		t.Fatalf("state not cleared: %+v", detail.Item)
	}
}

func TestBatch4cExactNFOIDAppliesDirectly(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/search/movie", func(w http.ResponseWriter, r *http.Request) {
		t.Error("search must not run when NFO tmdb id exists")
		fmt.Fprint(w, `{"results":[]}`)
	})
	mux.HandleFunc("/movie/123", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"id":123,"title":"完全不同的标题","overview":"ov","release_date":"1980-01-01","vote_average":8.0,"genres":[],"production_companies":[],"credits":{"cast":[],"crew":[]}}`)
	})
	mux.HandleFunc("/movie/123/images", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"posters":[],"backdrops":[]}`)
	})
	fakeProvider(t, mux)
	svc, lib, _ := setupScrape(t)
	media := t.TempDir()
	writeFile(t, filepath.Join(media, "Whatever (2020)", "whatever.mkv"), "data")
	writeFile(t, filepath.Join(media, "Whatever (2020)", "movie.nfo"),
		`<movie><title>Whatever</title><year>2020</year><uniqueid type="tmdb">123</uniqueid></movie>`)
	it := scanOne(t, lib, "Films", "movie", media)
	res, err := svc.ScrapeItem(it.ID, false)
	if err != nil || !res.Matched || res.TmdbID != "123" {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

func TestBatch4cBackoffScheduleAndManualOverride(t *testing.T) {
	for attempts, want := range map[int]time.Duration{
		1: time.Hour, 2: 2 * time.Hour, 3: 4 * time.Hour, 4: 8 * time.Hour,
		8: 128 * time.Hour, 9: 7 * 24 * time.Hour, 30: 7 * 24 * time.Hour,
	} {
		if got := backoffDelay(attempts); got != want {
			t.Fatalf("backoffDelay(%d) = %v, want %v", attempts, got, want)
		}
	}

	var searches atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/search/movie", func(w http.ResponseWriter, r *http.Request) {
		searches.Add(1)
		fmt.Fprint(w, `{"results":[]}`)
	})
	fakeProvider(t, mux)
	svc, lib, _ := setupScrape(t)
	fixed := time.Now().Truncate(time.Second)
	svc.now = func() time.Time { return fixed }

	media := t.TempDir()
	writeFile(t, filepath.Join(media, "Nope (2021)", "nope.mkv"), "data")
	lb, err := lib.CreateLibrary("Films", "movie", "normal", []string{media})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.ScanLibrary(lb.ID); err != nil {
		t.Fatal(err)
	}
	items, _, _ := lib.ListItems(library.ListQuery{LibraryID: lb.ID})
	it := items[0]

	// Scheduled/library run: one attempt, then backoff gates re-runs.
	if _, _, err := svc.ScrapeLibrary(lb.ID, false, nil); err != nil {
		t.Fatal(err)
	}
	if searches.Load() != 1 {
		t.Fatalf("searches = %d", searches.Load())
	}
	if _, _, err := svc.ScrapeLibrary(lb.ID, false, nil); err != nil {
		t.Fatal(err)
	}
	if searches.Load() != 1 {
		t.Fatalf("backoff not respected: searches = %d", searches.Load())
	}
	detail, _ := lib.GetItem(it.ID, 0)
	if detail.ScrapeAttempts != 1 || detail.ScrapeNextRetryAt != fixed.Add(time.Hour).Unix() {
		t.Fatalf("after 1st: attempts=%d next=%d", detail.ScrapeAttempts, detail.ScrapeNextRetryAt)
	}

	// Manual rescrape overrides the backoff window immediately.
	if _, err := svc.ScrapeItem(it.ID, false); err != nil {
		t.Fatal(err)
	}
	if searches.Load() != 2 {
		t.Fatalf("manual override did not run: searches = %d", searches.Load())
	}
	detail, _ = lib.GetItem(it.ID, 0)
	if detail.ScrapeAttempts != 2 || detail.ScrapeNextRetryAt != fixed.Add(2*time.Hour).Unix() {
		t.Fatalf("after manual: attempts=%d next=%d want 2 / %d", detail.ScrapeAttempts, detail.ScrapeNextRetryAt, fixed.Add(2*time.Hour).Unix())
	}

	// Once the retry time passes (simulate by moving it into the past),
	// the library run picks the item up again.
	if _, err := svc.holder.Get().DB.Exec(`UPDATE items SET scrape_next_retry_at = ? WHERE id = ?`, time.Now().Add(-time.Minute).Unix(), it.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.ScrapeLibrary(lb.ID, false, nil); err != nil {
		t.Fatal(err)
	}
	if searches.Load() != 3 {
		t.Fatalf("due retry did not run: searches = %d", searches.Load())
	}
	detail, _ = lib.GetItem(it.ID, 0)
	if detail.ScrapeAttempts != 3 || detail.ScrapeNextRetryAt != fixed.Add(4*time.Hour).Unix() {
		t.Fatalf("after due retry: attempts=%d next=%d", detail.ScrapeAttempts, detail.ScrapeNextRetryAt)
	}
}

func TestBatch4cEpisodeBackfill(t *testing.T) {
	var tvDetails, seasonCalls atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/search/tv", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"results":[{"id":456,"name":"暗黑","original_name":"Dark","first_air_date":"2017-12-01","vote_average":8.4}]}`)
	})
	mux.HandleFunc("/tv/456", func(w http.ResponseWriter, r *http.Request) {
		tvDetails.Add(1)
		fmt.Fprint(w, `{"id":456,"name":"暗黑","overview":"时间旅行","first_air_date":"2017-12-01","vote_average":8.4,"genres":[],"networks":[],"credits":{"cast":[],"crew":[]},"external_ids":{}}`)
	})
	mux.HandleFunc("/tv/456/images", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"posters":[],"backdrops":[]}`)
	})
	mux.HandleFunc("/tv/456/season/1", func(w http.ResponseWriter, r *http.Request) {
		seasonCalls.Add(1)
		fmt.Fprint(w, `{"id":1,"name":"第 1 季","episodes":[{"id":1001,"name":"秘密","overview":"ep1","air_date":"2017-12-01","episode_number":1,"season_number":1,"still_path":"/still1.jpg"},{"id":1002,"name":"谎言","overview":"ep2","air_date":"2017-12-08","episode_number":2,"season_number":1,"still_path":"/still2.jpg"}]}`)
	})
	img := func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("\xff\xd8\xff\xe0fake")) }
	mux.HandleFunc("/w780/", img)
	mux.HandleFunc("/original/", img)
	fakeProvider(t, mux)
	svc, lib, _ := setupScrape(t)

	media := t.TempDir()
	writeFile(t, filepath.Join(media, "Dark (2017)", "Season 1", "Dark.S01E01.mkv"), "data")
	lb, err := lib.CreateLibrary("Shows", "series", "normal", []string{media})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.ScanLibrary(lb.ID); err != nil {
		t.Fatal(err)
	}
	items, _, _ := lib.ListItems(library.ListQuery{LibraryID: lb.ID})
	series := items[0]
	if res, err := svc.ScrapeItem(series.ID, false); err != nil || !res.Matched {
		t.Fatalf("initial scrape res=%+v err=%v", res, err)
	}
	if tvDetails.Load() != 1 || seasonCalls.Load() != 1 {
		t.Fatalf("initial calls tv=%d season=%d", tvDetails.Load(), seasonCalls.Load())
	}

	// New episode appears; rescan picks it up unscraped.
	writeFile(t, filepath.Join(media, "Dark (2017)", "Season 1", "Dark.S01E02.mkv"), "data")
	if _, err := lib.ScanLibrary(lb.ID); err != nil {
		t.Fatal(err)
	}
	needing, err := lib.ItemsNeedingScrape(lb.ID, false)
	if err != nil || len(needing) != 1 || needing[0].ID != series.ID {
		t.Fatalf("needing = %+v err=%v (matched series with new episode must be queued)", needing, err)
	}
	counts, _ := lib.ScrapeCounts(lb.ID)
	if counts.EpisodeBackfill != 1 {
		t.Fatalf("counts = %+v", counts)
	}

	res, err := svc.ScrapeItem(series.ID, false)
	if err != nil || !res.Matched || res.EpisodesBackfilled != 1 {
		t.Fatalf("backfill res=%+v err=%v", res, err)
	}
	if tvDetails.Load() != 1 {
		t.Fatalf("full series rescrape happened: tv details calls = %d", tvDetails.Load())
	}
	if seasonCalls.Load() != 2 {
		t.Fatalf("season calls = %d, want 2 (initial + backfill)", seasonCalls.Load())
	}
	detail, _ := lib.GetItem(series.ID, 0)
	season, _ := lib.GetItem(detail.Children[0].ID, 0)
	if len(season.Children) != 2 {
		t.Fatalf("episodes = %d", len(season.Children))
	}
	ep2, _ := lib.GetItem(season.Children[1].ID, 0)
	if ep2.Name != "谎言" || ep2.Overview != "ep2" || ep2.PremiereDate != "2017-12-08" {
		t.Fatalf("ep2 = %+v", ep2.Item)
	}
	hasPrimary := false
	for _, typ := range ep2.Images {
		if typ == "Primary" {
			hasPrimary = true
		}
	}
	if !hasPrimary {
		t.Fatalf("ep2 still missing: %v", ep2.Images)
	}
	// Nothing left to backfill: not queued again.
	needing, _ = lib.ItemsNeedingScrape(lb.ID, false)
	if len(needing) != 0 {
		t.Fatalf("still needing scrape: %+v", needing)
	}
}

func TestBatch4cConcurrencyBoundAndQueueCounts(t *testing.T) {
	var inFlight, maxInFlight atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/search/movie", func(w http.ResponseWriter, r *http.Request) {
		cur := inFlight.Add(1)
		for {
			m := maxInFlight.Load()
			if cur <= m || maxInFlight.CompareAndSwap(m, cur) {
				break
			}
		}
		time.Sleep(120 * time.Millisecond)
		inFlight.Add(-1)
		q := r.URL.Query().Get("query")
		if strings.Contains(q, "Remake") {
			fmt.Fprint(w, `{"results":[{"id":999,"title":"Remake Film","original_title":"Remake Film","release_date":"1990-05-01"}]}`)
			return
		}
		fmt.Fprintf(w, `{"results":[{"id":%d,"title":%q,"original_title":%q,"release_date":"2020-01-01"}]}`, 1000+len(q), q, q)
	})
	mux.HandleFunc("/movie/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/images") {
			fmt.Fprint(w, `{"posters":[],"backdrops":[]}`)
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/movie/")
		fmt.Fprintf(w, `{"id":%s,"title":"Matched %s","overview":"ov","release_date":"2020-01-01","vote_average":7.5,"genres":[],"production_companies":[],"credits":{"cast":[],"crew":[]}}`, id, id)
	})
	fakeProvider(t, mux)
	svc, lib, _ := setupScrape(t)
	if err := svc.holder.Get().SetSetting(SettingWorkers, "2"); err != nil {
		t.Fatal(err)
	}
	if svc.Workers() != 2 {
		t.Fatalf("workers = %d", svc.Workers())
	}

	media := t.TempDir()
	for i := 1; i <= 8; i++ {
		name := fmt.Sprintf("Movie Number %d", i)
		writeFile(t, filepath.Join(media, name+" (2020)", "movie.mkv"), "data")
	}
	writeFile(t, filepath.Join(media, "Remake Film (2020)", "remake.mkv"), "data")
	lb, err := lib.CreateLibrary("Films", "movie", "normal", []string{media})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.ScanLibrary(lb.ID); err != nil {
		t.Fatal(err)
	}
	matched, failed, err := svc.ScrapeLibrary(lb.ID, false, nil)
	if err != nil || matched != 8 || failed != 0 {
		t.Fatalf("matched=%d failed=%d err=%v", matched, failed, err)
	}
	if maxInFlight.Load() > 2 {
		t.Fatalf("concurrency bound violated: max in flight = %d (workers=2)", maxInFlight.Load())
	}
	if maxInFlight.Load() < 2 {
		t.Fatalf("pool did not parallelize: max in flight = %d", maxInFlight.Load())
	}
	st, err := svc.Status(lb.ID)
	if err != nil {
		t.Fatal(err)
	}
	if st.Workers != 2 || st.Queued != 0 || st.Running != 0 || st.Done != 9 || st.Failed != 0 {
		t.Fatalf("queue status = %+v", st)
	}
	if st.NeedsReview != 1 || st.Matched != 8 || st.Pending != 0 || st.Waiting != 1 {
		t.Fatalf("db counts = %+v", st.ScrapeCounts)
	}
}

func TestBatch4cScoringAndThresholdSetting(t *testing.T) {
	cases := []struct {
		name      string
		itemName  string
		itemYear  int
		candidate SearchResult
		wantAbove bool
	}{
		{"exact title+year", "Interstellar", 2014, SearchResult{Title: "星际穿越", OriginalTitle: "Interstellar", ReleaseDate: "2014-11-07"}, true},
		{"chinese title exact, year unknown", "星际穿越", 0, SearchResult{Title: "星际穿越", ReleaseDate: "2014-11-07"}, true},
		{"remake same title wrong year", "Dune", 2021, SearchResult{Title: "Dune", OriginalTitle: "Dune", ReleaseDate: "1984-12-14"}, false},
		{"unrelated title same year", "Interstellar", 2014, SearchResult{Title: "完全无关", OriginalTitle: "Something Else", ReleaseDate: "2014-01-01"}, false},
		{"off by one year exact title", "Dune", 2021, SearchResult{Title: "Dune", OriginalTitle: "Dune", ReleaseDate: "2020-09-03"}, true},
		{"type mismatch", "Dark", 2017, SearchResult{Name: "Dark", OriginalName: "Dark", FirstAirDate: "2017-12-01", MediaType: "movie"}, false},
	}
	for _, tc := range cases {
		itemType := "movie"
		if tc.candidate.MediaType == "movie" && tc.name == "type mismatch" {
			itemType = "series"
		}
		score := scoreCandidate(tc.itemName, tc.itemYear, itemType, tc.candidate)
		if above := score >= DefaultMatchThreshold; above != tc.wantAbove {
			t.Errorf("%s: score=%.3f above=%v want %v", tc.name, score, above, tc.wantAbove)
		}
	}

	svc, _, _ := setupScrape(t)
	if svc.MatchThreshold() != DefaultMatchThreshold || svc.Workers() != DefaultWorkers {
		t.Fatalf("defaults threshold=%v workers=%d", svc.MatchThreshold(), svc.Workers())
	}
	st := svc.holder.Get()
	st.SetSetting(SettingMatchThreshold, "0.85")
	st.SetSetting(SettingWorkers, "99")
	if svc.MatchThreshold() != 0.85 || svc.Workers() != maxWorkers {
		t.Fatalf("configured threshold=%v workers=%d", svc.MatchThreshold(), svc.Workers())
	}
	st.SetSetting(SettingMatchThreshold, "bogus")
	st.SetSetting(SettingWorkers, "0")
	if svc.MatchThreshold() != DefaultMatchThreshold || svc.Workers() != DefaultWorkers {
		t.Fatalf("invalid settings must fall back: threshold=%v workers=%d", svc.MatchThreshold(), svc.Workers())
	}
}
