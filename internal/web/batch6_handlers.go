package web

// Batch 6 handlers: display preferences (site default + user override),
// brand, and browse settings. Storage: settings KV keys below for the
// site layer; the user layer lives in user prefs under "display".
// Route registration is intentionally left to server.go integration.

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"hehe-emby/internal/display"
)

const (
	settingDisplayDefaults = "display_defaults"
	settingBrand           = "brand"
	settingBrowse          = "browse_settings"
	prefsDisplayKey        = "display"
)

func (s *server) siteDisplay() display.Settings {
	raw, _ := s.deps.Store.Get().GetSetting(settingDisplayDefaults)
	out, _ := display.ParseSettings(raw)
	return out
}

func (s *server) userDisplay(userID int64) display.Settings {
	prefs, err := s.deps.Auth.GetPrefs(userID)
	if err != nil {
		return display.Settings{}
	}
	raw, ok := prefs[prefsDisplayKey]
	if !ok {
		return display.Settings{}
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return display.Settings{}
	}
	out, _ := display.ParseSettings(string(b))
	return out
}

// GET /api/me/display -> effective settings + per-field source layer.
func (s *server) getMyDisplay(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	if user == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "login required"})
		return
	}
	eff, src := display.Effective(s.siteDisplay(), s.userDisplay(user.ID))
	writeJSON(w, http.StatusOK, map[string]any{"display": eff, "sources": src})
}

// PUT /api/me/display -> replace the user layer (empty object = reset).
func (s *server) setMyDisplay(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	if user == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "login required"})
		return
	}
	var req display.Settings
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	if err := req.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	blob, err := display.Marshal(req)
	if err != nil {
		writeErr(w, err)
		return
	}
	var asMap map[string]any
	if err := json.Unmarshal([]byte(blob), &asMap); err != nil {
		writeErr(w, err)
		return
	}
	if _, err := s.deps.Auth.SetPrefs(user.ID, map[string]any{prefsDisplayKey: asMap}); err != nil {
		writeErr(w, err)
		return
	}
	eff, src := display.Effective(s.siteDisplay(), req)
	writeJSON(w, http.StatusOK, map[string]any{"display": eff, "sources": src})
}

// GET /api/admin/display-defaults (admin)
func (s *server) getDisplayDefaults(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"display": s.siteDisplay()})
}

// PUT /api/admin/display-defaults (admin)
func (s *server) setDisplayDefaults(w http.ResponseWriter, r *http.Request) {
	var req display.Settings
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	if err := req.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	blob, err := display.Marshal(req)
	if err != nil {
		writeErr(w, err)
		return
	}
	if err := s.deps.Store.Get().SetSetting(settingDisplayDefaults, blob); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"display": req})
}

func (s *server) brand() display.Brand {
	raw, _ := s.deps.Store.Get().GetSetting(settingBrand)
	var b display.Brand
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &b)
	}
	if b.ServerName == "" {
		b.ServerName = s.deps.ServerName
	}
	b.CustomCSS = display.SanitizeCSS(b.CustomCSS)
	return b
}

// GET /api/brand -> public, for the login page. Display fields only.
func (s *server) getBrand(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"brand": s.brand()})
}

// PUT /api/admin/brand (admin); custom CSS is sanitized before storing.
func (s *server) setBrand(w http.ResponseWriter, r *http.Request) {
	var req display.Brand
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	if err := req.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	req.CustomCSS = display.SanitizeCSS(req.CustomCSS)
	blob, err := display.Marshal(req)
	if err != nil {
		writeErr(w, err)
		return
	}
	if err := s.deps.Store.Get().SetSetting(settingBrand, blob); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"brand": s.brand()})
}

// defaultBrowse preserves pre-batch6 behavior when nothing is stored:
// resize+webp on, merge on, info groups shown.
func defaultBrowse() display.Browse {
	return display.Browse{ImageResize: true, ImageWebP: true, ImageCacheLimitMB: 512,
		MergeVersions: true, VersionNameStyle: "suffix", SerialBadge: true,
		ShowDetailInfo: true, ShowPosterInfo: true, ShowEpisodeInfo: true,
		AllowUserHomeCustom: true, HomeCountMode: "items"}
}

func (s *server) browseSettings() display.Browse {
	raw, _ := s.deps.Store.Get().GetSetting(settingBrowse)
	if raw == "" {
		return defaultBrowse()
	}
	var b display.Browse
	_ = json.Unmarshal([]byte(raw), &b)
	return b
}

// GET /api/admin/browse-settings (admin)
func (s *server) getBrowseSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"browse": s.browseSettings()})
}

// PUT /api/admin/browse-settings (admin)
func (s *server) setBrowseSettings(w http.ResponseWriter, r *http.Request) {
	var req display.Browse
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	if err := req.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	blob, err := display.Marshal(req)
	if err != nil {
		writeErr(w, err)
		return
	}
	if err := s.deps.Store.Get().SetSetting(settingBrowse, blob); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"browse": req})
}

// registerBatch6Routes is called from server.go during integration.
// Kept here so the shared-file change is a single line.
func (s *server) registerBatch6Routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/me/display", s.requireAuth(s.getMyDisplay))
	mux.HandleFunc("PUT /api/me/display", s.requireAuth(s.setMyDisplay))
	mux.HandleFunc("GET /api/admin/display-defaults", s.requireAdmin(s.getDisplayDefaults))
	mux.HandleFunc("PUT /api/admin/display-defaults", s.requireAdmin(s.setDisplayDefaults))
	mux.HandleFunc("GET /api/brand", s.getBrand)
	mux.HandleFunc("PUT /api/admin/brand", s.requireAdmin(s.setBrand))
	mux.HandleFunc("GET /api/admin/browse-settings", s.requireAdmin(s.getBrowseSettings))
	mux.HandleFunc("PUT /api/admin/browse-settings", s.requireAdmin(s.setBrowseSettings))
	mux.HandleFunc("GET /api/browse-settings", s.requireAuth(s.getBrowseSettings))
	mux.HandleFunc("GET /api/admin/image-cache", s.requireAdmin(s.imageCacheStats))
	mux.HandleFunc("POST /api/admin/image-cache/trim", s.requireAdmin(s.imageCacheTrim))
	mux.HandleFunc("POST /api/admin/brand/logo", s.requireAdmin(s.uploadBrandLogo))
	mux.HandleFunc("GET /api/brand/logo/{kind}", s.serveBrandLogo)
}

// imageCacheDir is the existing resized-image cache (library service).
func (s *server) imageCacheDir() string { return s.deps.Library.ImageCacheDir }

func (s *server) imageCacheStats(w http.ResponseWriter, r *http.Request) {
	st, err := display.ImageCacheStats(s.imageCacheDir())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"files": st.Files, "totalBytes": st.TotalBytes, "limitMb": s.browseSettings().ImageCacheLimitMB})
}

func (s *server) imageCacheTrim(w http.ResponseWriter, r *http.Request) {
	limit := s.browseSettings().ImageCacheLimitMB
	if v := r.URL.Query().Get("limitMb"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			limit = n
		}
	}
	if limit <= 0 {
		limit = 1
	} // explicit trim with no limit configured: trim to ~0
	freed, err := display.TrimImageCache(s.imageCacheDir(), limit)
	if err != nil {
		writeErr(w, err)
		return
	}
	st, _ := display.ImageCacheStats(s.imageCacheDir())
	writeJSON(w, http.StatusOK, map[string]any{"freedBytes": freed, "files": st.Files, "totalBytes": st.TotalBytes})
}

// uploadBrandLogo stores logo_light/logo_dark under ConfigDir/brand and
// points the brand field at the public serve route.
func (s *server) uploadBrandLogo(w http.ResponseWriter, r *http.Request) {
	kind := r.URL.Query().Get("kind")
	if kind != "light" && kind != "dark" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "kind must be light|dark"})
		return
	}
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad upload"})
		return
	}
	f, hdr, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "file required"})
		return
	}
	defer f.Close()
	ext := strings.ToLower(filepath.Ext(hdr.Filename))
	if ext != ".png" && ext != ".jpg" && ext != ".jpeg" && ext != ".webp" && ext != ".svg" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "logo must be png/jpg/webp/svg"})
		return
	}
	dir := filepath.Join(s.deps.ConfigDir, "brand")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		writeErr(w, err)
		return
	}
	dst, err := os.Create(filepath.Join(dir, "logo_"+kind+ext))
	if err != nil {
		writeErr(w, err)
		return
	}
	if _, err := io.Copy(dst, io.LimitReader(f, 8<<20)); err != nil {
		dst.Close()
		writeErr(w, err)
		return
	}
	dst.Close()
	b := s.brand()
	if kind == "light" {
		b.LogoLight = "/api/brand/logo/light"
	} else {
		b.LogoDark = "/api/brand/logo/dark"
	}
	blob, _ := display.Marshal(b)
	if err := s.deps.Store.Get().SetSetting(settingBrand, blob); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"brand": s.brand()})
}

func (s *server) serveBrandLogo(w http.ResponseWriter, r *http.Request) {
	kind := r.PathValue("kind")
	if kind != "light" && kind != "dark" {
		http.NotFound(w, r)
		return
	}
	dir := filepath.Join(s.deps.ConfigDir, "brand")
	for _, ext := range []string{".png", ".jpg", ".jpeg", ".webp", ".svg"} {
		p := filepath.Join(dir, "logo_"+kind+ext)
		if _, err := os.Stat(p); err == nil {
			w.Header().Set("Cache-Control", "public, max-age=86400")
			http.ServeFile(w, r, p)
			return
		}
	}
	http.NotFound(w, r)
}
