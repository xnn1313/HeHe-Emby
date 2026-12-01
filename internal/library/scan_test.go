package library

import (
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"

	"nova-server/internal/store"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeJPEG(t *testing.T, path string, w, h int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{200, 100, 50, 255})
		}
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := jpeg.Encode(f, img, nil); err != nil {
		t.Fatal(err)
	}
}

func newTestService(t *testing.T) *Service {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	svc := NewService(store.NewHolder(st))
	svc.ImageCacheDir = filepath.Join(t.TempDir(), "imgcache")
	return svc
}

func TestScanMovieAndSeriesReadonly(t *testing.T) {
	svc := newTestService(t)
	root := t.TempDir()

	// Movie with NFO, poster, two versions, mediainfo.
	movieDir := filepath.Join(root, "The Matrix (1999)")
	writeFile(t, filepath.Join(movieDir, "The.Matrix.1999.2160p.mkv"), "fake-video-1")
	writeFile(t, filepath.Join(movieDir, "The.Matrix.1999.1080p.mkv"), "fake-video-2")
	writeFile(t, filepath.Join(movieDir, "movie.nfo"), `<?xml version="1.0"?>
<movie><title>The Matrix</title><year>1999</year><plot>A hacker learns the truth.</plot>
<uniqueid type="tmdb">603</uniqueid><genre>Sci-Fi</genre><studio>Warner Bros</studio>
<actor><name>Keanu Reeves</name><role>Neo</role></actor></movie>`)
	writeFile(t, filepath.Join(movieDir, "The.Matrix.1999.2160p-mediainfo.json"), `{"Bitrate": 50000000}`)
	writeJPEG(t, filepath.Join(movieDir, "poster.jpg"), 100, 150)

	// Loose movie at root.
	writeFile(t, filepath.Join(root, "Loose Film 2020.mp4"), "fake")

	// Series with two episodes.
	showDir := filepath.Join(root, "My Show (2021)")
	writeFile(t, filepath.Join(showDir, "tvshow.nfo"), `<?xml version="1.0"?>
<tvshow><title>My Show</title><year>2021</year><genre>Drama</genre></tvshow>`)
	writeJPEG(t, filepath.Join(showDir, "poster.jpg"), 80, 120)
	writeFile(t, filepath.Join(showDir, "Season 1", "My.Show.S01E01.mkv"), "ep1")
	writeFile(t, filepath.Join(showDir, "Season 1", "My.Show.S01E02.mkv"), "ep2")

	lib, err := svc.CreateLibrary("Test", "mixed", "readonly", []string{root})
	if err != nil {
		t.Fatal(err)
	}

	// Snapshot mtimes to prove readonly (no writes into media dir).
	before := map[string]int64{}
	filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			before[p] = info.ModTime().UnixNano()
		}
		return nil
	})

	scan, err := svc.ScanLibrary(lib.ID)
	if err != nil {
		t.Fatal(err)
	}
	if scan.Status != "done" || scan.Added != 5 {
		t.Fatalf("scan = %+v, want done/added=5", scan)
	}

	filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			if before[p] != info.ModTime().UnixNano() {
				t.Errorf("media file modified by readonly scan: %s", p)
			}
		}
		return nil
	})

	items, total, err := svc.ListItems(ListQuery{LibraryID: lib.ID})
	if err != nil || total != 3 {
		t.Fatalf("ListItems total = %d, %v; want 3 (2 movies + 1 series)", total, err)
	}
	var matrix *ItemSummary
	for i := range items {
		if items[i].Name == "The Matrix" {
			matrix = &items[i]
		}
	}
	if matrix == nil {
		t.Fatalf("The Matrix not found in %+v", items)
	}
	if matrix.Versions != 2 || !matrix.HasPrimary || matrix.Year != 1999 || matrix.TmdbID != "603" {
		t.Fatalf("matrix summary wrong: %+v", matrix)
	}

	detail, err := svc.GetItem(matrix.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(detail.Files) != 2 || detail.Files[0].Bitrate != 50000000 {
		t.Fatalf("files/bitrate wrong: %+v", detail.Files)
	}
	if len(detail.People) != 1 || detail.People[0].Name != "Keanu Reeves" || detail.People[0].Character != "Neo" {
		t.Fatalf("people wrong: %+v", detail.People)
	}
	if len(detail.Tags) != 2 {
		t.Fatalf("tags wrong: %+v", detail.Tags)
	}

	// Series children: 1 season, 2 episodes.
	var show *ItemSummary
	for i := range items {
		if items[i].Type == "series" {
			show = &items[i]
		}
	}
	showDetail, err := svc.GetItem(show.ID, 0)
	if err != nil || len(showDetail.Children) != 1 {
		t.Fatalf("show children: %+v, %v", showDetail, err)
	}
	seasonDetail, err := svc.GetItem(showDetail.Children[0].ID, 0)
	if err != nil || len(seasonDetail.Children) != 2 {
		t.Fatalf("season children: %+v, %v", seasonDetail, err)
	}

	// Incremental rescan: nothing added.
	scan2, err := svc.ScanLibrary(lib.ID)
	if err != nil || scan2.Added != 0 || scan2.Removed != 0 {
		t.Fatalf("rescan = %+v, %v; want no changes", scan2, err)
	}

	// Remove one episode: removed=1, item cleaned up.
	os.Remove(filepath.Join(showDir, "Season 1", "My.Show.S01E02.mkv"))
	scan3, err := svc.ScanLibrary(lib.ID)
	if err != nil || scan3.Removed != 1 {
		t.Fatalf("scan3 = %+v, %v; want removed=1", scan3, err)
	}
	seasonDetail2, _ := svc.GetItem(showDetail.Children[0].ID, 0)
	if len(seasonDetail2.Children) != 1 {
		t.Fatalf("episodes after removal = %d, want 1", len(seasonDetail2.Children))
	}

	// Search + facets.
	found, people, err := svc.SearchHints("Matrix", 10)
	if err != nil || len(found) != 1 {
		t.Fatalf("search = %d, %v", len(found), err)
	}
	if _, people, _ = svc.SearchHints("Keanu", 10); len(people) != 1 {
		t.Fatalf("people search = %+v", people)
	}
	genres, studios, years, err := svc.Facets(lib.ID)
	if err != nil || len(genres) != 2 || len(studios) != 1 || len(years) == 0 {
		t.Fatalf("facets = %v %v %v, %v", genres, studios, years, err)
	}

	// Image resize + cache (JPEG).
	src, err := svc.ImagePath(matrix.ID, "Primary")
	if err != nil {
		t.Fatal(err)
	}
	small, err := svc.ResizedImage(src, 50, "jpeg")
	if err != nil || small == src {
		t.Fatalf("ResizedImage = %q, %v", small, err)
	}
	f, _ := os.Open(small)
	img, _, err := image.Decode(f)
	f.Close()
	if err != nil || img.Bounds().Dx() != 50 {
		t.Fatalf("resized width = %v, %v; want 50", img.Bounds(), err)
	}

	// WebP output: valid RIFF/WEBP when libwebp is available (JPEG fallback otherwise).
	webpPath, err := svc.ResizedImage(src, 50, "webp")
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(webpPath)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Ext(webpPath) == ".webp" {
		if len(data) < 12 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
			t.Fatalf("webp header wrong: %q", data[:12])
		}
		dec, err := decodeImage(webpPath)
		if err != nil || dec.Bounds().Dx() != 50 {
			t.Fatalf("webp decode = %v, %v", dec, err)
		}
	}
}

func TestDeleteProtection(t *testing.T) {
	svc := newTestService(t)
	root := t.TempDir()
	for i := 0; i < 12; i++ {
		writeFile(t, filepath.Join(root, "Film "+string(rune('A'+i))+" 2000.mkv"), "x")
	}
	lib, err := svc.CreateLibrary("Films", "movie", "normal", []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ScanLibrary(lib.ID); err != nil {
		t.Fatal(err)
	}
	// Remove 10 of 12 files (83% > 50% threshold): deletions must be blocked.
	for i := 0; i < 10; i++ {
		os.Remove(filepath.Join(root, "Film "+string(rune('A'+i))+" 2000.mkv"))
	}
	scan, err := svc.ScanLibrary(lib.ID)
	if err != nil {
		t.Fatal(err)
	}
	if scan.Status != "delete_blocked" || scan.Removed != 0 {
		t.Fatalf("scan = %+v, want delete_blocked/removed=0", scan)
	}
	_, total, _ := svc.ListItems(ListQuery{LibraryID: lib.ID})
	if total != 12 {
		t.Fatalf("items after blocked delete = %d, want 12", total)
	}
}

func TestScanLibraryPathScoped(t *testing.T) {
	svc := newTestService(t)
	root := t.TempDir()
	dirA := filepath.Join(root, "Film A (2001)")
	dirB := filepath.Join(root, "Film B (2002)")
	writeFile(t, filepath.Join(dirA, "Film.A.2001.mkv"), "a")
	writeFile(t, filepath.Join(dirB, "Film.B.2002.mkv"), "b")
	lib, err := svc.CreateLibrary("Films", "movie", "normal", []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ScanLibrary(lib.ID); err != nil {
		t.Fatal(err)
	}
	// Remove B's file, then dir-scan only A: B must survive.
	os.Remove(filepath.Join(dirB, "Film.B.2002.mkv"))
	writeFile(t, filepath.Join(dirA, "Film.A.2001.1080p.mkv"), "a2")
	scan, err := svc.ScanLibraryPath(lib.ID, dirA)
	if err != nil {
		t.Fatal(err)
	}
	if scan.Added != 1 || scan.Removed != 0 {
		t.Fatalf("scoped scan = %+v, want added=1 removed=0", scan)
	}
	_, total, _ := svc.ListItems(ListQuery{LibraryID: lib.ID})
	if total != 2 {
		t.Fatalf("items after scoped scan = %d, want 2", total)
	}
	// Full scan now removes B.
	scan, err = svc.ScanLibrary(lib.ID)
	if err != nil || scan.Removed != 1 {
		t.Fatalf("full scan = %+v, %v; want removed=1", scan, err)
	}
	_, total, _ = svc.ListItems(ListQuery{LibraryID: lib.ID})
	if total != 1 {
		t.Fatalf("items after full scan = %d, want 1", total)
	}
}

func TestCleanTitle(t *testing.T) {
	cases := []struct {
		in, want string
		year     int
	}{
		{"The.Matrix.1999.1080p.BluRay.x264", "The Matrix", 1999},
		{"My Show (2021)", "My Show", 2021},
		{"Loose Film 2020.mp4", "Loose Film", 2020},
		{"Plain Name", "Plain Name", 0},
	}
	for _, c := range cases {
		got, y := CleanTitle(c.in)
		if got != c.want || y != c.year {
			t.Errorf("CleanTitle(%q) = (%q, %d), want (%q, %d)", c.in, got, y, c.want, c.year)
		}
	}
}
