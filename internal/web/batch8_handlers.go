package web

// Batch 8: cover styles page backend (styles/overrides/fonts/batch).

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"hehe-emby/internal/cover"
	"hehe-emby/internal/scheduler"
)

func (s *server) registerBatch8Routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/admin/cover", s.requireAdmin(s.coverOverview))
	mux.HandleFunc("POST /api/admin/cover/styles", s.requireAdmin(s.coverCreateStyle))
	mux.HandleFunc("PUT /api/admin/cover/styles/{id}", s.requireAdmin(s.coverUpdateStyle))
	mux.HandleFunc("DELETE /api/admin/cover/styles/{id}", s.requireAdmin(s.coverDeleteStyle))
	mux.HandleFunc("PUT /api/admin/cover/default", s.requireAdmin(s.coverSetDefault))
	mux.HandleFunc("PUT /api/admin/cover/libraries/{id}/override", s.requireAdmin(s.coverSetOverride))
	mux.HandleFunc("DELETE /api/admin/cover/libraries/{id}/override", s.requireAdmin(s.coverResetOverride))
	mux.HandleFunc("POST /api/admin/cover/libraries/{id}/preview", s.requireAdmin(s.coverPreview))
	mux.HandleFunc("POST /api/admin/cover/libraries/{id}/apply", s.requireAdmin(s.coverApply))
	mux.HandleFunc("DELETE /api/admin/cover/libraries/{id}", s.requireAdmin(s.coverRemove))
	mux.HandleFunc("POST /api/admin/cover/batch", s.requireAdmin(s.coverBatch))
	mux.HandleFunc("PUT /api/admin/cover/render", s.requireAdmin(s.coverRenderPut))
	mux.HandleFunc("POST /api/admin/cover/fonts", s.requireAdmin(s.coverAddFont))
	mux.HandleFunc("POST /api/admin/cover/fonts/{id}/download", s.requireAdmin(s.coverDownloadFont))
	mux.HandleFunc("DELETE /api/admin/cover/fonts/{id}", s.requireAdmin(s.coverDeleteFont))
	mux.HandleFunc("PUT /api/admin/cover/libraries/{id}/settings", s.requireAdmin(s.coverLibSettings))
	mux.HandleFunc("POST /api/admin/cover/libraries/{id}/generate", s.requireAdmin(s.coverGenerateOnly))
	mux.HandleFunc("GET /api/admin/cover/libraries/{id}/output", s.requireAdmin(s.coverOutput))
	mux.HandleFunc("POST /api/admin/cover/libraries/{id}/apply-output", s.requireAdmin(s.coverApplyOutput))
	mux.HandleFunc("GET /api/admin/cover/fonts/{id}/preview", s.requireAdmin(s.coverFontPreview))
	mux.HandleFunc("GET /api/admin/cover/batch-status", s.requireAdmin(s.coverBatchStatus))
}

func (s *server) coverSvc(w http.ResponseWriter) *cover.Service {
	if s.deps.Cover == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "cover service unavailable"})
		return nil
	}
	return s.deps.Cover
}

func pathID(r *http.Request) int64 {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return id
}

func (s *server) coverOverview(w http.ResponseWriter, r *http.Request) {
	svc := s.coverSvc(w)
	if svc == nil {
		return
	}
	styles, err := svc.ListStyles()
	if err != nil {
		writeErr(w, err)
		return
	}
	overrides, _ := svc.ListOverrides()
	fonts, _ := svc.ListFonts()
	libs, _ := s.deps.Library.ListLibraries()
	type libInfo struct {
		ID            int64          `json:"id"`
		Name          string         `json:"name"`
		ManualCover   bool           `json:"manual_cover"`
		HasCover      bool           `json:"has_cover"`
		Source        string         `json:"source"`
		Effective     cover.Params   `json:"effective"`
		Subtitle      string         `json:"subtitle"`
		Excluded      bool           `json:"excluded"`
		OverrideCount int            `json:"override_count"`
		Cover         cover.FileInfo `json:"cover"`
		Output        cover.FileInfo `json:"output"`
		ItemCount     int            `json:"item_count"`
	}
	libSettings := svc.ListLibSettings()
	ovByLib := map[int64]*cover.Override{}
	for i := range overrides {
		ovByLib[overrides[i].LibraryID] = &overrides[i]
	}
	libInfos := []libInfo{}
	for _, l := range libs {
		eff, src := svc.EffectiveFor(l.ID)
		ls := libSettings[l.ID]
		libInfos = append(libInfos, libInfo{l.ID, l.Name, l.ManualCover, svc.CoverPath(l.ID, false) != "", src, eff,
			ls.Subtitle, ls.Excluded, cover.OverrideCount(ovByLib[l.ID]), svc.CoverInfo(l.ID), svc.OutputInfo(l.ID), l.ItemCount})
	}
	fontURL, _ := s.deps.Store.Get().GetSetting(cover.SettingFontURL)
	writeJSON(w, http.StatusOK, map[string]any{
		"schema": cover.Schema(), "styles": styles, "overrides": overrides,
		"fonts": fonts, "libraries": libInfos,
		"default_style_id": svc.DefaultStyleID(),
		"render":           svc.RenderSettings(),
		"font_url":         fontURL,
		"defaults":         cover.DefaultParams(),
	})
}

type styleReq struct {
	Name   string       `json:"name"`
	Params cover.Params `json:"params"`
}

func (s *server) coverCreateStyle(w http.ResponseWriter, r *http.Request) {
	svc := s.coverSvc(w)
	if svc == nil {
		return
	}
	var req styleReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, 400, map[string]string{"error": "bad json"})
		return
	}
	st, err := svc.CreateStyle(req.Name, req.Params)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *server) coverUpdateStyle(w http.ResponseWriter, r *http.Request) {
	svc := s.coverSvc(w)
	if svc == nil {
		return
	}
	var req styleReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, 400, map[string]string{"error": "bad json"})
		return
	}
	st, err := svc.UpdateStyle(pathID(r), req.Name, req.Params)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *server) coverDeleteStyle(w http.ResponseWriter, r *http.Request) {
	svc := s.coverSvc(w)
	if svc == nil {
		return
	}
	if err := svc.DeleteStyle(pathID(r)); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

func (s *server) coverSetDefault(w http.ResponseWriter, r *http.Request) {
	svc := s.coverSvc(w)
	if svc == nil {
		return
	}
	var req struct {
		StyleID int64 `json:"style_id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	if err := svc.SetDefaultStyleID(req.StyleID); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"default_style_id": req.StyleID})
}

func (s *server) coverSetOverride(w http.ResponseWriter, r *http.Request) {
	svc := s.coverSvc(w)
	if svc == nil {
		return
	}
	var req struct {
		StyleID int64        `json:"style_id"`
		Params  cover.Params `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, 400, map[string]string{"error": "bad json"})
		return
	}
	ov, err := svc.SetOverride(pathID(r), req.StyleID, req.Params)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	eff, src := svc.EffectiveFor(pathID(r))
	writeJSON(w, http.StatusOK, map[string]any{"override": ov, "effective": eff, "source": src})
}

func (s *server) coverResetOverride(w http.ResponseWriter, r *http.Request) {
	svc := s.coverSvc(w)
	if svc == nil {
		return
	}
	if err := svc.ResetOverride(pathID(r)); err != nil {
		writeErr(w, err)
		return
	}
	eff, src := svc.EffectiveFor(pathID(r))
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "effective": eff, "source": src})
}

func (s *server) coverPreview(w http.ResponseWriter, r *http.Request) {
	svc := s.coverSvc(w)
	if svc == nil {
		return
	}
	var req struct {
		Params *cover.Params `json:"params"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	p, _ := svc.EffectiveFor(pathID(r))
	if req.Params != nil {
		if err := req.Params.Validate(); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		p = cover.MergeParams(p, *req.Params)
	}
	path, cached, err := svc.Preview(pathID(r), p)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("X-Preview-Cache", fmt.Sprint(cached))
	http.ServeFile(w, r, path)
}

func (s *server) coverApply(w http.ResponseWriter, r *http.Request) {
	svc := s.coverSvc(w)
	if svc == nil {
		return
	}
	id := pathID(r)
	force := r.URL.Query().Get("force") == "1"
	if lib, err := s.deps.Library.GetLibrary(id); err == nil && lib.ManualCover && !force {
		writeJSON(w, http.StatusOK, map[string]any{"skipped": true, "manual_cover": true})
		return
	}
	p, src := svc.EffectiveFor(id)
	path, err := svc.GenerateWithParams(id, p)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	if force {
		_ = s.deps.Library.SetManualCover(id, false)
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "path": path, "source": src})
}

func (s *server) coverRemove(w http.ResponseWriter, r *http.Request) {
	svc := s.coverSvc(w)
	if svc == nil {
		return
	}
	if err := svc.RemoveCover(pathID(r)); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

func (s *server) coverBatch(w http.ResponseWriter, r *http.Request) {
	if s.coverSvc(w) == nil {
		return
	}
	var req struct {
		LibraryIDs []int64 `json:"library_ids"`
		Force      bool    `json:"force"`
		Apply      *bool   `json:"apply"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	apply := req.Apply == nil || *req.Apply
	opts, _ := json.Marshal(map[string]any{"library_ids": req.LibraryIDs, "force": req.Force, "apply": apply})
	task, err := s.deps.Scheduler.CreateTask(scheduler.Task{
		Name: "批量生成封面 " + time.Now().Format("01-02 15:04"), Kind: scheduler.KindCover,
		IntervalMinutes: 100000, Enabled: false, Options: opts, Category: "cover",
	})
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	run, err := s.deps.Scheduler.RunNow(task.ID)
	if err != nil {
		writeJSON(w, 409, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"task_id": task.ID, "run_id": run.ID, "status": run.Status})
}

func (s *server) coverRenderPut(w http.ResponseWriter, r *http.Request) {
	svc := s.coverSvc(w)
	if svc == nil {
		return
	}
	var rs cover.RenderSettings
	if err := json.NewDecoder(r.Body).Decode(&rs); err != nil {
		writeJSON(w, 400, map[string]string{"error": "bad json"})
		return
	}
	if err := svc.SaveRenderSettings(rs); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, svc.RenderSettings())
}

func (s *server) coverAddFont(w http.ResponseWriter, r *http.Request) {
	svc := s.coverSvc(w)
	if svc == nil {
		return
	}
	var req struct {
		Name   string `json:"name"`
		URL    string `json:"url"`
		SHA256 string `json:"sha256"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, 400, map[string]string{"error": "bad json"})
		return
	}
	f, err := svc.AddFont(req.Name, req.URL, req.SHA256)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, f)
}

func (s *server) coverDownloadFont(w http.ResponseWriter, r *http.Request) {
	svc := s.coverSvc(w)
	if svc == nil {
		return
	}
	f, err := svc.GetFont(pathID(r))
	if err != nil {
		writeJSON(w, 404, map[string]string{"error": "font not found"})
		return
	}
	_ = svc.DownloadFont(f)
	out, _ := svc.GetFont(pathID(r))
	writeJSON(w, http.StatusOK, out)
}

func (s *server) coverDeleteFont(w http.ResponseWriter, r *http.Request) {
	svc := s.coverSvc(w)
	if svc == nil {
		return
	}
	if err := svc.DeleteFont(pathID(r)); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

func (s *server) coverLibSettings(w http.ResponseWriter, r *http.Request) {
	svc := s.coverSvc(w)
	if svc == nil {
		return
	}
	var req struct {
		Subtitle string `json:"subtitle"`
		Excluded bool   `json:"excluded"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, 400, map[string]string{"error": "bad json"})
		return
	}
	ls, err := svc.SetLibSettings(pathID(r), req.Subtitle, req.Excluded)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, ls)
}

// coverGenerateOnly: Nova "只生成" — stage output, don't apply.
func (s *server) coverGenerateOnly(w http.ResponseWriter, r *http.Request) {
	svc := s.coverSvc(w)
	if svc == nil {
		return
	}
	id := pathID(r)
	p, src := svc.EffectiveFor(id)
	var req struct {
		Params *cover.Params `json:"params"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	if req.Params != nil {
		if err := req.Params.Validate(); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		p = cover.MergeParams(p, *req.Params)
	}
	path, err := svc.GenerateOnly(id, p)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "path": path, "source": src, "output": svc.OutputInfo(id)})
}

func (s *server) coverOutput(w http.ResponseWriter, r *http.Request) {
	svc := s.coverSvc(w)
	if svc == nil {
		return
	}
	path := svc.OutputPath(pathID(r))
	if path == "" {
		writeJSON(w, 404, map[string]string{"error": "no generated output"})
		return
	}
	http.ServeFile(w, r, path)
}

func (s *server) coverApplyOutput(w http.ResponseWriter, r *http.Request) {
	svc := s.coverSvc(w)
	if svc == nil {
		return
	}
	id := pathID(r)
	force := r.URL.Query().Get("force") == "1"
	if lib, err := s.deps.Library.GetLibrary(id); err == nil && lib.ManualCover && !force {
		writeJSON(w, http.StatusOK, map[string]any{"skipped": true, "manual_cover": true})
		return
	}
	path, err := svc.ApplyOutput(id)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	if force {
		_ = s.deps.Library.SetManualCover(id, false)
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "path": path, "cover": svc.CoverInfo(id)})
}

func (s *server) coverFontPreview(w http.ResponseWriter, r *http.Request) {
	svc := s.coverSvc(w)
	if svc == nil {
		return
	}
	data, err := svc.FontPreviewPNG(pathID(r), r.URL.Query().Get("text"))
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "image/png")
	_, _ = w.Write(data)
}

// coverBatchStatus: latest cover-kind runs for in-page progress/logs.
func (s *server) coverBatchStatus(w http.ResponseWriter, r *http.Request) {
	tasks, _ := s.deps.Scheduler.ListTasks()
	coverTasks := map[int64]bool{}
	for _, t := range tasks {
		if t.Kind == scheduler.KindCover {
			coverTasks[t.ID] = true
		}
	}
	runs, _ := s.deps.Scheduler.ListRunsFiltered(0, "", 50)
	out := []scheduler.Run{}
	for _, run := range runs {
		if coverTasks[run.TaskID] {
			out = append(out, run)
		}
		if len(out) >= 10 {
			break
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": out})
}
