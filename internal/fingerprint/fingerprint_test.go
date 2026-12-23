package fingerprint

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"hehe-emby/internal/library"
	"hehe-emby/internal/store"
)

func makeEpisode(t *testing.T, path string, bodyFreq int) {
	t.Helper()
	// 20s intro (440Hz) + 40s body (bodyFreq) + 15s credits (330Hz)
	filter := "[0:a][1:a][2:a]concat=n=3:v=0:a=1[a]"
	cmd := exec.Command("ffmpeg", "-y", "-v", "error",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=20",
		"-f", "lavfi", "-i", "sine=frequency="+itoa(bodyFreq)+":duration=40",
		"-f", "lavfi", "-i", "sine=frequency=330:duration=15",
		"-f", "lavfi", "-i", "color=c=black:s=160x120:d=75",
		"-filter_complex", filter, "-map", "3:v", "-map", "[a]",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v %s", err, out)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	s := ""
	for n > 0 {
		s = string(rune('0'+n%10)) + s
		n /= 10
	}
	return s
}

func TestDetectSeason(t *testing.T) {
	if !Available() {
		t.Skip("ffmpeg not available")
	}
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	lib := library.NewService(store.NewHolder(st))

	sd := filepath.Join(dir, "media", "Show (2024)", "Season 1")
	os.MkdirAll(sd, 0o755)
	makeEpisode(t, filepath.Join(sd, "Show.S01E01.mkv"), 220)
	makeEpisode(t, filepath.Join(sd, "Show.S01E02.mkv"), 550)

	l, err := lib.CreateLibrary("Shows", "series", "normal", []string{filepath.Join(dir, "media")})
	if err != nil {
		t.Fatal(err)
	}
	// Batch 2: fingerprint detection is opt-in per library.
	opts := library.DefaultLibraryOptions()
	opts.MarkerDetection = true
	if err := lib.SetLibraryOptions(l.ID, opts); err != nil {
		t.Fatal(err)
	}
	if _, err := lib.ScanLibrary(l.ID); err != nil {
		t.Fatal(err)
	}
	items, _, _ := lib.ListItems(library.ListQuery{LibraryID: l.ID})
	if len(items) != 1 {
		t.Fatalf("series items = %v", items)
	}
	series, err := lib.GetItem(items[0].ID, 0)
	if err != nil || len(series.Children) != 1 {
		t.Fatalf("series children = %v, %v", series, err)
	}
	seasonID := series.Children[0].ID
	svc := NewService(store.NewHolder(st), lib, nil)
	marked, err := svc.DetectSeason(seasonID)
	if err != nil {
		t.Fatal(err)
	}
	if marked == 0 {
		t.Fatal("no episodes marked")
	}
	season, err := lib.GetItem(seasonID, 0)
	if err != nil {
		t.Fatal(err)
	}
	foundIntro := false
	for _, ep := range season.Children {
		markers, _ := lib.GetMarkers(ep.ID)
		for _, m := range markers {
			if m.Type == "intro" {
				foundIntro = true
				// intro is 0-20s; allow ±3s tolerance
				if m.EndTicks < 15*1e7 || m.EndTicks > 25*1e7 {
					t.Fatalf("intro end = %ds, want ~20s", m.EndTicks/1e7)
				}
			}
		}
	}
	if !foundIntro {
		t.Fatal("no intro marker found")
	}
}

// Batch 2: markerDetection=false (default) keeps seasons out of the
// detection queue; markersEnabled=false does too.
func TestDetectSeasonGate(t *testing.T) {
	if !Available() {
		t.Skip("ffmpeg not available")
	}
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	lib := library.NewService(store.NewHolder(st))
	sd := filepath.Join(dir, "media", "Show (2024)", "Season 1")
	os.MkdirAll(sd, 0o755)
	os.WriteFile(filepath.Join(sd, "Show.S01E01.mkv"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(sd, "Show.S01E02.mkv"), []byte("x"), 0o644)
	l, err := lib.CreateLibrary("Shows", "series", "normal", []string{filepath.Join(dir, "media")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.ScanLibrary(l.ID); err != nil {
		t.Fatal(err)
	}
	items, _, _ := lib.ListItems(library.ListQuery{LibraryID: l.ID})
	series, err := lib.GetItem(items[0].ID, 0)
	if err != nil || len(series.Children) != 1 {
		t.Fatalf("series = %+v %v", series, err)
	}
	seasonID := series.Children[0].ID
	svc := NewService(store.NewHolder(st), lib, nil)
	if _, err := svc.DetectSeason(seasonID); err == nil ||
		!strings.Contains(err.Error(), "marker detection disabled") {
		t.Fatalf("default gate = %v", err)
	}
	// Manual admin action bypasses the markerDetection queue gate.
	if _, err := svc.DetectSeasonManual(seasonID); err != nil &&
		strings.Contains(err.Error(), "marker detection disabled") {
		t.Fatalf("manual bypass blocked by gate = %v", err)
	}
	opts := library.DefaultLibraryOptions()
	opts.MarkerDetection = true
	opts.MarkersEnabled = false
	lib.SetLibraryOptions(l.ID, opts)
	if _, err := svc.DetectSeason(seasonID); err == nil ||
		!strings.Contains(err.Error(), "marker detection disabled") {
		t.Fatalf("markersEnabled gate = %v", err)
	}
}
