package library

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Batch 2: options round-trip with unknown fields, defaults filling,
// validation naming the field, effective follow-global resolution.
func TestLibraryOptionsRoundTrip(t *testing.T) {
	raw := `{"hideStrmUrl":true,"scanConcurrency":8,"markersEnabled":false,
		"futureField":{"nested":[1,2]},"anotherNew":"x"}`
	o, err := ParseLibraryOptions(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !o.HideStrmURL || o.ScanConcurrency != 8 || o.MarkersEnabled {
		t.Fatalf("parsed = %+v", o)
	}
	// Defaults fill the rest.
	if o.MetadataMode != "normal" || o.ImageLanguage != "follow" ||
		o.VersionSort != "dynamicRange" || o.RefreshScan != "none" ||
		!o.MarkerOnline || !o.SubtitleUseMetadata || o.MarkerDetection {
		t.Fatalf("defaults not filled: %+v", o)
	}
	out, err := json.Marshal(o)
	if err != nil {
		t.Fatal(err)
	}
	var back map[string]any
	if err := json.Unmarshal(out, &back); err != nil {
		t.Fatal(err)
	}
	if _, ok := back["futureField"]; !ok {
		t.Fatalf("unknown field lost: %s", out)
	}
	if back["anotherNew"] != "x" {
		t.Fatalf("unknown field lost: %s", out)
	}
	// All 24 known fields present.
	if len(back) != 26 {
		t.Fatalf("field count = %d, want 24 known + 2 unknown: %s", len(back), out)
	}
	if back["metadataPlugins"] == nil || back["subtitleSources"] == nil {
		t.Fatalf("slices must marshal as []: %s", out)
	}
	// Empty = defaults; explicit false beats true default.
	d, _ := ParseLibraryOptions("")
	if !d.MarkersEnabled || d.ScanConcurrency != 0 {
		t.Fatalf("empty options = %+v", d)
	}
}

func TestLibraryOptionsValidate(t *testing.T) {
	bad := []string{
		`{"scanConcurrency":65}`,
		`{"scanConcurrency":-1}`,
		`{"metadataMode":"weird"}`,
		`{"versionSort":"size"}`,
		`{"refreshScan":"daily"}`,
		`{"imageLanguage":"sometimes"}`,
		`{"metadataCountry":"CHN"}`,
		`{"metadataLanguage":"not a lang!"}`,
		`{"subtitleSources":["a","b","c"]}`,
		`{"metadataPlugins":[""]}`,
	}
	for _, raw := range bad {
		o, err := ParseLibraryOptions(raw)
		if err != nil {
			t.Fatalf("%s parse: %v", raw, err)
		}
		err = o.Validate()
		if err == nil || !strings.Contains(err.Error(), "options.") {
			t.Fatalf("%s validate = %v, want options.<field> error", raw, err)
		}
	}
	// Type error names the field too.
	if _, err := ParseLibraryOptions(`{"scanConcurrency":"eight"}`); err == nil ||
		!strings.Contains(err.Error(), "options.scanConcurrency") {
		t.Fatalf("type error = %v", err)
	}
	good, _ := ParseLibraryOptions(`{"scanConcurrency":64,"imageLanguage":"ja","metadataCountry":"jp","subtitleSources":["a","b"]}`)
	if err := good.Validate(); err != nil {
		t.Fatalf("valid options rejected: %v", err)
	}
}

func TestLibraryOptionsEffective(t *testing.T) {
	o := DefaultLibraryOptions()
	e := o.Effective("en-US", "")
	if e.MetadataLanguage != "en-US" || e.TitleLanguage != "en-US" ||
		e.ImageLanguage != "en-US" || e.ScanConcurrency != DefaultScanConcurrency {
		t.Fatalf("effective follow-global = %+v", e)
	}
	// Legacy per-library scrape_language beats the global.
	e = o.Effective("en-US", "ja-JP")
	if e.MetadataLanguage != "ja-JP" {
		t.Fatalf("legacy language = %q", e.MetadataLanguage)
	}
	// Explicit values win; none stays none; country upper-cased.
	o.MetadataLanguage = "ko-KR"
	o.TitleLanguage = "en"
	o.ImageLanguage = "none"
	o.MetadataCountry = "kr"
	o.ScanConcurrency = 8
	e = o.Effective("en-US", "ja-JP")
	if e.MetadataLanguage != "ko-KR" || e.TitleLanguage != "en" ||
		e.ImageLanguage != "none" || e.MetadataCountry != "KR" || e.ScanConcurrency != 8 {
		t.Fatalf("effective explicit = %+v", e)
	}
	// No global anywhere: zh-CN.
	e = DefaultLibraryOptions().Effective("", "")
	if e.MetadataLanguage != "zh-CN" {
		t.Fatalf("fallback language = %q", e.MetadataLanguage)
	}
}

func TestVersionSort(t *testing.T) {
	mk := func(path string, size, bitrate int64, mi string) ItemFile {
		return ItemFile{Path: path, Size: size, Bitrate: bitrate, MediainfoJSON: mi}
	}
	hdr := `{"streams":[{"codec_type":"video","width":3840,"height":2160,"color_transfer":"smpte2084"}]}`
	dv := `{"streams":[{"codec_type":"video","width":3840,"height":2160,"side_data_list":[{"dv_profile":8}]}]}`
	sdr := `{"streams":[{"codec_type":"video","width":1920,"height":1080}]}`
	files := []ItemFile{
		mk("/m/Film.1080p.mkv", 100, 8000, sdr),
		mk("/m/Film.2160p.HDR.mkv", 400, 40000, hdr),
		mk("/m/Film.2160p.DV.mkv", 300, 30000, dv),
	}
	o := DefaultLibraryOptions() // dynamicRange
	SortItemFiles(files, o)
	if !strings.Contains(files[0].Path, "DV") || !strings.Contains(files[2].Path, "1080p") {
		t.Fatalf("dynamicRange order = %v", []string{files[0].Path, files[1].Path, files[2].Path})
	}
	o.VersionSort = "bitrate"
	SortItemFiles(files, o)
	if files[0].Bitrate != 40000 {
		t.Fatalf("bitrate first = %+v", files[0])
	}
	o.VersionSort = "fileSize"
	o.VersionSortReverse = true
	SortItemFiles(files, o)
	if files[0].Size != 100 {
		t.Fatalf("fileSize reversed first = %+v", files[0])
	}
	o.VersionSort = "versionName"
	o.VersionSortReverse = false
	SortItemFiles(files, o)
	if !strings.Contains(files[0].Path, "1080p") {
		t.Fatalf("versionName first = %s", files[0].Path)
	}
	o.VersionSort = "resolution"
	SortItemFiles(files, o)
	if !strings.Contains(files[0].Path, "2160p") {
		t.Fatalf("resolution first = %s", files[0].Path)
	}
}

// scanConcurrency bounds parallel file preparation: with a slow prep
// hook, concurrency 1 never overlaps and 8 does (cap respected).
func TestScanConcurrencyCap(t *testing.T) {
	svc := newTestService(t)
	root := t.TempDir()
	for i := 0; i < 24; i++ {
		dir := filepath.Join(root, "Film "+strings.Repeat("x", i+1))
		writeFile(t, filepath.Join(dir, "film.mkv"), "v")
	}
	lib, err := svc.CreateLibrary("Films", "movie", "normal", []string{root})
	if err != nil {
		t.Fatal(err)
	}
	var cur, maxSeen atomic.Int64
	svc.scanPrepHook = func() {
		n := cur.Add(1)
		for {
			m := maxSeen.Load()
			if n <= m || maxSeen.CompareAndSwap(m, n) {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
		cur.Add(-1)
	}
	setConc := func(n int) {
		opts := DefaultLibraryOptions()
		opts.ScanConcurrency = n
		if err := svc.SetLibraryOptions(lib.ID, opts); err != nil {
			t.Fatal(err)
		}
	}
	setConc(1)
	cur.Store(0)
	maxSeen.Store(0)
	if _, err := svc.ScanLibrary(lib.ID); err != nil {
		t.Fatal(err)
	}
	if maxSeen.Load() != 1 {
		t.Fatalf("concurrency 1 max overlap = %d", maxSeen.Load())
	}
	// Force re-prep of everything by touching sizes.
	filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			os.WriteFile(p, []byte("vv"), 0o644)
		}
		return nil
	})
	setConc(8)
	cur.Store(0)
	maxSeen.Store(0)
	if _, err := svc.ScanLibrary(lib.ID); err != nil {
		t.Fatal(err)
	}
	if m := maxSeen.Load(); m < 2 || m > 8 {
		t.Fatalf("concurrency 8 max overlap = %d, want 2..8", m)
	}
	// scan_runs recorded both runs; last_scan_at populated.
	runs, err := svc.ScanRuns(lib.ID, 20)
	if err != nil || len(runs) != 2 || runs[0].Status != "done" {
		t.Fatalf("scan runs = %+v, %v", runs, err)
	}
	got, err := svc.GetLibrary(lib.ID)
	if err != nil || got.LastScanAt == 0 {
		t.Fatalf("last_scan_at = %d, %v", got.LastScanAt, err)
	}
}

// strictScan / preserveStrmMediaInfo / scanRepair scan behavior.
func TestScanStrmOptions(t *testing.T) {
	svc := newTestService(t)
	root := t.TempDir()
	dir := filepath.Join(root, "Streamed (2022)")
	strm := filepath.Join(dir, "Streamed.2022.strm")
	sidecar := filepath.Join(dir, "Streamed.2022-mediainfo.json")
	writeFile(t, strm, "https://example.com/a.mkv\n")
	writeFile(t, sidecar, `{"streams":[{"codec_type":"video","width":1920,"height":1080}],"format":{"bit_rate":"8000000"}}`)
	// Sidecar older than the .strm.
	old := time.Now().Add(-time.Hour)
	os.Chtimes(sidecar, old, old)

	lib, err := svc.CreateLibrary("S", "movie", "normal", []string{root})
	if err != nil {
		t.Fatal(err)
	}
	mediainfoOf := func() string {
		items, _, _ := svc.ListItems(ListQuery{LibraryID: lib.ID})
		if len(items) != 1 {
			t.Fatalf("items = %v", items)
		}
		d, err := svc.GetItem(items[0].ID, 0)
		if err != nil || len(d.Files) != 1 {
			t.Fatalf("detail = %+v %v", d, err)
		}
		return d.Files[0].MediainfoJSON
	}
	setOpts := func(mut func(*LibraryOptions)) {
		opts := DefaultLibraryOptions()
		mut(&opts)
		if err := svc.SetLibraryOptions(lib.ID, opts); err != nil {
			t.Fatal(err)
		}
	}

	// Default: sidecar adopted for strm.
	if _, err := svc.ScanLibrary(lib.ID); err != nil {
		t.Fatal(err)
	}
	if mediainfoOf() == "" {
		t.Fatal("strm sidecar mediainfo not adopted by default")
	}
	// strictScan: sidecar not strictly newer than .strm -> dropped.
	setOpts(func(o *LibraryOptions) { o.StrictScan = true })
	if _, err := svc.ScanLibrary(lib.ID); err != nil {
		t.Fatal(err)
	}
	if mediainfoOf() != "" {
		t.Fatal("strictScan kept stale sidecar mediainfo")
	}
	// Touch sidecar newer: strict adopts again.
	now := time.Now().Add(time.Hour)
	os.Chtimes(sidecar, now, now)
	if _, err := svc.ScanLibrary(lib.ID); err != nil {
		t.Fatal(err)
	}
	if mediainfoOf() == "" {
		t.Fatal("strictScan rejected fresh sidecar")
	}
	// preserveStrmMediaInfo: link change keeps mediainfo even with
	// the sidecar gone.
	os.Remove(sidecar)
	writeFile(t, strm, "https://example.com/b.mkv\n")
	setOpts(func(o *LibraryOptions) { o.PreserveStrmMediaInfo = true })
	if _, err := svc.ScanLibrary(lib.ID); err != nil {
		t.Fatal(err)
	}
	if mediainfoOf() == "" {
		t.Fatal("preserveStrmMediaInfo lost mediainfo on link change")
	}
	// Without preserve, the next link change clears it.
	writeFile(t, strm, "https://example.com/c.mkv\n")
	setOpts(func(o *LibraryOptions) {})
	if _, err := svc.ScanLibrary(lib.ID); err != nil {
		t.Fatal(err)
	}
	if mediainfoOf() != "" {
		t.Fatal("mediainfo kept without preserveStrmMediaInfo")
	}
	// One-scan override: strictScan via overrides, not persisted.
	writeFile(t, sidecar, `{"streams":[{"codec_type":"video","width":1280,"height":720}]}`)
	os.Chtimes(sidecar, old, old)
	tru := true
	if _, err := svc.ScanLibraryWithOverrides(lib.ID, &ScanOverrides{StrictScan: &tru}); err != nil {
		t.Fatal(err)
	}
	if mediainfoOf() != "" {
		t.Fatal("override strictScan adopted stale sidecar")
	}
	got, _ := svc.GetLibrary(lib.ID)
	if got.Options.StrictScan {
		t.Fatal("override persisted into stored options")
	}
}

func TestScanRepair(t *testing.T) {
	svc := newTestService(t)
	root := t.TempDir()
	dir := filepath.Join(root, "Broken (2020)")
	writeFile(t, filepath.Join(dir, "Broken.2020.mkv"), "v")
	// Broken NFO: bare ampersand; broken sidecar: invalid JSON.
	writeFile(t, filepath.Join(dir, "movie.nfo"),
		`<movie><title>Tom & Jerry</title><year>2020</year></movie>`)
	writeFile(t, filepath.Join(dir, "Broken.2020-mediainfo.json"), `{not json`)
	lib, err := svc.CreateLibrary("B", "movie", "normal", []string{root})
	if err != nil {
		t.Fatal(err)
	}
	opts := DefaultLibraryOptions()
	opts.ScanRepair = true
	if err := svc.SetLibraryOptions(lib.ID, opts); err != nil {
		t.Fatal(err)
	}
	scan, err := svc.ScanLibrary(lib.ID)
	if err != nil {
		t.Fatal(err)
	}
	items, _, _ := svc.ListItems(ListQuery{LibraryID: lib.ID})
	if len(items) != 1 || items[0].Name != "Tom & Jerry" {
		t.Fatalf("repaired NFO title = %+v", items)
	}
	// Broken file replaced with the sanitized document.
	data, _ := os.ReadFile(filepath.Join(dir, "movie.nfo"))
	if !strings.Contains(string(data), "Tom &amp; Jerry") {
		t.Fatalf("NFO not rewritten: %s", data)
	}
	if scan.Errors == 0 || !strings.Contains(scan.Message, "scanRepair") {
		t.Fatalf("scan errors/message = %d %q", scan.Errors, scan.Message)
	}
	d, _ := svc.GetItem(items[0].ID, 0)
	if len(d.Files) == 1 && d.Files[0].MediainfoJSON != "" {
		t.Fatalf("broken mediainfo stored: %q", d.Files[0].MediainfoJSON)
	}
	runs, _ := svc.ScanRuns(lib.ID, 20)
	if len(runs) != 1 || runs[0].Errors == 0 {
		t.Fatalf("scan_runs errors = %+v", runs)
	}
}
