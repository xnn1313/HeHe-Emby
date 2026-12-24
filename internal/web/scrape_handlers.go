package web

import (
	"encoding/json"
	"hehe-emby/internal/display"
	"net/http"
	"strconv"
	"strings"

	"hehe-emby/internal/activity"
	"hehe-emby/internal/scrape"
)

// --- scrape settings ---

func (s *server) getScrapeSettings(w http.ResponseWriter, r *http.Request) {
	st := s.deps.Store.Get()
	key, _ := st.GetSetting(scrape.SettingAPIKey)
	lang, _ := st.GetSetting(scrape.SettingLanguage)
	base, _ := st.GetSetting(scrape.SettingBaseURL)
	imgBase, _ := st.GetSetting(scrape.SettingImageBase)
	ff, _ := st.GetSetting(scrape.SettingFFprobe)
	masked := ""
	if key != "" {
		masked = "••••" + key[len(key)-min(4, len(key)):]
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"tmdb_api_key_set":       key != "",
		"tmdb_api_key":           masked,
		"tmdb_api_key_masked":    masked,
		"tmdb_language":          lang,
		"tmdb_base_url":          base,
		"tmdb_image_base":        imgBase,
		"ffprobe_enabled":        ff != "0",
		"ffprobe_present":        scrape.FFprobeAvailable(),
		"scrape_match_threshold": s.deps.Scrape.MatchThreshold(),
		"scrape_workers":         s.deps.Scrape.Workers(),
	})
}

func (s *server) setScrapeSettings(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TMDBAPIKey     *string  `json:"tmdb_api_key"`
		TMDBLanguage   *string  `json:"tmdb_language"`
		TMDBBaseURL    *string  `json:"tmdb_base_url"`
		TMDBImageBase  *string  `json:"tmdb_image_base"`
		FFprobeEnabled *bool    `json:"ffprobe_enabled"`
		MatchThreshold *float64 `json:"scrape_match_threshold"`
		Workers        *int     `json:"scrape_workers"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	st := s.deps.Store.Get()
	if req.TMDBAPIKey != nil {
		// Masked placeholder means "keep existing".
		if !strings.HasPrefix(*req.TMDBAPIKey, "•") {
			if err := st.SetSetting(scrape.SettingAPIKey, strings.TrimSpace(*req.TMDBAPIKey)); err != nil {
				writeErr(w, err)
				return
			}
		}
	}
	if req.TMDBLanguage != nil {
		if err := st.SetSetting(scrape.SettingLanguage, strings.TrimSpace(*req.TMDBLanguage)); err != nil {
			writeErr(w, err)
			return
		}
	}
	if req.TMDBBaseURL != nil {
		if err := st.SetSetting(scrape.SettingBaseURL, strings.TrimSpace(*req.TMDBBaseURL)); err != nil {
			writeErr(w, err)
			return
		}
	}
	if req.TMDBImageBase != nil {
		if err := st.SetSetting(scrape.SettingImageBase, strings.TrimSpace(*req.TMDBImageBase)); err != nil {
			writeErr(w, err)
			return
		}
	}
	if req.MatchThreshold != nil {
		if *req.MatchThreshold <= 0 || *req.MatchThreshold > 1 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "scrape_match_threshold must be in (0,1]"})
			return
		}
		if err := st.SetSetting(scrape.SettingMatchThreshold, strconv.FormatFloat(*req.MatchThreshold, 'f', -1, 64)); err != nil {
			writeErr(w, err)
			return
		}
	}
	if req.Workers != nil {
		if *req.Workers < 1 || *req.Workers > 16 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "scrape_workers must be in [1,16]"})
			return
		}
		if err := st.SetSetting(scrape.SettingWorkers, strconv.Itoa(*req.Workers)); err != nil {
			writeErr(w, err)
			return
		}
	}
	if req.FFprobeEnabled != nil {
		v := "1"
		if !*req.FFprobeEnabled {
			v = "0"
		}
		if err := st.SetSetting(scrape.SettingFFprobe, v); err != nil {
			writeErr(w, err)
			return
		}
	}
	s.getScrapeSettings(w, r)
}

// --- scrape jobs ---

type scrapeJob struct {
	Running bool   `json:"running"`
	Done    int    `json:"done"`
	Total   int    `json:"total"`
	Matched int    `json:"matched"`
	Failed  int    `json:"failed"`
	Message string `json:"message,omitempty"`
}

func (s *server) jobStatus(key string) *scrapeJob {
	s.scrapeMu.Lock()
	defer s.scrapeMu.Unlock()
	if j, ok := s.scrapeJobs[key]; ok {
		cp := *j
		return &cp
	}
	return &scrapeJob{}
}

func (s *server) jobUpdate(key string, fn func(*scrapeJob)) {
	s.scrapeMu.Lock()
	defer s.scrapeMu.Unlock()
	j, ok := s.scrapeJobs[key]
	if !ok {
		j = &scrapeJob{}
		s.scrapeJobs[key] = j
	}
	fn(j)
}

func (s *server) scrapeItem(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	var req struct {
		Force bool `json:"force"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	res, err := s.deps.Scrape.ScrapeItem(id, req.Force)
	if err != nil {
		s.emit(activity.TypeMetadataScrapeFailed, "", actorName(r),
			"item:"+strconv.FormatInt(id, 10),
			map[string]any{"item_id": id, "error": err.Error()})
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	if res != nil && !res.Matched {
		s.emit(activity.TypeMetadataUnmatched, "", actorName(r),
			"item:"+strconv.FormatInt(id, 10),
			map[string]any{"item_id": id, "name": res.Name, "needs_review": res.NeedsReview})
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *server) scrapeLibrary(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	var req struct {
		Force bool `json:"force"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	key := "scrape:" + strconv.FormatInt(id, 10)
	if s.jobStatus(key).Running {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "scrape already running"})
		return
	}
	s.jobUpdate(key, func(j *scrapeJob) { *j = scrapeJob{Running: true} })
	go func() {
		matched, failed, err := s.deps.Scrape.ScrapeLibrary(id, req.Force, func(done, total, m, f int) {
			s.jobUpdate(key, func(j *scrapeJob) { j.Done, j.Total, j.Matched, j.Failed = done, total, m, f })
		})
		s.jobUpdate(key, func(j *scrapeJob) {
			j.Running = false
			j.Matched, j.Failed = matched, failed
			if err != nil {
				j.Message = err.Error()
			}
		})
	}()
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "started"})
}

func (s *server) scrapeStatus(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	job := s.jobStatus("scrape:" + strconv.FormatInt(id, 10))
	queue, qerr := s.deps.Scrape.Status(id)
	if qerr != nil {
		writeJSON(w, http.StatusOK, job)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		*scrapeJob
		Queue scrape.QueueStatus `json:"queue"`
	}{job, queue})
}

// scrapeQueueStatus is the admin queue-visibility endpoint:
// queued/running/done/failed from the worker pool plus
// pending/waiting/needs-review/backfill/matched from the database.
// ?library_id= scopes the database counts (default all libraries).
func (s *server) scrapeQueueStatus(w http.ResponseWriter, r *http.Request) {
	var libraryID int64
	if v := r.URL.Query().Get("library_id"); v != "" {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad library_id"})
			return
		}
		libraryID = id
	}
	queue, err := s.deps.Scrape.Status(libraryID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, queue)
}

func (s *server) probeLibrary(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	key := "probe:" + strconv.FormatInt(id, 10)
	if s.jobStatus(key).Running {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "probe already running"})
		return
	}
	s.jobUpdate(key, func(j *scrapeJob) { *j = scrapeJob{Running: true} })
	go func() {
		ok, failed, err := s.deps.Scrape.ProbeLibrary(id, func(done, total, o, f int) {
			s.jobUpdate(key, func(j *scrapeJob) { j.Done, j.Total, j.Matched, j.Failed = done, total, o, f })
		})
		s.jobUpdate(key, func(j *scrapeJob) {
			j.Running = false
			j.Matched, j.Failed = ok, failed
			if err != nil {
				j.Message = err.Error()
			}
		})
	}()
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "started"})
}

func (s *server) probeStatus(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	writeJSON(w, http.StatusOK, s.jobStatus("probe:"+strconv.FormatInt(id, 10)))
}

func (s *server) personImage(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	visible, restricted := visibleFor(currentUser(r))
	if !s.deps.Library.PersonVisible(id, visible, restricted) {
		http.NotFound(w, r)
		return
	}
	path, err := s.deps.Library.PersonImagePath(id)
	if err != nil || path == "" {
		http.NotFound(w, r)
		return
	}
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		local, err := s.deps.Library.FetchRemoteImage(path)
		if err != nil {
			http.Redirect(w, r, path, http.StatusFound)
			return
		}
		path = local
	}
	qw, _ := strconv.Atoi(r.URL.Query().Get("maxWidth"))
	maxWidth, format := display.EffectiveImageParams(s.browseSettings(), qw, r.Header.Get("Accept"), r.URL.Query().Get("format"))
	out, err := s.deps.Library.ResizedImage(path, maxWidth, format)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if strings.HasSuffix(out, ".webp") {
		w.Header().Set("Content-Type", "image/webp")
	} else {
		w.Header().Set("Content-Type", "image/jpeg")
	}
	http.ServeFile(w, r, out)
}
