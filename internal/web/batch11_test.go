package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestBatch11Alignment covers the Nova 0.17.90/91 alignment gaps:
// anonymous subtitle GET/HEAD (invalid presented token still 401),
// /Items subtitle aliases incl. legacy and empty-format spellings,
// ?Format= fallback without mislabeling, IsChunkedResponse/
// IsInterlaced fields, and PlaybackInfo GET + user-scoped spellings.
func TestBatch11Alignment(t *testing.T) {
	h, code := testHandler(t)
	_, out := do(t, h, "POST", "/api/setup", map[string]any{"code": code, "username": "admin", "password": "secret1", "database": "sqlite"}, "")
	adminToken, _ := out["token"].(string)
	if c, _ := do(t, h, "POST", "/api/admin/users", map[string]any{"name": "viewer", "password": "secret2"}, adminToken); c != 201 {
		t.Fatalf("create viewer = %d", c)
	}

	media := t.TempDir()
	movieDir := filepath.Join(media, "Film (2020)")
	os.MkdirAll(movieDir, 0o755)
	os.WriteFile(filepath.Join(movieDir, "Film.2020.mkv"), []byte("fake-video"), 0o644)
	// GBK-encoded Chinese subtitle; unprobed file => external index 1.
	os.WriteFile(filepath.Join(movieDir, "Film.2020.chs.srt"),
		[]byte("1\n00:00:01,000 --> 00:00:02,000\n\xc4\xe3\xba\xc3\n"), 0o644)
	os.WriteFile(filepath.Join(movieDir, "movie.nfo"),
		[]byte(`<movie><title>Film</title><year>2020</year></movie>`), 0o644)

	if c, _ := do(t, h, "POST", "/api/libraries", map[string]any{
		"name": "All", "type": "mixed", "mode": "normal", "paths": []string{media},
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

	rec := doRaw(t, h, "POST", "/emby/Users/AuthenticateByName",
		map[string]any{"Username": "viewer", "Pw": "secret2"}, nil)
	if rec.Code != 200 {
		t.Fatalf("login = %d %s", rec.Code, rec.Body)
	}
	auth := jsonOf(t, rec)
	token, _ := auth["AccessToken"].(string)
	userID := auth["User"].(map[string]any)["Id"].(string)
	embyAuth := map[string]string{"X-Emby-Token": token}

	rec = doRaw(t, h, "GET", "/emby/Users/"+userID+"/Items?ParentId=lib-1&Limit=50", nil, embyAuth)
	items := jsonOf(t, rec)["Items"].([]any)
	if len(items) != 1 {
		t.Fatalf("items = %s", rec.Body)
	}
	filmID := items[0].(map[string]any)["Id"].(string)

	// PlaybackInfo GET spelling + subtitle stream fields.
	rec = doRaw(t, h, "GET", "/emby/Items/"+filmID+"/PlaybackInfo", nil, embyAuth)
	if rec.Code != 200 {
		t.Fatalf("playbackinfo GET = %d %s", rec.Code, rec.Body)
	}
	src := jsonOf(t, rec)["MediaSources"].([]any)[0].(map[string]any)
	msid := src["Id"].(string)
	var sub map[string]any
	for _, s := range src["MediaStreams"].([]any) {
		if m := s.(map[string]any); m["Type"] == "Subtitle" && m["IsExternal"] == true {
			sub = m
		}
	}
	if sub == nil || sub["Index"].(float64) != 1 {
		t.Fatalf("external subtitle stream = %v", sub)
	}
	if v, ok := sub["IsChunkedResponse"]; !ok || v != false {
		t.Fatalf("IsChunkedResponse = %v (present=%v), want false", v, ok)
	}
	if v, ok := sub["IsInterlaced"]; !ok || v != false {
		t.Fatalf("IsInterlaced = %v (present=%v), want false", v, ok)
	}

	// User-scoped PlaybackInfo: own id GET+POST ok, other id 403,
	// admin may use the viewer's scoped spelling.
	for _, method := range []string{"GET", "POST"} {
		rec = doRaw(t, h, method, "/emby/Users/"+userID+"/Items/"+filmID+"/PlaybackInfo", map[string]any{}, embyAuth)
		if rec.Code != 200 {
			t.Fatalf("user-scoped playbackinfo %s = %d %s", method, rec.Code, rec.Body)
		}
	}
	rec = doRaw(t, h, "GET", "/emby/Users/999999/Items/"+filmID+"/PlaybackInfo", nil, embyAuth)
	if rec.Code != 403 {
		t.Fatalf("user-scoped playbackinfo mismatch = %d, want 403", rec.Code)
	}
	rec = doRaw(t, h, "GET", "/emby/Users/"+userID+"/Items/"+filmID+"/PlaybackInfo", nil,
		map[string]string{"X-Emby-Token": adminToken})
	if rec.Code != 200 {
		t.Fatalf("admin user-scoped playbackinfo = %d %s", rec.Code, rec.Body)
	}

	// Anonymous subtitle fetch: Videos + Items prefixes, legacy
	// start-ticks segment, empty-format Stream./Stream, GBK -> UTF-8.
	anonPaths := []string{
		"/emby/Videos/" + filmID + "/" + msid + "/Subtitles/1/Stream.srt",
		"/emby/Items/" + filmID + "/" + msid + "/Subtitles/1/Stream.srt",
		"/emby/Items/" + filmID + "/" + msid + "/Subtitles/1/0/Stream.srt",
		"/emby/Items/" + filmID + "/" + msid + "/Subtitles/1/0/Stream.",
		"/emby/Videos/" + filmID + "/" + msid + "/Subtitles/1/Stream.",
		"/emby/Videos/" + filmID + "/" + msid + "/Subtitles/1/Stream",
	}
	for _, path := range anonPaths {
		rec = doRaw(t, h, "GET", path, nil, nil)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), "你好") {
			t.Fatalf("anon subtitle %s = %d %q", path, rec.Code, rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "subrip") {
			t.Fatalf("anon subtitle %s Content-Type = %q", path, ct)
		}
	}

	// Anonymous HEAD + Range 206.
	rec = doRaw(t, h, "HEAD", anonPaths[0], nil, nil)
	if rec.Code != 200 || rec.Body.Len() != 0 {
		t.Fatalf("anon subtitle HEAD = %d body=%d bytes", rec.Code, rec.Body.Len())
	}
	rec = doRaw(t, h, "GET", anonPaths[1], nil, map[string]string{"Range": "bytes=0-3"})
	if rec.Code != 206 || !strings.HasPrefix(rec.Header().Get("Content-Range"), "bytes 0-3/") {
		t.Fatalf("anon subtitle range = %d Content-Range=%q", rec.Code, rec.Header().Get("Content-Range"))
	}

	// ?Format=/?format= fallback: original srt, correctly labeled.
	for _, q := range []string{"?Format=vtt", "?format=vtt", "?Format=ass"} {
		rec = doRaw(t, h, "GET", anonPaths[0]+q, nil, nil)
		ct := rec.Header().Get("Content-Type")
		if rec.Code != 200 || !strings.Contains(ct, "subrip") || strings.Contains(ct, "vtt") {
			t.Fatalf("subtitle %s = %d Content-Type=%q", q, rec.Code, ct)
		}
		if !strings.Contains(rec.Body.String(), "你好") {
			t.Fatalf("subtitle %s body = %q", q, rec.Body.String())
		}
	}

	// Presented-but-invalid credentials are 401, not anonymous.
	rec = doRaw(t, h, "GET", anonPaths[0]+"?api_key=deadbeefdeadbeef", nil, nil)
	if rec.Code != 401 {
		t.Fatalf("invalid api_key subtitle = %d, want 401", rec.Code)
	}
	rec = doRaw(t, h, "GET", anonPaths[0], nil, map[string]string{"X-Emby-Token": "deadbeefdeadbeef"})
	if rec.Code != 401 {
		t.Fatalf("invalid token subtitle = %d, want 401", rec.Code)
	}
	// A valid credential among presented ones still serves.
	rec = doRaw(t, h, "GET", anonPaths[0]+"?api_key=deadbeefdeadbeef&api_key="+token, nil, nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "你好") {
		t.Fatalf("valid+invalid api_key subtitle = %d %q", rec.Code, rec.Body.String())
	}
	rec = doRaw(t, h, "GET", anonPaths[0]+"?api_key="+token, nil, nil)
	if rec.Code != 200 {
		t.Fatalf("valid api_key subtitle = %d", rec.Code)
	}
}
