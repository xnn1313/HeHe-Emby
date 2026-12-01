package ratings

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"hehe-emby/internal/library"
	"hehe-emby/internal/store"
)

func TestRatingsFetch(t *testing.T) {
	douban := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/j/search_suggest":
			fmt.Fprint(w, `[{"id":"1292052","title":"肖申克的救赎","year":"1994","type":"movie"}]`)
		case "/j/subject_abstract":
			fmt.Fprint(w, `{"subject":{"rate":"9.7"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer douban.Close()
	mdb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"ratings":[{"source":"mdblist","score":8.9},{"source":"imdb","value":9.3}]}`)
	}))
	defer mdb.Close()
	t.Setenv("HEHE_DOUBAN_BASE", douban.URL)
	t.Setenv("HEHE_MDBLIST_BASE", mdb.URL)

	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	holder := store.NewHolder(st)
	lib := library.NewService(holder)
	st.SetSetting(SettingMDBListKey, "testkey")
	svc := NewService(holder, lib, nil)

	md := filepath.Join(dir, "media")
	os.MkdirAll(filepath.Join(md, "Shawshank (1994)"), 0o755)
	os.WriteFile(filepath.Join(md, "Shawshank (1994)", "Shawshank.1994.mkv"), []byte("x"), 0o644)
	l, err := lib.CreateLibrary("Films", "movie", "normal", []string{md})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.ScanLibrary(l.ID); err != nil {
		t.Fatal(err)
	}
	items, _, _ := lib.ListItems(library.ListQuery{LibraryID: l.ID})
	if len(items) != 1 {
		t.Fatalf("items = %v", items)
	}
	it := items[0].Item
	it.TmdbID = "278"
	out, err := svc.FetchForItem(it)
	if err != nil {
		t.Fatal(err)
	}
	if out["douban_rating"] != 9.7 || out["mdblist_rating"] != 8.9 {
		t.Fatalf("out = %v", out)
	}
	detail, err := lib.GetItem(it.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if detail.DoubanRating != 9.7 || detail.MDBListRating != 8.9 || detail.DoubanID != "1292052" {
		t.Fatalf("stored ratings = %v %v %q", detail.DoubanRating, detail.MDBListRating, detail.DoubanID)
	}
}
