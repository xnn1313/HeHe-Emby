package web

import "testing"

func TestBatch3ScrapeAdminAPI(t *testing.T) {
	h, code, lib := testHandlerWithLibrary(t)
	_, out := do(t, h, "POST", "/api/setup", map[string]any{"code": code, "username": "admin", "password": "secret1", "database": "sqlite"}, "")
	token, _ := out["token"].(string)
	if token == "" {
		t.Fatalf("setup returned no token: %v", out)
	}

	// Unauthenticated status is 401.
	if c, _ := do(t, h, "GET", "/api/admin/scrape/status", nil, ""); c != 401 {
		t.Fatalf("unauth status = %d, want 401", c)
	}

	// Status shape: queues/rates/breaker/usage/paused/version + legacy fields.
	c, st := do(t, h, "GET", "/api/admin/scrape/status", nil, token)
	if c != 200 {
		t.Fatalf("status = %d %v", c, st)
	}
	for _, k := range []string{"queues", "rates", "strm_breaker", "usage", "paused", "version", "workers", "pending"} {
		if _, ok := st[k]; !ok {
			t.Fatalf("status missing %q: %v", k, st)
		}
	}
	queues := st["queues"].(map[string]any)
	if v, present := queues["markers_pending"]; !present || v != nil {
		t.Fatalf("markers_pending must be present and null, got %v", queues["markers_pending"])
	}

	// Schema: >=100 fields, secret masked, grey fields carry reason.
	c, schema := do(t, h, "GET", "/api/admin/settings/scrape-schema", nil, token)
	if c != 200 {
		t.Fatalf("schema = %d", c)
	}
	fields, _ := schema["fields"].([]any)
	if len(fields) < 100 {
		t.Fatalf("schema fields = %d, want >=100", len(fields))
	}

	// Illegal field rejects whole update and names the field.
	c, resp := do(t, h, "PUT", "/api/admin/settings/scrape-schema",
		map[string]any{"scrapeConcurrency": 8, "maxCast": 999}, token)
	if c != 400 || resp["field"] != "maxCast" {
		t.Fatalf("illegal update = %d %v, want 400 field=maxCast", c, resp)
	}
	_, schema = do(t, h, "GET", "/api/admin/settings/scrape-schema", nil, token)
	for _, f := range schema["fields"].([]any) {
		fm := f.(map[string]any)
		if fm["key"] == "scrapeConcurrency" && fm["value"] != float64(4) {
			t.Fatalf("rejected update partially applied: %v", fm["value"])
		}
	}

	// Secret: set, read back masked tail4 only, empty submit keeps.
	if c, _ := do(t, h, "PUT", "/api/admin/settings/scrape-schema",
		map[string]any{"tmdbApiKey": "abcdef123456"}, token); c != 200 {
		t.Fatalf("set secret = %d", c)
	}
	_, schema = do(t, h, "GET", "/api/admin/settings/scrape-schema", nil, token)
	for _, f := range schema["fields"].([]any) {
		fm := f.(map[string]any)
		if fm["key"] == "tmdbApiKey" {
			if fm["value"] != "••••3456" || fm["set"] != true {
				t.Fatalf("secret view = %v", fm)
			}
		}
		if fm["key"] == "hwAccel" && fm["effective"] != false {
			t.Fatalf("hwAccel must be grey: %v", fm)
		}
	}
	if c, _ := do(t, h, "PUT", "/api/admin/settings/scrape-schema",
		map[string]any{"tmdbApiKey": ""}, token); c != 200 {
		t.Fatalf("empty secret submit = %d", c)
	}
	_, legacy := do(t, h, "GET", "/api/admin/settings/scrape", nil, token)
	if legacy["tmdb_api_key_set"] != true {
		t.Fatalf("empty submit cleared secret: %v", legacy)
	}

	// Pause switch round-trip through status.
	if c, _ := do(t, h, "PUT", "/api/admin/settings/scrape-schema",
		map[string]any{"scrapePaused": true, "scrapeConcurrency": 7}, token); c != 200 {
		t.Fatalf("pause update = %d", c)
	}
	_, st = do(t, h, "GET", "/api/admin/scrape/status", nil, token)
	if st["paused"].(map[string]any)["scrapePaused"] != true || st["workers"] != float64(7) {
		t.Fatalf("status after pause/concurrency change: paused=%v workers=%v", st["paused"], st["workers"])
	}

	// Unmatched + probe failures lists (seeded via library service).
	lb, err := lib.CreateLibrary("Films", "movie", "normal", []string{t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	_ = lb
	c, un := do(t, h, "GET", "/api/admin/scrape/unmatched", nil, token)
	if c != 200 || un["total"] == nil {
		t.Fatalf("unmatched = %d %v", c, un)
	}
	c, pf := do(t, h, "GET", "/api/admin/scrape/probe-failures", nil, token)
	if c != 200 || pf["total"] != float64(0) {
		t.Fatalf("probe failures = %d %v", c, pf)
	}
	if c, _ := do(t, h, "POST", "/api/admin/scrape/probe-failures/clear", nil, token); c != 200 {
		t.Fatalf("probe failures clear = %d", c)
	}
}
