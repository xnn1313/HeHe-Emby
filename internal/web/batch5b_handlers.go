package web

import (
	"encoding/json"
	"net/http"
	"strconv"
)

// Batch 5b admin endpoints: read-only self-check report and the
// pending-identification list. Manual identification itself reuses
// the existing POST /api/items/{id}/identify endpoint.

// parseLibraryIDQuery reads ?library_id= (absent = 0 = all).
// Returns false after writing a 400 for a malformed value.
func parseLibraryIDQuery(w http.ResponseWriter, r *http.Request) (int64, bool) {
	v := r.URL.Query().Get("library_id")
	if v == "" {
		return 0, true
	}
	id, err := strconv.ParseInt(v, 10, 64)
	if err != nil || id < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad library_id"})
		return 0, false
	}
	return id, true
}

// selfCheck serves GET /api/admin/self-check[?library_id=]: duplicate
// subtitles, missing mediainfo, unmatched/backoff/low-confidence
// counts, orphan items. Read-only; exact counts, capped examples.
func (s *server) selfCheck(w http.ResponseWriter, r *http.Request) {
	libraryID, ok := parseLibraryIDQuery(w, r)
	if !ok {
		return
	}
	rep, err := s.deps.Library.SelfCheck(libraryID)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

// pendingIdentification serves
// GET /api/admin/pending-identification[?library_id=&limit=&offset=]:
// unmatched items carrying a low-confidence scrape candidate.
func (s *server) pendingIdentification(w http.ResponseWriter, r *http.Request) {
	libraryID, ok := parseLibraryIDQuery(w, r)
	if !ok {
		return
	}
	limit, offset := 50, 0
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad limit"})
			return
		}
		limit = n
	}
	if v := r.URL.Query().Get("offset"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad offset"})
			return
		}
		offset = n
	}
	items, total, err := s.deps.Library.PendingIdentification(libraryID, limit, offset)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items": items, "total": total, "limit": limit, "offset": offset,
	})
}

// repairMediainfo serves POST /api/admin/self-check/repair-mediainfo:
// body {"library_id":0,"dry_run":true}. Dry-run (default true when
// omitted? no — explicit) counts only; dry_run=false rewrites stored
// mediainfo sanitized. Preview and repair are separate calls.
func (s *server) repairMediainfo(w http.ResponseWriter, r *http.Request) {
	var req struct {
		LibraryID int64 `json:"library_id"`
		DryRun    *bool `json:"dry_run"`
	}
	if r.Body != nil {
		json.NewDecoder(r.Body).Decode(&req)
	}
	dryRun := true
	if req.DryRun != nil {
		dryRun = *req.DryRun
	}
	files, entries, err := s.deps.Library.RepairMediainfo(req.LibraryID, dryRun)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"dry_run": dryRun, "files": files, "external_entries": entries,
	})
}

// pendingIdentificationAction serves retry/cancel for one pending item.
func (s *server) pendingIdentificationAction(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
			return
		}
		if action == "retry" {
			err = s.deps.Library.RetryPendingIdentification(id)
		} else {
			err = s.deps.Library.DismissPendingIdentification(id)
		}
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "action": action, "id": id})
	}
}
