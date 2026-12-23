package library

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSubtitlesAndRuntime(t *testing.T) {
	dir := t.TempDir()
	movie := filepath.Join(dir, "Film.2020.mkv")
	writeFile(t, movie, "x")
	writeFile(t, filepath.Join(dir, "Film.2020.srt"), "1\n00:00:01,000 --> 00:00:02,000\nhi\n")
	writeFile(t, filepath.Join(dir, "Film.2020.zh.ass"), "ass")
	writeFile(t, filepath.Join(dir, "Other.2020.srt"), "no")

	subs := SubtitlesForFile(movie)
	if len(subs) != 2 {
		t.Fatalf("subs = %+v, want 2", subs)
	}
	if subs[0].Format != "srt" || subs[1].Language != "chi" || subs[1].Format != "ass" {
		t.Fatalf("subs = %+v", subs)
	}

	if got := RuntimeTicks(ItemFile{MediainfoJSON: `{"Duration": 3600}`}); got != 3600*1e7 {
		t.Fatalf("RuntimeTicks duration = %d", got)
	}
	if got := RuntimeTicks(ItemFile{MediainfoJSON: `{"MediaSources":[{"RunTimeTicks": 12345}]}`}); got != 12345 {
		t.Fatalf("RuntimeTicks ticks = %d", got)
	}
	if got := RuntimeTicks(ItemFile{MediainfoJSON: `{}`}); got != 0 {
		t.Fatalf("RuntimeTicks empty = %d", got)
	}
	// ffprobe style: duration as string inside format.
	if got := RuntimeTicks(ItemFile{MediainfoJSON: `{"format":{"duration":"120.500000","bit_rate":"800000"}}`}); got != int64(120.5*1e7) {
		t.Fatalf("RuntimeTicks ffprobe = %d", got)
	}
}

func TestDeepDelete(t *testing.T) {
	svc := newTestService(t)
	root := t.TempDir()
	movieDir := filepath.Join(root, "Film (2020)")
	writeFile(t, filepath.Join(movieDir, "Film.2020.mkv"), "data")
	strmDir := filepath.Join(root, "Stream Film (2021)")
	target := filepath.Join(t.TempDir(), "real.mkv")
	writeFile(t, target, "real")
	writeFile(t, filepath.Join(strmDir, "Stream.Film.2021.strm"), target+"\n")

	lib, err := svc.CreateLibrary("Films", "movie", "normal", []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ScanLibrary(lib.ID); err != nil {
		t.Fatal(err)
	}
	items, total, err := svc.ListItems(ListQuery{LibraryID: lib.ID})
	if err != nil || total != 2 {
		t.Fatalf("items = %d, %v", total, err)
	}
	var filmID, strmID int64
	for _, it := range items {
		if it.Name == "Film" {
			filmID = it.ID
		} else {
			strmID = it.ID
		}
	}

	// Shallow delete: DB gone, file stays.
	if err := svc.DeleteItem(filmID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(movieDir, "Film.2020.mkv")); err != nil {
		t.Fatalf("shallow delete removed file: %v", err)
	}

	// Deep delete strm: strm file + local target + empty dirs removed.
	if err := svc.DeleteItem(strmID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(strmDir, "Stream.Film.2021.strm")); !os.IsNotExist(err) {
		t.Fatal("strm file not deleted")
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatal("strm target not deleted")
	}
	if _, err := os.Stat(strmDir); !os.IsNotExist(err) {
		t.Fatal("empty dir not removed")
	}
	_, total, _ = svc.ListItems(ListQuery{LibraryID: lib.ID})
	if total != 0 {
		t.Fatalf("items after deletes = %d, want 0", total)
	}
}
