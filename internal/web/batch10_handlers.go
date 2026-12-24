package web

// Batch 10 wiring handlers: chart preview + manual refresh.
// Route registration left to server.go integration (one line).

import (
	"encoding/json"
	"net/http"

	"hehe-emby/internal/library"
	"hehe-emby/internal/scrape"
)

type chartRequest struct {
	Chart  library.ChartConfig `json:"chart"`
	Limit  int                 `json:"limit,omitempty"`
	Offset int                 `json:"offset,omitempty"`
}

// POST /api/admin/dynamic/chart-preview (admin)
// Body: {"chart": {...}, "limit": 20, "offset": 0}
func (s *server) chartPreview(w http.ResponseWriter, r *http.Request) {
	var req chartRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	if err := req.Chart.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 20
	}
	page, err := s.deps.Library.ChartLibraryPage(req.Chart, limit, req.Offset)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

// POST /api/admin/dynamic/chart-refresh (admin)
// Body: {"chart": {...}} — reuses the scraping TMDB key, never echoes it.
func (s *server) chartRefresh(w http.ResponseWriter, r *http.Request) {
	var req chartRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	if err := req.Chart.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	key, _ := s.deps.Store.Get().GetSetting(scrape.SettingAPIKey)
	cache, err := s.deps.Library.RefreshChart(r.Context(), req.Chart, key, nil)
	if err != nil {
		// Stale cache keeps serving; report the failure with cache state.
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error": err.Error(), "cache": cache,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"cache": cache})
}

// GET /api/admin/dynamic/chart-sources (admin): form source options,
// greyed sources labelled, no fake entries.
func (s *server) chartSources(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"sources": []map[string]any{
		{"value": "tmdb_trending", "label": "TMDB 热门趋势", "enabled": true},
		{"value": "tmdb_top_rated", "label": "TMDB 高分榜", "enabled": true},
		{"value": "tmdb_popular", "label": "TMDB 人气榜", "enabled": true},
		{"value": "anilist_trending", "label": "AniList 趋势", "enabled": true},
		{"value": "douban_top250", "label": "豆瓣 Top250（无合规公开源，未启用）", "enabled": false},
	}})
}

func (s *server) registerBatch10Routes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/admin/dynamic/chart-preview", s.requireAdmin(s.chartPreview))
	mux.HandleFunc("POST /api/admin/dynamic/chart-refresh", s.requireAdmin(s.chartRefresh))
	mux.HandleFunc("GET /api/admin/dynamic/chart-sources", s.requireAdmin(s.chartSources))
}
