package scrape

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"hehe-emby/internal/library"
)

// Batch 5a: scrape fills person external ids from TMDB person detail
// (credits carry only the TMDB id), caches the lookup, skips it when
// the IMDb id is already stored, and keys avatars by external id.
func TestBatch5aScrapePersonExternalIDs(t *testing.T) {
	var personCalls atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/search/movie", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"results":[{"id":123,"title":"Film","original_title":"Film","release_date":"2020-01-01","vote_average":8.0}]}`)
	})
	mux.HandleFunc("/movie/123", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"id":123,"title":"Film","overview":"ov","release_date":"2020-01-01","poster_path":"","backdrop_path":"","vote_average":8.0,"imdb_id":"tt0000123","genres":[],"production_companies":[],"credits":{"cast":[{"id":11,"name":"Actor One","character":"Hero","profile_path":"","order":0},{"id":12,"name":"Actor Two","character":"Sidekick","profile_path":"/p12.jpg","order":1}],"crew":[{"id":13,"name":"Director One","job":"Director","profile_path":""}]}}`)
	})
	mux.HandleFunc("/movie/123/images", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"posters":[],"backdrops":[]}`)
	})
	// Person detail: IMDb + wikidata in external_ids, profile path
	// fallback for Actor One (credits had none).
	mux.HandleFunc("/person/11", func(w http.ResponseWriter, r *http.Request) {
		personCalls.Add(1)
		if !strings.Contains(r.URL.RawQuery, "external_ids") {
			t.Errorf("person detail without external_ids append: %s", r.URL.RawQuery)
		}
		fmt.Fprint(w, `{"id":11,"name":"Actor One","imdb_id":"nm0000011","profile_path":"/p11.jpg","external_ids":{"imdb_id":"nm0000011","wikidata_id":"Q11"}}`)
	})
	mux.HandleFunc("/person/12", func(w http.ResponseWriter, r *http.Request) {
		personCalls.Add(1)
		fmt.Fprint(w, `{"id":12,"name":"Actor Two","imdb_id":"nm0000012","profile_path":"/p12.jpg","external_ids":{"imdb_id":"nm0000012"}}`)
	})
	// Director detail fails: scrape must still succeed with TMDB id only.
	mux.HandleFunc("/person/13", func(w http.ResponseWriter, r *http.Request) {
		personCalls.Add(1)
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	mux.HandleFunc("/w185/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write([]byte("\xff\xd8\xff\xe0fake-jpeg"))
	})
	fakeProvider(t, mux)
	svc, lib, dir := setupScrape(t)

	media := t.TempDir()
	writeFile(t, filepath.Join(media, "Film (2020)", "film.mkv"), "data")
	it := scanOne(t, lib, "Films", "movie", media)
	res, err := svc.ScrapeItem(it.ID, false)
	if err != nil || !res.Matched {
		t.Fatalf("scrape = %+v, %v", res, err)
	}
	detail, _ := lib.GetItem(it.ID, 0)
	if len(detail.People) != 3 {
		t.Fatalf("people = %+v, want 3", detail.People)
	}
	byName := map[string]library.Person{}
	for _, p := range detail.People {
		byName[p.Name] = p
	}
	one := byName["Actor One"]
	if one.TmdbID != "11" || one.ImdbID != "nm0000011" || one.ProviderIDs["wikidata"] != "Q11" {
		t.Fatalf("actor one ids = %+v", one)
	}
	if !one.HasImage {
		t.Fatal("actor one avatar missing (person detail profile fallback)")
	}
	if _, err := os.Stat(filepath.Join(dir, "metadata", "people", "11.jpg")); err != nil {
		t.Fatalf("avatar not keyed by tmdb id: %v", err)
	}
	if two := byName["Actor Two"]; two.ImdbID != "nm0000012" || !two.HasImage {
		t.Fatalf("actor two = %+v", two)
	}
	if d := byName["Director One"]; d.TmdbID != "13" || d.ImdbID != "" {
		t.Fatalf("director after failed detail = %+v, want tmdb only", d)
	}
	if personCalls.Load() != 3 {
		t.Fatalf("person detail calls = %d, want 3", personCalls.Load())
	}

	// Force rescrape: stored IMDb ids skip the detail fetch for
	// actors (director retries and fails again, still non-fatal).
	if _, err := svc.ScrapeItem(it.ID, true); err != nil {
		t.Fatal(err)
	}
	if personCalls.Load() != 4 {
		t.Fatalf("person detail calls after rescrape = %d, want 4 (only director retried)", personCalls.Load())
	}
	detail, _ = lib.GetItem(it.ID, 0)
	if len(detail.People) != 3 {
		t.Fatalf("people after rescrape = %+v, want 3 (no duplicates)", detail.People)
	}
}
