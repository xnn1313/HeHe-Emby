package scrape

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"hehe-emby/internal/library"
	"hehe-emby/internal/store"
)

func fakeTMDB(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/search/movie", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"results":[{"id":123,"title":"星际穿越","original_title":"Interstellar","release_date":"2014-11-07","overview":"ov","poster_path":"/poster.jpg","backdrop_path":"/bg.jpg","vote_average":8.7}]}`)
	})
	mux.HandleFunc("/movie/123", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"id":123,"title":"星际穿越","overview":"穿越虫洞","release_date":"2014-11-07","poster_path":"/poster.jpg","backdrop_path":"/bg.jpg","vote_average":8.7,"imdb_id":"tt0816692","genres":[{"id":878,"name":"科幻"}],"production_companies":[{"id":1,"name":"传奇影业"}],"credits":{"cast":[{"id":11,"name":"马修·麦康纳","character":"库珀","profile_path":"/p11.jpg","order":0}],"crew":[{"id":12,"name":"克里斯托弗·诺兰","job":"Director","profile_path":""}]}}`)
	})
	mux.HandleFunc("/search/tv", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"results":[{"id":456,"name":"暗黑","original_name":"Dark","first_air_date":"2017-12-01","overview":"ov","poster_path":"/tvposter.jpg","vote_average":8.4}]}`)
	})
	mux.HandleFunc("/tv/456", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"id":456,"name":"暗黑","overview":"时间旅行","first_air_date":"2017-12-01","poster_path":"/tvposter.jpg","vote_average":8.4,"genres":[{"id":18,"name":"剧情"}],"networks":[{"id":2,"name":"Netflix"}],"credits":{"cast":[],"crew":[]},"external_ids":{"imdb_id":"tt5753856"}}`)
	})
	mux.HandleFunc("/movie/123/images", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"posters":[{"file_path":"/poster.jpg","iso_639_1":"zh","vote_average":9.0,"vote_count":100},{"file_path":"/textless.jpg","iso_639_1":null,"vote_average":5.0,"vote_count":2}],"backdrops":[]}`)
	})
	mux.HandleFunc("/tv/456/season/1", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"id":1,"name":"第 1 季","poster_path":"/s1.jpg","episodes":[{"id":1001,"name":"秘密","overview":"ep1","air_date":"2017-12-01","episode_number":1,"season_number":1,"still_path":"/still1.jpg"},{"id":1002,"name":"谎言","overview":"ep2","air_date":"2017-12-01","episode_number":2,"season_number":1,"still_path":""}]}`)
	})
	img := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		if strings.Contains(r.URL.Path, "textless") {
			w.Write([]byte("\xff\xd8\xff\xe0textless-jpeg"))
			return
		}
		w.Write([]byte("\xff\xd8\xff\xe0fake-jpeg"))
	}
	mux.HandleFunc("/w780/", img)
	mux.HandleFunc("/original/", img)
	mux.HandleFunc("/w1280/", img)
	mux.HandleFunc("/w185/", img)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	t.Setenv("HEHE_TMDB_BASE_URL", srv.URL)
	t.Setenv("HEHE_TMDB_IMAGE_BASE", srv.URL)
	return srv
}

func setupScrape(t *testing.T) (*Service, *library.Service, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	holder := store.NewHolder(st)
	lib := library.NewService(holder)
	lib.ImageCacheDir = filepath.Join(dir, "imgcache")
	svc := NewService(holder, lib, filepath.Join(dir, "metadata"), nil)
	if err := st.SetSetting(SettingAPIKey, "testkey123"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSetting(SettingFFprobe, "0"); err != nil {
		t.Fatal(err)
	}
	return svc, lib, dir
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestScrapeMovie(t *testing.T) {
	fakeTMDB(t)
	svc, lib, dir := setupScrape(t)
	media := t.TempDir()
	writeFile(t, filepath.Join(media, "Interstellar (2014)", "Interstellar.2014.mkv"), "data")

	lb, err := lib.CreateLibrary("Films", "movie", "normal", []string{media})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.ScanLibrary(lb.ID); err != nil {
		t.Fatal(err)
	}
	items, total, _ := lib.ListItems(library.ListQuery{LibraryID: lb.ID})
	if total != 1 {
		t.Fatalf("items = %d", total)
	}
	res, err := svc.ScrapeItem(items[0].ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Matched || res.TmdbID != "123" {
		t.Fatalf("result = %+v", res)
	}
	detail, err := lib.GetItem(items[0].ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if detail.TmdbID != "123" || detail.ImdbID != "tt0816692" || detail.Rating != 8.7 || detail.Overview != "穿越虫洞" {
		t.Fatalf("detail = %+v", detail.Item)
	}
	if len(detail.People) != 2 || detail.People[0].Name != "马修·麦康纳" || !detail.People[0].HasImage {
		t.Fatalf("people = %+v", detail.People)
	}
	hasPrimary := false
	for _, typ := range detail.Images {
		if typ == "Primary" {
			hasPrimary = true
		}
	}
	if !hasPrimary {
		t.Fatalf("images = %v", detail.Images)
	}
	poster := filepath.Join(dir, "metadata", "items", fmt.Sprint(items[0].ID), "poster.jpg")
	posterData, err := os.ReadFile(poster)
	if err != nil {
		t.Fatalf("poster not downloaded: %v", err)
	}
	// Textless poster preferred over the zh one from details.
	if !strings.Contains(string(posterData), "textless") {
		t.Fatalf("expected textless poster, got %q", posterData)
	}
	// Second scrape without force is a no-op (still matched).
	res2, err := svc.ScrapeItem(items[0].ID, false)
	if err != nil || !res2.Matched {
		t.Fatalf("res2 = %+v, %v", res2, err)
	}
}

func TestScrapeSeries(t *testing.T) {
	fakeTMDB(t)
	svc, lib, _ := setupScrape(t)
	media := t.TempDir()
	writeFile(t, filepath.Join(media, "Dark (2017)", "Season 1", "Dark.S01E01.mkv"), "data")
	writeFile(t, filepath.Join(media, "Dark (2017)", "Season 1", "Dark.S01E02.mkv"), "data")

	lb, err := lib.CreateLibrary("Shows", "series", "normal", []string{media})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.ScanLibrary(lb.ID); err != nil {
		t.Fatal(err)
	}
	items, total, _ := lib.ListItems(library.ListQuery{LibraryID: lb.ID})
	if total != 1 {
		t.Fatalf("items = %d", total)
	}
	res, err := svc.ScrapeItem(items[0].ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Matched || res.TmdbID != "456" {
		t.Fatalf("result = %+v", res)
	}
	detail, _ := lib.GetItem(items[0].ID, 0)
	if len(detail.Children) != 1 {
		t.Fatalf("seasons = %d", len(detail.Children))
	}
	season, _ := lib.GetItem(detail.Children[0].ID, 0)
	if len(season.Children) != 2 {
		t.Fatalf("episodes = %d", len(season.Children))
	}
	names := season.Children[0].Name + "," + season.Children[1].Name
	if !strings.Contains(names, "秘密") || !strings.Contains(names, "谎言") {
		t.Fatalf("episode names = %q", names)
	}
	// Episode 1 has a TMDB still → Primary image registered.
	ep1, _ := lib.GetItem(season.Children[0].ID, 0)
	hasPrimary := false
	for _, typ := range ep1.Images {
		if typ == "Primary" {
			hasPrimary = true
		}
	}
	if !hasPrimary {
		t.Fatalf("episode still missing: images = %v", ep1.Images)
	}
}

func TestIdentify(t *testing.T) {
	fakeTMDB(t)
	svc, lib, _ := setupScrape(t)
	media := t.TempDir()
	writeFile(t, filepath.Join(media, "Unknown (2014)", "unknown.mkv"), "data")

	lb, err := lib.CreateLibrary("Films", "movie", "normal", []string{media})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.ScanLibrary(lb.ID); err != nil {
		t.Fatal(err)
	}
	items, _, _ := lib.ListItems(library.ListQuery{LibraryID: lb.ID})
	results, err := svc.IdentifySearch(items[0].ID, "Interstellar", 2014)
	if err != nil || len(results) != 1 || results[0].ID != 123 {
		t.Fatalf("search = %+v, %v", results, err)
	}
	res, err := svc.IdentifyApply(items[0].ID, 123)
	if err != nil || !res.Matched || res.TmdbID != "123" {
		t.Fatalf("apply = %+v, %v", res, err)
	}
	detail, _ := lib.GetItem(items[0].ID, 0)
	if detail.Name != "星际穿越" {
		t.Fatalf("name = %q", detail.Name)
	}
	// NFO write-back happened (normal mode).
	if _, err := os.Stat(filepath.Join(media, "Unknown (2014)", "movie.nfo")); err != nil {
		t.Fatalf("movie.nfo not written: %v", err)
	}
}
