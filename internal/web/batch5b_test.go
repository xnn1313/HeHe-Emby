package web

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Batch 5b end-to-end (reversed by batch-5 follow-up): embedded +
// external same-language subtitles coexist in MediaStreams without
// renumbering, admin self-check counts, pending-identification.
func TestBatch5bDedupSelfCheckPending(t *testing.T) {
	h, code, libSvc := testHandlerWithLibrary(t)
	_, out := do(t, h, "POST", "/api/setup", map[string]any{"code": code, "username": "admin", "password": "secret1", "database": "sqlite"}, "")
	adminToken, _ := out["token"].(string)
	if c, _ := do(t, h, "POST", "/api/admin/users", map[string]any{"name": "viewer", "password": "secret2"}, adminToken); c != 201 {
		t.Fatalf("create viewer = %d", c)
	}
	_, out = do(t, h, "POST", "/api/login", map[string]any{"username": "viewer", "password": "secret2"}, "")
	viewerToken, _ := out["token"].(string)

	media := t.TempDir()
	movieDir := filepath.Join(media, "Film (2020)")
	os.MkdirAll(movieDir, 0o755)
	os.WriteFile(filepath.Join(movieDir, "Film.2020.mkv"), []byte("fake-video"), 0o644)
	// Embedded: chi subrip 2 (default), eng subrip 3.
	os.WriteFile(filepath.Join(movieDir, "Film.2020-mediainfo.json"), []byte(`{
		"streams":[
			{"index":0,"codec_name":"hevc","codec_type":"video","width":1920,"height":1080,"disposition":{"default":1}},
			{"index":1,"codec_name":"aac","codec_type":"audio","channels":2,"disposition":{"default":1},"tags":{"language":"eng"}},
			{"index":2,"codec_name":"subrip","codec_type":"subtitle","disposition":{"default":1},"tags":{"language":"chi"}},
			{"index":3,"codec_name":"subrip","codec_type":"subtitle","tags":{"language":"eng"}}
		],
		"format":{"duration":"3600.0","bit_rate":"8000000"}}`), 0o644)
	// Sidecars: chi/zh/eng — distinct files, all kept alongside the
	// embedded tracks (batch-5 follow-up reversal).
	os.WriteFile(filepath.Join(movieDir, "Film.2020.chi.srt"),
		[]byte("1\n00:00:01,000 --> 00:00:02,000\nchi-kept\n"), 0o644)
	os.WriteFile(filepath.Join(movieDir, "Film.2020.zh.srt"),
		[]byte("1\n00:00:01,000 --> 00:00:02,000\nzh-kept\n"), 0o644)
	os.WriteFile(filepath.Join(movieDir, "Film.2020.eng.srt"),
		[]byte("1\n00:00:01,000 --> 00:00:02,000\neng-kept\n"), 0o644)
	os.WriteFile(filepath.Join(movieDir, "movie.nfo"),
		[]byte(`<movie><title>Film</title><year>2020</year></movie>`), 0o644)

	if c, _ := do(t, h, "POST", "/api/libraries", map[string]any{
		"name": "Films", "type": "movie", "mode": "normal", "paths": []string{media},
	}, adminToken); c != 200 {
		t.Fatalf("create library = %d", c)
	}
	do(t, h, "POST", "/api/libraries/1/scan", nil, adminToken)
	deadline := time.Now().Add(15 * time.Second)
	for {
		_, out = do(t, h, "GET", "/api/libraries/1/scan-status", nil, adminToken)
		if scan, _ := out["scan"].(map[string]any); scan != nil && scan["status"] == "done" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("scan timeout")
		}
		time.Sleep(100 * time.Millisecond)
	}
	_, out = do(t, h, "GET", "/api/libraries/1/items", nil, adminToken)
	items, _ := out["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("items = %v", out)
	}
	filmID := int64(items[0].(map[string]any)["id"].(float64))

	// PlaybackInfo: embedded chi/eng AND external chi/zh/eng all
	// presented (same language coexists), indexes unrenumbered:
	// embedded 2,3 then external 4,5,6.
	rec := doRaw(t, h, "POST", "/emby/Items/"+strconv.FormatInt(filmID, 10)+"/PlaybackInfo",
		map[string]any{}, map[string]string{"X-Emby-Token": adminToken})
	if rec.Code != 200 {
		t.Fatalf("playbackinfo = %d %s", rec.Code, rec.Body)
	}
	src := jsonOf(t, rec)["MediaSources"].([]any)[0].(map[string]any)
	var subs []map[string]any
	for _, s := range src["MediaStreams"].([]any) {
		m := s.(map[string]any)
		if m["Type"] == "Subtitle" {
			subs = append(subs, m)
		}
	}
	if len(subs) != 5 {
		t.Fatalf("presented subtitles = %v, want 5 (2 embedded + 3 external)", subs)
	}
	wantIdx := []float64{2, 3, 4, 5, 6}
	for i, w := range wantIdx {
		if subs[i]["Index"].(float64) != w {
			t.Fatalf("subtitle indexes = %v, want %v", subs, wantIdx)
		}
	}
	if subs[0]["IsExternal"] != false || subs[0]["DeliveryMethod"] != "Embed" ||
		subs[2]["IsExternal"] != true || subs[2]["DeliveryMethod"] != "External" {
		t.Fatalf("embedded/external flags = %v / %v", subs[0], subs[2])
	}
	// Default stays on embedded chi (index 2): no drift to sidecar.
	if subs[0]["IsDefault"] != true || src["DefaultSubtitleStreamIndex"].(float64) != 2 {
		t.Fatalf("default subtitle = %v / %v, want index 2", subs[0], src["DefaultSubtitleStreamIndex"])
	}
	msid := src["Id"].(string)
	delivery, _ := subs[2]["DeliveryUrl"].(string)
	if !strings.Contains(delivery, "/Subtitles/4/0/Stream.srt") {
		t.Fatalf("DeliveryUrl = %q, want /Subtitles/4/", delivery)
	}
	// Endpoint serves kept tracks at their stable indexes...
	for idx, want := range map[string]string{"4": "chi-kept", "6": "eng-kept", "5": "zh-kept"} {
		rec = doRaw(t, h, "GET", "/emby/Videos/"+strconv.FormatInt(filmID, 10)+"/"+msid+
			"/Subtitles/"+idx+"/Stream.srt?api_key="+adminToken, nil, nil)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("subtitle %s = %d %q, want %q",
				idx, rec.Code, rec.Body.String(), want)
		}
	}
	// ...and embedded indexes still 404, not serve a sidecar.
	rec = doRaw(t, h, "GET", "/emby/Videos/"+strconv.FormatInt(filmID, 10)+"/"+msid+
		"/Subtitles/2/Stream.srt?api_key="+adminToken, nil, nil)
	if rec.Code != 404 {
		t.Fatalf("embedded index fetch = %d, want 404", rec.Code)
	}

	// Subtitle management list: no same-source duplicates here.
	_, out = do(t, h, "GET", "/api/items/"+strconv.FormatInt(filmID, 10)+"/subtitles", nil, adminToken)
	annotated := 0
	for _, s := range out["subtitles"].([]any) {
		if s.(map[string]any)["hidden_duplicate"] == true {
			annotated++
		}
	}
	if annotated != 0 {
		t.Fatalf("hidden annotations = %d, want 0 (%v)", annotated, out)
	}

	// Self-check: admin only, exact duplicate counts for this seed.
	if c, _ := do(t, h, "GET", "/api/admin/self-check", nil, ""); c != 401 {
		t.Fatalf("unauth self-check = %d, want 401", c)
	}
	if c, _ := do(t, h, "GET", "/api/admin/self-check", nil, viewerToken); c != 403 {
		t.Fatalf("viewer self-check = %d, want 403", c)
	}
	if c, _ := do(t, h, "GET", "/api/admin/self-check?library_id=abc", nil, adminToken); c != 400 {
		t.Fatalf("bad library_id = %d, want 400", c)
	}
	c, out := do(t, h, "GET", "/api/admin/self-check", nil, adminToken)
	if c != 200 {
		t.Fatalf("self-check = %d (%v)", c, out)
	}
	dup := out["duplicate_subtitles"].(map[string]any)
	if dup["hidden_tracks"].(float64) != 0 || dup["files_affected"].(float64) != 0 {
		t.Fatalf("self-check duplicates = %v, want 0 (embedded+external coexist)", dup)
	}
	if out["mediainfo_inconsistency"].(map[string]any)["files"].(float64) != 0 ||
		out["missing_subtitles"].(map[string]any)["files"].(float64) != 0 {
		t.Fatalf("self-check inconsistency/missing = %v / %v",
			out["mediainfo_inconsistency"], out["missing_subtitles"])
	}
	if out["missing_mediainfo"].(map[string]any)["files"].(float64) != 0 {
		t.Fatalf("self-check missing mediainfo = %v", out["missing_mediainfo"])
	}
	for _, k := range []string{"totals", "scrape", "orphans", "generated_at"} {
		if _, ok := out[k]; !ok {
			t.Fatalf("self-check missing %q: %v", k, out)
		}
	}
	scrape := out["scrape"].(map[string]any)
	for _, k := range []string{"unmatched", "pending_due", "waiting_backoff", "low_confidence_pending", "episode_backfill", "matched"} {
		if _, ok := scrape[k]; !ok {
			t.Fatalf("self-check scrape missing %q: %v", k, scrape)
		}
	}

	// Pending identification: honest empty state first.
	if c, _ := do(t, h, "GET", "/api/admin/pending-identification", nil, viewerToken); c != 403 {
		t.Fatalf("viewer pending = %d, want 403", c)
	}
	c, out = do(t, h, "GET", "/api/admin/pending-identification", nil, adminToken)
	if c != 200 || out["total"].(float64) != 0 || len(out["items"].([]any)) != 0 {
		t.Fatalf("pending empty = %d %v", c, out)
	}
	// Seed a low-confidence candidate the way batch 4c records it.
	if err := libSvc.RecordScrapeMiss(filmID, "603", "The Matrix", 0.55, time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	c, out = do(t, h, "GET", "/api/admin/pending-identification", nil, adminToken)
	if c != 200 || out["total"].(float64) != 1 {
		t.Fatalf("pending = %d %v", c, out)
	}
	pend := out["items"].([]any)[0].(map[string]any)
	if pend["id"].(float64) != float64(filmID) || pend["scrape_candidate_tmdb_id"] != "603" ||
		pend["scrape_candidate_name"] != "The Matrix" || pend["library_name"] != "Films" {
		t.Fatalf("pending item = %v", pend)
	}
	if c, _ := do(t, h, "GET", "/api/admin/pending-identification?limit=-1", nil, adminToken); c != 400 {
		t.Fatalf("bad limit = %d, want 400", c)
	}
	// The manual-identify action target exists and is admin-gated;
	// without a TMDB key it fails honestly and the item stays pending
	// (apply success is covered by scrape batch 4c tests).
	if c, _ := do(t, h, "POST", "/api/items/"+strconv.FormatInt(filmID, 10)+"/identify",
		map[string]any{"tmdb_id": 603}, viewerToken); c != 403 {
		t.Fatalf("viewer identify = %d, want 403", c)
	}
	if c, _ := do(t, h, "POST", "/api/items/"+strconv.FormatInt(filmID, 10)+"/identify",
		map[string]any{"tmdb_id": 603}, adminToken); c != 502 {
		t.Fatalf("identify without TMDB key = %d, want 502", c)
	}
	_, out = do(t, h, "GET", "/api/admin/pending-identification", nil, adminToken)
	if out["total"].(float64) != 1 {
		t.Fatalf("pending after failed identify = %v, want still 1", out)
	}

	// Admin UI wiring: pages exist and call the endpoints above.
	rec = doRaw(t, h, "GET", "/", nil, nil)
	if rec.Code != 200 {
		t.Fatalf("index = %d", rec.Code)
	}
	html := rec.Body.String()
	for _, want := range []string{
		"/admin/pending", "/admin/selfcheck",
		"admPending", "admSelfCheck", "pendingApply",
		"/api/admin/pending-identification", "/api/admin/self-check",
		"没有待识别条目",
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("admin UI missing %q", want)
		}
	}
}
