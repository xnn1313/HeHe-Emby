package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"hehe-emby/internal/activity"
	"hehe-emby/internal/auth"
	"hehe-emby/internal/backup"
	"hehe-emby/internal/cover"
	"hehe-emby/internal/fingerprint"
	"hehe-emby/internal/library"
	"hehe-emby/internal/logging"
	"hehe-emby/internal/notify"
	"hehe-emby/internal/plugins"
	"hehe-emby/internal/ratelimit"
	"hehe-emby/internal/ratings"
	"hehe-emby/internal/scheduler"
	"hehe-emby/internal/scrape"
	"hehe-emby/internal/store"
	"hehe-emby/internal/unhandled"
)

func testHandler(t *testing.T) (http.Handler, string) {
	h, code, _ := testHandlerWithLibrary(t)
	return h, code
}

// testHandlerWithLibrary also returns the library service so tests
// can seed state that has no admin API (e.g. scrape candidates).
func testHandlerWithLibrary(t *testing.T) (http.Handler, string, *library.Service) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	holder := store.NewHolder(st)
	t.Cleanup(func() { holder.Get().Close() })
	authSvc := auth.NewService(holder, filepath.Join(dir, "setup_code.txt"), time.Hour)
	code, err := authSvc.EnsureSetupCode()
	if err != nil || code == "" {
		t.Fatalf("EnsureSetupCode = %q, %v", code, err)
	}
	libSvc := library.NewService(holder)
	libSvc.ImageCacheDir = filepath.Join(dir, "imgcache")
	scrapeSvc := scrape.NewService(holder, libSvc, filepath.Join(dir, "metadata"), nil)
	schedSvc := scheduler.NewService(holder, func(ctx context.Context, kind string, libraryID int64, progress func(int)) (string, error) {
		return "ok " + kind, nil
	}, nil)
	backupSvc := backup.NewService(dir, "test", func(tmpPath string) (string, error) {
		_, err := holder.Get().DB.Exec(`VACUUM INTO '` + tmpPath + `'`)
		return "sqlite", err
	}, nil)
	notifySvc := notify.NewService(holder, nil)
	ratingsSvc := ratings.NewService(holder, libSvc, nil)
	coverSvc := cover.NewService(holder, libSvc, filepath.Join(dir, "metadata"), nil)
	fpSvc := fingerprint.NewService(holder, libSvc, nil)
	pluginMgr := plugins.NewManager(holder, dir, nil)
	t.Cleanup(pluginMgr.StopAll)
	activitySvc := activity.NewService(holder, nil)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go activitySvc.Start(ctx)
	h := NewHandler(Deps{
		Activity: activitySvc,
		Version:  "test", ServerName: "Test", ConfigDir: dir,
		Auth: authSvc, Library: libSvc, Scrape: scrapeSvc, Ratings: ratingsSvc, Cover: coverSvc, Fingerprint: fpSvc, Plugins: pluginMgr, Scheduler: schedSvc, Backup: backupSvc, Notify: notifySvc, Store: holder, Logs: logging.New("info", nil),
		SwitchDB: func(choice, dsn string) error {
			if choice != "sqlite" {
				return fmt.Errorf("db switch not available in tests")
			}
			return nil
		},
		DBKind:  func() string { return "sqlite" },
		Limiter: ratelimit.New(), Unhandled: unhandled.New(), StartedAt: time.Now(),
	})
	return h, code, libSvc
}

var ipCounter int

func do(t *testing.T, h http.Handler, method, path string, body any, token string) (int, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	// Distinct client IP per call so the login rate limiter (burst 5/IP)
	// does not interfere with the flow assertions.
	ipCounter++
	req.RemoteAddr = fmt.Sprintf("10.0.%d.%d:1234", ipCounter/250, ipCounter%250+1)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	json.NewDecoder(rec.Body).Decode(&out)
	return rec.Code, out
}

func TestSetupLoginAPIKeyFlow(t *testing.T) {
	h, code := testHandler(t)

	if c, _ := do(t, h, "GET", "/health", nil, ""); c != 200 {
		t.Fatalf("health = %d", c)
	}
	// Wrong setup code rejected.
	if c, _ := do(t, h, "POST", "/api/setup", map[string]any{"code": "000000", "username": "admin", "password": "secret1", "database": "sqlite"}, ""); c != 401 {
		t.Fatalf("bad setup code = %d, want 401", c)
	}
	// PostgreSQL choice is reserved, must be rejected clearly.
	if c, _ := do(t, h, "POST", "/api/setup", map[string]any{"code": code, "username": "admin", "password": "secret1", "database": "postgres"}, ""); c != 400 {
		t.Fatalf("postgres setup = %d, want 400", c)
	}
	// Correct setup creates admin and returns a session.
	c, out := do(t, h, "POST", "/api/setup", map[string]any{"code": code, "username": "admin", "password": "secret1", "database": "sqlite"}, "")
	if c != 200 {
		t.Fatalf("setup = %d (%v)", c, out)
	}
	token, _ := out["token"].(string)
	if token == "" {
		t.Fatal("setup returned no token")
	}
	// Setup is now closed.
	if c, _ := do(t, h, "POST", "/api/setup", map[string]any{"code": code, "username": "x", "password": "secret1"}, ""); c != 409 {
		t.Fatalf("second setup = %d, want 409", c)
	}
	// Login works, wrong password fails.
	if c, _ := do(t, h, "POST", "/api/login", map[string]any{"username": "admin", "password": "wrong-pass"}, ""); c != 401 {
		t.Fatalf("bad login = %d, want 401", c)
	}
	c, out = do(t, h, "POST", "/api/login", map[string]any{"username": "admin", "password": "secret1"}, "")
	if c != 200 {
		t.Fatalf("login = %d", c)
	}
	token, _ = out["token"].(string)

	// /api/me and admin status with session.
	if c, _ := do(t, h, "GET", "/api/me", nil, token); c != 200 {
		t.Fatalf("me = %d", c)
	}
	if c, _ := do(t, h, "GET", "/api/admin/status", nil, token); c != 200 {
		t.Fatalf("admin status = %d", c)
	}
	// Create an API key, then use it for admin access without a session.
	c, out = do(t, h, "POST", "/api/admin/api-keys", map[string]any{"name": "MoviePilot"}, token)
	if c != 200 {
		t.Fatalf("create api key = %d", c)
	}
	secret, _ := out["api_key"].(string)
	req := httptest.NewRequest("GET", "/api/admin/status", nil)
	req.Header.Set("X-HeHe-Api-Key", secret)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("api-key admin status = %d", rec.Code)
	}
	// Unhandled Emby route is counted.
	do(t, h, "GET", "/emby/QuickConnect/Enabled", nil, "")
	c, out = do(t, h, "GET", "/api/admin/unhandled", nil, token)
	if c != 200 {
		t.Fatalf("unhandled = %d", c)
	}
	list, _ := out["unhandled"].([]any)
	if len(list) != 1 {
		t.Fatalf("unhandled list = %v, want 1 entry", out)
	}
	// Public Emby info works.
	if c, _ := do(t, h, "GET", "/emby/System/Info/Public", nil, ""); c != 200 {
		t.Fatalf("emby public info = %d", c)
	}
}
