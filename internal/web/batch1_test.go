package web

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestBatch1ClientFlow exercises the P0 surface the way an Emby client
// does: login, views, latest, counts, playback info (subtitle index
// space, path privacy, token URLs, unique PlaySessionId), subtitle
// fetch variants, resume/next-up, similar, API-key scopes.
func TestBatch1ClientFlow(t *testing.T) {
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
	// ffprobe-shaped mediainfo: video 0, audio 1, embedded subtitle 2.
	os.WriteFile(filepath.Join(movieDir, "Film.2020-mediainfo.json"), []byte(`{
		"streams":[
			{"index":0,"codec_name":"hevc","codec_type":"video","width":1920,"height":1080,"disposition":{"default":1}},
			{"index":1,"codec_name":"aac","codec_type":"audio","channels":2,"disposition":{"default":1},"tags":{"language":"eng"}},
			{"index":2,"codec_name":"subrip","codec_type":"subtitle","tags":{"language":"eng"}}
		],
		"format":{"duration":"3600.0","bit_rate":"8000000"}}`), 0o644)
	// GBK-encoded Chinese subtitle (default) + English forced.
	os.WriteFile(filepath.Join(movieDir, "Film.2020.chs.default.srt"),
		[]byte("1\n00:00:01,000 --> 00:00:02,000\n\xc4\xe3\xba\xc3\n"), 0o644)
	os.WriteFile(filepath.Join(movieDir, "Film.2020.en.forced.srt"),
		[]byte("1\n00:00:01,000 --> 00:00:02,000\nhello\n"), 0o644)
	writeNFO := func(dir, body string) { os.WriteFile(filepath.Join(dir, "movie.nfo"), []byte(body), 0o644) }
	writeNFO(movieDir, `<movie><title>Film</title><year>2020</year><genre>Drama</genre></movie>`)
	otherDir := filepath.Join(media, "Other (2021)")
	os.MkdirAll(otherDir, 0o755)
	os.WriteFile(filepath.Join(otherDir, "Other.2021.mkv"), []byte("v"), 0o644)
	writeNFO(otherDir, `<movie><title>Other</title><year>2021</year><genre>Drama</genre></movie>`)
	strmDir := filepath.Join(media, "Streamed (2022)")
	os.MkdirAll(strmDir, 0o755)
	os.WriteFile(filepath.Join(strmDir, "Streamed.2022.strm"),
		[]byte("https://secret.example/token123/video.mkv\n"), 0o644)
	showDir := filepath.Join(media, "Show (2023)", "Season 1")
	os.MkdirAll(showDir, 0o755)
	os.WriteFile(filepath.Join(showDir, "Show.S01E01.mkv"), []byte("e1"), 0o644)
	os.WriteFile(filepath.Join(showDir, "Show.S01E02.mkv"), []byte("e2"), 0o644)
	// Episode still sidecar (stored as Thumb) + series backdrop:
	// Hills continue-watching needs a Primary tag on the episode.
	os.WriteFile(filepath.Join(showDir, "Show.S01E01.jpg"), []byte("still"), 0o644)
	os.WriteFile(filepath.Join(media, "Show (2023)", "fanart.jpg"), []byte("backdrop"), 0o644)
	specialDir := filepath.Join(media, "Show (2023)", "Season 0")
	os.MkdirAll(specialDir, 0o755)
	os.WriteFile(filepath.Join(specialDir, "Show.S00E01.mkv"), []byte("sp"), 0o644)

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

	// Batch 2: strm target hiding is the library's hideStrmUrl
	// option; enable it so the privacy assertions below apply.
	if c, out := do(t, h, "PUT", "/api/libraries/1", map[string]any{
		"name": "All", "type": "mixed", "mode": "normal", "paths": []string{media},
		"options": map[string]any{"hideStrmUrl": true},
	}, adminToken); c != 200 {
		t.Fatalf("enable hideStrmUrl = %d %v", c, out)
	}

	// Login as non-admin viewer.
	rec := doRaw(t, h, "POST", "/emby/Users/AuthenticateByName",
		map[string]any{"Username": "viewer", "Pw": "secret2"}, nil)
	if rec.Code != 200 {
		t.Fatalf("login = %d %s", rec.Code, rec.Body)
	}
	auth := jsonOf(t, rec)
	token, _ := auth["AccessToken"].(string)
	userID := auth["User"].(map[string]any)["Id"].(string)
	embyAuth := map[string]string{"X-Emby-Token": token}

	// Views + Latest (bare array) + Counts (all fields).
	rec = doRaw(t, h, "GET", "/emby/Users/"+userID+"/Views", nil, embyAuth)
	if rec.Code != 200 || len(jsonOf(t, rec)["Items"].([]any)) != 1 {
		t.Fatalf("views = %d %s", rec.Code, rec.Body)
	}
	rec = doRaw(t, h, "GET", "/emby/Users/"+userID+"/Items/Latest?Limit=10", nil, embyAuth)
	var latest []any
	if err := json.Unmarshal(rec.Body.Bytes(), &latest); err != nil || len(latest) == 0 {
		t.Fatalf("latest not bare array: %s", rec.Body)
	}
	rec = doRaw(t, h, "GET", "/emby/Items/Counts", nil, embyAuth)
	counts := jsonOf(t, rec)
	if counts["MovieCount"].(float64) != 3 || counts["SeriesCount"].(float64) != 1 ||
		counts["EpisodeCount"].(float64) != 3 {
		t.Fatalf("counts = %v", counts)
	}
	for _, k := range []string{"ItemCount", "ProgramCount", "TrailerCount", "SongCount", "AlbumCount", "ArtistCount", "MusicVideoCount", "BoxSetCount", "BookCount", "GameCount"} {
		if _, ok := counts[k]; !ok {
			t.Fatalf("counts missing %s: %v", k, counts)
		}
	}

	// Find Film + Streamed ids.
	rec = doRaw(t, h, "GET", "/emby/Users/"+userID+"/Items?ParentId=lib-1&Limit=50", nil, embyAuth)
	var filmID, strmID string
	for _, it := range jsonOf(t, rec)["Items"].([]any) {
		m := it.(map[string]any)
		switch m["Name"] {
		case "Film":
			filmID = m["Id"].(string)
		case "Streamed":
			strmID = m["Id"].(string)
		}
	}
	if filmID == "" || strmID == "" {
		t.Fatalf("items missing film/strm: %s", rec.Body)
	}

	// PlaybackInfo twice: unique PlaySessionId, privacy, subtitle space.
	var sessionIDs []string
	var src map[string]any
	for i := 0; i < 2; i++ {
		rec = doRaw(t, h, "POST", "/emby/Items/"+filmID+"/PlaybackInfo", map[string]any{}, embyAuth)
		if rec.Code != 200 {
			t.Fatalf("playbackinfo = %d %s", rec.Code, rec.Body)
		}
		body := rec.Body.String()
		if strings.Contains(body, media) || strings.Contains(body, "secret.example") {
			t.Fatalf("playbackinfo leaks path/strm target: %s", body)
		}
		pb := jsonOf(t, rec)
		sessionIDs = append(sessionIDs, pb["PlaySessionId"].(string))
		src = pb["MediaSources"].([]any)[0].(map[string]any)
	}
	if sessionIDs[0] == "" || sessionIDs[0] == sessionIDs[1] {
		t.Fatalf("PlaySessionId not unique: %v", sessionIDs)
	}
	if src["Path"] != "Film.2020.mkv" {
		t.Fatalf("Path = %v, want filename only", src["Path"])
	}
	direct, _ := src["DirectStreamUrl"].(string)
	for _, want := range []string{"/Videos/" + filmID + "/stream.mkv", "Static=true", "MediaSourceId=", "PlaySessionId=" + sessionIDs[1], "api_key=" + token} {
		if !strings.Contains(direct, want) {
			t.Fatalf("DirectStreamUrl %q missing %q", direct, want)
		}
	}
	// External subtitles continue the index space after embedded max (2):
	// chs default = 3, eng forced = 4.
	var subStreams []map[string]any
	for _, s := range src["MediaStreams"].([]any) {
		m := s.(map[string]any)
		if m["Type"] == "Subtitle" && m["IsExternal"] == true {
			subStreams = append(subStreams, m)
		}
	}
	if len(subStreams) != 2 || subStreams[0]["Index"].(float64) != 3 || subStreams[1]["Index"].(float64) != 4 {
		t.Fatalf("external subtitle indexes = %v, want 3,4", subStreams)
	}
	if subStreams[0]["IsDefault"] != true || subStreams[1]["IsForced"] != true {
		t.Fatalf("subtitle flags = %v", subStreams)
	}
	if src["DefaultSubtitleStreamIndex"].(float64) != 3 {
		t.Fatalf("DefaultSubtitleStreamIndex = %v", src["DefaultSubtitleStreamIndex"])
	}
	delivery, _ := subStreams[0]["DeliveryUrl"].(string)
	if !strings.Contains(delivery, "/Subtitles/3/0/Stream.srt?api_key="+token) ||
		subStreams[0]["DeliveryMethod"] != "External" || subStreams[0]["DeliveryFormat"] != "srt" {
		t.Fatalf("delivery = %q stream=%v", delivery, subStreams[0])
	}

	// Fetch subtitle via DeliveryUrl with no auth header: GBK -> UTF-8.
	rec = doRaw(t, h, "GET", delivery, nil, nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "你好") {
		t.Fatalf("subtitle delivery = %d %q", rec.Code, rec.Body.String())
	}
	msid := src["Id"].(string)
	// Empty-format (Infuse Stream. / Stream) and legacy spelling.
	for _, suffix := range []string{"Stream.", "Stream", "0/Stream.srt"} {
		path := "/emby/Videos/" + filmID + "/" + msid + "/Subtitles/3/" + suffix + "?api_key=" + token
		rec = doRaw(t, h, "GET", path, nil, nil)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), "你好") {
			t.Fatalf("subtitle %s = %d %q", suffix, rec.Code, rec.Body.String())
		}
	}
	// Wrong index (embedded 2) must 404, not serve an external file.
	rec = doRaw(t, h, "GET", "/emby/Videos/"+filmID+"/"+msid+"/Subtitles/2/Stream.srt?api_key="+token, nil, nil)
	if rec.Code != 404 {
		t.Fatalf("embedded index fetch = %d, want 404", rec.Code)
	}

	// strm PlaybackInfo must not expose the target URL.
	rec = doRaw(t, h, "POST", "/emby/Items/"+strmID+"/PlaybackInfo", map[string]any{}, embyAuth)
	if strings.Contains(rec.Body.String(), "secret.example") {
		t.Fatalf("strm target leaked: %s", rec.Body)
	}
	strmSrc := jsonOf(t, rec)["MediaSources"].([]any)[0].(map[string]any)
	if strmSrc["Protocol"] != "Http" || strmSrc["IsRemote"] != true {
		t.Fatalf("strm source = %v", strmSrc)
	}

	// Similar: Other shares Drama.
	rec = doRaw(t, h, "GET", "/emby/Items/"+filmID+"/Similar", nil, embyAuth)
	similar := jsonOf(t, rec)["Items"].([]any)
	if len(similar) != 1 || similar[0].(map[string]any)["Name"] != "Other" {
		t.Fatalf("similar = %v", similar)
	}

	// Resume/NextUp: progress on S01E01, then played -> next is S01E02.
	rec = doRaw(t, h, "GET", "/emby/Shows/NextUp?UserId="+userID, nil, embyAuth)
	if len(jsonOf(t, rec)["Items"].([]any)) != 0 {
		t.Fatalf("nextup before start should be empty: %s", rec.Body)
	}
	// Locate episode ids via Shows episodes.
	rec = doRaw(t, h, "GET", "/emby/Users/"+userID+"/Items?ParentId=lib-1&IncludeItemTypes=Series", nil, embyAuth)
	seriesID := jsonOf(t, rec)["Items"].([]any)[0].(map[string]any)["Id"].(string)
	rec = doRaw(t, h, "GET", "/emby/Shows/"+seriesID+"/Episodes", nil, embyAuth)
	epIDs := map[float64]string{}
	for _, it := range jsonOf(t, rec)["Items"].([]any) {
		m := it.(map[string]any)
		if m["ParentIndexNumber"].(float64) == 1 {
			epIDs[m["IndexNumber"].(float64)] = m["Id"].(string)
		}
	}
	rec = doRaw(t, h, "POST", "/emby/Sessions/Playing/Progress",
		map[string]any{"ItemId": epIDs[1], "PositionTicks": int64(600 * 1e7), "PlaySessionId": sessionIDs[0]}, embyAuth)
	if rec.Code != 204 {
		t.Fatalf("progress = %d", rec.Code)
	}
	rec = doRaw(t, h, "GET", "/emby/Users/"+userID+"/Items/Resume", nil, embyAuth)
	resume := jsonOf(t, rec)
	resumeItems := resume["Items"].([]any)
	if len(resumeItems) != 1 || resumeItems[0].(map[string]any)["Id"] != epIDs[1] {
		t.Fatalf("resume = %v, want S01E01", resume)
	}
	if _, ok := resume["StartIndex"]; !ok {
		t.Fatalf("resume envelope missing StartIndex: %v", resume)
	}
	// Hills continue-watching card: episode Thumb aliased to Primary,
	// parent/series thumb falls back to the series backdrop.
	epDTO := resumeItems[0].(map[string]any)
	epTags, _ := epDTO["ImageTags"].(map[string]any)
	if epTags["Primary"] == nil || epTags["Primary"] != epTags["Thumb"] {
		t.Fatalf("resume episode ImageTags = %v, want Primary==Thumb", epTags)
	}
	if epDTO["ParentThumbImageTag"] == nil || epDTO["SeriesThumbImageTag"] == nil {
		t.Fatalf("resume episode parent/series thumb missing: %v", epDTO)
	}
	rec = doRaw(t, h, "GET", "/emby/Items/"+epIDs[1]+"/Images/Primary", nil, embyAuth)
	if rec.Code != 200 {
		t.Fatalf("episode Primary image = %d", rec.Code)
	}
	// Hills detail continue-watching: NextUp?SeriesId must carry the
	// same image fields as Resume/Episodes (Thumb aliased to Primary,
	// parent/series thumb), not the bare item DTO.
	rec = doRaw(t, h, "GET", "/emby/Shows/NextUp?SeriesId="+seriesID+"&UserId="+userID, nil, embyAuth)
	nextItems := jsonOf(t, rec)["Items"].([]any)
	// SeriesId NextUp returns the next episode onward (Hills rail),
	// not a single episode.
	if len(nextItems) < 2 || nextItems[0].(map[string]any)["Id"] != epIDs[1] ||
		nextItems[1].(map[string]any)["Id"] != epIDs[2] {
		t.Fatalf("nextup series = %v, want S01E01,S01E02,...", nextItems)
	}
	rec = doRaw(t, h, "GET", "/emby/Shows/NextUp?SeriesId="+seriesID+"&UserId="+userID+"&Limit=1", nil, embyAuth)
	if got := jsonOf(t, rec)["Items"].([]any); len(got) != 1 {
		t.Fatalf("nextup Limit=1 = %v, want 1 item", got)
	}
	nextDTO := nextItems[0].(map[string]any)
	nextTags, _ := nextDTO["ImageTags"].(map[string]any)
	if nextTags["Primary"] == nil || nextTags["Primary"] != nextTags["Thumb"] {
		t.Fatalf("nextup episode ImageTags = %v, want Primary==Thumb", nextTags)
	}
	if nextDTO["ParentThumbImageTag"] == nil || nextDTO["SeriesThumbImageTag"] == nil {
		t.Fatalf("nextup episode parent/series thumb missing: %v", nextDTO)
	}
	rec = doRaw(t, h, "POST", "/emby/Users/"+userID+"/PlayedItems/"+epIDs[1], nil, embyAuth)
	if rec.Code != 204 {
		t.Fatalf("mark played = %d", rec.Code)
	}
	rec = doRaw(t, h, "GET", "/emby/Users/"+userID+"/Items/Resume", nil, embyAuth)
	resumeItems = jsonOf(t, rec)["Items"].([]any)
	if len(resumeItems) != 1 || resumeItems[0].(map[string]any)["Id"] != epIDs[2] {
		t.Fatalf("resume+nextup = %v, want S01E02", resumeItems)
	}
	rec = doRaw(t, h, "GET", "/emby/Users/"+userID+"/Items/Resume?IncludeNextUp=false", nil, embyAuth)
	if len(jsonOf(t, rec)["Items"].([]any)) != 0 {
		t.Fatalf("resume without nextup should be empty: %s", rec.Body)
	}

	// API key scopes: readonly cannot admin/mutate; unspecified = admin.
	_, out = do(t, h, "POST", "/api/admin/api-keys", map[string]any{"name": "ro", "scope": "readonly"}, adminToken)
	roKey, _ := out["api_key"].(string)
	if roKey == "" {
		t.Fatalf("readonly key not created: %v", out)
	}
	if c, _ := do(t, h, "GET", "/api/admin/status", nil, roKey); c != 403 {
		t.Fatalf("readonly admin status = %d, want 403", c)
	}
	if c, _ := do(t, h, "GET", "/api/libraries", nil, roKey); c != 200 {
		t.Fatalf("readonly libraries = %d, want 200", c)
	}
	if c, _ := do(t, h, "POST", "/api/libraries", map[string]any{"name": "X", "type": "movie", "mode": "normal", "paths": []string{media}}, roKey); c != 403 {
		t.Fatalf("readonly create library = %d, want 403", c)
	}
	_, out = do(t, h, "POST", "/api/admin/api-keys", map[string]any{"name": "legacy"}, adminToken)
	legacyKey, _ := out["api_key"].(string)
	if c, _ := do(t, h, "GET", "/api/admin/status", nil, legacyKey); c != 200 {
		t.Fatalf("legacy (admin) key status = %d, want 200", c)
	}
	// Repeated api_key: stale first value must not shadow the valid one.
	rec = doRaw(t, h, "GET", "/api/me?api_key=stale&api_key="+token, nil, nil)
	if rec.Code != 200 {
		t.Fatalf("repeated api_key = %d, want 200", rec.Code)
	}
}

func TestBatch1ClientIPTrustProxyDefaultOff(t *testing.T) {
	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = "203.0.113.9:1234"
	req.Header.Set("X-Forwarded-For", "198.51.100.7")
	off := &server{trustProxy: false}
	if got := off.clientIP(req); got != "203.0.113.9" {
		t.Fatalf("trust off clientIP = %q, want RemoteAddr", got)
	}
	on := &server{trustProxy: true}
	if got := on.clientIP(req); got != "198.51.100.7" {
		t.Fatalf("trust on clientIP = %q, want XFF", got)
	}
}
