package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Regression 2026-12-23: VidHub prepends its /emby server base to
// relative DirectStreamUrl, so /emby/Videos/... became
// /emby/emby/Videos/... and playback 404'd. URLs are now Nova-form
// /Videos/... and root + double-prefix aliases route defensively.
func TestVidHubStreamPrefix(t *testing.T) {
	h, code := testHandler(t)
	_, out := do(t, h, "POST", "/api/setup", map[string]any{"code": code, "username": "admin", "password": "secret1", "database": "sqlite"}, "")
	adminToken, _ := out["token"].(string)
	media := t.TempDir()
	dir := filepath.Join(media, "Film (2020)")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "Film.2020.mp4"), []byte("fake-video"), 0o644)
	os.WriteFile(filepath.Join(dir, "Film.2020.chs.srt"),
		[]byte("1\n00:00:01,000 --> 00:00:02,000\nhello\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "movie.nfo"),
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
	embyAuth := map[string]string{"X-Emby-Token": adminToken}
	rec := doRaw(t, h, "GET", "/emby/Items?Recursive=true&IncludeItemTypes=Movie", nil, embyAuth)
	items := jsonOf(t, rec)["Items"].([]any)
	if len(items) != 1 {
		t.Fatalf("items = %s", rec.Body)
	}
	filmID := items[0].(map[string]any)["Id"].(string)
	rec = doRaw(t, h, "POST", "/emby/Items/"+filmID+"/PlaybackInfo", map[string]any{}, embyAuth)
	if rec.Code != 200 {
		t.Fatalf("playbackinfo = %d %s", rec.Code, rec.Body)
	}
	src := jsonOf(t, rec)["MediaSources"].([]any)[0].(map[string]any)
	direct, _ := src["DirectStreamUrl"].(string)
	if !strings.HasPrefix(direct, "/Videos/"+filmID+"/stream.mp4?") || strings.Contains(direct, "/emby/") {
		t.Fatalf("DirectStreamUrl = %q, want /Videos/... no /emby", direct)
	}
	var delivery string
	for _, s := range src["MediaStreams"].([]any) {
		if m := s.(map[string]any); m["IsExternal"] == true {
			delivery, _ = m["DeliveryUrl"].(string)
		}
	}
	if !strings.HasPrefix(delivery, "/Videos/"+filmID+"/") || !strings.Contains(delivery, "/Subtitles/") ||
		!strings.Contains(delivery, "/0/Stream.srt?api_key=") || strings.Contains(delivery, "/emby/") {
		t.Fatalf("DeliveryUrl = %q, want /Videos/.../0/Stream.srt no /emby", delivery)
	}
	// Stream: verbatim root, VidHub double-prefix, classic /emby.
	for _, path := range []string{direct, "/emby" + direct,
		"/emby/Videos/" + filmID + "/stream.mp4?Static=true&api_key=" + adminToken,
		"/videos/" + filmID + "/stream.mp4?Static=true&api_key=" + adminToken} {
		rec = doRaw(t, h, "GET", path, nil, nil)
		if rec.Code != 200 || rec.Body.String() != "fake-video" {
			t.Fatalf("stream %s = %d %q", path, rec.Code, rec.Body.String())
		}
	}
	// Subtitle: verbatim root + double-prefix, anonymous.
	for _, path := range []string{delivery, "/emby" + delivery} {
		rec = doRaw(t, h, "GET", path, nil, nil)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), "hello") {
			t.Fatalf("subtitle %s = %d %q", path, rec.Code, rec.Body.String())
		}
	}
}
