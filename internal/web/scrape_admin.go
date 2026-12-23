package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"hehe-emby/internal/settings"
)

// Batch-3 scrape admin API: status aggregation, schema-driven
// settings, unmatched list, probe-failure list. The legacy
// /api/admin/settings/scrape endpoint stays for compatibility.

// scrapeAdminStatus serves GET /api/admin/scrape/status: queues,
// rate windows, STRM breaker, usage, pause state, version. The
// pre-batch-3 queue fields remain at top level.
func (s *server) scrapeAdminStatus(w http.ResponseWriter, r *http.Request) {
	var libraryID int64
	if v := r.URL.Query().Get("library_id"); v != "" {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad library_id"})
			return
		}
		libraryID = id
	}
	st, err := s.deps.Scrape.AdminStatusFor(libraryID, s.deps.Version)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// getScrapeSchema serves the settings registry + current values
// (secrets masked to tail 4).
func (s *server) getScrapeSchema(w http.ResponseWriter, r *http.Request) {
	groups := make([]map[string]string, 0, len(settings.Groups))
	for _, g := range settings.Groups {
		groups = append(groups, map[string]string{"key": g.Key, "label": g.Label})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"groups": groups,
		"fields": settings.View(s.deps.Store),
	})
}

// putScrapeSchema applies a partial update: every field validated
// first, any illegal field rejects the whole update naming it.
func (s *server) putScrapeSchema(w http.ResponseWriter, r *http.Request) {
	var patch map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	if err := settings.Update(s.deps.Store, patch); err != nil {
		var fe *settings.FieldError
		if errors.As(err, &fe) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": fe.Field + ": " + fe.Message, "field": fe.Field})
			return
		}
		writeErr(w, err)
		return
	}
	s.getScrapeSchema(w, r)
}

func pageParams(r *http.Request) (limit, offset int) {
	limit, _ = strconv.Atoi(r.URL.Query().Get("limit"))
	offset, _ = strconv.Atoi(r.URL.Query().Get("offset"))
	return limit, offset
}

// scrapeUnmatched lists all unmatched items (superset of
// pending-identification: candidate/confidence/backoff preserved).
func (s *server) scrapeUnmatched(w http.ResponseWriter, r *http.Request) {
	var libraryID int64
	if v := r.URL.Query().Get("library_id"); v != "" {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad library_id"})
			return
		}
		libraryID = id
	}
	limit, offset := pageParams(r)
	items, total, err := s.deps.Library.UnmatchedItems(libraryID, limit, offset)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "total": total})
}

// scrapeProbeFailures lists recorded probe failures.
func (s *server) scrapeProbeFailures(w http.ResponseWriter, r *http.Request) {
	limit, offset := pageParams(r)
	items, total, err := s.deps.Library.ListProbeFailures(limit, offset)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "total": total})
}

// scrapeProbeFailureRetry re-probes one failed file now.
func (s *server) scrapeProbeFailureRetry(w http.ResponseWriter, r *http.Request) {
	fileID, err := strconv.ParseInt(r.PathValue("fileId"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad fileId"})
		return
	}
	f, err := s.deps.Library.FileByID(fileID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "file not found"})
		return
	}
	ok := s.deps.Scrape.ProbeFile(*f)
	writeJSON(w, http.StatusOK, map[string]any{"ok": ok})
}

// scrapeProbeFailureClear removes one failure record.
func (s *server) scrapeProbeFailureClear(w http.ResponseWriter, r *http.Request) {
	fileID, err := strconv.ParseInt(r.PathValue("fileId"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad fileId"})
		return
	}
	if err := s.deps.Library.ClearProbeFailure(fileID); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// scrapeProbeFailuresClear empties the failure list.
func (s *server) scrapeProbeFailuresClear(w http.ResponseWriter, r *http.Request) {
	n, err := s.deps.Library.ClearAllProbeFailures()
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "removed": n})
}
