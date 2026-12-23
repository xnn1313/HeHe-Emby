package web

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Batch-5 console + notification + task endpoints over HTTP.

func batch5Setup(t *testing.T) (http.Handler, string) {
	t.Helper()
	h, code := testHandler(t)
	c, out := do(t, h, "POST", "/api/setup", map[string]any{
		"code": code, "username": "admin", "password": "secret1", "database": "sqlite"}, "")
	if c != 200 {
		t.Fatalf("setup = %d %v", c, out)
	}
	return h, out["token"].(string)
}

func TestBatch5ConsoleEndpoints(t *testing.T) {
	h, token := batch5Setup(t)

	// Event catalog: full registry (32 enumerated types) + switches.
	c, out := do(t, h, "GET", "/api/admin/event-types", nil, token)
	if c != 200 {
		t.Fatalf("event-types = %d", c)
	}
	if n := len(out["event_types"].([]any)); n != 32 {
		t.Fatalf("event_types = %d, want 32", n)
	}
	if out["switches"].(map[string]any)["webhook"] == nil {
		t.Fatalf("switches missing webhook channel: %v", out)
	}

	// Switch toggle round-trip + unregistered event rejected.
	c, _ = do(t, h, "PUT", "/api/admin/settings/notify/switches",
		map[string]any{"channel": "webhook", "event": "playback.start", "enabled": false}, token)
	if c != 200 {
		t.Fatalf("set switch = %d", c)
	}
	c, out = do(t, h, "GET", "/api/admin/event-types", nil, token)
	wh := out["switches"].(map[string]any)["webhook"].(map[string]any)
	if wh["playback.start"] != false {
		t.Fatalf("playback.start switch = %v, want false", wh["playback.start"])
	}
	c, _ = do(t, h, "PUT", "/api/admin/settings/notify/switches",
		map[string]any{"channel": "webhook", "event": "nope.nope", "enabled": true}, token)
	if c != 400 {
		t.Fatalf("unregistered switch = %d, want 400", c)
	}

	// Webhook CRUD + test send against a local receiver (4xx: no
	// retry, fail_count recorded).
	hits := 0
	recv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer recv.Close()
	c, out = do(t, h, "POST", "/api/admin/webhooks", map[string]any{
		"name": "t", "url": recv.URL, "format": "json", "enabled": true,
		"events": []string{"system.test"}}, token)
	if c != 201 {
		t.Fatalf("create webhook = %d %v", c, out)
	}
	whID := int64(out["webhook"].(map[string]any)["id"].(float64))
	c, _ = do(t, h, "POST", fmt.Sprintf("/api/admin/webhooks/%d/test", whID), nil, token)
	if c != 502 {
		t.Fatalf("webhook test 4xx = %d, want 502", c)
	}
	if hits != 1 {
		t.Fatalf("4xx hits = %d, want 1 (no retry)", hits)
	}
	c, out = do(t, h, "GET", "/api/admin/webhooks", nil, token)
	hooks := out["webhooks"].([]any)
	if len(hooks) != 1 || hooks[0].(map[string]any)["fail_count"] != float64(1) {
		t.Fatalf("webhooks after failed test = %v", hooks)
	}
	c, _ = do(t, h, "DELETE", fmt.Sprintf("/api/admin/webhooks/%d", whID), nil, token)
	if c != 204 {
		t.Fatalf("delete webhook = %d", c)
	}

	// Telegram test without config: honest error, nothing auto-sent.
	c, _ = do(t, h, "POST", "/api/admin/settings/notify/telegram/test", nil, token)
	if c != 502 {
		t.Fatalf("telegram test unconfigured = %d, want 502", c)
	}

	// Metrics + now-playing shapes.
	c, out = do(t, h, "GET", "/api/admin/metrics?hours=24", nil, token)
	if c != 200 || out["samples"] == nil {
		t.Fatalf("metrics = %d %v", c, out)
	}
	c, out = do(t, h, "GET", "/api/admin/now-playing", nil, token)
	if c != 200 || out["playing"] == nil {
		t.Fatalf("now-playing = %d %v", c, out)
	}

	// Activity cursor pagination + severity filter. A failed login
	// records auth.login_failed (warn) asynchronously; poll for it.
	do(t, h, "POST", "/api/login", map[string]any{"username": "admin", "password": "wrong"}, "")
	deadline := time.Now().Add(3 * time.Second)
	for {
		c, out = do(t, h, "GET", "/api/admin/activity?cursor=0&limit=5&severity=warn", nil, token)
		if c == 200 && len(out["events"].([]any)) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("activity warn events never appeared: %d %v", c, out)
		}
		time.Sleep(50 * time.Millisecond)
	}
	ev := out["events"].([]any)[0].(map[string]any)
	if ev["type"] != "auth.login_failed" || ev["severity"] != "warn" {
		t.Fatalf("activity event = %v", ev)
	}
	if _, ok := out["next_cursor"]; !ok {
		t.Fatalf("next_cursor missing: %v", out)
	}

	// Login failures carry client/device/reason fields.
	c, out = do(t, h, "GET", "/api/admin/login-failures?limit=5", nil, token)
	if c != 200 || len(out["failures"].([]any)) == 0 {
		t.Fatalf("login-failures = %d %v", c, out)
	}
	f := out["failures"].([]any)[0].(map[string]any)
	if f["reason"] != "bad_password" {
		t.Fatalf("failure reason = %v, want bad_password", f)
	}
	if _, ok := f["client"]; !ok {
		t.Fatalf("failure client missing: %v", f)
	}

	// Unauthenticated admin endpoints stay closed.
	for _, p := range []string{"/api/admin/event-types", "/api/admin/webhooks",
		"/api/admin/metrics", "/api/admin/update-check", "/api/admin/now-playing"} {
		if c, _ := do(t, h, "GET", p, nil, ""); c != 401 {
			t.Fatalf("unauth %s = %d, want 401", p, c)
		}
	}
}

func TestBatch5BuiltinTaskAndTriggers(t *testing.T) {
	h, token := batch5Setup(t)

	// Daily trigger task: next_run persisted in the future.
	c, out := do(t, h, "POST", "/api/admin/tasks", map[string]any{
		"name": "nightly scan", "kind": "scan", "enabled": true,
		"triggers": []map[string]any{{"kind": "daily", "time_of_day": "03:30"}},
		"options":  map[string]any{}}, token)
	if c != 201 {
		t.Fatalf("create daily task = %d %v", c, out)
	}
	task := out["task"].(map[string]any)
	if task["next_run_at"].(float64) <= float64(time.Now().Unix()) {
		t.Fatalf("next_run_at = %v, want future", task["next_run_at"])
	}
	taskID := int64(task["id"].(float64))

	// Invalid options rejected naming the problem.
	c, _ = do(t, h, "POST", "/api/admin/tasks", map[string]any{
		"name": "bad", "kind": "backup", "enabled": true,
		"options": map[string]any{"bogus": 1}}, token)
	if c != 400 {
		t.Fatalf("bad options = %d, want 400", c)
	}

	// User task deletable; builtin (seeded) task delete -> 409.
	c, _ = do(t, h, "DELETE", fmt.Sprintf("/api/admin/tasks/%d", taskID), nil, token)
	if c != 204 {
		t.Fatalf("delete user task = %d", c)
	}
	c, out = do(t, h, "GET", "/api/admin/tasks", nil, token)
	if c != 200 {
		t.Fatalf("list tasks = %d", c)
	}
	for _, x := range out["tasks"].([]any) {
		tk := x.(map[string]any)
		if tk["origin"] == "builtin" {
			id := int64(tk["id"].(float64))
			if c, _ := do(t, h, "DELETE", fmt.Sprintf("/api/admin/tasks/%d", id), nil, token); c != 409 {
				t.Fatalf("delete builtin = %d, want 409", c)
			}
			return
		}
	}
	t.Skip("no builtin task seeded in test handler")
}

func TestVersionNewer(t *testing.T) {
	if !versionNewer("0.20.0", "0.19.0") || versionNewer("0.19.0", "0.19.0") ||
		versionNewer("0.18.9", "0.19.0") || !versionNewer("v1.0.0", "0.19.0") {
		t.Fatal("versionNewer wrong")
	}
}
