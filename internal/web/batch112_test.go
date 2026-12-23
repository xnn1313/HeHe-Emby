package web

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestBatch112NovaAlignment: HidePlayedInLatest config, full Policy,
// Counts GameSystemCount, MediaSource extra fields, external subtitle
// DisplayTitle form, Sessions/Plugins/ScheduledTasks/System shapes.
func TestBatch112NovaAlignment(t *testing.T) {
	h, code := testHandler(t)
	_, out := do(t, h, "POST", "/api/setup", map[string]any{"code": code, "username": "admin", "password": "secret1", "database": "sqlite"}, "")
	adminToken, _ := out["token"].(string)
	if c, _ := do(t, h, "POST", "/api/admin/users", map[string]any{"name": "viewer", "password": "secret2"}, adminToken); c != 201 {
		t.Fatalf("create viewer = %d", c)
	}

	media := t.TempDir()
	for _, name := range []string{"Alpha", "Beta"} {
		dir := filepath.Join(media, name+" (2020)")
		os.MkdirAll(dir, 0o755)
		os.WriteFile(filepath.Join(dir, name+".2020.mkv"), []byte("v"), 0o644)
		os.WriteFile(filepath.Join(dir, "movie.nfo"), []byte("<movie><title>"+name+"</title><year>2020</year></movie>"), 0o644)
	}
	os.WriteFile(filepath.Join(media, "Alpha (2020)", "Alpha.2020.chs.srt"),
		[]byte("1\n00:00:01,000 --> 00:00:02,000\nhi\n"), 0o644)
	os.WriteFile(filepath.Join(media, "Alpha (2020)", "Alpha.2020.cht.ass"),
		[]byte("[Script Info]\n"), 0o644)
	os.WriteFile(filepath.Join(media, "Alpha (2020)", "Alpha.2020.eng.srt"),
		[]byte("1\n00:00:01,000 --> 00:00:02,000\nhi\n"), 0o644)

	if c, _ := do(t, h, "POST", "/api/libraries", map[string]any{
		"name": "Movies", "type": "movie", "mode": "normal", "paths": []string{media},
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
		time.Sleep(50 * time.Millisecond)
	}

	rec := doRaw(t, h, "POST", "/emby/Users/AuthenticateByName",
		map[string]any{"Username": "viewer", "Pw": "secret2"}, nil)
	auth := jsonOf(t, rec)
	token, _ := auth["AccessToken"].(string)
	userID := auth["User"].(map[string]any)["Id"].(string)
	embyAuth := map[string]string{"X-Emby-Token": token}

	// Configuration + full Policy defaults.
	rec = doRaw(t, h, "GET", "/emby/Users/Me", nil, embyAuth)
	me := jsonOf(t, rec)
	conf, _ := me["Configuration"].(map[string]any)
	if conf["HidePlayedInLatest"] != true {
		t.Fatalf("Configuration.HidePlayedInLatest = %v, want true", conf)
	}
	pol, _ := me["Policy"].(map[string]any)
	for _, k := range []string{"EnableAllChannels", "EnabledChannels", "EnableAllDevices",
		"EnabledDevices", "SimultaneousStreamLimit", "RemoteClientBitrateLimit",
		"EnableSubtitleDownloading", "EnableSubtitleManagement", "IsHidden",
		"EnableAudioPlaybackTranscoding", "EnableVideoPlaybackTranscoding",
		"EnablePlaybackRemuxing", "EnableLiveTvManagement", "EnableMediaConversion",
		"EnableUserPreferenceAccess", "AccessSchedules", "BlockUnratedItems"} {
		if _, ok := pol[k]; !ok {
			t.Fatalf("Policy missing %s: %v", k, pol)
		}
	}

	// Find Alpha, mark played.
	rec = doRaw(t, h, "GET", "/emby/Items?SearchTerm=Alpha", nil, embyAuth)
	items := jsonOf(t, rec)["Items"].([]any)
	alphaID := items[0].(map[string]any)["Id"].(string)
	if rec = doRaw(t, h, "POST", "/emby/Users/"+userID+"/PlayedItems/"+alphaID, nil, embyAuth); rec.Code != 200 && rec.Code != 204 {
		t.Fatalf("mark played = %d %s", rec.Code, rec.Body)
	}

	latestNames := func(query string) []string {
		rec = doRaw(t, h, "GET", "/emby/Users/"+userID+"/Items/Latest?Limit=10"+query, nil, embyAuth)
		var arr []any
		if err := json.Unmarshal(rec.Body.Bytes(), &arr); err != nil {
			t.Fatalf("latest not array: %s", rec.Body)
		}
		var names []string
		for _, it := range arr {
			names = append(names, it.(map[string]any)["Name"].(string))
		}
		return names
	}
	// Default HidePlayedInLatest=true: played Alpha hidden without IsPlayed.
	if names := latestNames(""); len(names) != 1 || names[0] != "Beta" {
		t.Fatalf("latest default = %v, want [Beta]", names)
	}
	// Explicit IsPlayed=true wins over config.
	if names := latestNames("&IsPlayed=true"); len(names) != 1 || names[0] != "Alpha" {
		t.Fatalf("latest IsPlayed=true = %v, want [Alpha]", names)
	}
	// Turn config off via admin user edit -> both shown.
	if c, o := do(t, h, "PUT", "/api/admin/users/"+userID,
		map[string]any{"hide_played_in_latest": false}, adminToken); c != 200 {
		t.Fatalf("update user = %d %v", c, o)
	}
	if names := latestNames(""); len(names) != 2 {
		t.Fatalf("latest hide=false = %v, want 2 items", names)
	}
	rec = doRaw(t, h, "GET", "/emby/Users/Me", nil, embyAuth)
	if jsonOf(t, rec)["Configuration"].(map[string]any)["HidePlayedInLatest"] != false {
		t.Fatalf("Configuration not updated: %s", rec.Body)
	}

	// Counts includes GameSystemCount.
	rec = doRaw(t, h, "GET", "/emby/Items/Counts", nil, embyAuth)
	counts := jsonOf(t, rec)
	if v, ok := counts["GameSystemCount"]; !ok || v.(float64) != 0 {
		t.Fatalf("counts GameSystemCount = %v", counts)
	}

	// PlaybackInfo MediaSource extra fields + subtitle DisplayTitle.
	rec = doRaw(t, h, "GET", "/emby/Users/"+userID+"/Items/"+alphaID+"/PlaybackInfo", nil, embyAuth)
	pi := jsonOf(t, rec)
	src := pi["MediaSources"].([]any)[0].(map[string]any)
	for _, k := range []string{"AddApiKeyToDirectStreamUrl", "HasMixedProtocols", "MimeType",
		"RequiredHttpHeaders", "SupportsProbing", "IsInfiniteStream", "ReadAtNativeFramerate",
		"RequiresOpening", "RequiresClosing", "RequiresLooping", "Type", "ItemId", "Formats"} {
		if _, ok := src[k]; !ok {
			t.Fatalf("MediaSource missing %s: %v", k, src)
		}
	}
	if src["MimeType"] != "video/x-matroska" || src["ItemId"] != alphaID {
		t.Fatalf("MediaSource MimeType/ItemId = %v %v", src["MimeType"], src["ItemId"])
	}
	if !strings.Contains(src["DirectStreamUrl"].(string), "api_key=") {
		t.Fatalf("DirectStreamUrl lacks api_key: %v", src["DirectStreamUrl"])
	}
	titles := map[string]string{}
	for _, st := range src["MediaStreams"].([]any) {
		m := st.(map[string]any)
		if m["Type"] == "Subtitle" && m["IsExternal"] == true {
			titles[m["Language"].(string)] = m["DisplayTitle"].(string)
		}
	}
	if titles["chs"] != "中文（简体） (外挂 SRT)" || titles["cht"] != "中文（繁体） (外挂 ASS)" ||
		titles["eng"] != "English (外挂 SRT)" {
		t.Fatalf("subtitle DisplayTitles = %v", titles)
	}

	// Sessions / Plugins / ScheduledTasks / System configuration shapes.
	rec = doRaw(t, h, "GET", "/emby/Sessions", nil, embyAuth)
	var sessions []any
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &sessions) != nil {
		t.Fatalf("sessions = %d %s", rec.Code, rec.Body)
	}
	adminAuth := map[string]string{"X-Emby-Token": adminToken}
	// adminToken is a web session token; Emby surface accepts it too.
	for _, path := range []string{"/emby/Plugins", "/emby/ScheduledTasks"} {
		rec = doRaw(t, h, "GET", path, nil, adminAuth)
		var arr []any
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &arr) != nil {
			t.Fatalf("%s = %d %s", path, rec.Code, rec.Body)
		}
	}
	rec = doRaw(t, h, "GET", "/emby/System/Configuration", nil, adminAuth)
	sysConf := jsonOf(t, rec)
	if sysConf["IsStartupWizardCompleted"] != true || sysConf["ServerName"] == nil {
		t.Fatalf("system configuration = %v", sysConf)
	}
	// Auth/Keys envelope.
	rec = doRaw(t, h, "GET", "/emby/Auth/Keys", nil, adminAuth)
	keys := jsonOf(t, rec)
	if _, ok := keys["Items"]; !ok {
		t.Fatalf("auth keys envelope = %v", keys)
	}
	if _, ok := keys["TotalRecordCount"]; !ok {
		t.Fatalf("auth keys missing TotalRecordCount: %v", keys)
	}
}
