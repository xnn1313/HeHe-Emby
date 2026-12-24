package web

// Batch 10 plugin store endpoints: multi-repo CRUD, aggregated
// catalog, install-from-repo, update, admin zip upload, plugin
// detail/config/logs/ops and the event subscription catalog.
// Registered from server.go via registerBatch10PluginRoutes; the
// pre-batch10 routes (list/install/enabled/uninstall/settings) stay
// in m5x_handlers.go.

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"hehe-emby/internal/activity"
	"hehe-emby/internal/plugins"
)

func (s *server) registerBatch10PluginRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/admin/plugins/repos", s.requireAdmin(s.listPluginRepos))
	mux.HandleFunc("POST /api/admin/plugins/repos", s.requireAdmin(s.createPluginRepo))
	// PATCH (partial RepoInput): PUT repos/{id} would conflict in
	// ServeMux with PUT plugins/{name}/config.
	mux.HandleFunc("PATCH /api/admin/plugins/repos/{id}", s.requireAdmin(s.updatePluginRepo))
	mux.HandleFunc("DELETE /api/admin/plugins/repos/{id}", s.requireAdmin(s.deletePluginRepo))
	mux.HandleFunc("GET /api/admin/plugins/catalog", s.requireAdmin(s.pluginCatalog))
	mux.HandleFunc("POST /api/admin/plugins/install-from-repo", s.requireAdmin(s.installPluginFromRepo))
	mux.HandleFunc("POST /api/admin/plugins/upload", s.requireAdmin(s.uploadPlugin))
	mux.HandleFunc("GET /api/admin/plugins/events", s.requireAdmin(s.pluginEventCatalog))
	mux.HandleFunc("GET /api/admin/plugins/ops", s.requireAdmin(s.pluginOps))
	mux.HandleFunc("GET /api/admin/plugins/{name}", s.requireAdmin(s.pluginDetail))
	mux.HandleFunc("POST /api/admin/plugins/{name}/update", s.requireAdmin(s.updatePlugin))
	mux.HandleFunc("GET /api/admin/plugins/{name}/config", s.requireAdmin(s.getPluginConfig))
	mux.HandleFunc("PUT /api/admin/plugins/{name}/config", s.requireAdmin(s.putPluginConfig))
	mux.HandleFunc("GET /api/admin/plugins/{name}/logs", s.requireAdmin(s.pluginLogs))
	mux.HandleFunc("GET /api/admin/plugins/{name}/ops", s.requireAdmin(s.pluginOpsFor))
}

// pluginManagerOr503 mirrors the m5x handlers' nil-manager guard.
func (s *server) pluginManagerOr503(w http.ResponseWriter) bool {
	if s.deps.Plugins == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "plugin manager unavailable"})
		return false
	}
	return true
}

// writePluginErr maps manager errors: validation 400, not-found 404,
// anything else to the caller's fallback (502 upstream, 500 local).
func writePluginErr(w http.ResponseWriter, err error, fallback int) {
	switch {
	case errors.Is(err, plugins.ErrValidation):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	case errors.Is(err, plugins.ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
	default:
		writeJSON(w, fallback, map[string]string{"error": err.Error()})
	}
}

func decodePluginJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil || json.Unmarshal(body, v) != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return false
	}
	return true
}

func pluginLimitParam(r *http.Request) int {
	n, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	return n
}

func (s *server) listPluginRepos(w http.ResponseWriter, r *http.Request) {
	if !s.pluginManagerOr503(w) {
		return
	}
	repos, err := s.deps.Plugins.ListRepos()
	if err != nil {
		writePluginErr(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"repos": repos})
}

func (s *server) createPluginRepo(w http.ResponseWriter, r *http.Request) {
	if !s.pluginManagerOr503(w) {
		return
	}
	var in plugins.RepoInput
	if !decodePluginJSON(w, r, &in) {
		return
	}
	repo, err := s.deps.Plugins.CreateRepo(in)
	if err != nil {
		writePluginErr(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"repo": repo})
}

func (s *server) updatePluginRepo(w http.ResponseWriter, r *http.Request) {
	if !s.pluginManagerOr503(w) {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad repo id"})
		return
	}
	var in plugins.RepoInput
	if !decodePluginJSON(w, r, &in) {
		return
	}
	repo, err := s.deps.Plugins.UpdateRepo(id, in)
	if err != nil {
		writePluginErr(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"repo": repo})
}

func (s *server) deletePluginRepo(w http.ResponseWriter, r *http.Request) {
	if !s.pluginManagerOr503(w) {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad repo id"})
		return
	}
	if err := s.deps.Plugins.DeleteRepo(id); err != nil {
		writePluginErr(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *server) pluginCatalog(w http.ResponseWriter, r *http.Request) {
	if !s.pluginManagerOr503(w) {
		return
	}
	cat, err := s.deps.Plugins.Catalog()
	if err != nil {
		writePluginErr(w, err, http.StatusBadGateway)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"plugins": cat.Plugins, "errors": cat.Errors})
}

func (s *server) installPluginFromRepo(w http.ResponseWriter, r *http.Request) {
	if !s.pluginManagerOr503(w) {
		return
	}
	var req struct {
		RepoID int64  `json:"repo_id"`
		Name   string `json:"name"`
	}
	if !decodePluginJSON(w, r, &req) {
		return
	}
	if req.Name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name required"})
		return
	}
	p, err := s.deps.Plugins.InstallFromRepo(req.RepoID, req.Name)
	if err != nil {
		s.emit(activity.TypePluginError, "", actorName(r), req.Name,
			map[string]any{"name": req.Name, "error": err.Error(), "stage": "install-from-repo"})
		writePluginErr(w, err, http.StatusBadGateway)
		return
	}
	s.emit(activity.TypePluginInstalled, "", actorName(r), p.Name,
		map[string]any{"plugin_id": p.ID, "name": p.Name, "version": p.Version, "repo_id": req.RepoID})
	writeJSON(w, http.StatusOK, map[string]any{"plugin": p})
}

func (s *server) updatePlugin(w http.ResponseWriter, r *http.Request) {
	if !s.pluginManagerOr503(w) {
		return
	}
	name := r.PathValue("name")
	res, err := s.deps.Plugins.Update(name)
	if err != nil {
		s.emit(activity.TypePluginError, "", actorName(r), name,
			map[string]any{"name": name, "error": err.Error(), "stage": "update"})
		writePluginErr(w, err, http.StatusBadGateway)
		return
	}
	if res.Updated {
		s.emit(activity.TypePluginUpdated, "", actorName(r), name,
			map[string]any{"plugin_id": res.Plugin.ID, "name": name, "version": res.ToVersion})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"plugin": res.Plugin, "updated": res.Updated,
		"from_version": res.FromVersion, "to_version": res.ToVersion, "repo_name": res.RepoName,
	})
}

// uploadPlugin accepts a multipart plugin zip (field "file") with
// optional base64 "signature" + "pubkey" form fields. Unsigned
// uploads are allowed for admins and flagged unsigned=true.
func (s *server) uploadPlugin(w http.ResponseWriter, r *http.Request) {
	if !s.pluginManagerOr503(w) {
		return
	}
	// 64MiB zip cap (enforced again in Manager.Upload) + form overhead.
	r.Body = http.MaxBytesReader(w, r.Body, (64<<20)+(1<<20))
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "multipart form required (file field)"})
		return
	}
	file, _, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "file field required"})
		return
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, (64<<20)+1))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "read upload failed"})
		return
	}
	res, err := s.deps.Plugins.Upload(data, r.FormValue("signature"), r.FormValue("pubkey"))
	if err != nil {
		s.emit(activity.TypePluginError, "", actorName(r), "upload",
			map[string]any{"error": err.Error(), "stage": "upload"})
		writePluginErr(w, err, http.StatusInternalServerError)
		return
	}
	s.emit(activity.TypePluginInstalled, "", actorName(r), res.Plugin.Name,
		map[string]any{"plugin_id": res.Plugin.ID, "name": res.Plugin.Name,
			"version": res.Plugin.Version, "source": "upload", "signed": res.Signed})
	writeJSON(w, http.StatusOK, map[string]any{
		"plugin": res.Plugin, "sha256": res.SHA256,
		"signed": res.Signed, "unsigned": res.Unsigned,
	})
}

func (s *server) pluginDetail(w http.ResponseWriter, r *http.Request) {
	if !s.pluginManagerOr503(w) {
		return
	}
	d, err := s.deps.Plugins.Detail(r.PathValue("name"))
	if err != nil {
		writePluginErr(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (s *server) getPluginConfig(w http.ResponseWriter, r *http.Request) {
	if !s.pluginManagerOr503(w) {
		return
	}
	name := r.PathValue("name")
	raw, err := s.deps.Plugins.GetConfig(name)
	if err != nil {
		writePluginErr(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name": name, "config": raw, "applies_on_restart": true,
	})
}

// putPluginConfig accepts either {"config": {...}} or the config
// object itself as the body.
func (s *server) putPluginConfig(w http.ResponseWriter, r *http.Request) {
	if !s.pluginManagerOr503(w) {
		return
	}
	name := r.PathValue("name")
	body, err := io.ReadAll(io.LimitReader(r.Body, (64<<10)+4096))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad body"})
		return
	}
	raw := body
	var wrapper struct {
		Config json.RawMessage `json:"config"`
	}
	if json.Unmarshal(body, &wrapper) == nil && len(wrapper.Config) > 0 {
		raw = wrapper.Config
	}
	restartRequired, err := s.deps.Plugins.SetConfig(name, raw)
	if err != nil {
		writePluginErr(w, err, http.StatusInternalServerError)
		return
	}
	saved, _ := s.deps.Plugins.GetConfig(name)
	writeJSON(w, http.StatusOK, map[string]any{
		"name": name, "config": saved,
		"applies_on_restart": true, "restart_required": restartRequired,
	})
}

func (s *server) pluginLogs(w http.ResponseWriter, r *http.Request) {
	if !s.pluginManagerOr503(w) {
		return
	}
	name := r.PathValue("name")
	if err := plugins.ValidatePluginName(name); err != nil {
		writePluginErr(w, err, http.StatusBadRequest)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name": name, "logs": s.deps.Plugins.Logs(name, pluginLimitParam(r)),
	})
}

func (s *server) pluginOps(w http.ResponseWriter, r *http.Request) {
	if !s.pluginManagerOr503(w) {
		return
	}
	ops, err := s.deps.Plugins.Ops(r.URL.Query().Get("plugin"), pluginLimitParam(r))
	if err != nil {
		writePluginErr(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ops": ops})
}

func (s *server) pluginOpsFor(w http.ResponseWriter, r *http.Request) {
	if !s.pluginManagerOr503(w) {
		return
	}
	name := r.PathValue("name")
	if err := plugins.ValidatePluginName(name); err != nil {
		writePluginErr(w, err, http.StatusBadRequest)
		return
	}
	ops, err := s.deps.Plugins.Ops(name, pluginLimitParam(r))
	if err != nil {
		writePluginErr(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"name": name, "ops": ops})
}

func (s *server) pluginEventCatalog(w http.ResponseWriter, r *http.Request) {
	if !s.pluginManagerOr503(w) {
		return
	}
	cat, err := s.deps.Plugins.EventCatalog()
	if err != nil {
		writePluginErr(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, cat)
}
