package web

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"

	"hehe-emby/internal/activity"
	"hehe-emby/internal/auth"
	"hehe-emby/internal/cover"
	"hehe-emby/internal/library"
	"hehe-emby/internal/plugins"
	"hehe-emby/internal/ratings"
)

// --- profile & prefs ---

func (s *server) changeOwnPassword(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	if user == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "login required"})
		return
	}
	var req struct {
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	if err := s.deps.Auth.ChangeOwnPassword(user.ID, req.CurrentPassword, req.NewPassword); err != nil {
		if errors.Is(err, auth.ErrBadCredentials) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "current password incorrect"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	s.emit(activity.TypeUserPasswordChanged, "", user.Name, "",
		map[string]any{"user_id": user.ID})
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *server) getPrefs(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	if user == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "login required"})
		return
	}
	prefs, err := s.deps.Auth.GetPrefs(user.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"prefs": prefs})
}

func (s *server) setPrefs(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	if user == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "login required"})
		return
	}
	var patch map[string]any
	if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	prefs, err := s.deps.Auth.SetPrefs(user.ID, patch)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"prefs": prefs})
}

// --- dynamic libraries ---

func (s *server) dynamicPreview(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Rules library.DynamicRules `json:"rules"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	items, total, err := s.deps.Library.ListItems(req.Rules.ToQuery(0, 24, 0))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "total": total})
}

// --- ratings ---

func (s *server) getRatingsSettings(w http.ResponseWriter, r *http.Request) {
	if s.deps.Ratings == nil {
		writeJSON(w, http.StatusOK, map[string]any{"douban_enabled": true, "mdblist_api_key_set": false})
		return
	}
	key := s.deps.Ratings.MDBListKey()
	masked := ""
	if len(key) > 4 {
		masked = "••••" + key[len(key)-4:]
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"douban_enabled":      s.deps.Ratings.DoubanEnabled(),
		"mdblist_api_key_set": key != "",
		"mdblist_api_key":     masked,
	})
}

func (s *server) setRatingsSettings(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DoubanEnabled *bool   `json:"douban_enabled"`
		MDBListKey    *string `json:"mdblist_api_key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	st := s.deps.Store.Get()
	if req.DoubanEnabled != nil {
		v := "1"
		if !*req.DoubanEnabled {
			v = "0"
		}
		st.SetSetting(ratings.SettingDoubanEnabled, v)
	}
	if req.MDBListKey != nil && len(*req.MDBListKey) > 0 && (*req.MDBListKey)[0] != 0xe2 { // ignore masked echo (•)
		st.SetSetting(ratings.SettingMDBListKey, *req.MDBListKey)
	}
	s.getRatingsSettings(w, r)
}

func (s *server) fetchItemRatings(w http.ResponseWriter, r *http.Request) {
	if s.deps.Ratings == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "ratings service unavailable"})
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	detail, err := s.deps.Library.GetItem(id, 0)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "item not found"})
		return
	}
	out, err := s.deps.Ratings.FetchForItem(detail.Item)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *server) fetchLibraryRatings(w http.ResponseWriter, r *http.Request) {
	if s.deps.Ratings == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "ratings service unavailable"})
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	key := "ratings:" + strconv.FormatInt(id, 10)
	s.scrapeMu.Lock()
	if j, ok := s.scrapeJobs[key]; ok && j.Running {
		s.scrapeMu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "ratings job already running"})
		return
	}
	job := &scrapeJob{Running: true}
	s.scrapeJobs[key] = job
	s.scrapeMu.Unlock()
	go func() {
		ok, failed, err := s.deps.Ratings.FetchLibrary(id, func(done, total, o, f int) {
			s.scrapeMu.Lock()
			job.Done, job.Total, job.Matched, job.Failed = done, total, o, f
			s.scrapeMu.Unlock()
		})
		s.scrapeMu.Lock()
		job.Running = false
		job.Matched, job.Failed = ok, failed
		if err != nil {
			job.Message = err.Error()
		}
		s.scrapeMu.Unlock()
	}()
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "started"})
}

func (s *server) ratingsStatus(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	s.scrapeMu.Lock()
	job := s.scrapeJobs["ratings:"+strconv.FormatInt(id, 10)]
	s.scrapeMu.Unlock()
	if job == nil {
		writeJSON(w, http.StatusOK, map[string]any{"running": false, "done": 0, "total": 0, "matched": 0, "failed": 0})
		return
	}
	writeJSON(w, http.StatusOK, job)
}

// --- covers ---

func (s *server) generateCover(w http.ResponseWriter, r *http.Request) {
	if s.deps.Cover == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "cover service unavailable"})
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	var req struct {
		Style *cover.Style `json:"style"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	if req.Style != nil {
		b, _ := json.Marshal(req.Style)
		s.deps.Library.SetCoverStyle(id, string(b))
	}
	// A manually uploaded cover is never overwritten by generation
	// unless the caller forces it (?force=1), which also clears the
	// manual flag.
	force := r.URL.Query().Get("force") == "1"
	if lib, err := s.deps.Library.GetLibrary(id); err == nil && lib.ManualCover && !force {
		writeJSON(w, http.StatusOK, map[string]any{"skipped": true, "manual_cover": true})
		return
	}
	path, err := s.deps.Cover.Generate(id)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if force {
		s.deps.Library.SetManualCover(id, false)
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "path": path, "manual_cover": false})
}

// uploadCover stores a manually uploaded library cover (multipart
// field "file") and flags manual_cover so generation skips it.
func (s *server) uploadCover(w http.ResponseWriter, r *http.Request) {
	if s.deps.Cover == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "cover service unavailable"})
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	if _, err := s.deps.Library.GetLibrary(id); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "library not found"})
		return
	}
	if err := r.ParseMultipartForm(20 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad multipart form: " + err.Error()})
		return
	}
	file, _, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "multipart field file required"})
		return
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, 20<<20))
	if err != nil {
		writeErr(w, err)
		return
	}
	path, err := s.deps.Cover.SaveManual(id, data)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := s.deps.Library.SetManualCover(id, true); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "path": path, "manual_cover": true})
}

func (s *server) libraryCover(w http.ResponseWriter, r *http.Request) {
	if s.deps.Cover == nil {
		http.NotFound(w, r)
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if !canSeeLibrary(currentUser(r), id) {
		http.NotFound(w, r)
		return
	}
	animated := r.URL.Query().Get("animated") == "1"
	p := s.deps.Cover.CoverPath(id, animated)
	if p == "" && animated {
		p = s.deps.Cover.CoverPath(id, false)
	}
	if p == "" {
		http.NotFound(w, r)
		return
	}
	http.ServeFile(w, r, p)
}

func (s *server) getCoverSettings(w http.ResponseWriter, r *http.Request) {
	url, _ := s.deps.Store.Get().GetSetting(cover.SettingFontURL)
	writeJSON(w, http.StatusOK, map[string]any{"font_url": url})
}

func (s *server) setCoverSettings(w http.ResponseWriter, r *http.Request) {
	var req struct {
		FontURL *string `json:"font_url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	if req.FontURL != nil {
		s.deps.Store.Get().SetSetting(cover.SettingFontURL, *req.FontURL)
	}
	s.getCoverSettings(w, r)
}

// --- fingerprint ---

func (s *server) detectMarkers(w http.ResponseWriter, r *http.Request) {
	if s.deps.Fingerprint == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "fingerprint service unavailable"})
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	detail, err := s.deps.Library.GetItem(id, 0)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "item not found"})
		return
	}
	seasonID := id
	if detail.Type == "episode" {
		seasonID = detail.ParentID
	} else if detail.Type == "series" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "detect per season: pass a season or episode id"})
		return
	}
	marked, err := s.deps.Fingerprint.DetectSeasonManual(seasonID)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"marked": marked})
}

// --- plugins ---

func (s *server) listPlugins(w http.ResponseWriter, r *http.Request) {
	if s.deps.Plugins == nil {
		writeJSON(w, http.StatusOK, map[string]any{"installed": []any{}, "available": []any{}})
		return
	}
	installed, _ := s.deps.Plugins.List()
	var available []plugins.RepoEntry
	if idx, err := s.deps.Plugins.RepoIndex(); err == nil {
		available = idx.Plugins
	}
	writeJSON(w, http.StatusOK, map[string]any{"installed": installed, "available": available})
}

func (s *server) installPlugin(w http.ResponseWriter, r *http.Request) {
	if s.deps.Plugins == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "plugin manager unavailable"})
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name required"})
		return
	}
	p, err := s.deps.Plugins.Install(req.Name)
	if err != nil {
		s.emit(activity.TypePluginError, "", actorName(r), req.Name,
			map[string]any{"name": req.Name, "error": err.Error(), "stage": "install"})
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	s.emit(activity.TypePluginInstalled, "", actorName(r), p.Name,
		map[string]any{"plugin_id": p.ID, "name": p.Name, "version": p.Version})
	writeJSON(w, http.StatusOK, map[string]any{"plugin": p})
}

func (s *server) setPluginEnabled(w http.ResponseWriter, r *http.Request) {
	if s.deps.Plugins == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "plugin manager unavailable"})
		return
	}
	name := r.PathValue("name")
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	if err := s.deps.Plugins.SetEnabled(name, req.Enabled); err != nil {
		s.emit(activity.TypePluginError, "", actorName(r), name,
			map[string]any{"name": name, "error": err.Error(), "stage": "enable"})
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	s.emit(activity.TypePluginUpdated, "", actorName(r), name,
		map[string]any{"name": name, "enabled": req.Enabled})
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *server) uninstallPlugin(w http.ResponseWriter, r *http.Request) {
	if s.deps.Plugins == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "plugin manager unavailable"})
		return
	}
	if err := s.deps.Plugins.Uninstall(r.PathValue("name")); err != nil {
		s.emit(activity.TypePluginError, "", actorName(r), r.PathValue("name"),
			map[string]any{"name": r.PathValue("name"), "error": err.Error(), "stage": "uninstall"})
		writeErr(w, err)
		return
	}
	s.emit(activity.TypePluginUninstalled, "", actorName(r), r.PathValue("name"),
		map[string]any{"name": r.PathValue("name")})
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *server) getPluginSettings(w http.ResponseWriter, r *http.Request) {
	st := s.deps.Store.Get()
	url, _ := st.GetSetting(plugins.SettingRepoURL)
	pub, _ := st.GetSetting(plugins.SettingRepoPubkey)
	writeJSON(w, http.StatusOK, map[string]any{"repo_url": url, "repo_pubkey": pub})
}

func (s *server) setPluginSettings(w http.ResponseWriter, r *http.Request) {
	var req struct {
		RepoURL    *string `json:"repo_url"`
		RepoPubkey *string `json:"repo_pubkey"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	st := s.deps.Store.Get()
	if req.RepoURL != nil {
		st.SetSetting(plugins.SettingRepoURL, *req.RepoURL)
	}
	if req.RepoPubkey != nil {
		st.SetSetting(plugins.SettingRepoPubkey, *req.RepoPubkey)
	}
	s.getPluginSettings(w, r)
}

// --- SyncMediaInfo (Emby-compatible mediainfo push) ---

func (s *server) syncMediaInfo(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil || !json.Valid(body) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
		return
	}
	detail, err := s.deps.Library.GetItem(id, 0)
	if err != nil || len(detail.Files) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "item or file not found"})
		return
	}
	// Extract a bitrate when recognizable (ffprobe format.bit_rate or Emby Bitrate).
	var probe struct {
		Format struct {
			BitRate string `json:"bit_rate"`
		} `json:"format"`
		MediaSources []struct {
			Bitrate int64 `json:"Bitrate"`
		} `json:"MediaSources"`
	}
	json.Unmarshal(body, &probe)
	var bitrate int64
	if probe.Format.BitRate != "" {
		bitrate, _ = strconv.ParseInt(probe.Format.BitRate, 10, 64)
	} else if len(probe.MediaSources) > 0 {
		bitrate = probe.MediaSources[0].Bitrate
	}
	if err := s.deps.Library.SetFileMediainfo(detail.Files[0].ID, string(body), bitrate); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

var _ = os.Getenv
