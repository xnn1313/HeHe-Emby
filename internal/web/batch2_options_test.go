package web

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Batch 2 API contract: options on library JSON, PUT validation,
// GET single library, scan-runs, cover upload/skip/force,
// VirtualFolders projection, hideStrmUrl, allowStrmRelay.
func TestBatch2LibraryOptionsAPI(t *testing.T) {
	h, code := testHandler(t)
	_, out := do(t, h, "POST", "/api/setup", map[string]any{
		"code": code, "username": "admin", "password": "secret1", "database": "sqlite"}, "")
	admin := out["token"].(string)
	if c, _ := do(t, h, "POST", "/api/admin/users",
		map[string]any{"name": "viewer", "password": "secret2"}, admin); c != 201 {
		t.Fatalf("create viewer = %d", c)
	}

	media := t.TempDir()
	movieDir := filepath.Join(media, "Film (2020)")
	os.MkdirAll(movieDir, 0o755)
	os.WriteFile(filepath.Join(movieDir, "Film.2020.mkv"), []byte("v"), 0o644)
	img := image.NewRGBA(image.Rect(0, 0, 80, 120))
	for y := 0; y < 120; y++ {
		for x := 0; x < 80; x++ {
			img.Set(x, y, color.RGBA{10, 100, 200, 255})
		}
	}
	var poster bytes.Buffer
	jpeg.Encode(&poster, img, nil)
	os.WriteFile(filepath.Join(movieDir, "poster.jpg"), poster.Bytes(), 0o644)
	strmDir := filepath.Join(media, "Streamed (2022)")
	os.MkdirAll(strmDir, 0o755)

	// Origin server for the relay check.
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Accept-Ranges", "bytes")
		if r.Header.Get("Range") == "bytes=2-5" {
			w.Header().Set("Content-Range", "bytes 2-5/10")
			w.WriteHeader(http.StatusPartialContent)
			w.Write([]byte("2345"))
			return
		}
		w.Write([]byte("0123456789"))
	}))
	defer origin.Close()
	os.WriteFile(filepath.Join(strmDir, "Streamed.2022.strm"),
		[]byte(origin.URL+"/video.mp4?token=secret\n"), 0o644)

	c, out := do(t, h, "POST", "/api/libraries", map[string]any{
		"name": "All", "type": "mixed", "mode": "normal", "paths": []string{media}}, admin)
	if c != 200 {
		t.Fatalf("create = %d %v", c, out)
	}
	lib := out["library"].(map[string]any)
	// Contract fields on create/list/get.
	for _, k := range []string{"options", "effectiveOptions", "last_scan_at", "manual_cover"} {
		if _, ok := lib[k]; !ok {
			t.Fatalf("library JSON missing %s: %v", k, lib)
		}
	}
	opts := lib["options"].(map[string]any)
	if opts["metadataMode"] != "normal" || opts["markersEnabled"] != true ||
		opts["versionSort"] != "dynamicRange" || opts["scanConcurrency"].(float64) != 0 {
		t.Fatalf("default options = %v", opts)
	}
	eff := lib["effectiveOptions"].(map[string]any)
	if eff["metadataLanguage"] != "zh-CN" || eff["titleLanguage"] != "zh-CN" ||
		eff["imageLanguage"] != "zh-CN" || eff["scanConcurrency"].(float64) != 4 {
		t.Fatalf("effective options = %v", eff)
	}
	if lib["last_scan_at"].(float64) != 0 || lib["manual_cover"] != false {
		t.Fatalf("last_scan_at/manual_cover = %v %v", lib["last_scan_at"], lib["manual_cover"])
	}

	// Invalid options: 400 naming the field, nothing persisted.
	c, out = do(t, h, "PUT", "/api/libraries/1", map[string]any{
		"name": "Renamed", "type": "mixed", "mode": "normal", "paths": []string{media},
		"options": map[string]any{"scanConcurrency": 99}}, admin)
	if c != 400 || !strings.Contains(out["error"].(string), "options.scanConcurrency") {
		t.Fatalf("invalid PUT = %d %v", c, out)
	}
	_, out = do(t, h, "GET", "/api/libraries/1", nil, admin)
	lib = out["library"].(map[string]any)
	if lib["name"] != "All" {
		t.Fatalf("invalid PUT persisted rename: %v", lib["name"])
	}

	// Valid PUT with unknown field + metadataMode sync.
	c, out = do(t, h, "PUT", "/api/libraries/1", map[string]any{
		"name": "All", "type": "mixed", "mode": "normal", "paths": []string{media},
		"options": map[string]any{
			"metadataMode": "readonly", "hideStrmUrl": true,
			"metadataLanguage": "ja-JP", "metadataCountry": "jp",
			"futureField": "keep-me",
		}}, admin)
	if c != 200 {
		t.Fatalf("PUT options = %d %v", c, out)
	}
	lib = out["library"].(map[string]any)
	if lib["mode"] != "readonly" {
		t.Fatalf("mode not synced from options.metadataMode: %v", lib["mode"])
	}
	opts = lib["options"].(map[string]any)
	if opts["futureField"] != "keep-me" || opts["hideStrmUrl"] != true {
		t.Fatalf("options round-trip = %v", opts)
	}
	eff = lib["effectiveOptions"].(map[string]any)
	if eff["metadataLanguage"] != "ja-JP" || eff["metadataCountry"] != "JP" {
		t.Fatalf("effective after PUT = %v", eff)
	}
	// Mode column wins on read: flip mode via legacy field only.
	c, out = do(t, h, "PUT", "/api/libraries/1", map[string]any{
		"name": "All", "type": "mixed", "mode": "normal", "paths": []string{media}}, admin)
	if c != 200 {
		t.Fatalf("legacy PUT = %d %v", c, out)
	}
	lib = out["library"].(map[string]any)
	if lib["options"].(map[string]any)["metadataMode"] != "normal" {
		t.Fatalf("metadataMode not from mode column: %v", lib["options"])
	}
	if lib["options"].(map[string]any)["futureField"] != "keep-me" {
		t.Fatalf("unknown field lost after legacy PUT: %v", lib["options"])
	}

	// Scan (with overrides body) then scan-runs + last_scan_at.
	c, _ = do(t, h, "POST", "/api/libraries/1/scan", map[string]any{
		"overrides": map[string]any{"strictScan": true}}, admin)
	if c != 202 {
		t.Fatalf("scan = %d", c)
	}
	waitScan(t, h, admin, 1)
	c, out = do(t, h, "GET", "/api/libraries/1/scan-runs", nil, admin)
	runs, _ := out["runs"].([]any)
	if c != 200 || len(runs) != 1 {
		t.Fatalf("scan-runs = %d %v", c, out)
	}
	run := runs[0].(map[string]any)
	for _, k := range []string{"id", "library_id", "started_at", "finished_at",
		"added", "updated", "deleted", "errors", "status"} {
		if _, ok := run[k]; !ok {
			t.Fatalf("scan run missing %s: %v", k, run)
		}
	}
	if run["status"] != "done" || run["added"].(float64) != 2 {
		t.Fatalf("scan run = %v", run)
	}
	_, out = do(t, h, "GET", "/api/libraries/1", nil, admin)
	if out["library"].(map[string]any)["last_scan_at"].(float64) == 0 {
		t.Fatal("last_scan_at still 0 after scan")
	}

	// VirtualFolders projection (9 fields).
	rec := doRaw(t, h, "GET", "/emby/Library/VirtualFolders", nil,
		map[string]string{"Authorization": "Bearer " + admin})
	if rec.Code != 200 {
		t.Fatalf("VirtualFolders = %d %s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), `"PreferredMetadataLanguage":"ja-JP"`) ||
		!strings.Contains(rec.Body.String(), `"MetadataCountryCode":"JP"`) ||
		!strings.Contains(rec.Body.String(), `"PreferredImageLanguage":"ja-JP"`) ||
		!strings.Contains(rec.Body.String(), `"SaveLocalMetadata":true`) {
		t.Fatalf("projection = %s", rec.Body)
	}

	// Cover: upload manual, generation skips, force regenerates.
	var mp bytes.Buffer
	mw := multipart.NewWriter(&mp)
	fw, _ := mw.CreateFormFile("file", "cover.jpg")
	fw.Write(poster.Bytes())
	mw.Close()
	req := httptest.NewRequest("POST", "/api/libraries/1/cover/upload", &mp)
	req.Header.Set("Authorization", "Bearer "+admin)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"manual_cover":true`) {
		t.Fatalf("cover upload = %d %s", rec.Code, rec.Body)
	}
	_, out = do(t, h, "GET", "/api/libraries/1", nil, admin)
	if out["library"].(map[string]any)["manual_cover"] != true {
		t.Fatal("manual_cover not set after upload")
	}
	c, out = do(t, h, "POST", "/api/libraries/1/cover", map[string]any{}, admin)
	if c != 200 || out["skipped"] != true || out["manual_cover"] != true {
		t.Fatalf("generate over manual = %d %v", c, out)
	}
	c, out = do(t, h, "POST", "/api/libraries/1/cover?force=1", map[string]any{}, admin)
	if c != 200 || out["status"] != "ok" {
		t.Fatalf("force generate = %d %v", c, out)
	}
	_, out = do(t, h, "GET", "/api/libraries/1", nil, admin)
	if out["library"].(map[string]any)["manual_cover"] != false {
		t.Fatal("manual_cover not cleared by force generate")
	}

	// hideStrmUrl: viewer PlaybackInfo must not contain the target;
	// admin sees it.
	rec = doRaw(t, h, "POST", "/emby/Users/AuthenticateByName",
		map[string]any{"Username": "viewer", "Pw": "secret2"}, nil)
	auth := jsonOf(t, rec)
	viewerToken := auth["AccessToken"].(string)
	userID := auth["User"].(map[string]any)["Id"].(string)
	rec = doRaw(t, h, "GET", "/emby/Users/"+userID+"/Items?ParentId=lib-1&Limit=50", nil,
		map[string]string{"X-Emby-Token": viewerToken})
	var strmID string
	for _, it := range jsonOf(t, rec)["Items"].([]any) {
		m := it.(map[string]any)
		if m["Name"] == "Streamed" {
			strmID = m["Id"].(string)
		}
	}
	if strmID == "" {
		t.Fatalf("strm item not found: %s", rec.Body)
	}
	rec = doRaw(t, h, "POST", "/emby/Items/"+strmID+"/PlaybackInfo", map[string]any{},
		map[string]string{"X-Emby-Token": viewerToken})
	if strings.Contains(rec.Body.String(), "token=secret") {
		t.Fatalf("hideStrmUrl leaked target to viewer: %s", rec.Body)
	}
	rec = doRaw(t, h, "POST", "/emby/Items/"+strmID+"/PlaybackInfo", map[string]any{},
		map[string]string{"Authorization": "Bearer " + admin})
	if !strings.Contains(rec.Body.String(), "token=secret") {
		t.Fatalf("admin cannot see strm target: %s", rec.Body)
	}

	// allowStrmRelay off: stream 302s to origin. On: proxied 206.
	streamPath := fmt.Sprintf("/emby/Videos/%s/stream.mp4?Static=true", strmID)
	rec = doRaw(t, h, "GET", streamPath, nil, map[string]string{"X-Emby-Token": viewerToken})
	if rec.Code != http.StatusFound {
		t.Fatalf("relay off stream = %d, want 302", rec.Code)
	}
	c, out = do(t, h, "PUT", "/api/libraries/1", map[string]any{
		"name": "All", "type": "mixed", "mode": "normal", "paths": []string{media},
		"options": map[string]any{"hideStrmUrl": true, "allowStrmRelay": true}}, admin)
	if c != 200 {
		t.Fatalf("PUT relay = %d %v", c, out)
	}
	req = httptest.NewRequest("GET", streamPath, nil)
	req.Header.Set("X-Emby-Token", viewerToken)
	req.Header.Set("Range", "bytes=2-5")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "2345" {
		t.Fatalf("relay stream = %d %q", rec.Code, rec.Body.String())
	}
}
