// Package web serves the admin UI and the /api/* management endpoints.
package web

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"hehe-emby/internal/auth"
	"hehe-emby/internal/backup"
	"hehe-emby/internal/cover"
	"hehe-emby/internal/embyapi"
	"hehe-emby/internal/fingerprint"
	"hehe-emby/internal/library"
	"hehe-emby/internal/logging"
	"hehe-emby/internal/memlimit"
	"hehe-emby/internal/notify"
	"hehe-emby/internal/playstate"
	"hehe-emby/internal/plugins"
	"hehe-emby/internal/ratelimit"
	"hehe-emby/internal/ratings"
	"hehe-emby/internal/scheduler"
	"hehe-emby/internal/scrape"
	"hehe-emby/internal/store"
	"hehe-emby/internal/unhandled"
)

//go:embed static/index.html
var staticFS embed.FS

// Deps bundles everything the web layer needs.
// Deps wires the web layer's collaborators.
type Deps struct {
	Version     string
	ServerName  string
	Auth        *auth.Service
	Library     *library.Service
	Scrape      *scrape.Service
	Ratings     *ratings.Service
	Cover       *cover.Service
	Fingerprint *fingerprint.Service
	Plugins     *plugins.Manager
	Scheduler   *scheduler.Service
	Backup      *backup.Service
	Notify      *notify.Service
	PlayState   *playstate.Tracker
	Store       *store.Holder
	// SwitchDB switches the database backend during setup (sqlite|builtin|external).
	SwitchDB func(choice, dsn string) error
	// DBKind reports the active backend: sqlite|postgres-builtin|postgres-external.
	DBKind    func() string
	Logs      *logging.Manager
	Limiter   *ratelimit.Limiter
	Unhandled *unhandled.Tracker
	StartedAt time.Time
}

type ctxKey string

const userCtxKey ctxKey = "user"

// NewHandler builds the full HTTP handler (UI + API + Emby stub).
func NewHandler(d Deps) http.Handler {
	s := &server{deps: d, log: d.Logs.Logger("web"),
		scanning: map[string]bool{}, scanTimers: map[string]*time.Timer{},
		scrapeJobs: map[string]*scrapeJob{},
		rateMode:   "reject", trustProxy: true}
	if s.deps.PlayState == nil {
		s.deps.PlayState = playstate.New()
	}
	s.refreshRateSettings()
	mux := http.NewServeMux()

	mux.HandleFunc("GET /health", s.health)
	mux.HandleFunc("GET /{$}", s.index)
	mux.HandleFunc("GET /api/setup/status", s.setupStatus)
	mux.HandleFunc("POST /api/setup", s.setup)
	mux.HandleFunc("POST /api/login", s.login)
	mux.HandleFunc("POST /api/logout", s.requireAuth(s.logout))
	mux.HandleFunc("GET /api/me", s.requireAuth(s.me))
	mux.HandleFunc("POST /api/me/password", s.requireAuth(s.changeOwnPassword))
	mux.HandleFunc("GET /api/me/prefs", s.requireAuth(s.getPrefs))
	mux.HandleFunc("POST /api/me/prefs", s.requireAuth(s.setPrefs))
	mux.HandleFunc("POST /api/libraries/dynamic/preview", s.requireAdmin(s.dynamicPreview))
	mux.HandleFunc("GET /api/libraries/{id}/cover", s.requireAuth(s.libraryCover))
	mux.HandleFunc("POST /api/libraries/{id}/cover", s.requireAdmin(s.generateCover))
	mux.HandleFunc("POST /api/libraries/{id}/ratings", s.requireAdmin(s.fetchLibraryRatings))
	mux.HandleFunc("GET /api/libraries/{id}/ratings-status", s.requireAdmin(s.ratingsStatus))
	mux.HandleFunc("POST /api/items/{id}/ratings", s.requireAdmin(s.fetchItemRatings))
	mux.HandleFunc("POST /api/items/{id}/detect-markers", s.requireAdmin(s.detectMarkers))
	mux.HandleFunc("GET /api/admin/settings/ratings", s.requireAdmin(s.getRatingsSettings))
	mux.HandleFunc("POST /api/admin/settings/ratings", s.requireAdmin(s.setRatingsSettings))
	mux.HandleFunc("GET /api/admin/settings/cover", s.requireAdmin(s.getCoverSettings))
	mux.HandleFunc("POST /api/admin/settings/cover", s.requireAdmin(s.setCoverSettings))
	mux.HandleFunc("GET /api/admin/plugins", s.requireAdmin(s.listPlugins))
	mux.HandleFunc("POST /api/admin/plugins/install", s.requireAdmin(s.installPlugin))
	mux.HandleFunc("POST /api/admin/plugins/{name}/enabled", s.requireAdmin(s.setPluginEnabled))
	mux.HandleFunc("DELETE /api/admin/plugins/{name}", s.requireAdmin(s.uninstallPlugin))
	mux.HandleFunc("GET /api/admin/settings/plugins", s.requireAdmin(s.getPluginSettings))
	mux.HandleFunc("POST /api/admin/settings/plugins", s.requireAdmin(s.setPluginSettings))

	mux.HandleFunc("GET /api/admin/status", s.requireAdmin(s.adminStatus))
	mux.HandleFunc("GET /api/admin/users", s.requireAdmin(s.adminListUsers))
	mux.HandleFunc("POST /api/admin/users", s.requireAdmin(s.adminCreateUser))
	mux.HandleFunc("PUT /api/admin/users/{id}", s.requireAdmin(s.adminUpdateUser))
	mux.HandleFunc("DELETE /api/admin/users/{id}", s.requireAdmin(s.adminDeleteUser))
	mux.HandleFunc("POST /api/admin/users/batch", s.requireAdmin(s.adminBatchUsers))
	mux.HandleFunc("POST /api/admin/users/import", s.requireAdmin(s.adminImportUsers))
	mux.HandleFunc("GET /api/admin/sessions", s.requireAdmin(s.adminListSessions))
	mux.HandleFunc("DELETE /api/admin/sessions/{hash}", s.requireAdmin(s.adminRevokeSession))
	mux.HandleFunc("DELETE /api/admin/users/{id}/sessions", s.requireAdmin(s.adminRevokeUserSessions))
	mux.HandleFunc("GET /api/admin/tasks", s.requireAdmin(s.adminListTasks))
	mux.HandleFunc("POST /api/admin/tasks", s.requireAdmin(s.adminCreateTask))
	mux.HandleFunc("PUT /api/admin/tasks/{id}", s.requireAdmin(s.adminUpdateTask))
	mux.HandleFunc("DELETE /api/admin/tasks/{id}", s.requireAdmin(s.adminDeleteTask))
	mux.HandleFunc("POST /api/admin/tasks/{id}/run", s.requireAdmin(s.adminRunTask))
	mux.HandleFunc("GET /api/admin/tasks/runs", s.requireAdmin(s.adminListRuns))
	mux.HandleFunc("GET /api/admin/backups", s.requireAdmin(s.adminListBackups))
	mux.HandleFunc("POST /api/admin/backups", s.requireAdmin(s.adminCreateBackup))
	mux.HandleFunc("POST /api/admin/backups/upload", s.requireAdmin(s.adminUploadBackup))
	mux.HandleFunc("GET /api/admin/backups/{name}", s.requireAdmin(s.adminDownloadBackup))
	mux.HandleFunc("DELETE /api/admin/backups/{name}", s.requireAdmin(s.adminDeleteBackup))
	mux.HandleFunc("POST /api/admin/backups/{name}/restore", s.requireAdmin(s.adminStageRestore))
	mux.HandleFunc("POST /api/admin/restart", s.requireAdmin(s.adminRestart))
	mux.HandleFunc("GET /api/admin/settings/notify", s.requireAdmin(s.getNotifySettings))
	mux.HandleFunc("POST /api/admin/settings/notify", s.requireAdmin(s.setNotifySettings))
	mux.HandleFunc("POST /api/admin/settings/notify/test", s.requireAdmin(s.testNotify))
	mux.HandleFunc("GET /api/admin/settings/general", s.requireAdmin(s.getGeneralSettings))
	mux.HandleFunc("POST /api/admin/settings/general", s.requireAdmin(s.setGeneralSettings))
	mux.HandleFunc("GET /api/admin/diagnostics", s.requireAdmin(s.diagnostics))
	mux.HandleFunc("GET /api/admin/logs", s.requireAdmin(s.adminLogs))
	mux.HandleFunc("GET /debug/pprof/", s.requireAdmin(s.pprofIndex))
	mux.HandleFunc("GET /debug/pprof/profile", s.requireAdmin(s.pprofProfile))
	mux.HandleFunc("GET /debug/pprof/symbol", s.requireAdmin(s.pprofSymbol))
	mux.HandleFunc("GET /debug/pprof/trace", s.requireAdmin(s.pprofTrace))
	mux.HandleFunc("GET /debug/pprof/cmdline", s.requireAdmin(s.pprofCmdline))
	mux.HandleFunc("GET /api/admin/api-keys", s.requireAdmin(s.listAPIKeys))
	mux.HandleFunc("POST /api/admin/api-keys", s.requireAdmin(s.createAPIKey))
	mux.HandleFunc("DELETE /api/admin/api-keys/{id}", s.requireAdmin(s.deleteAPIKey))
	mux.HandleFunc("GET /api/admin/logs/download", s.requireAdmin(s.downloadLogs))
	mux.HandleFunc("GET /api/admin/unhandled", s.requireAdmin(s.adminUnhandled))
	mux.HandleFunc("GET /api/admin/settings/memory-limit", s.requireAdmin(s.getMemoryLimit))
	mux.HandleFunc("POST /api/admin/settings/memory-limit", s.requireAdmin(s.setMemoryLimit))
	mux.HandleFunc("GET /api/admin/settings/scrape", s.requireAdmin(s.getScrapeSettings))
	mux.HandleFunc("POST /api/admin/settings/scrape", s.requireAdmin(s.setScrapeSettings))

	// M1: libraries, browsing, images, scan notifications.
	mux.HandleFunc("GET /api/libraries", s.requireAuth(s.listLibraries))
	mux.HandleFunc("POST /api/libraries", s.requireAdmin(s.createLibrary))
	mux.HandleFunc("PUT /api/libraries/{id}", s.requireAdmin(s.updateLibrary))
	mux.HandleFunc("DELETE /api/libraries/{id}", s.requireAdmin(s.deleteLibrary))
	mux.HandleFunc("POST /api/libraries/order", s.requireAdmin(s.orderLibraries))
	mux.HandleFunc("POST /api/libraries/{id}/scan", s.requireAdmin(s.scanLibrary))
	mux.HandleFunc("GET /api/libraries/{id}/scan-status", s.requireAuth(s.scanStatus))
	mux.HandleFunc("GET /api/libraries/{id}/items", s.requireAuth(s.listItems))
	mux.HandleFunc("GET /api/items/{id}", s.requireAuth(s.getItem))
	mux.HandleFunc("DELETE /api/items/{id}", s.requireAdmin(s.deleteItem))
	mux.HandleFunc("POST /api/items/{id}/scrape", s.requireAdmin(s.scrapeItem))
	mux.HandleFunc("POST /api/items/{id}/lock", s.requireAdmin(s.lockItem))
	mux.HandleFunc("POST /api/items/{id}/identify/search", s.requireAdmin(s.identifySearch))
	mux.HandleFunc("POST /api/items/{id}/identify", s.requireAdmin(s.identifyApply))
	mux.HandleFunc("GET /api/items/{id}/markers", s.requireAuth(s.getMarkers))
	mux.HandleFunc("POST /api/items/{id}/markers", s.requireAdmin(s.setMarker))
	mux.HandleFunc("DELETE /api/items/{id}/markers/{type}", s.requireAdmin(s.deleteMarker))
	mux.HandleFunc("GET /api/items/{id}/subtitles", s.requireAuth(s.itemSubtitles))
	mux.HandleFunc("POST /api/items/{id}/subtitles", s.requireAdmin(s.uploadSubtitle))
	mux.HandleFunc("DELETE /api/items/{id}/subtitles", s.requireAdmin(s.deleteSubtitle))
	mux.HandleFunc("GET /api/people", s.requireAdmin(s.listPeople))
	mux.HandleFunc("GET /api/people/{id}", s.requireAuth(s.getPerson))
	mux.HandleFunc("POST /api/people/merge", s.requireAdmin(s.mergePeople))
	mux.HandleFunc("POST /api/people/{id}/hide", s.requireAdmin(s.hidePerson))
	mux.HandleFunc("POST /api/libraries/{id}/scrape", s.requireAdmin(s.scrapeLibrary))
	mux.HandleFunc("GET /api/libraries/{id}/scrape-status", s.requireAuth(s.scrapeStatus))
	mux.HandleFunc("POST /api/libraries/{id}/probe", s.requireAdmin(s.probeLibrary))
	mux.HandleFunc("GET /api/libraries/{id}/probe-status", s.requireAuth(s.probeStatus))
	mux.HandleFunc("GET /api/people/{id}/image", s.requireAuth(s.personImage))
	mux.HandleFunc("POST /api/items/{id}/userdata", s.requireAuth(s.setUserData))
	mux.HandleFunc("GET /api/items/{id}/images/{type}", s.requireAuth(s.itemImage))
	mux.HandleFunc("GET /api/search", s.requireAuth(s.searchHints))
	mux.HandleFunc("GET /api/facets", s.requireAuth(s.facets))
	mux.HandleFunc("GET /api/fs/directories", s.requireAdmin(s.fsDirectories))
	mux.HandleFunc("POST /api/scan-notify", s.requireAdmin(s.scanNotify))
	mux.HandleFunc("POST /emby/Library/Media/Updated", s.requireAdmin(s.scanNotify))
	mux.HandleFunc("GET /api/admin/path-mappings", s.requireAdmin(s.getPathMappings))
	mux.HandleFunc("POST /api/admin/path-mappings", s.requireAdmin(s.setPathMappings))
	mux.HandleFunc("POST /api/admin/path-mappings/test", s.requireAdmin(s.testPathMapping))

	// Emby-compatible playback surface (M2). Registered before the catch-all.
	mux.HandleFunc("POST /emby/Users/AuthenticateByName", s.embyAuthenticateByName)
	mux.HandleFunc("GET /emby/System/Info", s.requireAuth(s.embySystemInfo))
	mux.HandleFunc("GET /emby/Users", s.requireAdmin(s.embyUsers))
	mux.HandleFunc("GET /emby/Users/{id}", s.requireAuth(s.embyUser))
	mux.HandleFunc("GET /emby/Users/{id}/Views", s.requireAuth(s.embyViews))
	mux.HandleFunc("GET /emby/Users/{id}/Items", s.requireAuth(s.embyItems))
	mux.HandleFunc("GET /emby/Users/{id}/Items/Resume", s.requireAuth(s.embyResumeItems))
	mux.HandleFunc("GET /emby/Users/{id}/Items/{itemId}", s.requireAuth(s.embyItemDetail))
	mux.HandleFunc("POST /emby/Users/{id}/PlayedItems/{itemId}", s.requireAuth(func(w http.ResponseWriter, r *http.Request) { s.embyMarkPlayed(w, r, true) }))
	mux.HandleFunc("DELETE /emby/Users/{id}/PlayedItems/{itemId}", s.requireAuth(func(w http.ResponseWriter, r *http.Request) { s.embyMarkPlayed(w, r, false) }))
	mux.HandleFunc("POST /emby/Users/{id}/FavoriteItems/{itemId}", s.requireAuth(func(w http.ResponseWriter, r *http.Request) { s.embyMarkFavorite(w, r, true) }))
	mux.HandleFunc("DELETE /emby/Users/{id}/FavoriteItems/{itemId}", s.requireAuth(func(w http.ResponseWriter, r *http.Request) { s.embyMarkFavorite(w, r, false) }))
	mux.HandleFunc("GET /emby/Items/{id}", s.requireAuth(s.embyItemDetail))
	mux.HandleFunc("DELETE /emby/Items/{id}", s.requireAdmin(s.embyDeleteItem))
	mux.HandleFunc("GET /emby/Items/{id}/Images/{type}", s.requireAuth(s.itemImage))
	mux.HandleFunc("POST /emby/Items/{id}/PlaybackInfo", s.requireAuth(s.embyPlaybackInfo))
	mux.HandleFunc("POST /emby/Items/{id}/SyncMediaInfo", s.requireAdmin(s.syncMediaInfo))
	mux.HandleFunc("GET /emby/Videos/{id}/{file}", s.requireAuth(s.embyStream))
	mux.HandleFunc("GET /emby/Videos/{id}/{msid}/Subtitles/{idx}/{file}", s.requireAuth(s.embySubtitle))
	mux.HandleFunc("POST /emby/Sessions/Playing", s.requireAuth(func(w http.ResponseWriter, r *http.Request) { s.embySessionReport(w, r, 1) }))
	mux.HandleFunc("POST /emby/Sessions/Playing/Progress", s.requireAuth(func(w http.ResponseWriter, r *http.Request) { s.embySessionReport(w, r, 0) }))
	mux.HandleFunc("POST /emby/Sessions/Playing/Stopped", s.requireAuth(func(w http.ResponseWriter, r *http.Request) { s.embySessionReport(w, r, 2) }))

	emby := &embyapi.Handler{ServerName: d.ServerName, Version: d.Version, Unhandled: d.Unhandled}
	mux.Handle("/emby/", emby)
	mux.Handle("/System/Info/Public", emby)

	return s.rateLimit(mux)
}

type server struct {
	deps       Deps
	log        *slog.Logger
	scanMu     sync.Mutex
	scanning   map[string]bool
	scanTimers map[string]*time.Timer
	scrapeMu   sync.Mutex
	scrapeJobs map[string]*scrapeJob
	rateMode   string // reject | log
	trustProxy bool
}

func (s *server) rateLimit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cat := ratelimit.API
		path := r.URL.Path
		switch {
		case path == "/api/login" || path == "/api/setup":
			cat = ratelimit.Login
		case path == "/emby/Users/AuthenticateByName":
			cat = ratelimit.Auth
		case strings.HasPrefix(path, "/api/admin/"):
			cat = ratelimit.Admin
		case strings.HasPrefix(path, "/emby/Videos/"):
			cat = ratelimit.Playback
		case strings.Contains(path, "/images/") || strings.Contains(path, "/Images/"):
			cat = ratelimit.Image
		case strings.HasPrefix(path, "/api/libraries/") && strings.HasSuffix(path, "/items"),
			path == "/api/search", strings.HasPrefix(path, "/api/items/"),
			strings.HasPrefix(path, "/emby/Users/") && strings.Contains(path, "/Items"):
			cat = ratelimit.Browse
		}
		if !s.deps.Limiter.Allow(cat, s.clientIP(r)) {
			if s.rateMode == "log" {
				s.log.Warn("rate limit exceeded (log only)", "category", string(cat), "path", path)
			} else {
				w.Header().Set("Retry-After", "60")
				writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "rate limited"})
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// refreshRateSettings reloads rate-limit mode + proxy trust from settings.
func (s *server) refreshRateSettings() {
	if s.deps.Store == nil {
		return
	}
	st := s.deps.Store.Get()
	if v, _ := st.GetSetting(notify.SettingRateMode); v == "log" {
		s.rateMode = "log"
	} else {
		s.rateMode = "reject"
	}
	if v, _ := st.GetSetting(notify.SettingTrustProxy); v == "0" {
		s.trustProxy = false
	} else {
		s.trustProxy = true
	}
}

// clientIP resolves the caller IP, honoring X-Forwarded-For only when
// proxy trust is on (frp/no-IP deployments turn it off).
func (s *server) clientIP(r *http.Request) string {
	if s.trustProxy {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			return strings.TrimSpace(strings.Split(xff, ",")[0])
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (s *server) index(w http.ResponseWriter, r *http.Request) {
	data, err := staticFS.ReadFile("static/index.html")
	if err != nil {
		http.Error(w, "ui missing", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(data)
}

func (s *server) health(w http.ResponseWriter, r *http.Request) {
	required, _ := s.deps.Auth.SetupRequired()
	writeJSON(w, http.StatusOK, map[string]any{
		"status":         "ok",
		"version":        s.deps.Version,
		"setup_required": required,
	})
}

func (s *server) setupStatus(w http.ResponseWriter, r *http.Request) {
	required, err := s.deps.Auth.SetupRequired()
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"setup_required": required})
}

func (s *server) setup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Code     string `json:"code"`
		Username string `json:"username"`
		Password string `json:"password"`
		Database string `json:"database"`
		PGDSN    string `json:"pg_dsn"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	choice := req.Database
	if choice == "" {
		choice = "sqlite"
	}
	if choice != "sqlite" && choice != "builtin" && choice != "external" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "database must be sqlite, builtin or external"})
		return
	}
	if choice == "external" && req.PGDSN == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "external PostgreSQL requires pg_dsn"})
		return
	}
	if err := s.deps.Auth.VerifySetupCode(req.Code); err != nil {
		if errors.Is(err, auth.ErrSetupDone) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "setup already completed"})
			return
		}
		if errors.Is(err, auth.ErrBadCredentials) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "bad setup code"})
			return
		}
		writeErr(w, err)
		return
	}
	// Switch the backend first (starts built-in PostgreSQL when chosen),
	// then create the admin in the chosen database.
	if s.deps.SwitchDB != nil && choice != choiceOfKind(s.dbKind()) {
		if err := s.deps.SwitchDB(choice, req.PGDSN); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "database switch failed: " + err.Error()})
			return
		}
	}
	token, user, err := s.deps.Auth.CreateFirstAdmin(req.Username, req.Password, s.clientIP(r), r.UserAgent())
	if errors.Is(err, auth.ErrSetupDone) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "setup already completed"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	s.log.Info("setup completed, admin created", "user", user.Name, "database", s.dbKind())
	setSessionCookie(w, token)
	writeJSON(w, http.StatusOK, map[string]any{"token": token, "user": user, "database": s.dbKind()})
}

func (s *server) dbKind() string {
	if s.deps.DBKind != nil {
		return s.deps.DBKind()
	}
	return "sqlite"
}

func choiceOfKind(kind string) string {
	switch kind {
	case "postgres-builtin":
		return "builtin"
	case "postgres-external":
		return "external"
	default:
		return "sqlite"
	}
}

func (s *server) login(w http.ResponseWriter, r *http.Request) {
	ip := s.clientIP(r)
	if n, err := s.deps.Auth.RecentFailures(ip, 10*time.Minute); err == nil && n >= 10 {
		w.Header().Set("Retry-After", "600")
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many failed logins, try later"})
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	token, user, err := s.deps.Auth.Login(req.Username, req.Password, ip, r.UserAgent())
	if errors.Is(err, auth.ErrBadCredentials) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "bad username or password"})
		return
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	s.log.Info("login", "user", user.Name, "ip", ip)
	setSessionCookie(w, token)
	writeJSON(w, http.StatusOK, map[string]any{"token": token, "user": user})
}

func (s *server) logout(w http.ResponseWriter, r *http.Request) {
	if token := bearerToken(r); token != "" {
		s.deps.Auth.Logout(token)
	}
	http.SetCookie(w, &http.Cookie{Name: "hehe_session", Value: "", Path: "/", MaxAge: -1})
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *server) me(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"user": currentUser(r)})
}

func (s *server) adminStatus(w http.ResponseWriter, r *http.Request) {
	users, _ := s.deps.Store.Get().UserCount()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	writeJSON(w, http.StatusOK, map[string]any{
		"version":         s.deps.Version,
		"server_name":     s.deps.ServerName,
		"uptime_sec":      int64(time.Since(s.deps.StartedAt).Seconds()),
		"users":           users,
		"memory_limit_mb": memlimit.Current(),
		"heap_alloc_mb":   ms.HeapAlloc >> 20,
		"goroutines":      runtime.NumGoroutine(),
		"database":        s.dbKind(),
	})
}

func (s *server) listAPIKeys(w http.ResponseWriter, r *http.Request) {
	keys, err := s.deps.Auth.ListAPIKeys()
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"api_keys": keys})
}

func (s *server) createAPIKey(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	var by int64
	if u := currentUser(r); u != nil {
		by = u.ID
	}
	secret, key, err := s.deps.Auth.CreateAPIKey(req.Name, by)
	if err != nil {
		writeErr(w, err)
		return
	}
	s.log.Info("api key created", "name", req.Name, "prefix", key.Prefix)
	writeJSON(w, http.StatusOK, map[string]any{"api_key": secret, "key": key})
}

func (s *server) deleteAPIKey(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	if err := s.deps.Auth.DeleteAPIKey(id); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *server) downloadLogs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Disposition", `attachment; filename="hehe.log"`)
	if path := s.deps.Logs.LogFilePath(); path != "" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		http.ServeFile(w, r, path)
		return
	}
	// No file logging: dump the ring buffer.
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	for _, e := range s.deps.Logs.Recent("", "", 0) {
		w.Write([]byte(e.Time.Format("2006-01-02T15:04:05Z07:00") + " " + e.Level + " " + e.Module + " " + e.Message + "\n"))
	}
}

func (s *server) adminUnhandled(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"unhandled": s.deps.Unhandled.List()})
}

func (s *server) getMemoryLimit(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"memory_limit_mb": memlimit.Current()})
}

func (s *server) setMemoryLimit(w http.ResponseWriter, r *http.Request) {
	var req struct {
		MB int `json:"memory_limit_mb"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.MB < 128 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "memory_limit_mb must be >= 128"})
		return
	}
	if err := s.deps.Store.Get().SetSetting("memory_limit_mb", strconv.Itoa(req.MB)); err != nil {
		writeErr(w, err)
		return
	}
	memlimit.Apply(req.MB)
	s.log.Info("memory limit updated", "mb", req.MB)
	writeJSON(w, http.StatusOK, map[string]any{"memory_limit_mb": memlimit.Current()})
}

// --- auth middleware ---

func (s *server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, ok := s.authenticate(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "login required"})
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), userCtxKey, user)))
	}
}

func (s *server) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if key := apiKeyFrom(r); key != "" && s.deps.Auth.AuthenticateAPIKey(key) {
			next(w, r)
			return
		}
		user, ok := s.authenticate(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "login required"})
			return
		}
		if !user.IsAdmin {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "admin only"})
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), userCtxKey, user)))
	}
}

func (s *server) authenticate(r *http.Request) (*auth.User, bool) {
	token := bearerToken(r)
	if token == "" {
		return nil, false
	}
	user, err := s.deps.Auth.AuthenticateSession(token)
	if err == nil {
		return user, true
	}
	// API keys authenticate as a synthetic admin (tools like MoviePilot).
	if s.deps.Auth.AuthenticateAPIKey(token) {
		return &auth.User{ID: 0, Name: "api-key", IsAdmin: true}, true
	}
	return nil, false
}

func currentUser(r *http.Request) *auth.User {
	u, _ := r.Context().Value(userCtxKey).(*auth.User)
	return u
}

func bearerToken(r *http.Request) string {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		return strings.TrimPrefix(h, "Bearer ")
	}
	// Emby clients: Authorization: MediaBrowser ..., Token="xxx"
	if h := r.Header.Get("Authorization"); strings.Contains(h, "Token=") {
		part := h[strings.Index(h, "Token=")+len("Token="):]
		part = strings.Trim(part, ` "`)
		if i := strings.IndexAny(part, `",`); i >= 0 {
			part = part[:i]
		}
		if part != "" {
			return part
		}
	}
	if t := r.Header.Get("X-Emby-Token"); t != "" {
		return t
	}
	if c, err := r.Cookie("hehe_session"); err == nil {
		return c.Value
	}
	if t := r.URL.Query().Get("api_key"); t != "" {
		return t
	}
	return ""
}

func apiKeyFrom(r *http.Request) string {
	if k := r.Header.Get("X-HeHe-Api-Key"); k != "" {
		return k
	}
	if k := r.Header.Get("X-Emby-Token"); k != "" {
		return k
	}
	return r.URL.Query().Get("api_key")
}

func setSessionCookie(w http.ResponseWriter, token string) {
	http.SetCookie(w, &http.Cookie{
		Name: "hehe_session", Value: token, Path: "/",
		HttpOnly: true, SameSite: http.SameSiteLaxMode,
		MaxAge: 30 * 24 * 3600,
	})
}

// normalizeSort maps UI sort names to library sort keys.
func normalizeSort(s string) string {
	switch s {
	case "year_desc", "year":
		return "year"
	case "added", "created":
		return "created"
	case "rating":
		return "rating"
	default:
		return "name"
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, err error) {
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
}
