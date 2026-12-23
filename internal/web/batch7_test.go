package web

// Batch 7 acceptance: selective backup manifest/verify, pending
// cancel, users-only restore import not touching libraries, log
// search/levels, apikey delete-immediate-401, ratelimit record vs
// reject + stats + unlock, system settings round-trip.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hehe-emby/internal/backup"
	"hehe-emby/internal/ratelimit"
)

func TestBatch7Ops(t *testing.T) {
	h, code, _ := testHandlerWithLibrary(t)
	_, out := do(t, h, "POST", "/api/setup", map[string]any{"code": code, "username": "admin", "password": "secret1", "database": "sqlite"}, "")
	token, _ := out["token"].(string)
	if token == "" {
		t.Fatal("no token")
	}
	// categories list = 10
	c, o := do(t, h, "GET", "/api/admin/backups/categories", nil, token)
	if c != 200 || len(o["categories"].([]any)) != 10 {
		t.Fatalf("categories = %d %v", c, o)
	}
	// create a library so libraries table has a row
	if c, o := do(t, h, "POST", "/api/libraries", map[string]any{"name": "Movies", "type": "movie", "mode": "normal", "paths": []string{t.TempDir()}}, token); c != 200 && c != 201 {
		t.Fatalf("create library = %d %v", c, o)
	}
	// selective backup users+libraries
	c, o = do(t, h, "POST", "/api/admin/backups", map[string]any{"categories": []string{"users", "libraries"}}, token)
	if c != 201 {
		t.Fatalf("create backup = %d %v", c, o)
	}
	name := o["backup"].(map[string]any)["name"].(string)
	c, o = do(t, h, "GET", "/api/admin/backups/"+name+"/detail", nil, token)
	if c != 200 || o["valid"] != true {
		t.Fatalf("detail = %d %v", c, o)
	}
	man := o["manifest"].(map[string]any)
	if man["version"].(float64) != 2 || man["trigger"] != "manual" || man["checksum"] == "" {
		t.Fatalf("manifest v2 wrong: %v", man)
	}
	if rc, ok := man["row_counts"].(map[string]any); !ok || rc["users"].(float64) < 1 {
		t.Fatalf("row counts: %v", man["row_counts"])
	}
	// stage users-only restore, pending visible, cancel clears
	c, o = do(t, h, "POST", "/api/admin/backups/"+name+"/restore", map[string]any{"categories": []string{"users"}}, token)
	if c != 200 || o["pending"] == nil {
		t.Fatalf("stage = %d %v", c, o)
	}
	_, o = do(t, h, "GET", "/api/admin/backups/pending", nil, token)
	if o["pending"] == nil {
		t.Fatal("pending not visible")
	}
	if c, _ := do(t, h, "DELETE", "/api/admin/backups/pending", nil, token); c != 200 {
		t.Fatalf("cancel pending = %d", c)
	}
	_, o = do(t, h, "GET", "/api/admin/backups/pending", nil, token)
	if o["pending"] != nil {
		t.Fatal("pending not cancelled")
	}
	// log levels + search
	if c, o := do(t, h, "PUT", "/api/admin/logs/levels", map[string]any{"global": "info", "modules": map[string]any{"web": "debug"}, "buffer_size": 500}, token); c != 200 {
		t.Fatalf("log levels = %d %v", c, o)
	}
	c, o = do(t, h, "GET", "/api/admin/logs?q=backup&limit=10", nil, token)
	if c != 200 {
		t.Fatalf("log search = %d %v", c, o)
	}
	if _, ok := o["next_cursor"]; !ok {
		t.Fatal("log search missing cursor")
	}
	// apikey: create, use, delete, immediate 401
	c, o = do(t, h, "POST", "/api/admin/api-keys", map[string]any{"name": "k1", "scope": "readonly"}, token)
	if c != 200 {
		t.Fatalf("create key = %d %v", c, o)
	}
	secret := o["api_key"].(string)
	keyID := int64(o["key"].(map[string]any)["id"].(float64))
	if c, _ := do(t, h, "GET", "/api/libraries", nil, secret); c != 200 {
		t.Fatalf("key use = %d", c)
	}
	_, o = do(t, h, "GET", "/api/admin/api-keys", nil, token)
	keys := o["api_keys"].([]any)
	if len(keys) != 1 || keys[0].(map[string]any)["creator"] != "admin" {
		t.Fatalf("key list creator: %v", keys)
	}
	if strings.Contains(keys[0].(map[string]any)["prefix"].(string), secret) {
		t.Fatal("prefix leaks secret")
	}
	if c, _ := do(t, h, "DELETE", "/api/admin/api-keys/"+itoa(keyID), nil, token); c != 200 {
		t.Fatalf("delete key = %d", c)
	}
	if c, _ := do(t, h, "GET", "/api/libraries", nil, secret); c != 401 {
		t.Fatalf("deleted key still works = %d", c)
	}
	// ratelimit: login category tiny limit record mode -> no 429, recorded
	cfg := ratelimit.DefaultConfig()
	cfg.ExemptAdmin = false
	cc := cfg.Categories["login"]
	cc.RatePerMin, cc.Burst, cc.Mode = 1, 1, "record"
	cfg.Categories["login"] = cc
	if c, o := do(t, h, "PUT", "/api/admin/ratelimit", cfg, token); c != 200 {
		t.Fatalf("put ratelimit = %d %v", c, o)
	}
	for i := 0; i < 3; i++ {
		c = doSameIP(t, h, "/api/login")
		if c == 429 {
			t.Fatal("record mode must not 429")
		}
	}
	_, o = do(t, h, "GET", "/api/admin/ratelimit/status", nil, token)
	stats := o["stats"].(map[string]any)["login"].(map[string]any)
	if stats["recorded"].(float64) < 1 {
		t.Fatalf("recorded stats: %v", stats)
	}
	// reject mode -> 429 + ratelimit.blocked activity
	cc.Mode = "reject"
	cfg.Categories["login"] = cc
	do(t, h, "PUT", "/api/admin/ratelimit", cfg, token)
	do(t, h, "POST", "/api/admin/ratelimit/unlock", map[string]any{"key": ""}, token)
	got429 := false
	for i := 0; i < 4; i++ {
		c = doSameIP(t, h, "/api/login")
		if c == 429 {
			got429 = true
		}
	}
	if !got429 {
		t.Fatal("reject mode never 429")
	}
	for i := 0; i < 50; i++ {
		_, o = do(t, h, "GET", "/api/admin/activity?type=ratelimit.blocked", nil, token)
		if len(o["events"].([]any)) >= 1 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if len(o["events"].([]any)) < 1 {
		t.Fatalf("no ratelimit.blocked event: %v", o)
	}
	// unlock clears
	_, o = do(t, h, "POST", "/api/admin/ratelimit/unlock", map[string]any{"key": ""}, token)
	if o["cleared"].(float64) < 1 {
		t.Fatalf("unlock cleared nothing: %v", o)
	}
	// restore default config for other tests
	ratelimit.SetConfig(ratelimit.DefaultConfig())
	// system round-trip
	c, o = do(t, h, "PUT", "/api/admin/system", map[string]any{
		"trusted_proxies": []string{"127.0.0.0/8"}, "session_ttl_days": 7,
		"session_max_per_user": 3, "upload_burst_mb": 5, "upload_concurrent": 2,
	}, token)
	if c != 200 || o["session_ttl_days"].(float64) != 7 || o["session_max_per_user"].(float64) != 3 {
		t.Fatalf("system put = %d %v", c, o)
	}
	if c, _ := do(t, h, "PUT", "/api/admin/system", map[string]any{"trusted_proxies": []string{"bogus!!"}}, token); c != 400 {
		t.Fatalf("bad trusted proxy accepted = %d", c)
	}
	_ = backup.AllCategoryKeys
}

// doSameIP posts a bad login from a fixed IP (rate-limit buckets).
func doSameIP(t *testing.T, h http.Handler, path string) int {
	t.Helper()
	var buf bytes.Buffer
	json.NewEncoder(&buf).Encode(map[string]any{"username": "admin", "password": "wrong"})
	req := httptest.NewRequest("POST", path, &buf)
	req.RemoteAddr = "203.0.113.9:1234"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}
