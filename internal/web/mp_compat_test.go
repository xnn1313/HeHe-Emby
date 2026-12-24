package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMoviePilotCompat covers the endpoints MoviePilot's Emby module
// calls at init: root /Users (no /emby prefix), /System/Info,
// Library/SelectableMediaFolders, Library/VirtualFolders/Query and
// Users/Query. MP authenticates with ?api_key= and expects an
// admin-scope key, like real Emby.
func TestMoviePilotCompat(t *testing.T) {
	h, code := testHandler(t)
	_, out := do(t, h, "POST", "/api/setup", map[string]any{"code": code, "username": "admin", "password": "secret1", "database": "sqlite"}, "")
	adminToken, _ := out["token"].(string)
	if adminToken == "" {
		t.Fatalf("setup = %v", out)
	}
	media := t.TempDir()
	os.MkdirAll(filepath.Join(media, "Alpha (2019)"), 0o755)
	os.WriteFile(filepath.Join(media, "Alpha (2019)", "Alpha.2019.mkv"), []byte("fake"), 0o644)
	if c, out := do(t, h, "POST", "/api/libraries", map[string]any{
		"name": "Movies", "type": "movie", "mode": "normal", "paths": []string{media},
	}, adminToken); c != 200 && c != 201 {
		t.Fatalf("create library = %d %v", c, out)
	}
	_, out = do(t, h, "POST", "/api/admin/api-keys", map[string]any{"name": "mp", "scope": "admin"}, adminToken)
	key, _ := out["api_key"].(string)
	if key == "" {
		t.Fatalf("create admin api key = %v", out)
	}

	// Root-alias routes MP calls without the /emby prefix.
	rec := doRaw(t, h, "GET", "/Users?api_key="+key, nil, nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"Name":"admin"`) {
		t.Fatalf("GET /Users = %d %s", rec.Code, rec.Body.String())
	}
	rec = doRaw(t, h, "GET", "/System/Info?api_key="+key, nil, nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"Id"`) {
		t.Fatalf("GET /System/Info = %d %s", rec.Code, rec.Body.String())
	}

	// SelectableMediaFolders: MediaFolderInfo with SubFolders paths.
	rec = doRaw(t, h, "GET", "/emby/Library/SelectableMediaFolders?api_key="+key, nil, nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"SubFolders"`) ||
		!strings.Contains(rec.Body.String(), media) {
		t.Fatalf("SelectableMediaFolders = %d %s", rec.Code, rec.Body.String())
	}

	// VirtualFolders/Query: QueryResult with PathInfos.
	rec = doRaw(t, h, "GET", "/emby/Library/VirtualFolders/Query?api_key="+key, nil, nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"PathInfos"`) ||
		!strings.Contains(rec.Body.String(), `"TotalRecordCount"`) {
		t.Fatalf("VirtualFolders/Query = %d %s", rec.Code, rec.Body.String())
	}

	// Users/Query: QueryResult with TotalRecordCount.
	rec = doRaw(t, h, "GET", "/emby/Users/Query?api_key="+key, nil, nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"TotalRecordCount":1`) {
		t.Fatalf("Users/Query = %d %s", rec.Code, rec.Body.String())
	}

	// Lowercase spellings route the same, root alias and /emby form.
	for _, p := range []string{
		"/system/info", "/emby/system/info",
		"/library/selectablemediafolders", "/emby/library/selectablemediafolders",
		"/library/virtualfolders/query",
		"/users/query", "/emby/users/query",
	} {
		rec = doRaw(t, h, "GET", p+"?api_key="+key, nil, nil)
		if rec.Code != 200 {
			t.Fatalf("GET %s = %d %s", p, rec.Code, rec.Body.String())
		}
	}

	// Readonly keys stay locked out of the admin surface.
	_, out = do(t, h, "POST", "/api/admin/api-keys", map[string]any{"name": "ro", "scope": "readonly"}, adminToken)
	roKey, _ := out["api_key"].(string)
	rec = doRaw(t, h, "GET", "/Users?api_key="+roKey, nil, nil)
	if rec.Code != 403 {
		t.Fatalf("readonly GET /Users = %d %s", rec.Code, rec.Body.String())
	}
}
