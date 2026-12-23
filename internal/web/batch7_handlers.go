package web

// Batch 7 ops: selective backup + pending restore banner, log
// levels/search/files, rate-limit config/status, system settings.

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"hehe-emby/internal/activity"
	"hehe-emby/internal/backup"
	"hehe-emby/internal/logging"
	"hehe-emby/internal/memlimit"
	"hehe-emby/internal/notify"
	"hehe-emby/internal/ratelimit"
)

const (
	settingBackupCategories = "backup_categories"
	settingBackupKeepDays   = "backup_keep_days"
	settingRateConfig       = "ratelimit_config_v7"
	settingTrustedProxies   = "trusted_proxies"
	settingLogLevels        = "log_levels_v7"
	settingLogBuffer        = "log_buffer_size"
	settingUploadBurst      = "global_upload_burst_mb"
	settingUploadConcurrent = "global_upload_concurrent"
	settingUploadAPIKey     = "global_upload_count_apikey"
)

func (s *server) registerBatch7Routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/admin/backups/categories", s.requireAdmin(s.backupCategories))
	mux.HandleFunc("GET /api/admin/backups/pending", s.requireAdmin(s.backupPending))
	mux.HandleFunc("DELETE /api/admin/backups/pending", s.requireAdmin(s.backupCancelPending))
	mux.HandleFunc("GET /api/admin/backups/{name}/verify", s.requireAdmin(s.backupVerify))
	mux.HandleFunc("GET /api/admin/backups/{name}/detail", s.requireAdmin(s.backupDetail))
	mux.HandleFunc("GET /api/admin/logs/levels", s.requireAdmin(s.logLevels))
	mux.HandleFunc("PUT /api/admin/logs/levels", s.requireAdmin(s.setLogLevels))
	mux.HandleFunc("GET /api/admin/logs/files", s.requireAdmin(s.logFiles))
	mux.HandleFunc("POST /api/admin/logs/rotate", s.requireAdmin(s.logRotate))
	mux.HandleFunc("GET /api/admin/logs/files/{name}", s.requireAdmin(s.logFileDownload))
	mux.HandleFunc("DELETE /api/admin/logs/files/{name}", s.requireAdmin(s.logFileDelete))
	mux.HandleFunc("GET /api/admin/ratelimit", s.requireAdmin(s.rateLimitGet))
	mux.HandleFunc("PUT /api/admin/ratelimit", s.requireAdmin(s.rateLimitPut))
	mux.HandleFunc("GET /api/admin/ratelimit/status", s.requireAdmin(s.rateLimitStatus))
	mux.HandleFunc("POST /api/admin/ratelimit/unlock", s.requireAdmin(s.rateLimitUnlock))
	mux.HandleFunc("GET /api/admin/system", s.requireAdmin(s.systemGet))
	mux.HandleFunc("PUT /api/admin/system", s.requireAdmin(s.systemPut))
}

// --- backup ---

func (s *server) backupCategories(w http.ResponseWriter, r *http.Request) {
	st := s.deps.Store.Get()
	saved, _ := st.GetSetting(settingBackupCategories)
	var cats []string
	json.Unmarshal([]byte(saved), &cats)
	if len(cats) == 0 {
		cats = backup.AllCategoryKeys()
	}
	keepDays := 0
	if v, _ := st.GetSetting(settingBackupKeepDays); v != "" {
		keepDays, _ = strconv.Atoi(v)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"categories": backup.Categories, "selected": cats, "keep_days": keepDays,
	})
}

// createSelectiveBackup exports category tables then writes archive.
func (s *server) createSelectiveBackup(cats []string, trigger string, keep, keepDays int) (*backup.Info, error) {
	norm, err := backup.NormalizeCategories(cats)
	if err != nil {
		return nil, err
	}
	st := s.deps.Store.Get()
	tables := map[string][]byte{}
	counts := map[string]int64{}
	for _, cat := range norm {
		c, _ := backup.CategoryByKey(cat)
		if len(c.Tables) == 0 {
			continue
		}
		data, n, err := st.ExportTables(c.Tables)
		if err != nil {
			return nil, err
		}
		tables[cat] = data
		counts[cat] = n
	}
	return s.deps.Backup.CreateSelective(backup.CreateOptions{
		Categories: norm, Trigger: trigger, Keep: keep, KeepDays: keepDays,
		Tables: tables, RowCounts: counts,
	})
}

func (s *server) backupPending(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"pending":     backup.PendingRestoreInfo(s.deps.ConfigDir),
		"last_result": backup.ReadRestoreResult(s.deps.ConfigDir),
	})
}

func (s *server) backupCancelPending(w http.ResponseWriter, r *http.Request) {
	cancelled := s.deps.Backup.CancelPendingRestore()
	writeJSON(w, http.StatusOK, map[string]any{"cancelled": cancelled})
}

func (s *server) backupVerify(w http.ResponseWriter, r *http.Request) {
	p, err := s.deps.Backup.Path(r.PathValue("name"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	rep, err := backup.Verify(p)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

func (s *server) backupDetail(w http.ResponseWriter, r *http.Request) {
	p, err := s.deps.Backup.Path(r.PathValue("name"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	m, err := backup.ReadManifest(p)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	rep, _ := backup.Verify(p)
	valid := rep != nil && rep.OK
	writeJSON(w, http.StatusOK, map[string]any{"manifest": m, "valid": valid, "verify": rep})
}

// --- logs ---

func (s *server) logLevels(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"global": s.deps.Logs.GlobalLevel(), "modules": s.deps.Logs.Levels(),
		"buffer_size": s.deps.Logs.BufferSize(), "file": s.deps.Logs.FileConfig(),
	})
}

func (s *server) setLogLevels(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Global     *string           `json:"global"`
		Modules    map[string]string `json:"modules"`
		BufferSize *int              `json:"buffer_size"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	valid := map[string]bool{"debug": true, "info": true, "warn": true, "error": true, "": true}
	if req.Global != nil {
		if !valid[*req.Global] || *req.Global == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad global level"})
			return
		}
		s.deps.Logs.SetGlobalLevel(*req.Global)
	}
	for mod, lvl := range req.Modules {
		if !valid[lvl] {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad level for " + mod})
			return
		}
		s.deps.Logs.SetModuleLevel(mod, lvl)
	}
	if req.BufferSize != nil {
		s.deps.Logs.SetBufferSize(*req.BufferSize)
	}
	// persist
	st := s.deps.Store.Get()
	overrides := map[string]string{}
	for _, li := range s.deps.Logs.Levels() {
		if li.Override {
			overrides[li.Module] = li.Level
		}
	}
	data, _ := json.Marshal(map[string]any{"global": s.deps.Logs.GlobalLevel(), "modules": overrides})
	st.SetSetting(settingLogLevels, string(data))
	st.SetSetting(settingLogBuffer, strconv.Itoa(s.deps.Logs.BufferSize()))
	s.logLevels(w, r)
}

// applySavedLogLevels restores persisted levels at startup.
func (s *server) applySavedLogLevels() {
	if s.deps.Store == nil || s.deps.Logs == nil {
		return
	}
	st := s.deps.Store.Get()
	if v, _ := st.GetSetting(settingLogLevels); v != "" {
		var saved struct {
			Global  string            `json:"global"`
			Modules map[string]string `json:"modules"`
		}
		if json.Unmarshal([]byte(v), &saved) == nil {
			if saved.Global != "" {
				s.deps.Logs.SetGlobalLevel(saved.Global)
			}
			for mod, lvl := range saved.Modules {
				s.deps.Logs.SetModuleLevel(mod, lvl)
			}
		}
	}
	if v, _ := st.GetSetting(settingLogBuffer); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			s.deps.Logs.SetBufferSize(n)
		}
	}
}

func (s *server) logFiles(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"files": s.deps.Logs.Files(), "config": s.deps.Logs.FileConfig(),
	})
}

func (s *server) logRotate(w http.ResponseWriter, r *http.Request) {
	if err := s.deps.Logs.RotateNow(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	s.logFiles(w, r)
}

func (s *server) logFileDownload(w http.ResponseWriter, r *http.Request) {
	p, err := s.deps.Logs.FilePath(r.PathValue("name"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	s.emit(activity.TypeSystemStarted, "", actorName(r), "log-download",
		map[string]any{"file": r.PathValue("name"), "ip": s.clientIP(r), "audit": "log_download"})
	w.Header().Set("Content-Disposition", "attachment; filename="+r.PathValue("name"))
	http.ServeFile(w, r, p)
}

func (s *server) logFileDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.deps.Logs.DeleteFile(r.PathValue("name")); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// searchLogs serves GET /api/admin/logs with q/cursor (batch 7) and
// falls back to the legacy module/level/limit shape.
func (s *server) searchLogs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	var before time.Time
	if c := q.Get("cursor"); c != "" {
		if ns, err := strconv.ParseInt(c, 10, 64); err == nil && ns > 0 {
			before = time.Unix(0, ns)
		}
	}
	res := s.deps.Logs.Search(logging.SearchQuery{
		Module: q.Get("module"), Level: q.Get("level"),
		Keyword: q.Get("q"), Before: before, Limit: limit,
	})
	// Legacy shape: logs chronological. With q/cursor keep newest-first.
	logs := res.Entries
	if q.Get("q") == "" && q.Get("cursor") == "" {
		for i, j := 0, len(logs)-1; i < j; i, j = i+1, j-1 {
			logs[i], logs[j] = logs[j], logs[i]
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"logs": logs, "next_cursor": res.NextCursor,
	})
}

// --- rate limit ---

func (s *server) loadRateConfig() ratelimit.Config {
	cfg := ratelimit.DefaultConfig()
	if s.deps.Store != nil {
		if v, _ := s.deps.Store.Get().GetSetting(settingRateConfig); v != "" {
			json.Unmarshal([]byte(v), &cfg)
		}
		// legacy global mode maps to all categories when no v7 config
		if v, _ := s.deps.Store.Get().GetSetting(settingRateConfig); v == "" {
			if m, _ := s.deps.Store.Get().GetSetting(notify.SettingRateMode); m == "log" {
				for k, cc := range cfg.Categories {
					cc.Mode = "record"
					cfg.Categories[k] = cc
				}
			}
		}
	}
	cfg.Normalize()
	ratelimit.SetConfig(cfg)
	return cfg
}

func (s *server) rateLimitGet(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"config": ratelimit.GetConfig(), "categories": ratelimit.SpecCategories,
		"trusted_proxies": s.trustedProxies(),
	})
}

func (s *server) rateLimitPut(w http.ResponseWriter, r *http.Request) {
	var cfg ratelimit.Config
	if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	for _, ip := range cfg.Whitelist {
		if net.ParseIP(ip) == nil {
			if _, _, err := net.ParseCIDR(ip); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad whitelist entry " + ip})
				return
			}
		}
	}
	cfg.Normalize()
	data, _ := json.Marshal(cfg)
	if err := s.deps.Store.Get().SetSetting(settingRateConfig, string(data)); err != nil {
		writeErr(w, err)
		return
	}
	ratelimit.SetConfig(cfg)
	s.rateLimitGet(w, r)
}

func (s *server) rateLimitStatus(w http.ResponseWriter, r *http.Request) {
	stats, recent, ips := ratelimit.StatsSnapshot()
	loopback := false
	ip := s.clientIP(r)
	if parsed := net.ParseIP(ip); parsed != nil && parsed.IsLoopback() {
		loopback = true
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"stats": stats, "recent": recent, "ip_hits": ips,
		"buckets":   s.deps.Limiter.BucketKeys(200),
		"client_ip": ip, "loopback_warning": loopback,
		"trust_proxy": s.trustProxy, "trusted_proxies": s.trustedProxies(),
	})
}

func (s *server) rateLimitUnlock(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Key string `json:"key"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	n := s.deps.Limiter.Unlock(req.Key)
	writeJSON(w, http.StatusOK, map[string]any{"cleared": n})
}

// trustedProxies parses the CIDR list setting.
func (s *server) trustedProxies() []string {
	if s.deps.Store == nil {
		return []string{}
	}
	v, _ := s.deps.Store.Get().GetSetting(settingTrustedProxies)
	if strings.TrimSpace(v) == "" {
		return []string{}
	}
	var out []string
	for _, part := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == '\n' || r == ' ' }) {
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

// isTrustedProxy reports whether ip is in the trusted CIDR list
// (empty list + trust_proxy on = trust any peer, legacy behavior).
func (s *server) isTrustedProxy(ip string) bool {
	list := s.trustedProxies()
	if len(list) == 0 {
		return s.trustProxy
	}
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return false
	}
	for _, entry := range list {
		if entry == ip {
			return true
		}
		if _, cidr, err := net.ParseCIDR(entry); err == nil && cidr.Contains(parsed) {
			return true
		}
	}
	return false
}

func ipWhitelisted(ip string, whitelist []string) bool {
	parsed := net.ParseIP(ip)
	for _, entry := range whitelist {
		if entry == ip {
			return true
		}
		if parsed != nil {
			if _, cidr, err := net.ParseCIDR(entry); err == nil && cidr.Contains(parsed) {
				return true
			}
		}
	}
	return false
}

// --- system ---

func (s *server) systemGet(w http.ResponseWriter, r *http.Request) {
	st := s.deps.Store.Get()
	get := func(k string) string { v, _ := st.GetSetting(k); return v }
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	// state persistence: what survives restart and where
	persist := []map[string]any{}
	for _, p := range []struct{ name, path string }{
		{"数据库", filepath.Join(s.deps.ConfigDir, "hehe.db")},
		{"配置", filepath.Join(s.deps.ConfigDir, "config.json")},
		{"备份目录", filepath.Join(s.deps.ConfigDir, "backups")},
		{"元数据", filepath.Join(s.deps.ConfigDir, "metadata")},
		{"图片缓存", filepath.Join(s.deps.ConfigDir, "imagecache")},
		{"日志", filepath.Join(s.deps.ConfigDir, "logs")},
	} {
		_, err := os.Stat(p.path)
		persist = append(persist, map[string]any{"name": p.name, "path": p.path, "exists": err == nil})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version": s.deps.Version, "database": s.dbKind(),
		"uptime_sec":           int64(time.Since(s.deps.StartedAt).Seconds()),
		"trust_proxy":          s.trustProxy,
		"trusted_proxies":      s.trustedProxies(),
		"global_upload_mbps":   s.deps.Auth.GlobalUploadLimitMbps(),
		"upload_burst_mb":      atoiOr(get(settingUploadBurst), 0),
		"upload_concurrent":    atoiOr(get(settingUploadConcurrent), 0),
		"upload_count_apikey":  get(settingUploadAPIKey) == "1",
		"session_ttl_days":     s.deps.Auth.SessionTTLDays(),
		"session_max_per_user": s.deps.Auth.SessionMaxPerUser(),
		"memory": map[string]any{
			"alloc_mb": ms.Alloc >> 20, "sys_mb": ms.Sys >> 20,
			"limit_mb": memlimit.Current(), "limit_source": memlimitSource(get),
			"note": "只展示生效值，不做手动钳制",
		},
		"persistence":     persist,
		"pending_restore": backup.PendingRestoreInfo(s.deps.ConfigDir),
		"last_restore":    backup.ReadRestoreResult(s.deps.ConfigDir),
		"config_dir":      s.deps.ConfigDir,
		"_fmt":            fmt.Sprint(),
	})
}

func memlimitSource(get func(string) string) string {
	if get(notify.SettingMemoryLimit) != "" {
		return "settings"
	}
	return "config/default"
}

func atoiOr(v string, def int) int {
	if n, err := strconv.Atoi(v); err == nil {
		return n
	}
	return def
}

func (s *server) systemPut(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TrustProxy        *bool    `json:"trust_proxy"`
		TrustedProxies    []string `json:"trusted_proxies"`
		GlobalUploadMbps  *int     `json:"global_upload_mbps"`
		UploadBurstMB     *int     `json:"upload_burst_mb"`
		UploadConcurrent  *int     `json:"upload_concurrent"`
		UploadCountAPIKey *bool    `json:"upload_count_apikey"`
		SessionTTLDays    *int     `json:"session_ttl_days"`
		SessionMaxPerUser *int     `json:"session_max_per_user"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	st := s.deps.Store.Get()
	if req.TrustProxy != nil {
		st.SetSetting(notify.SettingTrustProxy, boolStr(*req.TrustProxy))
	}
	if req.TrustedProxies != nil {
		for _, e := range req.TrustedProxies {
			if net.ParseIP(e) == nil {
				if _, _, err := net.ParseCIDR(e); err != nil {
					writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad trusted proxy " + e})
					return
				}
			}
		}
		st.SetSetting(settingTrustedProxies, strings.Join(req.TrustedProxies, ","))
	}
	if req.GlobalUploadMbps != nil {
		if err := s.deps.Auth.SetGlobalUploadLimitMbps(*req.GlobalUploadMbps); err != nil {
			writeErr(w, err)
			return
		}
	}
	if req.UploadBurstMB != nil {
		st.SetSetting(settingUploadBurst, strconv.Itoa(*req.UploadBurstMB))
	}
	if req.UploadConcurrent != nil {
		st.SetSetting(settingUploadConcurrent, strconv.Itoa(*req.UploadConcurrent))
	}
	if req.UploadCountAPIKey != nil {
		st.SetSetting(settingUploadAPIKey, boolStr(*req.UploadCountAPIKey))
	}
	if req.SessionTTLDays != nil {
		s.deps.Auth.SetSessionTTLDays(*req.SessionTTLDays)
	}
	if req.SessionMaxPerUser != nil {
		s.deps.Auth.SetSessionMaxPerUser(*req.SessionMaxPerUser)
	}
	s.refreshRateSettings()
	s.systemGet(w, r)
}
