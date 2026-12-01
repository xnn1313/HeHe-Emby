package web

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestLibraryFlow exercises create-library -> scan -> browse -> image -> notify test.
func TestLibraryFlow(t *testing.T) {
	h, code := testHandler(t)

	_, out := do(t, h, "POST", "/api/setup", map[string]any{"code": code, "username": "admin", "password": "secret1", "database": "sqlite"}, "")
	token, _ := out["token"].(string)
	if token == "" {
		t.Fatal("no token from setup")
	}

	media := t.TempDir()
	movieDir := filepath.Join(media, "Test Film (2022)")
	os.MkdirAll(movieDir, 0o755)
	os.WriteFile(filepath.Join(movieDir, "Test.Film.2022.mkv"), []byte("fake"), 0o644)
	os.WriteFile(filepath.Join(movieDir, "movie.nfo"), []byte(`<movie><title>Test Film</title><year>2022</year><genre>Action</genre></movie>`), 0o644)

	c, out := do(t, h, "POST", "/api/libraries", map[string]any{
		"name": "Films", "type": "movie", "mode": "readonly", "paths": []string{media},
	}, token)
	if c != 200 {
		t.Fatalf("create library = %d (%v)", c, out)
	}
	libObj, _ := out["library"].(map[string]any)
	libID := int64(libObj["id"].(float64))

	// Bad path rejected.
	if c, _ := do(t, h, "POST", "/api/libraries", map[string]any{
		"name": "Bad", "type": "movie", "mode": "normal", "paths": []string{"/no/such/dir"},
	}, token); c != 400 {
		t.Fatalf("bad path library = %d, want 400", c)
	}

	// Trigger scan (async) and poll status.
	if c, _ := do(t, h, "POST", "/api/libraries/1/scan", nil, token); c != 202 {
		t.Fatalf("scan trigger = %d, want 202", c)
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		_, out = do(t, h, "GET", "/api/libraries/1/scan-status", nil, token)
		scan, _ := out["scan"].(map[string]any)
		if scan != nil && scan["status"] != "running" {
			if scan["status"] != "done" || scan["added"].(float64) != 1 {
				t.Fatalf("scan result = %v", scan)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("scan did not finish in time")
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Browse.
	c, out = do(t, h, "GET", "/api/libraries/1/items", nil, token)
	if c != 200 || out["total"].(float64) != 1 {
		t.Fatalf("items = %d %v", c, out)
	}
	items := out["items"].([]any)
	itemID := int64(items[0].(map[string]any)["id"].(float64))
	c, out = do(t, h, "GET", "/api/items/1", nil, token)
	if c != 200 {
		t.Fatalf("item detail = %d", c)
	}
	_ = itemID

	// Facets + search.
	if c, out = do(t, h, "GET", "/api/facets?library_id=1", nil, token); c != 200 || len(out["genres"].([]any)) != 1 {
		t.Fatalf("facets = %d %v", c, out)
	}
	if c, out = do(t, h, "GET", "/api/search?q=Test", nil, token); c != 200 || len(out["items"].([]any)) != 1 {
		t.Fatalf("search = %d %v", c, out)
	}

	// User data.
	played := true
	if c, _ := do(t, h, "POST", "/api/items/1/userdata", map[string]any{"played": played}, token); c != 200 {
		t.Fatalf("userdata = %d", c)
	}

	// Update library (rename + mode).
	if c, out = do(t, h, "PUT", "/api/libraries/1", map[string]any{
		"name": "Renamed", "type": "movie", "mode": "normal", "paths": []string{media},
	}, token); c != 200 || out["library"].(map[string]any)["name"] != "Renamed" {
		t.Fatalf("update library = %d %v", c, out)
	}

	// FS picker.
	if c, out = do(t, h, "GET", "/api/fs/directories?path="+media, nil, token); c != 200 || len(out["dirs"].([]any)) != 1 {
		t.Fatalf("fs dirs = %d %v", c, out)
	}

	// Path mapping test: map /mnt/115 -> media root, then notify matches library.
	if c, _ := do(t, h, "POST", "/api/admin/path-mappings", map[string]any{
		"path_mappings": []map[string]string{{"from": "/mnt/115", "to": media}},
	}, token); c != 200 {
		t.Fatalf("set mappings = %d", c)
	}
	c, out = do(t, h, "POST", "/api/admin/path-mappings/test", map[string]any{"path": "/mnt/115/Test Film (2022)"}, token)
	if c != 200 || out["matched"] != true || int64(out["library_id"].(float64)) != libID {
		t.Fatalf("mapping test = %d %v", c, out)
	}
	c, out = do(t, h, "POST", "/api/scan-notify", map[string]any{"paths": []string{"/mnt/115/Test Film (2022)"}}, token)
	if c != 200 || len(out["queued_libraries"].([]any)) != 1 {
		t.Fatalf("scan notify = %d %v", c, out)
	}
	// Emby-format notify also accepted.
	if c, _ := do(t, h, "POST", "/emby/Library/Media/Updated", map[string]any{
		"Updates": []map[string]string{{"Path": "/mnt/115/Test Film (2022)"}},
	}, token); c != 200 {
		t.Fatalf("emby notify = %d", c)
	}
}
