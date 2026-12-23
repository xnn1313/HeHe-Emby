package web

import (
	"image"
	"image/color"
	"image/jpeg"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Batch 6 acceptance: display override/reset+sources, CSS sanitization,
// webp on/off content type, OrderedViews library order.
func TestBatch6DisplayBrandBrowse(t *testing.T) {
	h, code, libSvc := testHandlerWithLibrary(t)
	_, out := do(t, h, "POST", "/api/setup", map[string]any{"code": code, "username": "admin", "password": "secret1", "database": "sqlite"}, "")
	token, _ := out["token"].(string)
	if token == "" {
		t.Fatal("no token")
	}
	// site default then user override
	if c, o := do(t, h, "PUT", "/api/admin/display-defaults", map[string]any{"accent": "teal", "posterSize": "large"}, token); c != 200 {
		t.Fatalf("site defaults = %d %v", c, o)
	}
	c, o := do(t, h, "PUT", "/api/me/display", map[string]any{"accent": "red"}, token)
	if c != 200 {
		t.Fatalf("user display = %d %v", c, o)
	}
	disp := o["display"].(map[string]any)
	src := o["sources"].(map[string]any)
	if disp["accent"] != "red" || src["accent"] != "user" || disp["posterSize"] != "large" || src["posterSize"] != "site" {
		t.Fatalf("effective/sources wrong: %v %v", disp, src)
	}
	// reset clears user layer
	_, o = do(t, h, "PUT", "/api/me/display", map[string]any{}, token)
	disp = o["display"].(map[string]any)
	src = o["sources"].(map[string]any)
	if disp["accent"] != "teal" || src["accent"] != "site" {
		t.Fatalf("after reset: %v %v", disp, src)
	}
	// invalid accent rejected naming field
	if c, o := do(t, h, "PUT", "/api/me/display", map[string]any{"accent": "neon"}, token); c != 400 || !strings.Contains(o["error"].(string), "accent") {
		t.Fatalf("invalid accent = %d %v", c, o)
	}
	// brand CSS sanitization, public read
	evil := `@import url("https://evil.example/x.css"); body{background:url(javascript:alert(1))} </style><script>alert(1)</script> .x{color:red}`
	if c, o := do(t, h, "PUT", "/api/admin/brand", map[string]any{"serverName": "BJ", "loginNotice": "hi", "customCss": evil}, token); c != 200 {
		t.Fatalf("brand = %d %v", c, o)
	}
	_, o = do(t, h, "GET", "/api/brand", nil, "")
	brand := o["brand"].(map[string]any)
	css := brand["customCss"].(string)
	for _, bad := range []string{"@import", "evil.example", "javascript:", "</style", "<script"} {
		if strings.Contains(css, bad) {
			t.Fatalf("css not sanitized, contains %q: %s", bad, css)
		}
	}
	if !strings.Contains(css, "color:red") || brand["serverName"] != "BJ" {
		t.Fatalf("brand lost legit content: %v", brand)
	}
	// OrderedViews: two libraries, reverse via Configuration
	dir := t.TempDir()
	for _, n := range []string{"a", "b"} {
		os.MkdirAll(filepath.Join(dir, n), 0o755)
	}
	movieDir := filepath.Join(dir, "a", "Film (2020)")
	os.MkdirAll(movieDir, 0o755)
	os.WriteFile(filepath.Join(movieDir, "Film (2020).mkv"), []byte("x"), 0o644)
	img := image.NewRGBA(image.Rect(0, 0, 200, 300))
	for y := 0; y < 300; y++ {
		for x := 0; x < 200; x++ {
			img.Set(x, y, color.RGBA{200, 100, 50, 255})
		}
	}
	pf, _ := os.Create(filepath.Join(movieDir, "poster.jpg"))
	jpeg.Encode(pf, img, nil)
	pf.Close()
	_, o1 := do(t, h, "POST", "/api/libraries", map[string]any{"name": "A", "type": "movie", "mode": "normal", "paths": []string{filepath.Join(dir, "a")}}, token)
	_, o2 := do(t, h, "POST", "/api/libraries", map[string]any{"name": "B", "type": "movie", "mode": "normal", "paths": []string{filepath.Join(dir, "b")}}, token)
	idA := int64(o1["library"].(map[string]any)["id"].(float64))
	idB := int64(o2["library"].(map[string]any)["id"].(float64))
	// set OrderedViews through Emby user configuration endpoint if present; else via admin user update
	_, me := do(t, h, "GET", "/api/me", nil, token)
	uid := int64(me["user"].(map[string]any)["id"].(float64))
	c, o = do(t, h, "POST", "/emby/Users/"+itoa(uid)+"/Configuration", map[string]any{"OrderedViews": []string{itoa(idB), itoa(idA)}}, token)
	if c != 200 && c != 204 {
		t.Fatalf("set configuration = %d %v", c, o)
	}
	_, o = do(t, h, "GET", "/api/libraries", nil, token)
	libs := o["libraries"].([]any)
	if len(libs) < 2 || int64(libs[0].(map[string]any)["id"].(float64)) != idB {
		t.Fatalf("OrderedViews not applied: %v", libs)
	}
	// webp: seed a person image? use item image path via library service cache directly:
	// create jpeg, run through handler by seeding an item is heavy; test ResizedImage+params via browse toggle on person image endpoint is covered in display pkg.
	// Here verify browse defaults preserve webp and toggle persists.
	_, o = do(t, h, "GET", "/api/browse-settings", nil, token)
	bw := o["browse"].(map[string]any)
	if bw["imageWebp"] != true || bw["imageResize"] != true {
		t.Fatalf("browse defaults regressed: %v", bw)
	}
	// scan lib A and check webp negotiation content-type
	do(t, h, "POST", "/api/libraries/"+itoa(idA)+"/scan", map[string]any{}, token)
	var oi map[string]any
	var items []any
	for i := 0; i < 50; i++ {
		_, oi = do(t, h, "GET", "/api/libraries/"+itoa(idA)+"/items", nil, token)
		items, _ = oi["items"].([]any)
		if len(items) > 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if len(items) == 0 {
		t.Fatalf("scan produced no items: %v", oi)
	}
	itemID := int64(items[0].(map[string]any)["id"].(float64))
	getImg := func() (int, string) {
		req := httptest.NewRequest("GET", "/api/items/"+itoa(itemID)+"/images/Primary?maxWidth=100", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "image/webp")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code, rec.Header().Get("Content-Type")
	}
	if c, ct := getImg(); c != 200 || ct != "image/webp" {
		t.Fatalf("webp on: code=%d content-type=%q", c, ct)
	}
	bw["imageWebp"] = false
	if c, o := do(t, h, "PUT", "/api/admin/browse-settings", bw, token); c != 200 {
		t.Fatalf("save browse = %d %v", c, o)
	}
	_, o = do(t, h, "GET", "/api/browse-settings", nil, token)
	if o["browse"].(map[string]any)["imageWebp"] != false {
		t.Fatalf("webp off not persisted: %v", o)
	}
	if c, ct := getImg(); c != 200 || ct == "image/webp" {
		t.Fatalf("webp off should serve original format: code=%d content-type=%q", c, ct)
	}
	// cache stats endpoint
	if c, o := do(t, h, "GET", "/api/admin/image-cache", nil, token); c != 200 || o["limitMb"] == nil {
		t.Fatalf("cache stats = %d %v", c, o)
	}
	_ = libSvc
}
