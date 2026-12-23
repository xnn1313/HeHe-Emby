package web

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

var hex32 = regexp.MustCompile(`^[0-9a-f]{32}$`)

func itemsOf(t *testing.T, out map[string]any) []map[string]any {
	t.Helper()
	raw, _ := out["Items"].([]any)
	items := []map[string]any{}
	for _, r := range raw {
		if m, ok := r.(map[string]any); ok {
			items = append(items, m)
		}
	}
	return items
}

func findByName(items []map[string]any, name string) map[string]any {
	for _, it := range items {
		if it["Name"] == name {
			return it
		}
	}
	return nil
}

// TestBatch2ProtocolAlignment exercises Items params, DTO fields, the
// new routes, MediaStreams fields and token alignment as a client would.
func TestBatch2ProtocolAlignment(t *testing.T) {
	h, code := testHandler(t)
	_, out := do(t, h, "POST", "/api/setup", map[string]any{"code": code, "username": "admin", "password": "secret1", "database": "sqlite"}, "")
	adminToken, _ := out["token"].(string)
	if !hex32.MatchString(adminToken) {
		t.Fatalf("setup token not 32-char hex: %q", adminToken)
	}
	do(t, h, "POST", "/api/admin/users", map[string]any{"name": "viewer", "password": "secret2"}, adminToken)

	media := t.TempDir()
	alphaDir := filepath.Join(media, "Alpha (2019)")
	os.MkdirAll(alphaDir, 0o755)
	os.WriteFile(filepath.Join(alphaDir, "Alpha.2019.mkv"), []byte("fake"), 0o644)
	os.WriteFile(filepath.Join(alphaDir, "Alpha.2019-mediainfo.json"), []byte(`{
		"streams":[
			{"index":0,"codec_name":"hevc","codec_type":"video","profile":"Main 10","level":150,
			 "width":3840,"height":2160,"color_transfer":"smpte2084","avg_frame_rate":"24000/1001",
			 "disposition":{"default":1}},
			{"index":1,"codec_name":"truehd","codec_type":"audio","channels":8,"channel_layout":"7.1",
			 "sample_rate":"48000","disposition":{"default":1},"tags":{"language":"eng"}},
			{"index":2,"codec_name":"aac","codec_type":"audio","channels":2,"channel_layout":"stereo",
			 "disposition":{},"tags":{"language":"chi"}},
			{"index":3,"codec_name":"hdmv_pgs_subtitle","codec_type":"subtitle","disposition":{},"tags":{"language":"eng"}},
			{"index":4,"codec_name":"mjpeg","codec_type":"video","width":500,"height":750,
			 "disposition":{"attached_pic":1}}
		],"format":{"duration":"7200.0","bit_rate":"40000000"}}`), 0o644)
	os.WriteFile(filepath.Join(alphaDir, "movie.nfo"), []byte(`<movie><title>Alpha</title><originaltitle>Alpha Original</originaltitle><year>2019</year><premiered>2019-05-01</premiered><genre>Action</genre><studio>StudioA</studio><tmdbid>111</tmdbid><actor><name>Actor One</name><role>Hero</role></actor></movie>`), 0o644)
	for _, img := range []string{"poster.jpg", "fanart.jpg", "logo.png", "thumb.jpg"} {
		os.WriteFile(filepath.Join(alphaDir, img), []byte("img-"+img), 0o644)
	}
	betaDir := filepath.Join(media, "Beta (2023)")
	os.MkdirAll(betaDir, 0o755)
	os.WriteFile(filepath.Join(betaDir, "Beta.2023.mkv"), []byte("v"), 0o644)
	os.WriteFile(filepath.Join(betaDir, "movie.nfo"), []byte(`<movie><title>Beta</title><year>2023</year><genre>Drama</genre><actor><name>Actor Two</name></actor></movie>`), 0o644)
	showDir := filepath.Join(media, "Show (2021)")
	for _, ep := range []string{"Season 0/Show.S00E01.mkv", "Season 1/Show.S01E01.mkv", "Season 1/Show.S01E02.mkv"} {
		p := filepath.Join(showDir, ep)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte("e"), 0o644)
	}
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

	// Token alignment: 32-hex, same user+DeviceId reuses, other device differs.
	login := func(device string) string {
		rec := doRaw(t, h, "POST", "/emby/Users/AuthenticateByName",
			map[string]any{"Username": "viewer", "Pw": "secret2"},
			map[string]string{"Authorization": `MediaBrowser Client="Infuse", Device="iPhone", DeviceId="` + device + `", Version="8.0"`})
		if rec.Code != 200 {
			t.Fatalf("login = %d %s", rec.Code, rec.Body.String())
		}
		var auth map[string]any
		json.Unmarshal(rec.Body.Bytes(), &auth)
		tok, _ := auth["AccessToken"].(string)
		return tok
	}
	token := login("device-1")
	if !hex32.MatchString(token) {
		t.Fatalf("access token not 32-char hex: %q", token)
	}
	if again := login("device-1"); again != token {
		t.Fatalf("same DeviceId must reuse token: %q vs %q", again, token)
	}
	if other := login("device-2"); other == token {
		t.Fatal("different DeviceId must get a different token")
	}
	viewerID := "2"

	// Items: multi-type + sort + filtered total, via GET /emby/Items?UserId=
	_, out = do(t, h, "GET", "/emby/Items?UserId="+viewerID+"&IncludeItemTypes=Movie,Series&SortBy=ProductionYear&SortOrder=Descending", nil, token)
	items := itemsOf(t, out)
	if len(items) != 3 || out["TotalRecordCount"] != float64(3) {
		t.Fatalf("items = %d total %v", len(items), out["TotalRecordCount"])
	}
	if items[0]["Name"] != "Beta" || items[2]["Name"] != "Alpha" {
		t.Fatalf("year desc order wrong: %v %v %v", items[0]["Name"], items[1]["Name"], items[2]["Name"])
	}
	alpha := findByName(items, "Alpha")
	alphaID, _ := alpha["Id"].(string)
	beta := findByName(items, "Beta")
	betaID, _ := beta["Id"].(string)
	show := findByName(items, "Show")
	showID, _ := show["Id"].(string)
	if show["ChildCount"] != float64(2) || show["RecursiveItemCount"] != float64(3) {
		t.Fatalf("show counts: child=%v recursive=%v", show["ChildCount"], show["RecursiveItemCount"])
	}

	// DTO fields on Alpha.
	if alpha["OriginalTitle"] != "Alpha Original" || alpha["PremiereDate"] != "2019-05-01T00:00:00.0000000Z" {
		t.Fatalf("dto original/premiere: %v %v", alpha["OriginalTitle"], alpha["PremiereDate"])
	}
	if alpha["DateCreated"] == "" || alpha["DateCreated"] == nil {
		t.Fatal("DateCreated missing")
	}
	if pids, _ := alpha["ProviderIds"].(map[string]any); pids["Tmdb"] != "111" {
		t.Fatalf("ProviderIds = %v", alpha["ProviderIds"])
	}
	tags, _ := alpha["ImageTags"].(map[string]any)
	if tags["Primary"] == "" || tags["Primary"] == "1" || tags["Logo"] == "" || tags["Thumb"] == "" {
		t.Fatalf("ImageTags = %v", tags)
	}
	if bd, _ := alpha["BackdropImageTags"].([]any); len(bd) != 1 {
		t.Fatalf("BackdropImageTags = %v", alpha["BackdropImageTags"])
	}
	if alpha["RunTimeTicks"] != float64(7200*1e7) {
		t.Fatalf("RunTimeTicks = %v", alpha["RunTimeTicks"])
	}
	// Poster change invalidates the tag.
	os.WriteFile(filepath.Join(alphaDir, "poster.jpg"), []byte("img-poster-v2-longer"), 0o644)
	_, out = do(t, h, "GET", "/emby/Users/"+viewerID+"/Items/"+alphaID, nil, token)
	newTags, _ := out["ImageTags"].(map[string]any)
	if newTags["Primary"] == tags["Primary"] {
		t.Fatal("Primary tag must change when poster changes")
	}

	// UserData write + filters.
	if c, ud := do(t, h, "POST", "/emby/Users/"+viewerID+"/Items/"+alphaID+"/UserData",
		map[string]any{"Played": true}, token); c != 200 || ud["Played"] != true {
		t.Fatalf("userdata write = %d %v", c, ud)
	}
	do(t, h, "POST", "/emby/Users/"+viewerID+"/Items/"+betaID+"/UserData",
		map[string]any{"IsFavorite": true, "PlaybackPositionTicks": 12345}, token)
	_, out = do(t, h, "GET", "/emby/Users/"+viewerID+"/Items?Filters=IsPlayed", nil, token)
	if items = itemsOf(t, out); len(items) != 1 || items[0]["Name"] != "Alpha" {
		t.Fatalf("Filters=IsPlayed -> %v", items)
	}
	_, out = do(t, h, "GET", "/emby/Users/"+viewerID+"/Items?IsFavorite=true", nil, token)
	if items = itemsOf(t, out); len(items) != 1 || items[0]["Name"] != "Beta" {
		t.Fatalf("IsFavorite -> %v", items)
	}
	_, out = do(t, h, "GET", "/emby/Users/"+viewerID+"/Items?IsPlayed=false&IncludeItemTypes=Movie", nil, token)
	if items = itemsOf(t, out); len(items) != 1 || items[0]["Name"] != "Beta" {
		t.Fatalf("IsPlayed=false -> %v", items)
	}
	_, out = do(t, h, "GET", "/emby/Users/"+viewerID+"/Items?Filters=IsResumable", nil, token)
	if items = itemsOf(t, out); len(items) != 1 || items[0]["Name"] != "Beta" {
		t.Fatalf("IsResumable -> %v", items)
	}

	// GenreIds / PersonIds / Years / name variants / original-title search.
	_, out = do(t, h, "GET", "/emby/Genres?ParentId=lib-1", nil, token)
	genres := itemsOf(t, out)
	action := findByName(genres, "Action")
	if action == nil || action["Type"] != "Genre" {
		t.Fatalf("genres = %v", genres)
	}
	_, out = do(t, h, "GET", "/emby/Users/"+viewerID+"/Items?GenreIds="+action["Id"].(string), nil, token)
	if items = itemsOf(t, out); len(items) != 1 || items[0]["Name"] != "Alpha" {
		t.Fatalf("GenreIds -> %v", items)
	}
	_, out = do(t, h, "GET", "/emby/Studios", nil, token)
	if findByName(itemsOf(t, out), "StudioA") == nil {
		t.Fatalf("studios = %v", out)
	}
	_, out = do(t, h, "GET", "/emby/Persons?SearchTerm=Actor", nil, token)
	persons := itemsOf(t, out)
	actorOne := findByName(persons, "Actor One")
	if actorOne == nil || actorOne["Type"] != "Person" {
		t.Fatalf("persons = %v", persons)
	}
	_, out = do(t, h, "GET", "/emby/Users/"+viewerID+"/Items?PersonIds="+actorOne["Id"].(string), nil, token)
	if items = itemsOf(t, out); len(items) != 1 || items[0]["Name"] != "Alpha" {
		t.Fatalf("PersonIds -> %v", items)
	}
	_, out = do(t, h, "GET", "/emby/Users/"+viewerID+"/Items?Years=2023", nil, token)
	if items = itemsOf(t, out); len(items) != 1 || items[0]["Name"] != "Beta" {
		t.Fatalf("Years -> %v", items)
	}
	_, out = do(t, h, "GET", "/emby/Users/"+viewerID+"/Items?Genres=Drama", nil, token)
	if items = itemsOf(t, out); len(items) != 1 || items[0]["Name"] != "Beta" {
		t.Fatalf("Genres name -> %v", items)
	}
	_, out = do(t, h, "GET", "/emby/Users/"+viewerID+"/Items?SearchTerm=Alpha%20Original", nil, token)
	if items = itemsOf(t, out); len(items) != 1 || items[0]["Name"] != "Alpha" {
		t.Fatalf("original title search -> %v", items)
	}

	// Recursive + S00 zero not dropped.
	_, out = do(t, h, "GET", "/emby/Users/"+viewerID+"/Items?ParentId=lib-1&Recursive=true&IncludeItemTypes=Episode", nil, token)
	if items = itemsOf(t, out); len(items) != 3 {
		t.Fatalf("recursive episodes = %d", len(items))
	}
	_, out = do(t, h, "GET", "/emby/Shows/"+showID+"/Episodes", nil, token)
	eps := itemsOf(t, out)
	var special map[string]any
	for _, ep := range eps {
		if ep["ParentIndexNumber"] == float64(0) {
			special = ep
		}
	}
	if special == nil || special["IndexNumber"] != float64(1) || special["SeriesName"] != "Show" {
		t.Fatalf("S00 episode dto = %v (all %v)", special, eps)
	}

	// PlaybackInfo MediaStreams full fields.
	_, out = do(t, h, "GET", "/emby/Items/"+alphaID+"/PlaybackInfo", nil, token)
	sources, _ := out["MediaSources"].([]any)
	if len(sources) != 1 {
		t.Fatalf("media sources = %v", out)
	}
	src := sources[0].(map[string]any)
	streams, _ := src["MediaStreams"].([]any)
	if len(streams) != 4 {
		t.Fatalf("streams = %d (attached pic must be excluded): %v", len(streams), streams)
	}
	video := streams[0].(map[string]any)
	if video["Profile"] != "Main 10" || video["Level"] != float64(150) ||
		video["VideoRange"] != "HDR" || video["VideoRangeType"] != "HDR10" ||
		video["AspectRatio"] != "16:9" {
		t.Fatalf("video stream = %v", video)
	}
	audio := streams[1].(map[string]any)
	if audio["ChannelLayout"] != "7.1" || audio["Channels"] != float64(8) ||
		!strings.Contains(audio["DisplayTitle"].(string), "TRUEHD") {
		t.Fatalf("audio stream = %v", audio)
	}
	if src["DefaultAudioStreamIndex"] != float64(1) {
		t.Fatalf("DefaultAudioStreamIndex = %v", src["DefaultAudioStreamIndex"])
	}
	sub := streams[3].(map[string]any)
	if sub["IsTextSubtitleStream"] != false || sub["DeliveryMethod"] != "Embed" {
		t.Fatalf("pgs stream = %v", sub)
	}

	// New routes shapes.
	rec := doRaw(t, h, "GET", "/emby/Users/Public", nil, nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "viewer") {
		t.Fatalf("Users/Public = %d %s", rec.Code, rec.Body.String())
	}
	rec = doRaw(t, h, "GET", "/emby/System/Ping", nil, nil)
	if rec.Code != 200 {
		t.Fatalf("System/Ping = %d", rec.Code)
	}
	_, out = do(t, h, "GET", "/emby/UserViews?UserId="+viewerID, nil, token)
	if len(itemsOf(t, out)) != 1 {
		t.Fatalf("UserViews = %v", out)
	}
	_, out = do(t, h, "GET", "/emby/Search/Hints?SearchTerm=Alpha&UserId="+viewerID, nil, token)
	hints, _ := out["SearchHints"].([]any)
	if len(hints) == 0 || hints[0].(map[string]any)["Name"] != "Alpha" {
		t.Fatalf("Search/Hints = %v", out)
	}
	_, out = do(t, h, "GET", "/emby/Search/Hints?SearchTerm=Actor%20One", nil, token)
	hints, _ = out["SearchHints"].([]any)
	foundPerson := false
	for _, hh := range hints {
		if hh.(map[string]any)["Type"] == "Person" {
			foundPerson = true
		}
	}
	if !foundPerson {
		t.Fatalf("person hint missing: %v", out)
	}
	_, out = do(t, h, "GET", "/emby/DisplayPreferences/usersettings?UserId="+viewerID+"&Client=Infuse", nil, token)
	if out["SortBy"] != "SortName" || out["Client"] != "Infuse" {
		t.Fatalf("DisplayPreferences default = %v", out)
	}
	if c, _ := do(t, h, "POST", "/emby/DisplayPreferences/usersettings?UserId="+viewerID+"&Client=Infuse",
		map[string]any{"SortBy": "DateCreated", "CustomPrefs": map[string]any{"x": "y"}}, token); c != 204 {
		t.Fatalf("DisplayPreferences POST = %d", c)
	}
	_, out = do(t, h, "GET", "/emby/DisplayPreferences/usersettings?UserId="+viewerID+"&Client=Infuse", nil, token)
	if out["SortBy"] != "DateCreated" {
		t.Fatalf("DisplayPreferences stored = %v", out)
	}
	_, out = do(t, h, "GET", "/emby/Branding/Configuration", nil, "")
	if _, ok := out["CustomCss"]; !ok {
		t.Fatalf("Branding = %v", out)
	}
	rec = doRaw(t, h, "GET", "/emby/Sessions", nil, map[string]string{"Authorization": "Bearer " + token})
	if rec.Code != 200 || !strings.HasPrefix(strings.TrimSpace(rec.Body.String()), "[") {
		t.Fatalf("Sessions = %d %s", rec.Code, rec.Body.String())
	}
	if c, _ := do(t, h, "POST", "/emby/Sessions/Capabilities/Full", map[string]any{}, token); c != 204 {
		t.Fatalf("Capabilities/Full = %d", c)
	}
	if c, _ := do(t, h, "POST", "/emby/Sessions/Capabilities", map[string]any{}, token); c != 204 {
		t.Fatalf("Capabilities = %d", c)
	}

	// Case-insensitive path + query keys.
	_, out = do(t, h, "GET", "/emby/users/"+viewerID+"/items?parentid=lib-1&includeitemtypes=movie", nil, token)
	if items = itemsOf(t, out); len(items) != 2 {
		t.Fatalf("lowercase route -> %v", out)
	}

	// UserData DELETE resets.
	_, ud := do(t, h, "DELETE", "/emby/Users/"+viewerID+"/Items/"+betaID+"/UserData", nil, token)
	if ud["IsFavorite"] != false || ud["PlaybackPositionTicks"] != float64(0) {
		t.Fatalf("userdata delete = %v", ud)
	}

	// Admin-shaped routes + API key format.
	_, out = do(t, h, "GET", "/emby/System/Configuration", nil, adminToken)
	if out["ServerName"] == nil {
		t.Fatalf("System/Configuration = %v", out)
	}
	rec = doRaw(t, h, "GET", "/emby/Library/VirtualFolders", nil, map[string]string{"Authorization": "Bearer " + adminToken})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "lib-1") {
		t.Fatalf("VirtualFolders = %d %s", rec.Code, rec.Body.String())
	}
	_, out = do(t, h, "POST", "/api/admin/api-keys", map[string]any{"name": "k1"}, adminToken)
	key, _ := out["api_key"].(string)
	if !hex32.MatchString(key) {
		t.Fatalf("api key not 32-char hex: %q (%v)", key, out)
	}

	// Unhandled stats normalized by template.
	do(t, h, "GET", "/emby/Items/12345/Ancestors", nil, token)
	do(t, h, "GET", "/emby/Items/67890/Ancestors", nil, token)
	_, out = do(t, h, "GET", "/api/admin/unhandled", nil, adminToken)
	stats, _ := out["unhandled"].([]any)
	found := false
	for _, st := range stats {
		m := st.(map[string]any)
		if m["route"] == "GET /emby/Items/{id}/Ancestors" && m["count"] == float64(2) {
			found = true
		}
		if strings.Contains(m["route"].(string), "12345") {
			t.Fatalf("unhandled not normalized: %v", m)
		}
	}
	if !found {
		t.Fatalf("unhandled template stat missing: %v", stats)
	}
	_ = http.StatusOK
}
