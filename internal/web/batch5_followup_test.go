package web

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Batch-5 follow-up (小八对照) end-to-end: AnyProviderIdEquals on
// Items+Persons, IncludeItemTypes=Person, Person bio DTO, item
// ProviderIds casing incl. Tvdb, SyncMediaInfo idempotent +
// embedded-only, subtitle endpoint kept 200/206 + deleted 404,
// person favorite, self-check repair dry-run vs repair, pending
// retry/cancel.
func TestBatch5Followup(t *testing.T) {
	h, code, libSvc := testHandlerWithLibrary(t)
	_, out := do(t, h, "POST", "/api/setup", map[string]any{"code": code, "username": "admin", "password": "secret1", "database": "sqlite"}, "")
	adminToken, _ := out["token"].(string)

	media := t.TempDir()
	movieDir := filepath.Join(media, "The Matrix (1999)")
	os.MkdirAll(movieDir, 0o755)
	os.WriteFile(filepath.Join(movieDir, "The.Matrix.1999.mkv"), []byte("fake"), 0o644)
	os.WriteFile(filepath.Join(movieDir, "The.Matrix.1999.chi.srt"),
		[]byte("1\n00:00:01,000 --> 00:00:02,000\nchi-sub\n"), 0o644)
	os.WriteFile(filepath.Join(movieDir, "movie.nfo"), []byte(`<movie><title>The Matrix</title><year>1999</year>`+
		`<uniqueid type="tmdb">603</uniqueid><uniqueid type="imdb">tt0133093</uniqueid>`+
		`<uniqueid type="tvdb">789</uniqueid><uniqueid type="anidb">42</uniqueid>`+
		`<actor><name>Keanu Reeves</name><role>Neo</role>`+
		`<uniqueid type="tmdb">6384</uniqueid><uniqueid type="imdb">nm0000206</uniqueid></actor>`+
		`<actor><name>Carrie-Anne Moss</name><role>Trinity</role>`+
		`<uniqueid type="tmdb">530</uniqueid><uniqueid type="imdb">nm0005251</uniqueid></actor></movie>`), 0o644)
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
	filmID := int64(out["items"].([]any)[0].(map[string]any)["id"].(float64))
	filmIDStr := strconv.FormatInt(filmID, 10)

	// Item DTO ProviderIds: Tmdb/Imdb/Tvdb casing, string values,
	// unknown provider preserved capitalized.
	_, out = do(t, h, "GET", "/emby/Items/"+filmIDStr, nil, adminToken)
	pids, _ := out["ProviderIds"].(map[string]any)
	if pids["Tmdb"] != "603" || pids["Imdb"] != "tt0133093" || pids["Tvdb"] != "789" || pids["Anidb"] != "42" {
		t.Fatalf("item ProviderIds = %v", pids)
	}
	people, _ := out["People"].([]any)
	if len(people) != 2 {
		t.Fatalf("people = %v", people)
	}
	keanuID := people[0].(map[string]any)["Id"].(string)
	// Second person: id does not collide with the item id space
	// (person/item numeric id collision is a known deferral).
	mossID := people[1].(map[string]any)["Id"].(string)

	// AnyProviderIdEquals on Items (own ids, multi OR, case-insens).
	for _, q := range []string{"tmdb.603", "imdb.tt0133093", "tvdb.789", "TMDB.1,Anidb.42"} {
		_, out = do(t, h, "GET", "/emby/Items?AnyProviderIdEquals="+url.QueryEscape(q), nil, adminToken)
		items := itemsOf(t, out)
		if len(items) != 1 || items[0]["Id"] != filmIDStr {
			t.Fatalf("Items AnyProviderIdEquals=%s -> %v", q, out)
		}
	}
	// AnyProviderIdEquals + IncludeItemTypes=Person on Items.
	for _, q := range []string{"imdb.nm0000206", "tmdb.6384", "tmdb.1,imdb.NM0000206"} {
		_, out = do(t, h, "GET", "/emby/Items?IncludeItemTypes=Person&AnyProviderIdEquals="+
			url.QueryEscape(q), nil, adminToken)
		items := itemsOf(t, out)
		if len(items) != 1 || items[0]["Id"] != keanuID || items[0]["Type"] != "Person" {
			t.Fatalf("Items Person AnyProviderIdEquals=%s -> %v", q, out)
		}
		if pids, _ := items[0]["ProviderIds"].(map[string]any); pids["Imdb"] != "nm0000206" {
			t.Fatalf("person ProviderIds = %v", items[0]["ProviderIds"])
		}
	}
	// Persons endpoint, same parameter.
	_, out = do(t, h, "GET", "/emby/Persons?AnyProviderIdEquals=imdb.nm0000206,tmdb.1", nil, adminToken)
	if items := itemsOf(t, out); len(items) != 1 || items[0]["Id"] != keanuID {
		t.Fatalf("Persons AnyProviderIdEquals -> %v", out)
	}
	// PersonIds (internal) finds the works; People.Id matches.
	_, out = do(t, h, "GET", "/emby/Items?PersonIds="+keanuID, nil, adminToken)
	if items := itemsOf(t, out); len(items) != 1 || items[0]["Id"] != filmIDStr {
		t.Fatalf("Items PersonIds -> %v", out)
	}
	// Search hints include Person; restricted types exclude it.
	_, out = do(t, h, "GET", "/emby/Search/Hints?SearchTerm=Keanu", nil, adminToken)
	foundPerson := false
	for _, hint := range out["SearchHints"].([]any) {
		if hint.(map[string]any)["Type"] == "Person" {
			foundPerson = true
		}
	}
	if !foundPerson {
		t.Fatalf("search hints lack Person: %v", out)
	}
	_, out = do(t, h, "GET", "/emby/Search/Hints?SearchTerm=Keanu&IncludeItemTypes=Movie", nil, adminToken)
	for _, hint := range out["SearchHints"].([]any) {
		if hint.(map[string]any)["Type"] == "Person" {
			t.Fatalf("movie-only hints include Person: %v", out)
		}
	}

	// Person bio DTO fields.
	keanuNum, _ := strconv.ParseInt(keanuID, 10, 64)
	keanuNum, _ = rawPersonID(keanuNum)
	if err := libSvc.SetPersonBio(keanuNum, "1964-09-02", "", "Beirut, Lebanon"); err != nil {
		t.Fatal(err)
	}
	_, out = do(t, h, "GET", "/emby/Persons/"+keanuID, nil, adminToken)
	if out["PremiereDate"] != "1964-09-02T00:00:00.0000000Z" {
		t.Fatalf("person PremiereDate = %v", out["PremiereDate"])
	}
	if locs, _ := out["ProductionLocations"].([]any); len(locs) != 1 || locs[0] != "Beirut, Lebanon" {
		t.Fatalf("person ProductionLocations = %v", out["ProductionLocations"])
	}

	// Person favorite via FavoriteItems, visible in DTO + filter.
	_, out = do(t, h, "GET", "/emby/Users/Me", nil, adminToken)
	adminID, _ := out["Id"].(string)
	if adminID == "" {
		adminID = "1"
	}
	if c, _ := do(t, h, "POST", "/emby/Users/"+adminID+"/FavoriteItems/"+mossID, nil, adminToken); c != 204 {
		t.Fatalf("favorite person = %d", c)
	}
	_, out = do(t, h, "GET", "/emby/Persons/"+mossID, nil, adminToken)
	if ud, _ := out["UserData"].(map[string]any); ud["IsFavorite"] != true {
		t.Fatalf("person UserData = %v", out["UserData"])
	}
	_, out = do(t, h, "GET", "/emby/Items?IncludeItemTypes=Person&Filters=IsFavorite", nil, adminToken)
	if items := itemsOf(t, out); len(items) != 1 || items[0]["Id"] != mossID {
		t.Fatalf("favorite persons -> %v", out)
	}

	// SyncMediaInfo: contaminated payload stored embedded-only;
	// re-applying is idempotent (no track growth).
	payload := `{"streams":[
		{"index":0,"codec_name":"hevc","codec_type":"video","disposition":{"default":1}},
		{"index":1,"codec_name":"aac","codec_type":"audio","disposition":{"default":1},"tags":{"language":"eng"}},
		{"index":2,"codec_name":"subrip","codec_type":"subtitle","disposition":{"default":1},"tags":{"language":"chi"}},
		{"index":3,"codec_name":"subrip","codec_type":"subtitle","filename":"The.Matrix.1999.chi.srt","tags":{"language":"chi"}}
	],"format":{"duration":"3600","bit_rate":"8000000"}}`
	for i := 0; i < 2; i++ {
		rec := doRaw(t, h, "POST", "/emby/Items/"+filmIDStr+"/SyncMediaInfo",
			json.RawMessage(payload), map[string]string{"X-Emby-Token": adminToken, "Content-Type": "application/json"})
		if rec.Code != 200 {
			t.Fatalf("SyncMediaInfo #%d = %d %s", i, rec.Code, rec.Body)
		}
	}
	rec := doRaw(t, h, "POST", "/emby/Items/"+filmIDStr+"/PlaybackInfo",
		map[string]any{}, map[string]string{"X-Emby-Token": adminToken})
	src := jsonOf(t, rec)["MediaSources"].([]any)[0].(map[string]any)
	var subs []map[string]any
	for _, s := range src["MediaStreams"].([]any) {
		if m := s.(map[string]any); m["Type"] == "Subtitle" {
			subs = append(subs, m)
		}
	}
	// Embedded chi (2) + external chi.srt (3): both, exactly once each
	// after two SyncMediaInfo applies. Default stays embedded 2.
	if len(subs) != 2 || subs[0]["Index"].(float64) != 2 || subs[0]["IsExternal"] != false ||
		subs[1]["Index"].(float64) != 3 || subs[1]["IsExternal"] != true ||
		subs[1]["DeliveryMethod"] != "External" {
		t.Fatalf("subs after SyncMediaInfo x2 = %v", subs)
	}
	if src["DefaultSubtitleStreamIndex"].(float64) != 2 {
		t.Fatalf("DefaultSubtitleStreamIndex = %v, want 2", src["DefaultSubtitleStreamIndex"])
	}
	msid := src["Id"].(string)
	delivery, _ := subs[1]["DeliveryUrl"].(string)
	if !strings.Contains(delivery, "/Subtitles/3/0/Stream.srt") {
		t.Fatalf("DeliveryUrl = %q", delivery)
	}
	// VidHub DeliveryUrl + Infuse empty-format Stream. both 200;
	// Range request 206.
	for _, path := range []string{
		"/emby" + delivery,
		"/emby/Videos/" + filmIDStr + "/" + msid + "/Subtitles/3/0/Stream.?api_key=" + adminToken,
		"/emby/Videos/" + filmIDStr + "/" + msid + "/Subtitles/3/Stream?api_key=" + adminToken,
	} {
		rec = doRaw(t, h, "GET", path, nil, nil)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), "chi-sub") {
			t.Fatalf("subtitle %s = %d %q", path, rec.Code, rec.Body.String())
		}
	}
	rec = doRaw(t, h, "GET", "/emby/Videos/"+filmIDStr+"/"+msid+"/Subtitles/3/0/Stream.srt?api_key="+adminToken,
		nil, map[string]string{"Range": "bytes=0-3"})
	if rec.Code != 206 {
		t.Fatalf("subtitle range = %d, want 206", rec.Code)
	}
	// Deleted sidecar: old index is an explicit 404, never remapped.
	os.Remove(filepath.Join(movieDir, "The.Matrix.1999.chi.srt"))
	rec = doRaw(t, h, "GET", "/emby/Videos/"+filmIDStr+"/"+msid+"/Subtitles/3/0/Stream.srt?api_key="+adminToken, nil, nil)
	if rec.Code != 404 {
		t.Fatalf("deleted subtitle index = %d, want 404", rec.Code)
	}

	// Self-check repair: seed legacy contamination directly, dry-run
	// counts only, repair rewrites, second repair no-op.
	detail, err := libSvc.GetItem(filmID, 0)
	if err != nil || len(detail.Files) == 0 {
		t.Fatal(err)
	}
	if _, err := libSvc.DB().Exec(`UPDATE item_files SET mediainfo_json=? WHERE id=?`,
		payload, detail.Files[0].ID); err != nil {
		// DB() may not be exported; fall back to SetFileMediainfo path
		// is sanitized, so contamination cannot be seeded that way.
		t.Skipf("cannot seed contamination: %v", err)
	}
	c, out := do(t, h, "POST", "/api/admin/self-check/repair-mediainfo",
		map[string]any{"dry_run": true}, adminToken)
	if c != 200 || out["files"].(float64) != 1 || out["external_entries"].(float64) != 1 {
		t.Fatalf("repair dry-run = %d %v", c, out)
	}
	_, out = do(t, h, "GET", "/api/admin/self-check", nil, adminToken)
	if out["mediainfo_inconsistency"].(map[string]any)["files"].(float64) != 1 {
		t.Fatalf("dry-run changed data: %v", out["mediainfo_inconsistency"])
	}
	c, out = do(t, h, "POST", "/api/admin/self-check/repair-mediainfo",
		map[string]any{"dry_run": false}, adminToken)
	if c != 200 || out["files"].(float64) != 1 {
		t.Fatalf("repair = %d %v", c, out)
	}
	c, out = do(t, h, "POST", "/api/admin/self-check/repair-mediainfo",
		map[string]any{"dry_run": false}, adminToken)
	if c != 200 || out["files"].(float64) != 0 {
		t.Fatalf("second repair = %d %v, want no-op", c, out)
	}

	// Pending retry/cancel endpoints.
	if err := libSvc.RecordScrapeMiss(filmID, "603", "The Matrix", 0.55, time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	// RecordScrapeMiss needs scraped_at=0 to list as pending.
	if _, err := libSvc.DB().Exec(`UPDATE items SET scraped_at=0 WHERE id=?`, filmID); err != nil {
		t.Fatal(err)
	}
	if c, _ := do(t, h, "POST", "/api/admin/pending-identification/"+filmIDStr+"/retry", nil, adminToken); c != 200 {
		t.Fatalf("pending retry = %d", c)
	}
	_, out = do(t, h, "GET", "/api/admin/pending-identification", nil, adminToken)
	if out["total"].(float64) != 1 {
		t.Fatalf("pending after retry = %v", out)
	}
	if c, _ := do(t, h, "POST", "/api/admin/pending-identification/"+filmIDStr+"/cancel", nil, adminToken); c != 200 {
		t.Fatalf("pending cancel = %d", c)
	}
	_, out = do(t, h, "GET", "/api/admin/pending-identification", nil, adminToken)
	if out["total"].(float64) != 0 {
		t.Fatalf("pending after cancel = %v", out)
	}
}
