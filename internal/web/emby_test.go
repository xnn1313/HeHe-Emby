package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func doRaw(t *testing.T, h http.Handler, method, path string, body any, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	ipCounter++
	req.RemoteAddr = fmt.Sprintf("10.1.%d.%d:1234", ipCounter/250, ipCounter%250+1)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func jsonOf(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("bad json %q: %v", rec.Body.String(), err)
	}
	return out
}

// TestEmbyPlaybackFlow simulates an Emby client: login by name, views,
// items, playback info, ranged stream, strm redirect, subtitles, progress.
func TestEmbyPlaybackFlow(t *testing.T) {
	h, code := testHandler(t)
	_, out := do(t, h, "POST", "/api/setup", map[string]any{"code": code, "username": "admin", "password": "secret1", "database": "sqlite"}, "")
	adminToken, _ := out["token"].(string)

	media := t.TempDir()
	movieDir := filepath.Join(media, "Film (2020)")
	os.MkdirAll(movieDir, 0o755)
	payload := bytes.Repeat([]byte("0123456789"), 100) // 1000 bytes
	os.WriteFile(filepath.Join(movieDir, "Film.2020.1080p.mkv"), payload, 0o644)
	os.WriteFile(filepath.Join(movieDir, "Film.2020.2160p.mkv"), payload, 0o644)
	os.WriteFile(filepath.Join(movieDir, "Film.2020.1080p-mediainfo.json"), []byte(`{"Duration": 3600}`), 0o644)
	os.WriteFile(filepath.Join(movieDir, "movie.nfo"), []byte(`<movie><title>Film</title><year>2020</year></movie>`), 0o644)
	os.WriteFile(filepath.Join(movieDir, "Film.2020.1080p.srt"), []byte("1\n00:00:01,000 --> 00:00:02,000\nhi\n"), 0o644)
	strmDir := filepath.Join(media, "Stream Film (2021)")
	os.MkdirAll(strmDir, 0o755)
	os.WriteFile(filepath.Join(strmDir, "Stream.Film.2021.strm"), []byte("https://example.com/video.mkv\n"), 0o644)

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

	// Emby login by name.
	rec := doRaw(t, h, "POST", "/emby/Users/AuthenticateByName",
		map[string]any{"Username": "admin", "Pw": "secret1"}, nil)
	if rec.Code != 200 {
		t.Fatalf("AuthenticateByName = %d %s", rec.Code, rec.Body)
	}
	auth := jsonOf(t, rec)
	token, _ := auth["AccessToken"].(string)
	userID := auth["User"].(map[string]any)["Id"].(string)
	if token == "" {
		t.Fatal("no AccessToken")
	}
	embyAuth := map[string]string{"X-Emby-Token": token}

	// Views.
	rec = doRaw(t, h, "GET", "/emby/Users/"+userID+"/Views", nil, embyAuth)
	views := jsonOf(t, rec)
	viewItems := views["Items"].([]any)
	if len(viewItems) != 1 || viewItems[0].(map[string]any)["Id"] != "lib-1" {
		t.Fatalf("views = %v", views)
	}

	// Items in the view.
	rec = doRaw(t, h, "GET", "/emby/Users/"+userID+"/Items?ParentId=lib-1", nil, embyAuth)
	items := jsonOf(t, rec)["Items"].([]any)
	if len(items) != 2 {
		t.Fatalf("items = %v", items)
	}
	var filmID, strmID string
	for _, it := range items {
		m := it.(map[string]any)
		if m["Name"] == "Film" {
			filmID = m["Id"].(string)
		} else {
			strmID = m["Id"].(string)
		}
	}

	// PlaybackInfo: two versions.
	rec = doRaw(t, h, "POST", "/emby/Items/"+filmID+"/PlaybackInfo", map[string]any{}, embyAuth)
	pb := jsonOf(t, rec)
	sources := pb["MediaSources"].([]any)
	if len(sources) != 2 {
		t.Fatalf("media sources = %v", sources)
	}
	src0 := sources[0].(map[string]any)
	msid := src0["Id"].(string)
	streams := src0["MediaStreams"].([]any)
	hasSub := false
	for _, s := range streams {
		if s.(map[string]any)["Type"] == "Subtitle" {
			hasSub = true
		}
	}
	// Subtitle is attached to the 1080p file; whichever source has it must list it.
	if !hasSub {
		src1 := sources[1].(map[string]any)
		for _, s := range src1["MediaStreams"].([]any) {
			if s.(map[string]any)["Type"] == "Subtitle" {
				hasSub = true
				msid = src1["Id"].(string)
			}
		}
	}
	if !hasSub {
		t.Fatal("no subtitle stream in playback info")
	}

	// Ranged stream.
	rec = doRaw(t, h, "GET", "/emby/Videos/"+filmID+"/stream?MediaSourceId="+msid, nil,
		map[string]string{"X-Emby-Token": token, "Range": "bytes=10-19"})
	if rec.Code != 206 || rec.Body.String() != "0123456789" {
		t.Fatalf("range stream = %d %q", rec.Code, rec.Body.String())
	}

	// Subtitle stream.
	rec = doRaw(t, h, "GET", "/emby/Videos/"+filmID+"/"+msid+"/Subtitles/1/Stream.srt", nil, embyAuth)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "hi") {
		t.Fatalf("subtitle = %d %q", rec.Code, rec.Body.String())
	}

	// strm redirect.
	rec = doRaw(t, h, "GET", "/emby/Videos/"+strmID+"/stream", nil, embyAuth)
	if rec.Code != 302 || rec.Header().Get("Location") != "https://example.com/video.mkv" {
		t.Fatalf("strm = %d loc=%q", rec.Code, rec.Header().Get("Location"))
	}

	// Progress then stopped at 95% -> played.
	rec = doRaw(t, h, "POST", "/emby/Sessions/Playing/Progress",
		map[string]any{"ItemId": filmID, "MediaSourceId": msid, "PositionTicks": int64(1000)}, embyAuth)
	if rec.Code != 204 {
		t.Fatalf("progress = %d", rec.Code)
	}
	_, detail := do(t, h, "GET", "/api/items/"+filmID, nil, adminToken)
	ud := detail["item"].(map[string]any)["user_data"].(map[string]any)
	if ud["position_ticks"].(float64) != 1000 {
		t.Fatalf("position = %v", ud)
	}
	// 95% of 3600s = 3420s.
	rec = doRaw(t, h, "POST", "/emby/Sessions/Playing/Stopped",
		map[string]any{"ItemId": filmID, "MediaSourceId": msid, "PositionTicks": int64(3420 * 1e7)}, embyAuth)
	if rec.Code != 204 {
		t.Fatalf("stopped = %d", rec.Code)
	}
	_, detail = do(t, h, "GET", "/api/items/"+filmID, nil, adminToken)
	ud = detail["item"].(map[string]any)["user_data"].(map[string]any)
	if ud["played"] != true {
		t.Fatalf("played not set: %v", ud)
	}

	// Deep delete via own API removes the file.
	if c, _ := do(t, h, "DELETE", "/api/items/"+filmID+"?deep=1", nil, adminToken); c != 200 {
		t.Fatalf("deep delete = %d", c)
	}
	if _, err := os.Stat(filepath.Join(movieDir, "Film.2020.1080p.mkv")); !os.IsNotExist(err) {
		t.Fatal("deep delete did not remove file")
	}
}
