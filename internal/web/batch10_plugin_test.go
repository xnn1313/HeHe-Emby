package web

import (
	"archive/zip"
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Batch 10 plugin store acceptance: repo CRUD, catalog aggregation
// with a broken repo, install-from-repo, update, multipart upload
// (unsigned flagged), detail/config/logs/ops/events, unauth 401.
func TestBatch10PluginStore(t *testing.T) {
	h, code := testHandler(t)
	_, out := do(t, h, "POST", "/api/setup",
		map[string]any{"code": code, "username": "admin", "password": "secret1", "database": "sqlite"}, "")
	token, _ := out["token"].(string)
	if token == "" {
		t.Fatal("no token")
	}
	if c, _ := do(t, h, "GET", "/api/admin/plugins/repos", nil, ""); c != 401 {
		t.Fatalf("unauth repos = %d", c)
	}
	if c, _ := do(t, h, "GET", "/api/admin/plugins/catalog", nil, ""); c != 401 {
		t.Fatalf("unauth catalog = %d", c)
	}

	// Signed repo serving webplug 1.0.0 and 2.0.0.
	zipFor := func(version string) []byte {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		mw, _ := zw.Create("plugin.json")
		fmt.Fprintf(mw, `{"name":"webplug","version":%q,"entry":"run.sh","hooks":["playback.start"]}`, version)
		hdr := &zip.FileHeader{Name: "run.sh", Method: zip.Deflate}
		hdr.SetMode(0o755)
		rw, _ := zw.CreateHeader(hdr)
		rw.Write([]byte("#!/bin/sh\nwhile IFS= read -r line; do echo \"$line\"; done\n"))
		zw.Close()
		return buf.Bytes()
	}
	zips := map[string][]byte{"1.0.0": zipFor("1.0.0"), "2.0.0": zipFor("2.0.0")}
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	var repoSrv *httptest.Server
	repoSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/index.json":
			entries := []map[string]any{}
			for version, data := range zips {
				sum := sha256.Sum256(data)
				entries = append(entries, map[string]any{
					"name": "webplug", "version": version,
					"url":       repoSrv.URL + "/webplug-" + version + ".zip",
					"sha256":    hex.EncodeToString(sum[:]),
					"signature": base64.StdEncoding.EncodeToString(ed25519.Sign(priv, data)),
				})
			}
			json.NewEncoder(w).Encode(map[string]any{"plugins": entries})
		case "/webplug-1.0.0.zip":
			w.Write(zips["1.0.0"])
		case "/webplug-2.0.0.zip":
			w.Write(zips["2.0.0"])
		default:
			http.NotFound(w, r)
		}
	}))
	defer repoSrv.Close()
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer broken.Close()

	// Repo CRUD.
	c, o := do(t, h, "POST", "/api/admin/plugins/repos", map[string]any{
		"name": "main", "url": repoSrv.URL + "/index.json",
		"pubkey": base64.StdEncoding.EncodeToString(pub),
	}, token)
	if c != 200 {
		t.Fatalf("create repo = %d %v", c, o)
	}
	repoID := int64(o["repo"].(map[string]any)["id"].(float64))
	if c, o := do(t, h, "POST", "/api/admin/plugins/repos",
		map[string]any{"name": "broken", "url": broken.URL + "/index.json"}, token); c != 200 {
		t.Fatalf("create broken repo = %d %v", c, o)
	}
	if c, _ := do(t, h, "POST", "/api/admin/plugins/repos",
		map[string]any{"name": "main", "url": repoSrv.URL}, token); c != 400 {
		t.Fatalf("duplicate repo = %d, want 400", c)
	}
	if c, _ := do(t, h, "POST", "/api/admin/plugins/repos",
		map[string]any{"name": "bad", "url": "ftp://x"}, token); c != 400 {
		t.Fatalf("bad url repo = %d, want 400", c)
	}
	c, o = do(t, h, "GET", "/api/admin/plugins/repos", nil, token)
	if c != 200 || len(o["repos"].([]any)) != 2 {
		t.Fatalf("list repos = %d %v", c, o)
	}

	// Catalog aggregates main, reports broken, doesn't fail overall.
	c, o = do(t, h, "GET", "/api/admin/plugins/catalog", nil, token)
	if c != 200 || len(o["plugins"].([]any)) != 2 || len(o["errors"].([]any)) != 1 {
		t.Fatalf("catalog = %d %v", c, o)
	}
	first := o["plugins"].([]any)[0].(map[string]any)
	if first["repo_name"] != "main" || first["version"] != "2.0.0" {
		t.Fatalf("catalog first entry = %v", first)
	}

	// Install from repo picks highest version (2.0.0).
	c, o = do(t, h, "POST", "/api/admin/plugins/install-from-repo",
		map[string]any{"repo_id": repoID, "name": "webplug"}, token)
	if c != 200 || o["plugin"].(map[string]any)["version"] != "2.0.0" {
		t.Fatalf("install-from-repo = %d %v", c, o)
	}
	if c, _ := do(t, h, "POST", "/api/admin/plugins/install-from-repo",
		map[string]any{"repo_id": repoID, "name": "../evil"}, token); c != 400 {
		t.Fatalf("traversal install = %d, want 400", c)
	}
	if c, _ := do(t, h, "POST", "/api/admin/plugins/install-from-repo",
		map[string]any{"repo_id": 9999, "name": "webplug"}, token); c != 404 {
		t.Fatalf("missing repo install = %d, want 404", c)
	}

	// Update is a no-op at highest version.
	c, o = do(t, h, "POST", "/api/admin/plugins/webplug/update", nil, token)
	if c != 200 || o["updated"] != false {
		t.Fatalf("update noop = %d %v", c, o)
	}

	// Detail / config / logs / ops.
	c, o = do(t, h, "GET", "/api/admin/plugins/webplug", nil, token)
	if c != 200 || o["manifest"].(map[string]any)["name"] != "webplug" ||
		o["config_applies_on_restart"] != true {
		t.Fatalf("detail = %d %v", c, o)
	}
	if c, _ := do(t, h, "GET", "/api/admin/plugins/nope", nil, token); c != 404 {
		t.Fatalf("missing detail = %d, want 404", c)
	}
	c, o = do(t, h, "PUT", "/api/admin/plugins/webplug/config",
		map[string]any{"config": map[string]any{"k": "v"}}, token)
	if c != 200 || o["applies_on_restart"] != true || o["config"].(map[string]any)["k"] != "v" {
		t.Fatalf("put config = %d %v", c, o)
	}
	if c, _ := do(t, h, "PUT", "/api/admin/plugins/webplug/config",
		map[string]any{"config": []any{1, 2}}, token); c != 400 {
		t.Fatalf("array config = %d, want 400", c)
	}
	c, o = do(t, h, "GET", "/api/admin/plugins/webplug/config", nil, token)
	if c != 200 || o["config"].(map[string]any)["k"] != "v" {
		t.Fatalf("get config = %d %v", c, o)
	}
	c, o = do(t, h, "GET", "/api/admin/plugins/webplug/logs", nil, token)
	if c != 200 || o["logs"] == nil {
		t.Fatalf("logs = %d %v", c, o)
	}
	c, o = do(t, h, "GET", "/api/admin/plugins/webplug/ops", nil, token)
	if c != 200 || len(o["ops"].([]any)) == 0 {
		t.Fatalf("ops = %d %v", c, o)
	}
	c, o = do(t, h, "GET", "/api/admin/plugins/ops?plugin=webplug", nil, token)
	if c != 200 || len(o["ops"].([]any)) == 0 {
		t.Fatalf("global ops = %d %v", c, o)
	}

	// Event catalog lists registry types with webplug subscribed.
	c, o = do(t, h, "GET", "/api/admin/plugins/events", nil, token)
	if c != 200 {
		t.Fatalf("events = %d %v", c, o)
	}
	found := false
	for _, e := range o["events"].([]any) {
		ev := e.(map[string]any)
		if ev["key"] == "playback.start" {
			for _, sub := range ev["subscribers"].([]any) {
				if sub == "webplug" {
					found = true
				}
			}
		}
	}
	if !found {
		t.Fatalf("webplug not in playback.start subscribers: %v", o["events"])
	}

	// Multipart unsigned upload flagged; traversal zip rejected.
	upload := func(data []byte, fields map[string]string) (int, map[string]any) {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fw, _ := mw.CreateFormFile("file", "plugin.zip")
		fw.Write(data)
		for k, v := range fields {
			mw.WriteField(k, v)
		}
		mw.Close()
		req := httptest.NewRequest("POST", "/api/admin/plugins/upload", &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var out map[string]any
		json.NewDecoder(rec.Body).Decode(&out)
		return rec.Code, out
	}
	var upBuf bytes.Buffer
	zw := zip.NewWriter(&upBuf)
	mw2, _ := zw.Create("plugin.json")
	mw2.Write([]byte(`{"name":"uploaded","version":"0.1.0","entry":"run.sh","hooks":[]}`))
	hdr := &zip.FileHeader{Name: "run.sh", Method: zip.Deflate}
	hdr.SetMode(0o755)
	rw, _ := zw.CreateHeader(hdr)
	rw.Write([]byte("#!/bin/sh\ncat\n"))
	zw.Close()
	c, o = upload(upBuf.Bytes(), nil)
	if c != 200 || o["unsigned"] != true || o["signed"] != false || o["sha256"] == "" {
		t.Fatalf("unsigned upload = %d %v", c, o)
	}
	// Bad signature rejected.
	c, _ = upload(upBuf.Bytes(), map[string]string{
		"signature": base64.StdEncoding.EncodeToString(make([]byte, 64)),
		"pubkey":    base64.StdEncoding.EncodeToString(pub),
	})
	if c != 400 {
		t.Fatalf("bad-signature upload = %d, want 400", c)
	}
	// Traversal zip rejected.
	var evilBuf bytes.Buffer
	ezw := zip.NewWriter(&evilBuf)
	emw, _ := ezw.Create("plugin.json")
	emw.Write([]byte(`{"name":"evil","version":"1.0.0","entry":"run.sh"}`))
	erw, _ := ezw.Create("run.sh")
	erw.Write([]byte("#!/bin/sh\n"))
	xw, _ := ezw.Create("../escape.txt")
	xw.Write([]byte("x"))
	ezw.Close()
	if c, _ := upload(evilBuf.Bytes(), nil); c != 400 {
		t.Fatalf("traversal upload = %d, want 400", c)
	}

	// Repo update + delete.
	c, o = do(t, h, "PATCH", fmt.Sprintf("/api/admin/plugins/repos/%d", repoID),
		map[string]any{"enabled": false}, token)
	if c != 200 || o["repo"].(map[string]any)["enabled"] != false {
		t.Fatalf("disable repo = %d %v", c, o)
	}
	if c, _ := do(t, h, "DELETE", fmt.Sprintf("/api/admin/plugins/repos/%d", repoID), nil, token); c != 200 {
		t.Fatalf("delete repo = %d", c)
	}
	if c, _ := do(t, h, "DELETE", fmt.Sprintf("/api/admin/plugins/repos/%d", repoID), nil, token); c != 404 {
		t.Fatalf("re-delete repo = %d, want 404", c)
	}
}
