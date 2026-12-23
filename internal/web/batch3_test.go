package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestBatch3LibraryPermissions: a restricted user must not see, play,
// stream, subtitle-fetch (with token), count or userdata-touch items in
// hidden libraries; allowed library + admin stay unaffected.
func TestBatch3LibraryPermissions(t *testing.T) {
	h, code := testHandler(t)
	_, out := do(t, h, "POST", "/api/setup", map[string]any{"code": code, "username": "admin", "password": "secret1", "database": "sqlite"}, "")
	adminToken, _ := out["token"].(string)

	mkLib := func(name, movie string) (string, string) {
		dir := t.TempDir()
		md := filepath.Join(dir, movie+" (2020)")
		os.MkdirAll(md, 0o755)
		os.WriteFile(filepath.Join(md, movie+".2020.mkv"), []byte("video-"+movie), 0o644)
		os.WriteFile(filepath.Join(md, movie+".2020.srt"), []byte("1\n00:00:01,000 --> 00:00:02,000\nhi\n"), 0o644)
		os.WriteFile(filepath.Join(md, "poster.jpg"), []byte("img"), 0o644)
		os.WriteFile(filepath.Join(md, "movie.nfo"), []byte("<movie><title>"+movie+"</title><year>2020</year><genre>Drama</genre><actor><name>Actor "+movie+"</name></actor></movie>"), 0o644)
		c, o := do(t, h, "POST", "/api/libraries", map[string]any{"name": name, "type": "movie", "mode": "normal", "paths": []string{dir}}, adminToken)
		if c != 200 {
			t.Fatalf("create lib %s = %d %v", name, c, o)
		}
		lib, _ := o["library"].(map[string]any)
		id := int(lib["id"].(float64))
		do(t, h, "POST", "/api/libraries/"+b3itoa(id)+"/scan", nil, adminToken)
		deadline := time.Now().Add(15 * time.Second)
		for {
			_, o = do(t, h, "GET", "/api/libraries/"+b3itoa(id)+"/scan-status", nil, adminToken)
			if scan, _ := o["scan"].(map[string]any); scan != nil && scan["status"] == "done" {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("scan timeout")
			}
			time.Sleep(50 * time.Millisecond)
		}
		_, o = do(t, h, "GET", "/emby/Items?SearchTerm="+movie, nil, adminToken)
		items := itemsOf(t, o)
		if len(items) != 1 {
			t.Fatalf("admin search %s = %d items", movie, len(items))
		}
		return b3itoa(id), items[0]["Id"].(string)
	}
	visLib, visID := mkLib("Visible", "VisibleFilm")
	hidLib, hidID := mkLib("Hidden", "HiddenFilm")
	_ = hidLib

	// Dynamic library (id 3) spanning all libraries.
	c, o := do(t, h, "POST", "/api/libraries", map[string]any{
		"name": "Dyn", "type": "dynamic", "dynamic_rules": map[string]any{},
	}, adminToken)
	if c != 200 {
		t.Fatalf("create dynamic = %d %v", c, o)
	}
	dynLib := b3itoa(int(o["library"].(map[string]any)["id"].(float64)))

	mkUser := func(name string) (string, string) {
		c, o := do(t, h, "POST", "/api/admin/users", map[string]any{"name": name, "password": "secret2"}, adminToken)
		if c != 201 && c != 200 {
			t.Fatalf("create user %s = %d %v", name, c, o)
		}
		uid := b3itoa(int(o["user"].(map[string]any)["id"].(float64)))
		_, lo := do(t, h, "POST", "/api/login", map[string]any{"username": name, "password": "secret2"}, "")
		tok, _ := lo["token"].(string)
		return uid, tok
	}
	restrID, restrTok := mkUser("restricted")
	noplayID, noplayTok := mkUser("noplay")

	// Restrict: only Visible + Dyn libraries.
	visLibN, dynLibN := b3atoi(visLib), b3atoi(dynLib)
	if c, o := do(t, h, "PUT", "/api/admin/users/"+restrID, map[string]any{
		"enable_all_folders": false, "enabled_folder_ids": []int{visLibN, dynLibN},
	}, adminToken); c != 200 {
		t.Fatalf("set perms = %d %v", c, o)
	}
	// No-play user: all folders but playback off.
	do(t, h, "PUT", "/api/admin/users/"+noplayID, map[string]any{"enable_media_playback": false}, adminToken)

	// Policy DTO.
	_, o = do(t, h, "GET", "/emby/Users/Me", nil, restrTok)
	pol, _ := o["Policy"].(map[string]any)
	if pol["EnableAllFolders"] != false || pol["EnableMediaPlayback"] != true || pol["EnableContentDeletion"] != false {
		t.Fatalf("policy = %v", pol)
	}
	if folders, _ := pol["EnabledFolders"].([]any); len(folders) != 2 {
		t.Fatalf("EnabledFolders = %v", pol["EnabledFolders"])
	}

	// Views: Visible + Dyn, not Hidden.
	_, o = do(t, h, "GET", "/emby/Users/"+restrID+"/Views", nil, restrTok)
	names := map[string]bool{}
	for _, it := range itemsOf(t, o) {
		names[it["Name"].(string)] = true
	}
	if !names["Visible"] || !names["Dyn"] || names["Hidden"] {
		t.Fatalf("views = %v", names)
	}
	// Items / search / latest / counts.
	_, o = do(t, h, "GET", "/emby/Items?IncludeItemTypes=Movie", nil, restrTok)
	if len(itemsOf(t, o)) != 1 || itemsOf(t, o)[0]["Name"] != "VisibleFilm" {
		t.Fatalf("items leak: %v", o)
	}
	_, o = do(t, h, "GET", "/emby/Search/Hints?SearchTerm=Film", nil, restrTok)
	hints, _ := o["SearchHints"].([]any)
	for _, hh := range hints {
		if strings.Contains(hh.(map[string]any)["Name"].(string), "Hidden") {
			t.Fatalf("search hints leak: %v", hints)
		}
	}
	_, o = do(t, h, "GET", "/emby/Items/Counts", nil, restrTok)
	if o["MovieCount"] != float64(1) {
		t.Fatalf("counts = %v", o)
	}
	// Dynamic library contents restricted.
	_, o = do(t, h, "GET", "/emby/Items?ParentId=lib-"+dynLib+"&IncludeItemTypes=Movie", nil, restrTok)
	if len(itemsOf(t, o)) != 1 {
		t.Fatalf("dynamic items = %v", o)
	}
	// Hidden library ParentId -> empty, not leak.
	_, o = do(t, h, "GET", "/emby/Items?ParentId=lib-"+hidLib, nil, restrTok)
	if len(itemsOf(t, o)) != 0 {
		t.Fatalf("hidden parent items = %v", o)
	}

	// Detail / image / playback / stream / userdata on hidden -> 404.
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{"GET", "/emby/Items/" + hidID, nil},
		{"GET", "/emby/Items/" + hidID + "/Images/Primary", nil},
		{"GET", "/emby/Items/" + hidID + "/PlaybackInfo", nil},
		{"GET", "/emby/Videos/" + hidID + "/stream.mkv?Static=true", nil},
		{"GET", "/emby/Items/" + hidID + "/Similar", nil},
		{"POST", "/emby/Users/" + restrID + "/PlayedItems/" + hidID, nil},
		{"POST", "/emby/Users/" + restrID + "/Items/" + hidID + "/UserData", map[string]any{"Played": true}},
		{"GET", "/api/items/" + hidID, nil},
		{"GET", "/api/libraries/" + hidLib + "/items", nil},
	} {
		if c, _ := do(t, h, tc.method, tc.path, tc.body, restrTok); c != 404 {
			t.Fatalf("%s %s = %d, want 404", tc.method, tc.path, c)
		}
	}
	// Allowed item works end to end.
	if c, _ := do(t, h, "GET", "/emby/Items/"+visID+"/PlaybackInfo", nil, restrTok); c != 200 {
		t.Fatalf("visible playbackinfo = %d", c)
	}
	if c, _ := do(t, h, "GET", "/emby/Videos/"+visID+"/stream.mkv?Static=true", nil, restrTok); c != 200 {
		t.Fatalf("visible stream = %d", c)
	}
	// Web detail hides real paths for non-admin.
	_, o = do(t, h, "GET", "/api/items/"+visID, nil, restrTok)
	item, _ := o["item"].(map[string]any)
	if p, _ := item["path"].(string); strings.Contains(p, "/") {
		t.Fatalf("web detail path leak: %q", p)
	}
	if files, _ := item["files"].([]any); len(files) > 0 {
		if p, _ := files[0].(map[string]any)["path"].(string); strings.Contains(p, "/") {
			t.Fatalf("web detail file path leak: %q", p)
		}
	}
	// Web libraries: hidden absent, paths stripped.
	_, o = do(t, h, "GET", "/api/libraries", nil, restrTok)
	for _, l := range o["libraries"].([]any) {
		lm := l.(map[string]any)
		if lm["name"] == "Hidden" {
			t.Fatal("web libraries leak Hidden")
		}
		if paths, _ := lm["paths"].([]any); len(paths) > 0 {
			t.Fatalf("web library paths leak: %v", paths)
		}
	}

	// Subtitle: token-present hidden -> 404; anonymous stays allowed;
	// visible with token -> 200. Need media source ids from admin.
	msidOf := func(itemID string) string {
		_, o := do(t, h, "GET", "/emby/Items/"+itemID+"/PlaybackInfo", nil, adminToken)
		srcs, _ := o["MediaSources"].([]any)
		return srcs[0].(map[string]any)["Id"].(string)
	}
	hidMS, visMS := msidOf(hidID), msidOf(visID)
	subPath := func(itemID, ms string) string {
		return "/emby/Videos/" + itemID + "/" + ms + "/Subtitles/1/Stream.srt"
	}
	if c, _ := do(t, h, "GET", subPath(hidID, hidMS), nil, restrTok); c != 404 {
		t.Fatalf("hidden subtitle with token = %d, want 404", c)
	}
	if c, _ := do(t, h, "GET", subPath(hidID, hidMS), nil, ""); c != 200 {
		t.Fatalf("anonymous subtitle = %d, want 200 (Nova alignment)", c)
	}
	if c, _ := do(t, h, "GET", subPath(visID, visMS), nil, restrTok); c != 200 {
		t.Fatalf("visible subtitle = %d", c)
	}

	// No-play user: detail ok, playback/stream 403.
	if c, _ := do(t, h, "GET", "/emby/Items/"+visID, nil, noplayTok); c != 200 {
		t.Fatalf("noplay detail = %d", c)
	}
	if c, _ := do(t, h, "GET", "/emby/Items/"+visID+"/PlaybackInfo", nil, noplayTok); c != 403 {
		t.Fatalf("noplay playbackinfo = %d, want 403", c)
	}
	if c, _ := do(t, h, "GET", "/emby/Videos/"+visID+"/stream.mkv?Static=true", nil, noplayTok); c != 403 {
		t.Fatalf("noplay stream = %d, want 403", c)
	}

	// Delete: restricted (deletion off) 403; enable deletion -> works
	// on visible, still 404 on hidden.
	if c, _ := do(t, h, "DELETE", "/emby/Items/"+visID, nil, restrTok); c != 403 {
		t.Fatalf("delete without permission = %d, want 403", c)
	}
	do(t, h, "PUT", "/api/admin/users/"+restrID, map[string]any{"enable_content_deletion": true}, adminToken)
	if c, _ := do(t, h, "DELETE", "/emby/Items/"+hidID, nil, restrTok); c != 404 {
		t.Fatalf("delete hidden with permission = %d, want 404", c)
	}

	// Concurrent limit on stream endpoint.
	do(t, h, "PUT", "/api/admin/users/"+restrID, map[string]any{"max_concurrent": 1}, adminToken)
	if c, _ := do(t, h, "GET", "/emby/Videos/"+visID+"/stream.mkv?Static=true&PlaySessionId=s1", nil, restrTok); c != 200 {
		t.Fatalf("stream s1 = %d", c)
	}
	if c, _ := do(t, h, "GET", "/emby/Videos/"+visID+"/stream.mkv?Static=true&PlaySessionId=s1", nil, restrTok); c != 200 {
		t.Fatalf("stream s1 range/seek = %d", c)
	}
	if c, _ := do(t, h, "GET", "/emby/Videos/"+visID+"/stream.mkv?Static=true&PlaySessionId=s2", nil, restrTok); c != 403 {
		t.Fatalf("stream s2 over limit = %d, want 403", c)
	}

	// Batch permissions: admins skipped by default.
	_, o = do(t, h, "POST", "/api/admin/users/batch", map[string]any{
		"ids": []int{1, b3atoi(restrID), b3atoi(noplayID)}, "action": "permissions",
		"enable_all_folders": false, "enabled_folder_ids": []int{visLibN},
		"enable_media_playback": true,
	}, adminToken)
	if o["affected"] != float64(2) {
		t.Fatalf("batch affected = %v, want 2 (admin skipped)", o["affected"])
	}
	_, o = do(t, h, "GET", "/emby/Users/Me", nil, adminToken)
	if pol, _ := o["Policy"].(map[string]any); pol["EnableAllFolders"] != true {
		t.Fatalf("admin policy changed by batch: %v", pol)
	}
	// Admin still sees everything.
	_, o = do(t, h, "GET", "/emby/Items/Counts", nil, adminToken)
	if o["MovieCount"] != float64(2) {
		t.Fatalf("admin counts = %v", o)
	}
}

func b3itoa(n int) string {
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

func b3atoi(s string) int {
	n := 0
	for _, c := range s {
		n = n*10 + int(c-'0')
	}
	return n
}

// TestBatch311ClientGaps covers Xiaoba B/A small alignments.
func TestBatch311ClientGaps(t *testing.T) {
	h, code := testHandler(t)
	_, out := do(t, h, "POST", "/api/setup", map[string]any{"code": code, "username": "admin", "password": "secret1", "database": "sqlite"}, "")
	adminToken, _ := out["token"].(string)
	media := t.TempDir()
	md := filepath.Join(media, "Alpha Beta (2020)")
	os.MkdirAll(md, 0o755)
	os.WriteFile(filepath.Join(md, "Alpha.Beta.2020.mkv"), []byte("v"), 0o644)
	os.WriteFile(filepath.Join(md, "movie.nfo"), []byte("<movie><title>Alpha Beta</title><year>2020</year><genre>Drama</genre><tmdbid>4242</tmdbid><actor><name>Gamma Actor</name></actor></movie>"), 0o644)
	os.WriteFile(filepath.Join(md, "poster.jpg"), []byte("img"), 0o644)
	do(t, h, "POST", "/api/libraries", map[string]any{"name": "All", "type": "movie", "mode": "normal", "paths": []string{media}}, adminToken)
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
	// Limit=0 count only.
	_, out = do(t, h, "GET", "/emby/Items?Limit=0", nil, adminToken)
	if len(itemsOf(t, out)) != 0 || out["TotalRecordCount"] != float64(1) {
		t.Fatalf("Limit=0 = %v", out)
	}
	// Search semantics: tmdb:, pure digits, multi-word AND, actor.
	for _, term := range []string{"tmdb:4242", "4242", "Alpha Beta", "Gamma", "Alpha Gamma"} {
		_, out = do(t, h, "GET", "/emby/Items?SearchTerm="+strings.ReplaceAll(term, " ", "%20"), nil, adminToken)
		if len(itemsOf(t, out)) != 1 {
			t.Fatalf("search %q = %v", term, out)
		}
	}
	_, out = do(t, h, "GET", "/emby/Items?SearchTerm=Alpha%20Nope", nil, adminToken)
	if len(itemsOf(t, out)) != 0 {
		t.Fatalf("multi-word AND must exclude: %v", out)
	}
	// Ids + DTO extras + EnableImageTypes/EnableUserData.
	_, out = do(t, h, "GET", "/emby/Items?SearchTerm=Alpha", nil, adminToken)
	id := itemsOf(t, out)[0]["Id"].(string)
	_, out = do(t, h, "GET", "/emby/Items?Ids="+id+"&EnableImageTypes=Backdrop&EnableUserData=false", nil, adminToken)
	items := itemsOf(t, out)
	if len(items) != 1 {
		t.Fatalf("Ids = %v", out)
	}
	dto := items[0]
	if _, ok := dto["UserData"]; ok {
		t.Fatal("EnableUserData=false must drop UserData")
	}
	if tags, _ := dto["ImageTags"].(map[string]any); tags["Primary"] != nil {
		t.Fatalf("EnableImageTypes must filter Primary: %v", tags)
	}
	if dto["PrimaryImageAspectRatio"] == nil || dto["MediaSourceCount"] == nil || dto["PlayAccess"] != "Full" {
		t.Fatalf("dto extras missing: %v", dto)
	}
	if gi, _ := dto["GenreItems"].([]any); len(gi) != 1 || gi[0].(map[string]any)["Id"] == nil {
		t.Fatalf("GenreItems = %v", dto["GenreItems"])
	}
	// SearchHints ItemId dual-write.
	_, out = do(t, h, "GET", "/emby/Search/Hints?SearchTerm=Alpha", nil, adminToken)
	hints, _ := out["SearchHints"].([]any)
	if len(hints) == 0 || hints[0].(map[string]any)["ItemId"] == nil {
		t.Fatalf("hints = %v", out)
	}
	// Persons/{Name}.
	if c, _ := do(t, h, "GET", "/emby/Persons/Gamma%20Actor", nil, adminToken); c != 200 {
		t.Fatalf("Persons/{Name} = %d", c)
	}
	// PlaybackInfo DefaultSubtitleStreamIndex=-1 + Etag.
	_, out = do(t, h, "GET", "/emby/Items/"+id+"/PlaybackInfo", nil, adminToken)
	src := out["MediaSources"].([]any)[0].(map[string]any)
	if src["DefaultSubtitleStreamIndex"] != float64(-1) || src["Etag"] == nil {
		t.Fatalf("mediasource = %v", src)
	}
	// Auth/Keys plaintext for newly created keys, admin only.
	c, out := do(t, h, "POST", "/emby/Auth/Keys?App=test", nil, adminToken)
	if c != 200 || out["AccessToken"] == "" || out["AccessToken"] == nil {
		t.Fatalf("create auth key = %d %v", c, out)
	}
	secret := out["AccessToken"].(string)
	_, out = do(t, h, "GET", "/emby/Auth/Keys", nil, adminToken)
	found := false
	for _, k := range itemsOf(t, out) {
		if k["AccessToken"] == secret {
			found = true
		}
	}
	if !found {
		t.Fatalf("Auth/Keys must return plaintext: %v", out)
	}
	// FavoriteItems GET list.
	do(t, h, "POST", "/emby/Users/1/FavoriteItems/"+id, nil, adminToken)
	_, out = do(t, h, "GET", "/emby/Users/1/FavoriteItems", nil, adminToken)
	if len(itemsOf(t, out)) != 1 {
		t.Fatalf("FavoriteItems list = %v", out)
	}
	// DisplayPreferences unknown id -> default, not 404.
	if c, _ := do(t, h, "GET", "/emby/DisplayPreferences/whatever?Client=Infuse", nil, adminToken); c != 200 {
		t.Fatalf("DisplayPreferences unknown = %d", c)
	}
}
