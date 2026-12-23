package web

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"hehe-emby/internal/ratelimit"
)

// TestBatch4aClassifyRate: category mapping incl. lowercase client
// spellings that used to miss Playback, and subtitle/image paths
// nested under Items/Videos.
func TestBatch4aClassifyRate(t *testing.T) {
	cases := map[string]ratelimit.Category{
		"/api/login":                               ratelimit.Login,
		"/api/setup":                               ratelimit.Login,
		"/emby/Users/AuthenticateByName":           ratelimit.Auth,
		"/emby/Items":                              ratelimit.Sync,
		"/emby/Users/1/Items":                      ratelimit.Sync,
		"/emby/Users/1/Items/Latest":               ratelimit.Sync,
		"/emby/Users/1/Items/Resume":               ratelimit.Sync,
		"/api/libraries/3/items":                   ratelimit.Sync,
		"/emby/Users/1/Items/42":                   ratelimit.Browse,
		"/emby/Shows/NextUp":                       ratelimit.Browse,
		"/emby/Search/Hints":                       ratelimit.Browse,
		"/emby/Items/42/Images/Primary":            ratelimit.Image,
		"/api/items/42/images/Primary":             ratelimit.Image,
		"/api/people/7/image":                      ratelimit.Image,
		"/emby/Videos/42/stream.mkv":               ratelimit.Stream, // batch7 stream category
		"/emby/videos/42/stream.mkv":               ratelimit.Stream, // VidHub lowercase
		"/Videos/42/stream.mkv":                    ratelimit.Stream,
		"/emby/emby/Videos/42/stream.mkv":          ratelimit.Stream,
		"/emby/Items/42/PlaybackInfo":              ratelimit.Playback,
		"/emby/Videos/42/9/Subtitles/2/Stream.srt": ratelimit.Subtitle,
		"/videos/42/9/Subtitles/2/0/Stream.srt":    ratelimit.Subtitle,
		"/api/admin/users":                         ratelimit.Admin,
		"/emby/Sessions/Playing/Progress":          ratelimit.Browse,
		"/health":                                  ratelimit.API,
	}
	for path, want := range cases {
		if got := classifyRate(path); got != want {
			t.Errorf("classifyRate(%q) = %s, want %s", path, got, want)
		}
	}
}

func batch4aRaw(t *testing.T, h http.Handler, method, path, token, ip string, body any) int {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.RemoteAddr = ip + ":1234"
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

// TestBatch4aRateLimitKeyedByUser: authenticated sync paging from
// one IP sails past the anonymous IP burst (per-user bucket), while
// anonymous requests from the same IP keep the strict limit, and
// login stays strict per IP.
func TestBatch4aRateLimitKeyedByUser(t *testing.T) {
	h, code := testHandler(t)
	c, out := do(t, h, "POST", "/api/setup", map[string]any{
		"code": code, "username": "admin", "password": "secret1", "database": "sqlite"}, "")
	if c != 200 {
		t.Fatalf("setup = %d (%v)", c, out)
	}
	token, _ := out["token"].(string)
	if token == "" {
		t.Fatal("no token")
	}
	const ip = "203.0.113.7"
	// 100 sync pages: above the anonymous burst (60), within the
	// authenticated burst (120). All must pass from one IP.
	for i := 0; i < 100; i++ {
		if got := batch4aRaw(t, h, "GET", "/emby/Items?Limit=1", token, ip, nil); got != 200 {
			t.Fatalf("authenticated sync request %d = %d, want 200 (IP-limited?)", i, got)
		}
	}
	// Anonymous from the same IP: own strict bucket, 429s appear.
	limited := 0
	for i := 0; i < 100; i++ {
		switch got := batch4aRaw(t, h, "GET", "/emby/Items?Limit=1", "", ip, nil); got {
		case 401:
		case 429:
			limited++
		default:
			t.Fatalf("anonymous sync request %d = %d, want 401/429", i, got)
		}
	}
	if limited == 0 {
		t.Fatal("anonymous sync never rate limited; strict IP limit missing")
	}
	// Login: burst 5 per IP, then 429 (even with a valid token
	// presented, login class is IP-only).
	for i := 0; i < 5; i++ {
		if got := batch4aRaw(t, h, "POST", "/api/login", token, "203.0.113.8",
			map[string]any{"username": "admin", "password": "wrong"}); got == 429 {
			t.Fatalf("login %d rate limited within burst", i)
		}
	}
	if got := batch4aRaw(t, h, "POST", "/api/login", token, "203.0.113.8",
		map[string]any{"username": "admin", "password": "wrong"}); got != 429 {
		t.Fatalf("login over burst = %d, want 429", got)
	}
}
