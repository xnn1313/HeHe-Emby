package library

import (
	"path/filepath"
	"testing"
)

func TestBDMVScan(t *testing.T) {
	svc := newTestService(t)
	root := t.TempDir()
	stream := filepath.Join(root, "Some Film (2020)", "BDMV", "STREAM")
	writeFile(t, filepath.Join(stream, "00001.m2ts"), "small")
	writeFile(t, filepath.Join(stream, "00002.m2ts"), "much-bigger-feature-content-here")

	lib, err := svc.CreateLibrary("Films", "movie", "normal", []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ScanLibrary(lib.ID); err != nil {
		t.Fatal(err)
	}
	items, total, _ := svc.ListItems(ListQuery{LibraryID: lib.ID})
	if total != 1 {
		t.Fatalf("items = %d", total)
	}
	if items[0].Name != "Some Film" || items[0].Year != 2020 {
		t.Fatalf("name/year = %q %d", items[0].Name, items[0].Year)
	}
	detail, _ := svc.GetItem(items[0].ID, 0)
	if len(detail.Files) != 1 || filepath.Base(detail.Files[0].Path) != "00002.m2ts" {
		t.Fatalf("files = %+v", detail.Files)
	}
}

func TestPeopleMergeHide(t *testing.T) {
	svc := newTestService(t)
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "Film (2020)", "film.mkv"), "data")
	lib, _ := svc.CreateLibrary("Films", "movie", "normal", []string{root})
	svc.ScanLibrary(lib.ID)
	items, _, _ := svc.ListItems(ListQuery{LibraryID: lib.ID})
	id := items[0].ID
	if err := svc.ApplyScrape(id, ScrapeData{People: []ScrapedPerson{
		{Name: "张三", TmdbID: "1", Role: "Actor"},
		{Name: "张三丰", TmdbID: "", Role: "Actor"},
	}}); err != nil {
		t.Fatal(err)
	}
	people, err := svc.ListPeople()
	if err != nil || len(people) != 2 {
		t.Fatalf("people = %+v, %v", people, err)
	}
	var fromID, toID int64
	for _, p := range people {
		if p.Name == "张三丰" {
			fromID = p.ID
		} else {
			toID = p.ID
		}
	}
	if err := svc.MergePeople(fromID, toID); err != nil {
		t.Fatal(err)
	}
	people, _ = svc.ListPeople()
	if len(people) != 1 {
		t.Fatalf("after merge people = %d", len(people))
	}
	detail, _ := svc.GetItem(id, 0)
	if len(detail.People) != 1 || detail.People[0].Name != "张三" {
		t.Fatalf("item people = %+v", detail.People)
	}
	if err := svc.SetPersonHidden(toID, true); err != nil {
		t.Fatal(err)
	}
	detail, _ = svc.GetItem(id, 0)
	if len(detail.People) != 0 {
		t.Fatalf("hidden person still shown: %+v", detail.People)
	}
}

func TestMarkersAndChapters(t *testing.T) {
	svc := newTestService(t)
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "Film (2020)", "film.mkv"), "data")
	lib, _ := svc.CreateLibrary("Films", "movie", "normal", []string{root})
	svc.ScanLibrary(lib.ID)
	items, _, _ := svc.ListItems(ListQuery{LibraryID: lib.ID})
	id := items[0].ID
	if err := svc.SetMarker(id, Marker{Type: "intro", StartTicks: 10_000_000, EndTicks: 900_000_000}); err != nil {
		t.Fatal(err)
	}
	if err := svc.SetMarker(id, Marker{Type: "bogus"}); err == nil {
		t.Fatal("bogus marker type should fail")
	}
	markers, err := svc.GetMarkers(id)
	if err != nil || len(markers) != 1 || markers[0].EndTicks != 900_000_000 {
		t.Fatalf("markers = %+v, %v", markers, err)
	}
	// Update in place.
	svc.SetMarker(id, Marker{Type: "intro", StartTicks: 0, EndTicks: 500_000_000})
	markers, _ = svc.GetMarkers(id)
	if len(markers) != 1 || markers[0].EndTicks != 500_000_000 {
		t.Fatalf("markers after update = %+v", markers)
	}
	svc.DeleteMarker(id, "intro")
	markers, _ = svc.GetMarkers(id)
	if len(markers) != 0 {
		t.Fatalf("markers after delete = %+v", markers)
	}

	ch := Chapters(ItemFile{MediainfoJSON: `{"chapters":[{"start_time":"0.000000","end_time":"60.500000","tags":{"title":"Opening"}},{"start_time":"60.500000","end_time":"120.000000","tags":{}}]}`})
	if len(ch) != 2 || ch[0].Name != "Opening" || ch[0].EndTicks != 605_000_000 {
		t.Fatalf("chapters = %+v", ch)
	}
}
