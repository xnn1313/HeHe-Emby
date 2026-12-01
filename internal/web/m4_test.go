package web

import (
	"net/http"
	"testing"
)

func TestM4AdminAPI(t *testing.T) {
	h, code := testHandler(t)
	status, body := do(t, h, http.MethodPost, "/api/setup", map[string]any{
		"code": code, "username": "admin", "password": "secret1", "database": "sqlite",
	}, "")
	if status != 200 {
		t.Fatalf("setup = %d %+v", status, body)
	}
	token := body["token"].(string)

	// Create + list users.
	status, body = do(t, h, http.MethodPost, "/api/admin/users", map[string]any{
		"name": "bob", "password": "secret2", "is_admin": false,
	}, token)
	if status != 201 {
		t.Fatalf("create user = %d %+v", status, body)
	}
	bobID := int64(body["user"].(map[string]any)["id"].(float64))
	status, body = do(t, h, http.MethodGet, "/api/admin/users", nil, token)
	if status != 200 || len(body["users"].([]any)) != 2 {
		t.Fatalf("list users = %d %+v", status, body)
	}
	// Batch disable.
	status, body = do(t, h, http.MethodPost, "/api/admin/users/batch", map[string]any{
		"ids": []int64{bobID}, "action": "disable",
	}, token)
	if status != 200 || body["affected"].(float64) != 1 {
		t.Fatalf("batch = %d %+v", status, body)
	}
	// Sessions list + revoke admin's own is allowed (then re-login not needed).
	status, body = do(t, h, http.MethodGet, "/api/admin/sessions", nil, token)
	if status != 200 || len(body["sessions"].([]any)) != 1 {
		t.Fatalf("sessions = %d %+v", status, body)
	}
	// Tasks: create + run + runs.
	status, body = do(t, h, http.MethodPost, "/api/admin/tasks", map[string]any{
		"name": "t1", "kind": "scan", "interval_minutes": 60, "enabled": true,
	}, token)
	if status != 201 {
		t.Fatalf("create task = %d %+v", status, body)
	}
	taskID := int64(body["task"].(map[string]any)["id"].(float64))
	status, _ = do(t, h, http.MethodPost, "/api/admin/tasks/"+itoa(taskID)+"/run", nil, token)
	if status != 202 {
		t.Fatalf("run task = %d", status)
	}
	// Backup create + list + stage restore.
	status, body = do(t, h, http.MethodPost, "/api/admin/backups", map[string]any{}, token)
	if status != 201 {
		t.Fatalf("create backup = %d %+v", status, body)
	}
	name := body["backup"].(map[string]any)["name"].(string)
	status, body = do(t, h, http.MethodGet, "/api/admin/backups", nil, token)
	if status != 200 || len(body["backups"].([]any)) != 1 {
		t.Fatalf("list backups = %d %+v", status, body)
	}
	status, body = do(t, h, http.MethodPost, "/api/admin/backups/"+name+"/restore", nil, token)
	if status != 200 || body["status"] != "staged" {
		t.Fatalf("stage restore = %d %+v", status, body)
	}
	// Diagnostics + logs.
	status, body = do(t, h, http.MethodGet, "/api/admin/diagnostics", nil, token)
	if status != 200 || body["database"] != "sqlite" {
		t.Fatalf("diagnostics = %d %+v", status, body)
	}
	status, _ = do(t, h, http.MethodGet, "/api/admin/logs?limit=5", nil, token)
	if status != 200 {
		t.Fatalf("logs = %d", status)
	}
	// General settings round trip.
	status, _ = do(t, h, http.MethodPost, "/api/admin/settings/general", map[string]any{
		"auto_scrape_enabled": false, "ratelimit_mode": "log",
	}, token)
	if status != 200 {
		t.Fatalf("general settings = %d", status)
	}
	status, body = do(t, h, http.MethodGet, "/api/admin/settings/general", nil, token)
	if body["auto_scrape_enabled"] != false || body["ratelimit_mode"] != "log" {
		t.Fatalf("general settings get = %+v", body)
	}
}

func itoa(v int64) string {
	if v == 0 {
		return "0"
	}
	s := ""
	for v > 0 {
		s = string(rune('0'+v%10)) + s
		v /= 10
	}
	return s
}
