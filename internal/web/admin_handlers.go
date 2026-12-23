package web

import (
	"encoding/json"
	"net/http"
	"net/http/pprof"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"hehe-emby/internal/auth"
	"hehe-emby/internal/memlimit"
	"hehe-emby/internal/notify"
	"hehe-emby/internal/scheduler"
)

// permFields carries library-permission fields shared by user
// create/update/batch requests.
type permFields struct {
	EnableAllFolders         *bool   `json:"enable_all_folders"`
	EnabledFolderIDs         []int64 `json:"enabled_folder_ids"`
	EnableMediaPlayback      *bool   `json:"enable_media_playback"`
	EnableContentDownloading *bool   `json:"enable_content_downloading"`
	EnableContentDeletion    *bool   `json:"enable_content_deletion"`
	UploadLimitMbps          *int    `json:"upload_limit_mbps"`
	HidePlayedInLatest       *bool   `json:"hide_played_in_latest"`
	MaxConcurrentPerm        *int    `json:"max_concurrent_perm"`
}

func (pf permFields) hasPerms() bool {
	return pf.EnableAllFolders != nil || pf.EnabledFolderIDs != nil ||
		pf.EnableMediaPlayback != nil || pf.EnableContentDownloading != nil ||
		pf.EnableContentDeletion != nil || pf.UploadLimitMbps != nil || pf.HidePlayedInLatest != nil
}

func (pf permFields) toUpdate() auth.UserUpdate {
	return auth.UserUpdate{
		EnableAllFolders: pf.EnableAllFolders, EnabledFolderIDs: pf.EnabledFolderIDs,
		EnableMediaPlayback:      pf.EnableMediaPlayback,
		EnableContentDownloading: pf.EnableContentDownloading,
		EnableContentDeletion:    pf.EnableContentDeletion,
		UploadLimitMbps:          pf.UploadLimitMbps,
		HidePlayedInLatest:       pf.HidePlayedInLatest,
		MaxConcurrent:            pf.MaxConcurrentPerm,
	}
}

// --- users (M4) ---

func (s *server) adminListUsers(w http.ResponseWriter, r *http.Request) {
	users, err := s.deps.Auth.ListUsers()
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"users": users})
}

func (s *server) adminCreateUser(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name     string `json:"name"`
		Password string `json:"password"`
		IsAdmin  bool   `json:"is_admin"`
		permFields
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	u, err := s.deps.Auth.CreateUser(req.Name, req.Password, req.IsAdmin)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if req.hasPerms() {
		if u2, err := s.deps.Auth.UpdateUser(u.ID, req.toUpdate()); err == nil {
			u = u2
		}
	}
	writeJSON(w, http.StatusCreated, map[string]any{"user": u})
}

func (s *server) adminUpdateUser(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	var req struct {
		Name          *string `json:"name"`
		IsAdmin       *bool   `json:"is_admin"`
		Disabled      *bool   `json:"disabled"`
		MaxConcurrent *int    `json:"max_concurrent"`
		Password      *string `json:"password"`
		permFields
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	up := req.toUpdate()
	up.Name, up.IsAdmin, up.Disabled = req.Name, req.IsAdmin, req.Disabled
	up.MaxConcurrent, up.Password = req.MaxConcurrent, req.Password
	u, err := s.deps.Auth.UpdateUser(id, up)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"user": u})
}

func (s *server) adminDeleteUser(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	if err := s.deps.Auth.DeleteUser(id); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) adminBatchUsers(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs           []int64 `json:"ids"`
		Action        string  `json:"action"` // enable | disable | make_admin | remove_admin | delete | permissions
		IsAdmin       *bool   `json:"is_admin"`
		Disabled      *bool   `json:"disabled"`
		IncludeAdmins bool    `json:"include_admins"`
		permFields
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	switch req.Action {
	case "enable":
		f := false
		req.Disabled = &f
	case "disable":
		t := true
		req.Disabled = &t
	case "make_admin":
		t := true
		req.IsAdmin = &t
	case "remove_admin":
		f := false
		req.IsAdmin = &f
	case "delete":
		n, _ := s.deps.Auth.BatchDeleteUsers(req.IDs)
		writeJSON(w, http.StatusOK, map[string]any{"affected": n})
		return
	case "permissions":
		// Batch library permissions; admins skipped unless opted in.
		n, _ := s.deps.Auth.BatchUpdatePermissions(req.IDs, req.toUpdate(), req.IncludeAdmins)
		writeJSON(w, http.StatusOK, map[string]any{"affected": n})
		return
	}
	n, _ := s.deps.Auth.BatchUpdateUsers(req.IDs, req.IsAdmin, req.Disabled)
	writeJSON(w, http.StatusOK, map[string]any{"affected": n})
}

func (s *server) adminImportUsers(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Users []auth.ImportEntry `json:"users"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	preview := r.URL.Query().Get("preview") == "1"
	created, skipped, err := s.deps.Auth.ImportUsers(req.Users, preview)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"preview": preview, "created": created, "skipped": skipped})
}

// --- sessions / devices ---

func (s *server) adminListSessions(w http.ResponseWriter, r *http.Request) {
	sessions, err := s.deps.Auth.ListSessions()
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": sessions, "playing": s.deps.PlayState.Counts()})
}

func (s *server) adminRevokeSession(w http.ResponseWriter, r *http.Request) {
	if err := s.deps.Auth.RevokeSession(r.PathValue("hash")); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) adminRevokeUserSessions(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	if err := s.deps.Auth.RevokeUserSessions(id); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- scheduler ---

func (s *server) adminListTasks(w http.ResponseWriter, r *http.Request) {
	tasks, err := s.deps.Scheduler.ListTasks()
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tasks": tasks})
}

func (s *server) adminCreateTask(w http.ResponseWriter, r *http.Request) {
	var t scheduler.Task
	if err := json.NewDecoder(r.Body).Decode(&t); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	created, err := s.deps.Scheduler.CreateTask(t)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"task": created})
}

func (s *server) adminUpdateTask(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	var t scheduler.Task
	if err := json.NewDecoder(r.Body).Decode(&t); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	if err := s.deps.Scheduler.UpdateTask(id, t); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "updated"})
}

func (s *server) adminDeleteTask(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	if err := s.deps.Scheduler.DeleteTask(id); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) adminRunTask(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	go s.deps.Scheduler.RunNow(id)
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "started"})
}

func (s *server) adminListRuns(w http.ResponseWriter, r *http.Request) {
	taskID, _ := strconv.ParseInt(r.URL.Query().Get("task_id"), 10, 64)
	runs, err := s.deps.Scheduler.ListRuns(taskID, 50)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": runs})
}

// --- backups ---

func (s *server) adminListBackups(w http.ResponseWriter, r *http.Request) {
	list, err := s.deps.Backup.List()
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"backups": list})
}

func (s *server) adminCreateBackup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IncludeMetadata *bool `json:"include_metadata"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	st := s.deps.Store.Get()
	meta := false
	if v, _ := st.GetSetting(notify.SettingBackupMeta); v == "1" {
		meta = true
	}
	if req.IncludeMetadata != nil {
		meta = *req.IncludeMetadata
	}
	keep := notify.DefaultBackupKeep
	if v, _ := st.GetSetting(notify.SettingBackupKeep); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			keep = n
		}
	}
	info, err := s.deps.Backup.Create(meta, keep)
	if err != nil {
		writeErr(w, err)
		return
	}
	if s.deps.Notify != nil {
		s.deps.Notify.Notify(notify.EventBackupDone, "备份完成", info.Name)
	}
	writeJSON(w, http.StatusCreated, map[string]any{"backup": info})
}

func (s *server) adminDownloadBackup(w http.ResponseWriter, r *http.Request) {
	p, err := s.deps.Backup.Path(r.PathValue("name"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Disposition", "attachment; filename="+r.PathValue("name"))
	http.ServeFile(w, r, p)
}

func (s *server) adminDeleteBackup(w http.ResponseWriter, r *http.Request) {
	if err := s.deps.Backup.Delete(r.PathValue("name")); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) adminUploadBackup(w http.ResponseWriter, r *http.Request) {
	file, header, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "file field required"})
		return
	}
	defer file.Close()
	info, err := s.deps.Backup.SaveUpload(header.Filename, file)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"backup": info})
}

func (s *server) adminStageRestore(w http.ResponseWriter, r *http.Request) {
	m, err := s.deps.Backup.StageRestore(r.PathValue("name"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":   "staged",
		"manifest": m,
		"note":     "restore applies on next restart; the previous database is kept as .prev",
	})
}

func (s *server) adminRestart(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "restarting"})
	go func() {
		time.Sleep(500 * time.Millisecond)
		os.Exit(0)
	}()
}

// --- notify settings ---

func (s *server) getNotifySettings(w http.ResponseWriter, r *http.Request) {
	tg := s.deps.Notify.TelegramConfig()
	tokenSet := tg.BotToken != ""
	tg.BotToken = ""
	writeJSON(w, http.StatusOK, map[string]any{
		"webhooks":           s.deps.Notify.Webhooks(),
		"telegram":           tg,
		"telegram_token_set": tokenSet,
	})
}

func (s *server) setNotifySettings(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Webhooks []notify.Webhook `json:"webhooks"`
		Telegram *struct {
			BotToken   *string  `json:"bot_token"`
			ChatID     string   `json:"chat_id"`
			Enabled    bool     `json:"enabled"`
			Categories []string `json:"categories"`
			QuietStart string   `json:"quiet_start"`
			QuietEnd   string   `json:"quiet_end"`
			BotEnabled *bool    `json:"bot_enabled"`
			Whitelist  []string `json:"whitelist"`
		} `json:"telegram"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	if req.Webhooks != nil {
		if err := s.deps.Notify.SetWebhooks(req.Webhooks); err != nil {
			writeErr(w, err)
			return
		}
	}
	if req.Telegram != nil {
		cur := s.deps.Notify.TelegramConfig()
		tg := notify.Telegram{
			BotToken: cur.BotToken, ChatID: req.Telegram.ChatID, Enabled: req.Telegram.Enabled,
			Categories: req.Telegram.Categories, QuietStart: req.Telegram.QuietStart, QuietEnd: req.Telegram.QuietEnd,
			BotEnabled: cur.BotEnabled, Whitelist: cur.Whitelist,
		}
		if req.Telegram.BotEnabled != nil {
			tg.BotEnabled = *req.Telegram.BotEnabled
		}
		if req.Telegram.Whitelist != nil {
			tg.Whitelist = req.Telegram.Whitelist
		}
		if req.Telegram.BotToken != nil && !strings.HasPrefix(*req.Telegram.BotToken, "•") {
			tg.BotToken = *req.Telegram.BotToken
		}
		if err := s.deps.Notify.SetTelegram(tg); err != nil {
			writeErr(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "saved"})
}

func (s *server) testNotify(w http.ResponseWriter, r *http.Request) {
	s.deps.Notify.Test()
	writeJSON(w, http.StatusOK, map[string]string{"status": "sent"})
}

// --- general settings ---

func (s *server) getGeneralSettings(w http.ResponseWriter, r *http.Request) {
	st := s.deps.Store.Get()
	get := func(k string) string { v, _ := st.GetSetting(k); return v }
	writeJSON(w, http.StatusOK, map[string]any{
		"auto_scrape_enabled":     get(notify.SettingAutoScrape) != "0",
		"backup_keep":             get(notify.SettingBackupKeep),
		"backup_include_metadata": get(notify.SettingBackupMeta) == "1",
		"ratelimit_mode":          s.rateMode,
		"trust_proxy":             s.trustProxy,
		"memory_limit_mb":         get(notify.SettingMemoryLimit),
	})
}

func (s *server) setGeneralSettings(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AutoScrape    *bool   `json:"auto_scrape_enabled"`
		BackupKeep    *int    `json:"backup_keep"`
		BackupMeta    *bool   `json:"backup_include_metadata"`
		RateMode      *string `json:"ratelimit_mode"`
		TrustProxy    *bool   `json:"trust_proxy"`
		MemoryLimitMB *int    `json:"memory_limit_mb"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	st := s.deps.Store.Get()
	set := func(k, v string) { st.SetSetting(k, v) }
	if req.AutoScrape != nil {
		set(notify.SettingAutoScrape, boolStr(*req.AutoScrape))
	}
	if req.BackupKeep != nil {
		set(notify.SettingBackupKeep, strconv.Itoa(*req.BackupKeep))
	}
	if req.BackupMeta != nil {
		set(notify.SettingBackupMeta, boolStr(*req.BackupMeta))
	}
	if req.RateMode != nil {
		set(notify.SettingRateMode, *req.RateMode)
	}
	if req.TrustProxy != nil {
		set(notify.SettingTrustProxy, boolStr(*req.TrustProxy))
	}
	if req.MemoryLimitMB != nil && *req.MemoryLimitMB > 0 {
		set(notify.SettingMemoryLimit, strconv.Itoa(*req.MemoryLimitMB))
		memlimit.Apply(*req.MemoryLimitMB)
	}
	s.refreshRateSettings()
	writeJSON(w, http.StatusOK, map[string]string{"status": "saved"})
}

func boolStr(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// --- diagnostics & logs ---

func (s *server) diagnostics(w http.ResponseWriter, r *http.Request) {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	out := map[string]any{
		"version":        s.deps.Version,
		"uptime_seconds": int64(time.Since(s.deps.StartedAt).Seconds()),
		"goroutines":     runtime.NumGoroutine(),
		"memory": map[string]any{
			"alloc_mb":     ms.Alloc >> 20,
			"sys_mb":       ms.Sys >> 20,
			"heap_objects": ms.HeapObjects,
			"gc_cycles":    ms.NumGC,
			"memory_limit": memlimit.Current(),
		},
		"database": s.deps.DBKind(),
		"playing":  s.deps.PlayState.Counts(),
	}
	if libs, err := s.deps.Library.ListLibraries(); err == nil {
		total := 0
		for _, l := range libs {
			total += l.ItemCount
		}
		out["libraries"] = len(libs)
		out["items"] = total
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *server) adminLogs(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	entries := s.deps.Logs.Recent(r.URL.Query().Get("module"), r.URL.Query().Get("level"), limit)
	writeJSON(w, http.StatusOK, map[string]any{"logs": entries})
}

// pprofIndex serves runtime profiles (admin only).
func (s *server) pprofIndex(w http.ResponseWriter, r *http.Request) {
	pprof.Index(w, r)
}

func (s *server) pprofProfile(w http.ResponseWriter, r *http.Request) {
	pprof.Profile(w, r)
}

func (s *server) pprofSymbol(w http.ResponseWriter, r *http.Request) {
	pprof.Symbol(w, r)
}

func (s *server) pprofTrace(w http.ResponseWriter, r *http.Request) {
	pprof.Trace(w, r)
}

func (s *server) pprofCmdline(w http.ResponseWriter, r *http.Request) {
	pprof.Cmdline(w, r)
}
