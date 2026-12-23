package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Batch-4 user policy effect points over HTTP.

func batch4Setup(t *testing.T) (http.Handler, string, int64) {
	t.Helper()
	h, code := testHandler(t)
	c, out := do(t, h, "POST", "/api/setup", map[string]any{
		"code": code, "username": "admin", "password": "secret1", "database": "sqlite"}, "")
	if c != 200 {
		t.Fatalf("setup = %d %v", c, out)
	}
	adminToken, _ := out["token"].(string)
	c, out = do(t, h, "POST", "/api/admin/users", map[string]any{
		"name": "bob", "password": "secret2", "is_admin": false}, adminToken)
	if c != 201 {
		t.Fatalf("create bob = %d %v", c, out)
	}
	bobID := int64(out["user"].(map[string]any)["id"].(float64))
	return h, adminToken, bobID
}

func embyLogin(t *testing.T, h http.Handler, user, pw, deviceID, remoteAddr string, headers map[string]string) (int, map[string]any) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"Username": user, "Pw": pw})
	req := httptest.NewRequest("POST", "/emby/Users/AuthenticateByName", bytes.NewReader(body))
	req.RemoteAddr = remoteAddr
	if deviceID != "" {
		req.Header.Set("Authorization", fmt.Sprintf(`MediaBrowser Client="Test", Device="TV", DeviceId="%s", Version="1.0"`, deviceID))
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	json.NewDecoder(rec.Body).Decode(&out)
	return rec.Code, out
}

func TestBatch4PolicyEndpointsAndHidden(t *testing.T) {
	h, adminToken, bobID := batch4Setup(t)

	// Policy write via Emby endpoint, read back via GET user: full
	// field set, no missing keys for third-party clients.
	c, _ := do(t, h, "POST", fmt.Sprintf("/emby/Users/%d/Policy", bobID), map[string]any{
		"IsHidden": true, "EnableRemoteAccess": false,
		"SimultaneousStreamLimit": 2, "BlockedTags": []string{"horror"},
		"EnableVideoPlaybackTranscoding": true, // constant: ignored
	}, adminToken)
	if c != 204 {
		t.Fatalf("policy write = %d", c)
	}
	c, out := do(t, h, "GET", fmt.Sprintf("/emby/Users/%d", bobID), nil, adminToken)
	if c != 200 {
		t.Fatalf("get user = %d", c)
	}
	policy := out["Policy"].(map[string]any)
	if len(policy) < 40 {
		t.Fatalf("policy fields = %d, want >=40", len(policy))
	}
	if policy["IsHidden"] != true || policy["EnableRemoteAccess"] != false ||
		policy["SimultaneousStreamLimit"] != float64(2) ||
		policy["EnableVideoPlaybackTranscoding"] != false {
		t.Fatalf("policy = %v", policy)
	}
	conf := out["Configuration"].(map[string]any)
	if len(conf) != 15 || conf["SubtitleMode"] != "Smart" {
		t.Fatalf("configuration = %v", conf)
	}
	// Admin list (management page) agrees with Policy.
	c, out = do(t, h, "GET", "/api/admin/users", nil, adminToken)
	if c != 200 {
		t.Fatalf("admin users = %d", c)
	}
	for _, u := range out["users"].([]any) {
		m := u.(map[string]any)
		if m["name"] == "bob" && (m["is_hidden"] != true || m["enable_remote_access"] != false) {
			t.Fatalf("admin view disagrees: %v", m)
		}
	}
	// Hidden user absent from the public (login-page) list.
	req := httptest.NewRequest("GET", "/emby/Users/Public", nil)
	req.RemoteAddr = "10.9.9.9:1234"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if strings.Contains(rec.Body.String(), "bob") {
		t.Fatalf("hidden bob in public list: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "admin") {
		t.Fatalf("admin missing from public list: %s", rec.Body.String())
	}
	// Unhide via admin API -> back in public list (bidirectional).
	c, _ = do(t, h, "PUT", fmt.Sprintf("/api/admin/users/%d", bobID),
		map[string]any{"is_hidden": false, "enable_remote_access": true}, adminToken)
	if c != 200 {
		t.Fatalf("admin update = %d", c)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/emby/Users/Public", nil))
	if !strings.Contains(rec.Body.String(), "bob") {
		t.Fatalf("unhidden bob not in public list: %s", rec.Body.String())
	}
}

func TestBatch4DeviceWhitelistAndRemoteAccess(t *testing.T) {
	h, adminToken, bobID := batch4Setup(t)

	// Whitelist: only dev-good.
	c, _ := do(t, h, "POST", fmt.Sprintf("/emby/Users/%d/Policy", bobID), map[string]any{
		"EnableAllDevices": false, "EnabledDevices": []string{"dev-good"},
	}, adminToken)
	if c != 204 {
		t.Fatalf("policy = %d", c)
	}
	if c, out := embyLogin(t, h, "bob", "secret2", "dev-bad", "10.1.1.1:1234", nil); c != 403 {
		t.Fatalf("non-whitelisted login = %d %v, want 403", c, out)
	}
	if c, _ := embyLogin(t, h, "bob", "secret2", "dev-good", "10.1.1.2:1234", nil); c != 200 {
		t.Fatalf("whitelisted login = %d, want 200", c)
	}
	// Activity event recorded for the rejection (async writer: poll).
	found := false
	for i := 0; i < 50 && !found; i++ {
		_, out := do(t, h, "GET", "/api/admin/activity", nil, adminToken)
		if b, _ := json.Marshal(out); strings.Contains(string(b), "device_not_whitelisted") {
			found = true
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !found {
		t.Fatal("no device_not_whitelisted activity event")
	}

	// Remote access off: public IP rejected, LAN allowed, and the
	// nginx shape (loopback peer + X-Real-IP public) rejected too -
	// not everyone classified as LAN.
	c, _ = do(t, h, "POST", fmt.Sprintf("/emby/Users/%d/Policy", bobID), map[string]any{
		"EnableAllDevices": true, "EnableRemoteAccess": false,
	}, adminToken)
	if c != 204 {
		t.Fatalf("policy = %d", c)
	}
	if c, _ := embyLogin(t, h, "bob", "secret2", "dev-x", "203.0.113.9:1234", nil); c != 403 {
		t.Fatalf("remote login = %d, want 403", c)
	}
	if c, _ := embyLogin(t, h, "bob", "secret2", "dev-x", "192.168.1.50:1234", nil); c != 200 {
		t.Fatalf("LAN login = %d, want 200", c)
	}
	if c, _ := embyLogin(t, h, "bob", "secret2", "dev-x", "127.0.0.1:1234",
		map[string]string{"X-Real-IP": "203.0.113.9"}); c != 403 {
		t.Fatalf("nginx-proxied remote login = %d, want 403", c)
	}
	if c, _ := embyLogin(t, h, "bob", "secret2", "dev-x", "127.0.0.1:1234",
		map[string]string{"X-Real-IP": "192.168.1.50"}); c != 200 {
		t.Fatalf("nginx-proxied LAN login = %d, want 200", c)
	}
	// Spoofed X-Real-IP from a direct public peer must not help.
	if c, _ := embyLogin(t, h, "bob", "secret2", "dev-x", "203.0.113.9:1234",
		map[string]string{"X-Real-IP": "192.168.1.50"}); c != 403 {
		t.Fatalf("spoofed X-Real-IP login = %d, want 403", c)
	}
}

func TestBatch4AvatarAndUploadStates(t *testing.T) {
	h, adminToken, bobID := batch4Setup(t)

	// Avatar upload (non-square PNG -> center-cropped square JPEG).
	img := image.NewRGBA(image.Rect(0, 0, 120, 60))
	for y := 0; y < 60; y++ {
		for x := 0; x < 120; x++ {
			img.Set(x, y, color.RGBA{uint8(x * 2), 100, 200, 255})
		}
	}
	var pngBuf bytes.Buffer
	png.Encode(&pngBuf, img)
	req := httptest.NewRequest("POST", fmt.Sprintf("/api/admin/users/%d/avatar", bobID), bytes.NewReader(pngBuf.Bytes()))
	req.Header.Set("Authorization", "Bearer "+adminToken)
	req.Header.Set("Content-Type", "image/png")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("avatar upload = %d %s", rec.Code, rec.Body.String())
	}
	var up map[string]any
	json.Unmarshal(rec.Body.Bytes(), &up)
	tag1, _ := up["avatar_tag"].(string)
	if tag1 == "" {
		t.Fatal("no avatar_tag")
	}
	// Emby-compatible fetch + PrimaryImageTag in DTO.
	req = httptest.NewRequest("GET", fmt.Sprintf("/emby/Users/%d/Images/Primary", bobID), nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("avatar fetch = %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
	decoded, _, err := image.Decode(bytes.NewReader(rec.Body.Bytes()))
	if err != nil || decoded.Bounds().Dx() != decoded.Bounds().Dy() {
		t.Fatalf("avatar not square: %v %v", decoded.Bounds(), err)
	}
	_, out := do(t, h, "GET", fmt.Sprintf("/emby/Users/%d", bobID), nil, adminToken)
	if out["PrimaryImageTag"] != tag1 {
		t.Fatalf("PrimaryImageTag = %v, want %s", out["PrimaryImageTag"], tag1)
	}

	// Upload three-state through admin API + global setting.
	c, _ := do(t, h, "POST", "/api/admin/settings/global-upload",
		map[string]any{"global_upload_limit_mbps": 20}, adminToken)
	if c != 200 {
		t.Fatalf("global upload set = %d", c)
	}
	for _, v := range []int{-1, 0, 7} {
		c, out := do(t, h, "PUT", fmt.Sprintf("/api/admin/users/%d", bobID),
			map[string]any{"upload_limit_mbps": v}, adminToken)
		if c != 200 {
			t.Fatalf("set upload %d = %d", v, c)
		}
		if got := out["user"].(map[string]any)["upload_limit_mbps"]; got != float64(v) {
			t.Fatalf("upload_limit_mbps = %v, want %d", got, v)
		}
	}
	_, out = do(t, h, "GET", "/api/admin/users", nil, adminToken)
	if out["global_upload_limit_mbps"] != float64(20) {
		t.Fatalf("global in list = %v", out["global_upload_limit_mbps"])
	}
}

func TestBatch4ConfigurationGateAndSubtitleGate(t *testing.T) {
	h, adminToken, bobID := batch4Setup(t)
	_, login := embyLogin(t, h, "bob", "secret2", "dev-1", "10.2.2.2:1234", nil)
	bobToken, _ := login["AccessToken"].(string)
	if bobToken == "" {
		t.Fatal("bob login failed")
	}
	// Self configuration write works by default.
	c, _ := do(t, h, "POST", fmt.Sprintf("/emby/Users/%d/Configuration", bobID),
		map[string]any{"SubtitleMode": "Always"}, bobToken)
	if c != 204 {
		t.Fatalf("self configuration = %d", c)
	}
	// EnableUserPreferenceAccess=false blocks self, admin still can.
	do(t, h, "POST", fmt.Sprintf("/emby/Users/%d/Policy", bobID),
		map[string]any{"EnableUserPreferenceAccess": false}, adminToken)
	c, _ = do(t, h, "POST", fmt.Sprintf("/emby/Users/%d/Configuration", bobID),
		map[string]any{"SubtitleMode": "None"}, bobToken)
	if c != 403 {
		t.Fatalf("blocked self configuration = %d, want 403", c)
	}
	c, _ = do(t, h, "POST", fmt.Sprintf("/emby/Users/%d/Configuration", bobID),
		map[string]any{"SubtitleMode": "None"}, adminToken)
	if c != 204 {
		t.Fatalf("admin configuration = %d", c)
	}
	// Subtitle management gate: bob 403 until enabled.
	c, _ = do(t, h, "POST", "/api/items/999/subtitles", map[string]any{}, bobToken)
	if c != 403 {
		t.Fatalf("subtitle upload without permission = %d, want 403", c)
	}
	do(t, h, "POST", fmt.Sprintf("/emby/Users/%d/Policy", bobID),
		map[string]any{"EnableSubtitleManagement": true}, adminToken)
	c, _ = do(t, h, "POST", "/api/items/999/subtitles", map[string]any{}, bobToken)
	if c == 403 {
		t.Fatal("subtitle upload still 403 after enabling management")
	}
}
