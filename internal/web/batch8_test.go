package web

import (
	"fmt"
	"testing"
	"time"
)

// Batch 8 acceptance: overview schema/presets, style CRUD + default,
// override/reset, preview, batch via task registry, render settings,
// unauth 401.
func TestBatch8Cover(t *testing.T) {
	h, code, _ := testHandlerWithLibrary(t)
	_, out := do(t, h, "POST", "/api/setup", map[string]any{"code": code, "username": "admin", "password": "secret1", "database": "sqlite"}, "")
	token, _ := out["token"].(string)
	if token == "" {
		t.Fatal("no token")
	}
	if c, _ := do(t, h, "GET", "/api/admin/cover", nil, ""); c != 401 {
		t.Fatalf("unauth cover = %d", c)
	}
	c, o := do(t, h, "GET", "/api/admin/cover", nil, token)
	if c != 200 || len(o["schema"].([]any)) != 34 {
		t.Fatalf("overview = %d schema=%v", c, o["schema"])
	}
	if len(o["styles"].([]any)) < 63 {
		t.Fatalf("presets missing: %d styles", len(o["styles"].([]any)))
	}
	// create library (no posters: preview/apply will fail cleanly, batch reports failed)
	c, o = do(t, h, "POST", "/api/libraries", map[string]any{"name": "Movies", "type": "movie", "mode": "normal", "paths": []string{t.TempDir()}}, token)
	if c != 200 && c != 201 {
		t.Fatalf("create library = %d %v", c, o)
	}
	_, libs := do(t, h, "GET", "/api/libraries", nil, token)
	libID := int64(libs["libraries"].([]any)[0].(map[string]any)["id"].(float64))
	// style + default + override + reset
	c, o = do(t, h, "POST", "/api/admin/cover/styles", map[string]any{"name": "mine", "params": map[string]any{"layout": "grid3", "textColor": "#ff0000"}}, token)
	if c != 200 {
		t.Fatalf("create style = %d %v", c, o)
	}
	styleID := int64(o["id"].(float64))
	if c, o := do(t, h, "PUT", "/api/admin/cover/default", map[string]any{"style_id": styleID}, token); c != 200 {
		t.Fatalf("set default = %d %v", c, o)
	}
	c, o = do(t, h, "PUT", fmt.Sprintf("/api/admin/cover/libraries/%d/override", libID),
		map[string]any{"style_id": 0, "params": map[string]any{"layout": "golden"}}, token)
	if c != 200 || o["effective"].(map[string]any)["layout"] != "golden" {
		t.Fatalf("override = %d %v", c, o)
	}
	c, o = do(t, h, "DELETE", fmt.Sprintf("/api/admin/cover/libraries/%d/override", libID), nil, token)
	if c != 200 || o["source"] != "global" || o["effective"].(map[string]any)["layout"] != "grid3" {
		t.Fatalf("reset = %d %v", c, o)
	}
	// invalid params rejected naming field
	if c, o := do(t, h, "POST", "/api/admin/cover/styles", map[string]any{"name": "bad", "params": map[string]any{"width": 99999}}, token); c != 400 {
		t.Fatalf("invalid style = %d %v", c, o)
	}
	// render settings round-trip
	c, o = do(t, h, "PUT", "/api/admin/cover/render", map[string]any{"concurrency": 4, "font_proxy": "", "font_mirror": "", "webp_enabled": false, "golden_enabled": true}, token)
	if c != 200 || o["concurrency"].(float64) != 4 || o["webp_enabled"] != false {
		t.Fatalf("render = %d %v", c, o)
	}
	// batch via task registry: run completes (failed per-library, no posters)
	c, o = do(t, h, "POST", "/api/admin/cover/batch", map[string]any{"library_ids": []int64{libID}, "force": false}, token)
	if c != 202 {
		t.Fatalf("batch = %d %v", c, o)
	}
	taskID := int64(o["task_id"].(float64))
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, runs := do(t, h, "GET", fmt.Sprintf("/api/admin/tasks/runs?task_id=%d", taskID), nil, token)
		list, _ := runs["runs"].([]any)
		if len(list) > 0 {
			st := list[0].(map[string]any)["status"]
			if st == "done" || st == "failed" || st == "cancelled" {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("batch run did not finish: %v", runs)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
