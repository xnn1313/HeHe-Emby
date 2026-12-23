package web

import "testing"

// Batch 4c: admin scrape queue status endpoint + threshold/workers
// settings roundtrip and validation.
func TestBatch4cScrapeStatusAndSettings(t *testing.T) {
	h, code := testHandler(t)
	c, out := do(t, h, "POST", "/api/setup", map[string]any{"code": code, "username": "admin", "password": "secret1", "database": "sqlite"}, "")
	if c != 200 {
		t.Fatalf("setup = %d (%v)", c, out)
	}
	token, _ := out["token"].(string)

	if c, _ := do(t, h, "GET", "/api/admin/scrape/status", nil, ""); c != 401 {
		t.Fatalf("unauth status = %d, want 401", c)
	}
	c, out = do(t, h, "GET", "/api/admin/scrape/status", nil, token)
	if c != 200 {
		t.Fatalf("status = %d (%v)", c, out)
	}
	for _, k := range []string{"workers", "queued", "running", "done", "failed", "pending", "waiting_backoff", "needs_review", "episode_backfill", "matched"} {
		if _, ok := out[k]; !ok {
			t.Fatalf("status missing %q: %v", k, out)
		}
	}
	if out["workers"] != float64(4) {
		t.Fatalf("default workers = %v", out["workers"])
	}
	if c, _ := do(t, h, "GET", "/api/admin/scrape/status?library_id=abc", nil, token); c != 400 {
		t.Fatalf("bad library_id = %d, want 400", c)
	}

	c, out = do(t, h, "GET", "/api/admin/settings/scrape", nil, token)
	if c != 200 || out["scrape_match_threshold"] != 0.6 || out["scrape_workers"] != float64(4) {
		t.Fatalf("settings defaults = %d %v", c, out)
	}
	c, out = do(t, h, "POST", "/api/admin/settings/scrape", map[string]any{"scrape_match_threshold": 0.8, "scrape_workers": 2}, token)
	if c != 200 || out["scrape_match_threshold"] != 0.8 || out["scrape_workers"] != float64(2) {
		t.Fatalf("settings update = %d %v", c, out)
	}
	c, out = do(t, h, "GET", "/api/admin/scrape/status", nil, token)
	if c != 200 || out["workers"] != float64(2) {
		t.Fatalf("status workers after update = %d %v", c, out)
	}
	if c, _ := do(t, h, "POST", "/api/admin/settings/scrape", map[string]any{"scrape_match_threshold": 1.5}, token); c != 400 {
		t.Fatalf("threshold >1 = %d, want 400", c)
	}
	if c, _ := do(t, h, "POST", "/api/admin/settings/scrape", map[string]any{"scrape_workers": 0}, token); c != 400 {
		t.Fatalf("workers 0 = %d, want 400", c)
	}
}
