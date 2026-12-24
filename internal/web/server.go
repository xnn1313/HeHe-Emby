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

	"hehe-emby/internal/activity"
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
	ConfigDir   string // avatar storage under ConfigDir/avatars
	Auth        *auth.Service
	Library     *library.Service
	Scrape      *scrape.Service
	Ratings     *ratings.Service
	Cover       *cover.Service
	Fingerprint *fingerprint.Service
	Plugins     *plugins.Manager
	Scheduler   *scheduler.Service
	Activity    *activity.Service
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
const authCtxKey ctxKey = "auth-attempt"

// authAttempt carries the rate-limit middleware's authentication
// result downstream so requireAuth does not authenticate twice.
// attempted=false means the middleware did not try (no credential
// presented, or a login-class path); user is nil when attempted and
// the credential did not validate.
type authAttempt struct {
	attempted bool
	user      *auth.User
}

// NewHandler builds the full HTTP handler (UI + API + Emby stub).
func NewHandler(d Deps) http.Handler {
	s := &server{deps: d, log: d.Logs.Logger("web"),
		scanning: map[string]bool{}, scanTimers: map[string]*time.Timer{},
		scrapeJobs: map[string]*scrapeJob{},
		rateMode:   "reject", trustProxy: false}
	if s.deps.PlayState == nil {
		s.deps.PlayState = playstate.New()
	}
	if s.deps.Activity == nil && d.Store != nil {
		s.deps.Activity = activity.NewService(d.Store, nil)
	}
	// Batch 5: activity events drive notifications. Main also wires
	// this; doing it here keeps tests/embedders consistent.
	if s.deps.Activity != nil && s.deps.Notify != nil && s.deps.Activity.OnEvent == nil {
		s.deps.Activity.OnEvent = s.deps.Notify.HandleActivity
	}
	s.refreshRateSettings()
	s.loadRateConfig()
	s.applySavedLogLevels()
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
	mux.HandleFunc("POST /api/libraries/{id}/cover/upload", s.requireAdmin(s.uploadCover))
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
	mux.HandleFunc("POST /api/admin/tasks/runs/{id}/cancel", s.requireAdmin(s.adminCancelRun))
	mux.HandleFunc("GET /api/admin/activity", s.requireAdmin(s.adminActivity))
	mux.HandleFunc("GET /api/admin/login-failures", s.requireAdmin(s.adminLoginFailures))
	mux.HandleFunc("GET /api/admin/event-types", s.requireAdmin(s.eventTypes))
	mux.HandleFunc("PUT /api/admin/settings/notify/switches", s.requireAdmin(s.setNotifySwitches))
	mux.HandleFunc("GET /api/admin/webhooks", s.requireAdmin(s.listWebhooks))
	mux.HandleFunc("POST /api/admin/webhooks", s.requireAdmin(s.createWebhook))
	mux.HandleFunc("PUT /api/admin/webhooks/{id}", s.requireAdmin(s.updateWebhook))
	mux.HandleFunc("DELETE /api/admin/webhooks/{id}", s.requireAdmin(s.deleteWebhook))
	mux.HandleFunc("POST /api/admin/webhooks/{id}/test", s.requireAdmin(s.testWebhook))
	mux.HandleFunc("POST /api/admin/settings/notify/telegram/test", s.requireAdmin(s.testTelegram))
	s.registerBatch6Routes(mux)
	s.registerBatch7Routes(mux)
	s.registerBatch8Routes(mux)
	s.registerBatch9Routes(mux)
	s.registerBatch10PluginRoutes(mux)
	s.registerBatch10Routes(mux)
	mux.HandleFunc("GET /api/admin/metrics", s.requireAdmin(s.metrics))
	mux.HandleFunc("GET /api/admin/update-check", s.requireAdmin(s.updateCheck))
	mux.HandleFunc("GET /api/admin/now-playing", s.requireAdmin(s.nowPlaying))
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
	mux.HandleFunc("GET /api/admin/logs", s.requireAdmin(s.searchLogs))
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
	mux.HandleFunc("GET /api/admin/scrape/status", s.requireAdmin(s.scrapeAdminStatus))
	mux.HandleFunc("GET /api/admin/settings/scrape-schema", s.requireAdmin(s.getScrapeSchema))
	mux.HandleFunc("PUT /api/admin/settings/scrape-schema", s.requireAdmin(s.putScrapeSchema))
	mux.HandleFunc("GET /api/admin/scrape/unmatched", s.requireAdmin(s.scrapeUnmatched))
	mux.HandleFunc("POST /api/admin/scrape/unmatched/{id}/retry", s.requireAdmin(s.pendingIdentificationAction("retry")))
	mux.HandleFunc("POST /api/admin/scrape/unmatched/{id}/cancel", s.requireAdmin(s.pendingIdentificationAction("cancel")))
	mux.HandleFunc("GET /api/admin/scrape/probe-failures", s.requireAdmin(s.scrapeProbeFailures))
	mux.HandleFunc("POST /api/admin/scrape/probe-failures/clear", s.requireAdmin(s.scrapeProbeFailuresClear))
	mux.HandleFunc("POST /api/admin/scrape/probe-failures/{fileId}/retry", s.requireAdmin(s.scrapeProbeFailureRetry))
	mux.HandleFunc("DELETE /api/admin/scrape/probe-failures/{fileId}", s.requireAdmin(s.scrapeProbeFailureClear))
	mux.HandleFunc("GET /api/admin/self-check", s.requireAdmin(s.selfCheck))
	mux.HandleFunc("POST /api/admin/self-check/repair-mediainfo", s.requireAdmin(s.repairMediainfo))
	mux.HandleFunc("GET /api/admin/pending-identification", s.requireAdmin(s.pendingIdentification))
	mux.HandleFunc("POST /api/admin/pending-identification/{id}/retry", s.requireAdmin(s.pendingIdentificationAction("retry")))
	mux.HandleFunc("POST /api/admin/pending-identification/{id}/cancel", s.requireAdmin(s.pendingIdentificationAction("cancel")))

	// M1: libraries, browsing, images, scan notifications.
	mux.HandleFunc("GET /api/libraries", s.requireAuth(s.listLibraries))
	mux.HandleFunc("POST /api/libraries", s.requireAdmin(s.createLibrary))
	mux.HandleFunc("GET /api/libraries/{id}", s.requireAdmin(s.getLibrary))
	mux.HandleFunc("PUT /api/libraries/{id}", s.requireAdmin(s.updateLibrary))
	mux.HandleFunc("DELETE /api/libraries/{id}", s.requireAdmin(s.deleteLibrary))
	mux.HandleFunc("POST /api/libraries/order", s.requireAdmin(s.orderLibraries))
	mux.HandleFunc("POST /api/libraries/{id}/scan", s.requireAdmin(s.scanLibrary))
	mux.HandleFunc("GET /api/libraries/{id}/scan-runs", s.requireAdmin(s.scanRuns))
	mux.HandleFunc("GET /api/libraries/{id}/scan-status", s.requireAuth(s.scanStatus))
	mux.HandleFunc("GET /api/libraries/{id}/items", s.requireAuth(s.listItems))
	mux.HandleFunc("GET /api/items/{id}", s.requireAuth(s.getItem))
	mux.HandleFunc("DELETE /api/items/{id}", s.requireAuth(s.deleteItem)) // CanDelete checked in handler
	mux.HandleFunc("POST /api/items/{id}/scrape", s.requireAdmin(s.scrapeItem))
	mux.HandleFunc("POST /api/items/{id}/lock", s.requireAdmin(s.lockItem))
	mux.HandleFunc("POST /api/items/{id}/identify/search", s.requireAdmin(s.identifySearch))
	mux.HandleFunc("POST /api/items/{id}/identify", s.requireAdmin(s.identifyApply))
	mux.HandleFunc("GET /api/items/{id}/markers", s.requireAuth(s.getMarkers))
	mux.HandleFunc("POST /api/items/{id}/markers", s.requireAdmin(s.setMarker))
	mux.HandleFunc("DELETE /api/items/{id}/markers/{type}", s.requireAdmin(s.deleteMarker))
	mux.HandleFunc("GET /api/items/{id}/subtitles", s.requireAuth(s.itemSubtitles))
	mux.HandleFunc("POST /api/items/{id}/subtitles", s.requireAuth(s.uploadSubtitle)) // subtitle-management gate in handler
	mux.HandleFunc("DELETE /api/items/{id}/subtitles", s.requireAuth(s.deleteSubtitle))
	mux.HandleFunc("GET /api/people", s.requireAdmin(s.listPeople))
	mux.HandleFunc("GET /api/people/{id}", s.requireAuth(s.getPerson))
	mux.HandleFunc("POST /api/people/merge", s.requireAdmin(s.mergePeople))
	mux.HandleFunc("POST /api/people/dedupe", s.requireAdmin(s.dedupePeople))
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
	mux.HandleFunc("POST /emby/Users/{id}", s.requireAdmin(s.embyUpdateUser))
	mux.HandleFunc("POST /emby/Users/{id}/Policy", s.requireAdmin(s.embyUpdatePolicy))
	mux.HandleFunc("POST /emby/Users/{id}/Configuration", s.requireAuth(s.embyUpdateConfiguration))
	mux.HandleFunc("POST /emby/Users/{id}/Images/Primary", s.requireAuth(s.uploadAvatar))
	mux.HandleFunc("DELETE /emby/Users/{id}/Images/Primary", s.requireAuth(s.deleteAvatar))
	mux.HandleFunc("GET /emby/Users/{id}/Images/Primary", s.optionalAuth(s.userAvatar))
	mux.HandleFunc("POST /api/admin/users/{id}/avatar", s.requireAdmin(s.uploadAvatar))
	mux.HandleFunc("DELETE /api/admin/users/{id}/avatar", s.requireAdmin(s.deleteAvatar))
	mux.HandleFunc("GET /api/admin/settings/global-upload", s.requireAdmin(s.getGlobalUpload))
	mux.HandleFunc("POST /api/admin/settings/global-upload", s.requireAdmin(s.setGlobalUpload))
	mux.HandleFunc("GET /emby/Users/{id}", s.requireAuth(s.embyUser))
	mux.HandleFunc("GET /emby/Users/{id}/Views", s.requireAuth(s.embyViews))
	mux.HandleFunc("GET /emby/Users/{id}/Items", s.requireAuth(s.embyItems))
	mux.HandleFunc("GET /emby/Users/{id}/Items/Resume", s.requireAuth(s.embyResumeItems))
	mux.HandleFunc("GET /emby/Users/{id}/Items/{itemId}", s.requireAuth(s.embyItemDetail))
	mux.HandleFunc("POST /emby/Users/{id}/PlayedItems/{itemId}", s.requireAuth(func(w http.ResponseWriter, r *http.Request) { s.embyMarkPlayed(w, r, true) }))
	mux.HandleFunc("DELETE /emby/Users/{id}/PlayedItems/{itemId}", s.requireAuth(func(w http.ResponseWriter, r *http.Request) { s.embyMarkPlayed(w, r, false) }))
	mux.HandleFunc("POST /emby/Users/{id}/FavoriteItems/{itemId}", s.requireAuth(func(w http.ResponseWriter, r *http.Request) { s.embyMarkFavorite(w, r, true) }))
	mux.HandleFunc("DELETE /emby/Users/{id}/FavoriteItems/{itemId}", s.requireAuth(func(w http.ResponseWriter, r *http.Request) { s.embyMarkFavorite(w, r, false) }))
	mux.HandleFunc("GET /emby/Items/Counts", s.requireAuth(s.embyItemCounts))
	mux.HandleFunc("GET /emby/Shows/NextUp", s.requireAuth(s.embyNextUp))
	mux.HandleFunc("GET /emby/Shows/{id}/Seasons", s.requireAuth(s.embyShowSeasons))
	mux.HandleFunc("GET /emby/Shows/{id}/Episodes", s.requireAuth(s.embyShowEpisodes))
	mux.HandleFunc("GET /emby/Items/{id}", s.requireAuth(s.embyItemDetail))
	mux.HandleFunc("DELETE /emby/Items/{id}", s.requireAuth(s.embyDeleteItem)) // CanDelete checked in handler
	mux.HandleFunc("GET /emby/Items/{id}/Images/{type}", s.requireAuth(s.itemImage))
	mux.HandleFunc("POST /emby/Items/{id}/PlaybackInfo", s.requireAuth(s.embyPlaybackInfo))
	mux.HandleFunc("GET /emby/Items/{id}/PlaybackInfo", s.requireAuth(s.embyPlaybackInfo))
	mux.HandleFunc("GET /emby/Users/{userId}/Items/{itemId}/PlaybackInfo", s.requireAuth(s.embyPlaybackInfo))
	mux.HandleFunc("POST /emby/Users/{userId}/Items/{itemId}/PlaybackInfo", s.requireAuth(s.embyPlaybackInfo))
	mux.HandleFunc("POST /emby/Items/{id}/SyncMediaInfo", s.requireAdmin(s.syncMediaInfo))
	mux.HandleFunc("GET /emby/Videos/{id}/{file}", s.requireAuth(s.embyStream))
	// Defensive stream aliases: DirectStreamUrl is /Videos/... (no
	// /emby prefix, Nova form); clients may prepend their base path
	// (/emby/emby/Videos/...) or use it verbatim at root.
	for _, base := range []string{"", "/emby/emby"} {
		mux.HandleFunc("GET "+base+"/Videos/{id}/{file}", s.requireAuth(s.embyStream))
		mux.HandleFunc("GET "+base+"/videos/{id}/{file}", s.requireAuth(s.embyStream))
	}
	// Subtitle routes are anonymous GET/HEAD (Emby 4.10.3.0 alignment,
	// Nova 0.17.90/91): player kernels fetch them without headers. A
	// presented-but-invalid token still gets 401 (see optionalAuth).
	// {file} covers Stream.srt, Infuse's empty-format Stream. and bare
	// Stream; the legacy spelling inserts a start-ticks segment
	// (Subtitles/{index}/0/Stream.srt). Both /Videos and /Items
	// prefixes are registered, plus lowercase videos for VidHub.
	for _, base := range []string{"/emby", "", "/emby/emby"} {
		for _, prefix := range []string{"Videos", "videos", "Items", "items"} {
			mux.HandleFunc("GET "+base+"/"+prefix+"/{id}/{msid}/Subtitles/{idx}/{file}", s.optionalAuth(s.embySubtitle))
			mux.HandleFunc("GET "+base+"/"+prefix+"/{id}/{msid}/Subtitles/{idx}/{subidx}/{file}", s.optionalAuth(s.embySubtitle))
		}
	}
	// Some clients (VidHub) build lowercase stream URLs.
	mux.HandleFunc("GET /emby/videos/{id}/{file}", s.requireAuth(s.embyStream))
	mux.HandleFunc("GET /emby/Users/{id}/Items/Latest", s.requireAuth(s.embyLatestItems))
	mux.HandleFunc("GET /emby/Items/Latest", s.requireAuth(s.embyLatestItems))
	mux.HandleFunc("GET /emby/Items/{id}/Similar", s.requireAuth(s.embySimilarItems))
	mux.HandleFunc("POST /emby/Sessions/Playing", s.requireAuth(func(w http.ResponseWriter, r *http.Request) { s.embySessionReport(w, r, 1) }))
	mux.HandleFunc("POST /emby/Sessions/Playing/Progress", s.requireAuth(func(w http.ResponseWriter, r *http.Request) { s.embySessionReport(w, r, 0) }))
	mux.HandleFunc("POST /emby/Sessions/Playing/Stopped", s.requireAuth(func(w http.ResponseWriter, r *http.Request) { s.embySessionReport(w, r, 2) }))

	// Batch 2 protocol alignment routes.
	mux.HandleFunc("GET /emby/Items", s.requireAuth(s.embyItems))
	mux.HandleFunc("GET /emby/UserViews", s.requireAuth(s.embyViews))
	mux.HandleFunc("GET /emby/Users/{id}/UserViews", s.requireAuth(s.embyViews))
	mux.HandleFunc("GET /emby/Search/Hints", s.requireAuth(s.embySearchHints))
	mux.HandleFunc("GET /emby/Users/Public", s.embyUsersPublic)
	mux.HandleFunc("GET /emby/System/Ping", s.embySystemPing)
	mux.HandleFunc("POST /emby/System/Ping", s.embySystemPing)
	mux.HandleFunc("GET /emby/DisplayPreferences/{id}", s.requireAuth(s.embyDisplayPreferences))
	mux.HandleFunc("POST /emby/DisplayPreferences/{id}", s.requireAuth(s.embyDisplayPreferences))
	mux.HandleFunc("GET /emby/Branding/Configuration", s.embyBrandingConfiguration)
	mux.HandleFunc("GET /emby/Branding/Css", s.embyBrandingCss)
	mux.HandleFunc("GET /emby/Sessions", s.requireAuth(s.embySessions))
	mux.HandleFunc("POST /emby/Sessions/Capabilities", s.requireAuth(s.embySessionsCapabilities))
	mux.HandleFunc("POST /emby/Sessions/Capabilities/Full", s.requireAuth(s.embySessionsCapabilities))
	mux.HandleFunc("GET /emby/Genres", s.requireAuth(s.embyTagList("genre", "Genre")))
	mux.HandleFunc("GET /emby/Studios", s.requireAuth(s.embyTagList("studio", "Studio")))
	mux.HandleFunc("GET /emby/Persons", s.requireAuth(s.embyPersons))
	mux.HandleFunc("GET /emby/Persons/{id}", s.requireAuth(s.embyPersonDetail))
	mux.HandleFunc("POST /emby/Users/{id}/Items/{itemId}/UserData", s.requireAuth(s.embyUserDataWrite))
	mux.HandleFunc("DELETE /emby/Users/{id}/Items/{itemId}/UserData", s.requireAuth(s.embyUserDataWrite))
	mux.HandleFunc("GET /emby/Library/VirtualFolders", s.requireAdmin(s.embyVirtualFolders))
	mux.HandleFunc("GET /emby/Library/VirtualFolders/Query", s.requireAdmin(s.embyVirtualFoldersQuery))
	mux.HandleFunc("GET /emby/Library/SelectableMediaFolders", s.requireAdmin(s.embySelectableMediaFolders))
	mux.HandleFunc("GET /emby/Users/Query", s.requireAdmin(s.embyUsersQuery))
	mux.HandleFunc("POST /emby/Library/Refresh", s.requireAdmin(s.embyLibraryRefresh))
	mux.HandleFunc("GET /emby/System/Configuration", s.requireAdmin(s.embySystemConfiguration))
	mux.HandleFunc("GET /emby/Items/{id}/Images/{type}/{index}", s.requireAuth(s.itemImage))
	mux.HandleFunc("GET /emby/Persons/{id}/Images/{type}", s.requireAuth(s.embyPersonImage))
	mux.HandleFunc("GET /emby/Auth/Keys", s.requireAdmin(s.embyAuthKeys))
	mux.HandleFunc("GET /emby/Plugins", s.requireAdmin(s.embyPlugins))
	mux.HandleFunc("GET /emby/ScheduledTasks", s.requireAdmin(s.embyScheduledTasks))
	mux.HandleFunc("POST /emby/Auth/Keys", s.requireAdmin(s.embyAuthKeysCreate))
	mux.HandleFunc("DELETE /emby/Auth/Keys/{id}", s.requireAdmin(s.embyAuthKeysDelete))
	mux.HandleFunc("GET /emby/Users/{id}/FavoriteItems", s.requireAuth(s.embyFavoritePlayedList(true)))
	mux.HandleFunc("GET /emby/Users/{id}/PlayedItems", s.requireAuth(s.embyFavoritePlayedList(false)))

	emby := &embyapi.Handler{ServerName: d.ServerName, Version: d.Version, Unhandled: d.Unhandled}
	mux.Handle("/emby/", emby)
	mux.Handle("/System/Info/Public", emby)

	return s.rateLimit(embyCaseInsensitive(mux))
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
	// batch 5: update-check cache + ratelimit event throttle
	updateMu   sync.Mutex
	update     updateCache
	updateURL  string // overridable in tests
	rateEmitMu sync.Mutex
	rateEmitAt map[string]time.Time
}

// classifyRate maps a request path to its rate-limit category.
// Matching is case-insensitive: this middleware runs before
// embyCaseInsensitive canonicalizes the path, and lowercase client
// spellings (/emby/videos/...) used to fall through to the generic
// API bucket. Order matters: subtitles and images live under
// Items/Videos prefixes, PlaybackInfo under Items.
func classifyRate(path string) ratelimit.Category {
	p := strings.ToLower(path)
	switch {
	case p == "/api/login" || p == "/api/setup":
		return ratelimit.Login
	case p == "/emby/users/authenticatebyname":
		return ratelimit.Auth
	case strings.Contains(p, "/subtitles/"):
		return ratelimit.Subtitle
	case strings.Contains(p, "/images/") || strings.HasSuffix(p, "/image") ||
		strings.HasSuffix(p, "/cover"):
		return ratelimit.Image
	case strings.HasSuffix(p, "/playbackinfo"):
		return ratelimit.Playback
	case strings.Contains(p, "/videos/"):
		return ratelimit.Stream
	case strings.HasPrefix(p, "/api/admin/"):
		return ratelimit.Admin
	case p == "/emby/items" || strings.HasSuffix(p, "/items") ||
		strings.Contains(p, "/items/latest") || strings.Contains(p, "/items/resume") ||
		(strings.HasPrefix(p, "/api/libraries/") && strings.HasSuffix(p, "/items")):
		// Items paging is what full-library sync hammers.
		return ratelimit.Sync
	case strings.HasPrefix(p, "/emby/") || strings.HasPrefix(p, "/api/items/") ||
		strings.HasPrefix(p, "/api/libraries") || p == "/api/search" || p == "/api/facets" ||
		strings.HasPrefix(p, "/api/people"):
		return ratelimit.Browse
	default:
		return ratelimit.API
	}
}

// rateLimit enforces per-category token buckets (batch 4a).
// Authenticated requests are keyed by user/API-key + category at
// generous limits, so sync paging, poster walls, Range playback and
// subtitles are not harmed by shared-IP quotas; unauthenticated
// requests and login/setup stay on strict per-IP limits. The
// authentication done here is handed to requireAuth via context, so
// it costs no extra query versus authenticating in the handler.
func (s *server) rateLimit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cat := classifyRate(r.URL.Path)
		ip := s.clientIP(r)
		key := ip
		anon := true
		var user *auth.User
		if cat != ratelimit.Login && cat != ratelimit.Auth && len(credentialCandidates(r)) > 0 {
			var rateKey string
			var ok bool
			user, rateKey, ok = s.authenticateWithKey(r)
			r = r.WithContext(context.WithValue(r.Context(), authCtxKey,
				authAttempt{attempted: true, user: user}))
			if ok {
				// batch 7: key by user+IP so one account behind many
				// IPs and many accounts behind one NAT both bounded.
				key, anon = rateKey+"|"+ip, false
			}
		}
		cfg := ratelimit.GetConfig()
		dec := ratelimit.Decide(cat)
		exempt := ipWhitelisted(ip, cfg.Whitelist) ||
			(cfg.ExemptAdmin && user != nil && user.IsAdmin && user.APIKeyScope == "") ||
			(cfg.ExemptAPIKey && user != nil && user.APIKeyScope != "")
		if dec.Enabled && !exempt && s.deps.Limiter != nil {
			if ok, retry := s.deps.Limiter.AllowWithLimit(cat, key, anon, dec.Limit); !ok {
				mode := dec.Mode
				if s.rateMode == "log" {
					mode = "record"
				}
				ratelimit.RecordLimited(dec.SpecCat, key, ip, r.URL.Path, mode)
				if mode == "record" {
					s.log.Warn("rate limit exceeded (record only)", "category", dec.SpecCat, "path", r.URL.Path)
				} else {
					secs := int(retry.Seconds()) + 1
					if secs < 1 {
						secs = 1
					}
					s.emitRateLimited(cat, key, r.URL.Path)
					w.Header().Set("Retry-After", strconv.Itoa(secs))
					writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "rate limited"})
					return
				}
			} else {
				ratelimit.RecordAllowed(dec.SpecCat)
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
	// Default OFF: X-Forwarded-For is only honored when the admin has
	// explicitly enabled proxy trust (direct exposure + trusted XFF
	// would let anyone spoof IPs past rate limits / login lockout).
	s.trustProxy = false
	if v, _ := st.GetSetting(notify.SettingTrustProxy); v == "1" {
		s.trustProxy = true
	}
}

// clientIP resolves the caller IP, honoring X-Forwarded-For only when
// proxy trust is on (frp/no-IP deployments turn it off).
func (s *server) clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	// XFF honored only when the direct peer is a trusted proxy
	// (batch 7 CIDR list; empty list + trust_proxy = legacy any-peer).
	if s.isTrustedProxy(host) {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			return strings.TrimSpace(strings.Split(xff, ",")[0])
		}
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
		s.emit(activity.TypeAuthFailed, activity.SeverityWarn, req.Username, ip, map[string]any{"ip": ip, "client": "web"})
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "bad username or password"})
		return
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	if !s.loginGate(w, r, token, user, "") {
		return
	}
	s.log.Info("login", "user", user.Name, "ip", ip)
	s.emit(activity.TypeAuthLoginSuccess, "", user.Name, ip,
		map[string]any{"user_id": user.ID, "ip": ip, "client": "web"})
	setSessionCookie(w, token)
	writeJSON(w, http.StatusOK, map[string]any{"token": token, "user": user})
}

func (s *server) logout(w http.ResponseWriter, r *http.Request) {
	if u := currentUser(r); u != nil {
		s.emit(activity.TypeAuthLogout, "", u.Name, s.clientIP(r),
			map[string]any{"user_id": u.ID, "ip": s.clientIP(r), "client": "web"})
	}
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
		Name  string `json:"name"`
		Scope string `json:"scope"` // admin | readonly; empty = admin (historical default)
	}
	json.NewDecoder(r.Body).Decode(&req)
	var by int64
	if u := currentUser(r); u != nil {
		by = u.ID
	}
	secret, key, err := s.deps.Auth.CreateAPIKey(req.Name, by, req.Scope)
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
		user, ok := s.requestUser(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "login required"})
			return
		}
		// Readonly API keys may browse/stream but not mutate. PlaybackInfo
		// is a POST that only reads, so it stays allowed.
		if user.APIKeyScope == auth.APIKeyScopeReadonly &&
			r.Method != http.MethodGet && r.Method != http.MethodHead &&
			!strings.HasSuffix(r.URL.Path, "/PlaybackInfo") {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "readonly api key"})
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), userCtxKey, user)))
	}
}

// optionalAuth serves anonymous requests (subtitle routes) but rejects
// a presented credential that does not validate, so a stale/invalid
// token surfaces as 401 instead of silently downgrading to anonymous.
// A valid credential among several presented (e.g. repeated api_key)
// still authenticates. The session cookie alone does not count as a
// presented token here.
func (s *server) optionalAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !hasPresentedCredential(r) {
			// Cookie-only auth does not count as presented here
			// (historical behavior): serve truly anonymous even if
			// the rate-limit middleware resolved the cookie.
			next(w, r.WithContext(context.WithValue(r.Context(), userCtxKey, (*auth.User)(nil))))
			return
		}
		user, ok := s.requestUser(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid token"})
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), userCtxKey, user)))
	}
}

// hasPresentedCredential reports whether the request carries a token or
// api_key in a header or query parameter (cookie excluded).
func hasPresentedCredential(r *http.Request) bool {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") && strings.TrimSpace(strings.TrimPrefix(h, "Bearer ")) != "" {
		return true
	}
	if h := r.Header.Get("Authorization"); strings.Contains(h, "Token=") {
		part := h[strings.Index(h, "Token=")+len("Token="):]
		part = strings.Trim(part, ` "`)
		if i := strings.IndexAny(part, `",`); i >= 0 {
			part = part[:i]
		}
		if part != "" {
			return true
		}
	}
	if r.Header.Get("X-Emby-Token") != "" || r.Header.Get("X-HeHe-Api-Key") != "" {
		return true
	}
	for _, t := range r.URL.Query()["api_key"] {
		if t != "" {
			return true
		}
	}
	return false
}

func (s *server) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		for _, key := range credentialCandidates(r) {
			if scope, ok := s.deps.Auth.AuthenticateAPIKey(key); ok && scope == auth.APIKeyScopeAdmin {
				next(w, r.WithContext(context.WithValue(r.Context(), userCtxKey,
					&auth.User{ID: 0, Name: "api-key", IsAdmin: true, APIKeyScope: scope, EnableAllFolders: true, EnabledFolderIDs: []int64{}, EnableMediaPlayback: true, EnableContentDownloading: true, EnableContentDeletion: true, EnableAllDevices: true, EnabledDevices: []string{}, DeleteFolderIDs: []int64{}, EnableRemoteAccess: true, EnableUserPreferenceAccess: true, EnableSubtitleDownloading: true, EnableSubtitleManagement: true})))
				return
			}
		}
		user, ok := s.requestUser(r)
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

// requestUser resolves the caller, reusing the rate-limit
// middleware's authentication attempt when there was one.
func (s *server) requestUser(r *http.Request) (*auth.User, bool) {
	if att, ok := r.Context().Value(authCtxKey).(authAttempt); ok && att.attempted {
		return att.user, att.user != nil
	}
	user, _, ok := s.authenticateWithKey(r)
	return user, ok
}

// authenticateWithKey resolves presented credentials to a user plus
// its rate-limit bucket key ("user:<id>" / "apikey:<id>").
func (s *server) authenticateWithKey(r *http.Request) (*auth.User, string, bool) {
	// Try every presented credential: a stale repeated api_key must not
	// shadow a valid one.
	for _, token := range credentialCandidates(r) {
		if user, err := s.deps.Auth.AuthenticateSession(token); err == nil {
			return user, "user:" + strconv.FormatInt(user.ID, 10), true
		}
		// API keys authenticate as a synthetic user carrying the key's
		// scope (admin keys keep historical behavior; readonly are not).
		if keyID, scope, ok := s.deps.Auth.AuthenticateAPIKeyWithID(token); ok {
			return &auth.User{ID: 0, Name: "api-key", IsAdmin: scope == auth.APIKeyScopeAdmin, APIKeyScope: scope, EnableAllFolders: true, EnabledFolderIDs: []int64{}, EnableMediaPlayback: true, EnableContentDownloading: scope == auth.APIKeyScopeAdmin, EnableContentDeletion: scope == auth.APIKeyScopeAdmin, HidePlayedInLatest: true, EnableAllDevices: true, EnabledDevices: []string{}, DeleteFolderIDs: []int64{}, EnableRemoteAccess: true, EnableUserPreferenceAccess: true, EnableSubtitleDownloading: true, EnableSubtitleManagement: scope == auth.APIKeyScopeAdmin},
				"apikey:" + strconv.FormatInt(keyID, 10), true
		}
	}
	return nil, "", false
}

// credentialCandidates collects tokens from headers, cookie and every
// api_key query value, de-duplicated, in presentation order.
func credentialCandidates(r *http.Request) []string {
	var out []string
	seen := map[string]bool{}
	add := func(t string) {
		if t != "" && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	add(bearerTokenNoQuery(r))
	add(r.Header.Get("X-HeHe-Api-Key"))
	for _, t := range r.URL.Query()["api_key"] {
		add(t)
	}
	return out
}

func currentUser(r *http.Request) *auth.User {
	u, _ := r.Context().Value(userCtxKey).(*auth.User)
	return u
}

func bearerToken(r *http.Request) string {
	if t := bearerTokenNoQuery(r); t != "" {
		return t
	}
	return r.URL.Query().Get("api_key")
}

func bearerTokenNoQuery(r *http.Request) string {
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
	case "year_desc", "year_asc", "year":
		return "year"
	case "added", "created":
		return "created"
	case "rating":
		return "rating"
	case "premiere", "random", "dateplayed", "episode", "name":
		return s
	default:
		return "name"
	}
}

// sortDescParam maps the UI sort name + order param to SortDesc.
// nil keeps the sort key's historical default direction.
func sortDescParam(sortName, order string) *bool {
	switch order {
	case "asc":
		f := false
		return &f
	case "desc":
		t := true
		return &t
	}
	switch sortName {
	case "year_asc", "name":
		f := false
		return &f
	case "year_desc", "added", "created", "rating", "premiere", "dateplayed":
		t := true
		return &t
	}
	return nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, err error) {
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
}

// embyCaseInsensitive canonicalizes known Emby path segments and query
// keys so clients that vary case (/emby/users/1/items?parentid=...)
// still route. Unknown segments (ids, names) pass through untouched.
var embySegmentCanon = map[string]string{
	"emby": "emby", "users": "Users", "items": "Items", "videos": "Videos",
	"system": "System", "info": "Info", "public": "Public", "views": "Views",
	"userviews": "UserViews", "latest": "Latest", "resume": "Resume",
	"similar": "Similar", "counts": "Counts", "shows": "Shows",
	"nextup": "NextUp", "seasons": "Seasons", "episodes": "Episodes",
	"search": "Search", "hints": "Hints", "genres": "Genres",
	"studios": "Studios", "persons": "Persons",
	"displaypreferences": "DisplayPreferences", "branding": "Branding",
	"configuration": "Configuration", "css": "Css", "sessions": "Sessions",
	"capabilities": "Capabilities", "full": "Full", "playing": "Playing",
	"progress": "Progress", "stopped": "Stopped",
	"playbackinfo": "PlaybackInfo", "images": "Images",
	"subtitles": "Subtitles", "authenticatebyname": "AuthenticateByName",
	"playeditems": "PlayedItems", "favoriteitems": "FavoriteItems",
	"userdata": "UserData", "library": "Library",
	"virtualfolders": "VirtualFolders", "refresh": "Refresh",
	"selectablemediafolders": "SelectableMediaFolders", "query": "Query",
	"ping": "Ping", "me": "Me", "auth": "Auth", "keys": "Keys", "plugins": "Plugins", "scheduledtasks": "ScheduledTasks", "syncmediainfo": "SyncMediaInfo",
	"media": "Media", "updated": "Updated",
}

var embyQueryCanon = map[string]string{
	"parentid": "ParentId", "userid": "UserId", "limit": "Limit",
	"startindex": "StartIndex", "searchterm": "SearchTerm",
	"includeitemtypes": "IncludeItemTypes", "excludeitemtypes": "ExcludeItemTypes",
	"recursive": "Recursive", "filters": "Filters", "isplayed": "IsPlayed",
	"isfavorite": "IsFavorite", "isresumable": "IsResumable",
	"genreids": "GenreIds", "personids": "PersonIds", "years": "Years",
	"genres": "Genres", "studios": "Studios", "studioids": "StudioIds",
	"person": "Person", "sortby": "SortBy", "sortorder": "SortOrder",
	"tmdbid": "TmdbId", "imdbid": "ImdbId", "providerids": "ProviderIds",
	"providerid": "ProviderId", "persontmdbid": "PersonTmdbId",
	"personimdbid": "PersonImdbId", "personproviderids": "PersonProviderIds",
	"personproviderid": "PersonProviderId",
	"fields":           "Fields", "groupitems": "GroupItems", "seriesid": "SeriesId",
	"seasonid": "SeasonId", "client": "Client", "mediatypes": "MediaTypes",
	"includenextup": "IncludeNextUp", "enableimagetypes": "EnableImageTypes",
	"imagetypelimit": "ImageTypeLimit", "enableuserdata": "EnableUserData",
	"mediasourceid": "MediaSourceId", "playsessionid": "PlaySessionId",
	"static": "Static", "format": "Format",
}

// embyRootSegments are the capitalized Emby API roots real Emby also
// serves without the /emby prefix (MoviePilot calls /Users and
// /System/Info at the root). Single-segment lowercase spellings are
// frontend SPA routes (/library etc.) and must not be rewritten;
// multi-segment lowercase spellings whose second segment is a known
// Emby segment (/system/info, /users/query,
// /library/selectablemediafolders) are API calls and route too.
var embyRootSegments = map[string]bool{
	"Users": true, "System": true, "Library": true, "Items": true,
	"Shows": true, "Sessions": true, "Persons": true, "Genres": true,
	"Studios": true, "Search": true, "DisplayPreferences": true,
	"Branding": true, "Auth": true, "Plugins": true,
	"ScheduledTasks": true, "UserViews": true,
}

func embyCaseInsensitive(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if seg, rest, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/"); embyRootSegments[seg] {
			path = "/emby" + path
			r.URL.Path = path
		} else if canon, ok := embySegmentCanon[strings.ToLower(seg)]; ok && embyRootSegments[canon] && rest != "" {
			// Lowercase root alias: only when the second segment is a
			// known Emby segment, so SPA routes like /library/{id}
			// (unknown second segment) stay untouched.
			if second, _, _ := strings.Cut(rest, "/"); embySegmentCanon[strings.ToLower(second)] != "" {
				path = "/emby" + path
				r.URL.Path = path
			}
		}
		lower := strings.ToLower(path)
		if strings.HasPrefix(lower, "/emby/") || strings.HasPrefix(lower, "/system/") {
			segs := strings.Split(path, "/")
			changed := false
			for i, seg := range segs {
				if canon, ok := embySegmentCanon[strings.ToLower(seg)]; ok && canon != seg {
					// Keep lowercase videos/items subtitle+stream
					// spellings working: canonical forms route too.
					segs[i] = canon
					changed = true
				}
			}
			if changed {
				r.URL.Path = strings.Join(segs, "/")
			}
			if r.URL.RawQuery != "" {
				q := r.URL.Query()
				qChanged := false
				for k, vs := range q {
					if canon, ok := embyQueryCanon[strings.ToLower(k)]; ok && canon != k {
						if _, exists := q[canon]; !exists {
							q[canon] = vs
						}
						delete(q, k)
						qChanged = true
					}
				}
				if qChanged {
					r.URL.RawQuery = q.Encode()
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// emitRateLimited records ratelimit.blocked at most once a minute
// per key+category so a flood cannot drown the activity stream.
func (s *server) emitRateLimited(cat ratelimit.Category, key, path string) {
	k := string(cat) + "|" + key
	s.rateEmitMu.Lock()
	if s.rateEmitAt == nil {
		s.rateEmitAt = map[string]time.Time{}
	}
	last := s.rateEmitAt[k]
	if time.Since(last) < time.Minute {
		s.rateEmitMu.Unlock()
		return
	}
	s.rateEmitAt[k] = time.Now()
	s.rateEmitMu.Unlock()
	s.emit(activity.TypeRateLimitBlocked, "", key, path,
		map[string]any{"ip": key, "path": path, "category": string(cat)})
}

// emit records one activity event (batch-0 foundation). Nil-safe and
// non-blocking; drops are counted by the activity service.
func (s *server) emit(typ, severity, actor, target string, payload any) {
	if s.deps.Activity != nil {
		s.deps.Activity.Emit(typ, severity, actor, target, payload)
	}
}
