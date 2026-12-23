package web

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"hehe-emby/internal/activity"
	"hehe-emby/internal/library"
)

// --- item lock ---

func (s *server) lockItem(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	var req struct {
		Locked bool `json:"locked"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	if err := s.deps.Library.SetLocked(id, req.Locked); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"locked": req.Locked})
}

// --- manual identification ---

func (s *server) identifySearch(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	var req struct {
		Query string `json:"query"`
		Year  int    `json:"year"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	results, err := s.deps.Scrape.IdentifySearch(id, req.Query, req.Year)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	out := []map[string]any{}
	for _, res := range results {
		out = append(out, map[string]any{
			"tmdb_id": res.ID, "title": res.DisplayTitle(), "date": res.Date(),
			"overview": res.Overview, "rating": res.VoteAverage, "poster_path": res.PosterPath,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": out})
}

func (s *server) identifyApply(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	var req struct {
		TMDBID int `json:"tmdb_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.TMDBID == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tmdb_id required"})
		return
	}
	res, err := s.deps.Scrape.IdentifyApply(id, req.TMDBID)
	if err != nil {
		s.emit(activity.TypeMetadataScrapeFailed, "", actorName(r),
			"item:"+strconv.FormatInt(id, 10),
			map[string]any{"item_id": id, "provider": "tmdb", "error": err.Error()})
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	s.emit(activity.TypeItemIdentified, "", actorName(r),
		"item:"+strconv.FormatInt(id, 10),
		map[string]any{"item_id": id, "name": res.Name, "provider": "tmdb",
			"provider_id": strconv.Itoa(req.TMDBID)})
	writeJSON(w, http.StatusOK, res)
}

// --- people admin ---

func (s *server) listPeople(w http.ResponseWriter, r *http.Request) {
	people, err := s.deps.Library.ListPeople()
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"people": people})
}

func (s *server) getPerson(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	visible, restricted := visibleFor(currentUser(r))
	if !s.deps.Library.PersonVisible(id, visible, restricted) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "person not found"})
		return
	}
	p, err := s.deps.Library.GetPerson(id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "person not found"})
		return
	}
	items, err := s.deps.Library.PersonItems(id)
	if err != nil {
		writeErr(w, err)
		return
	}
	filtered := items[:0]
	for _, it := range items {
		if canSeeLibrary(currentUser(r), it.LibraryID) {
			filtered = append(filtered, it)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"person": p, "items": filtered})
}

func (s *server) mergePeople(w http.ResponseWriter, r *http.Request) {
	var req struct {
		FromID int64 `json:"from_id"`
		ToID   int64 `json:"to_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	if err := s.deps.Library.MergePeople(req.FromID, req.ToID); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "merged"})
}

// dedupePeople merges every group of people sharing an external id
// (batch 5a) and reports how many rows were merged away.
func (s *server) dedupePeople(w http.ResponseWriter, r *http.Request) {
	merged, err := s.deps.Library.DedupePeople()
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "deduped", "merged": merged})
}

func (s *server) hidePerson(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	var req struct {
		Hidden bool `json:"hidden"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	if err := s.deps.Library.SetPersonHidden(id, req.Hidden); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"hidden": req.Hidden})
}

// --- markers ---

func (s *server) getMarkers(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	if !s.requireVisibleItem(w, currentUser(r), id) {
		return
	}
	markers, err := s.deps.Library.GetMarkers(id)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"markers": markers})
}

func (s *server) setMarker(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	var m library.Marker
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	if err := s.deps.Library.SetMarker(id, m); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "saved"})
}

func (s *server) deleteMarker(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	if err := s.deps.Library.DeleteMarker(id, r.PathValue("type")); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- subtitle management ---

func (s *server) itemSubtitles(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	if !s.requireVisibleItem(w, currentUser(r), id) {
		return
	}
	detail, err := s.deps.Library.GetItem(id, 0)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "item not found"})
		return
	}
	out := []map[string]any{}
	for _, f := range detail.Files {
		// Annotate duplicates hidden from MediaStreams (batch 5b) so
		// the admin can see why a sidecar does not appear in clients.
		dedup := library.DedupSubtitles(f)
		hiddenByIndex := map[int]library.HiddenSubtitle{}
		for _, h := range dedup.Hidden {
			if h.External {
				hiddenByIndex[h.Index] = h
			}
		}
		base := library.ExternalSubtitleBase(f)
		for i, sub := range library.SubtitlesForFile(f.Path) {
			subPath := sub.Path
			if u := currentUser(r); u == nil || !u.IsAdmin {
				subPath = filepath.Base(sub.Path)
			}
			idx := base + i
			entry := map[string]any{
				"file_id": f.ID, "path": subPath, "name": filepath.Base(sub.Path),
				"language": sub.Language, "format": sub.Format, "index": idx,
				"title": sub.Title, "is_default": sub.IsDefault,
				"is_forced": sub.IsForced, "is_hearing_impaired": sub.IsHearingImpaired,
				"hidden_duplicate": false,
			}
			if h, ok := hiddenByIndex[idx]; ok {
				entry["hidden_duplicate"] = true
				entry["duplicate_of_index"] = h.KeptIndex
			}
			out = append(out, entry)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"subtitles": out})
}

func (s *server) uploadSubtitle(w http.ResponseWriter, r *http.Request) {
	if !currentUser(r).CanManageSubtitles() {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "subtitle management not allowed"})
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	detail, err := s.deps.Library.GetItem(id, 0)
	if err != nil || len(detail.Files) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "item not found"})
		return
	}
	lib, err := s.deps.Library.GetLibrary(detail.LibraryID)
	if err != nil {
		writeErr(w, err)
		return
	}
	if lib.Mode != "normal" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "readonly library: subtitle upload not allowed"})
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "file field required"})
		return
	}
	defer file.Close()
	name := filepath.Base(header.Filename)
	ext := strings.ToLower(filepath.Ext(name))
	if ext != ".srt" && ext != ".ass" && ext != ".ssa" && ext != ".vtt" && ext != ".sub" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported subtitle extension"})
		return
	}
	// Save beside the media file named after it (<base>[.<lang>].<ext>) so
	// the subtitle is recognized immediately.
	mediaBase := strings.TrimSuffix(detail.Files[0].Path, filepath.Ext(detail.Files[0].Path))
	lang := ""
	if parts := strings.Split(strings.TrimSuffix(name, ext), "."); len(parts) > 1 {
		if last := parts[len(parts)-1]; len(last) <= 5 {
			lang = "." + last
		}
	}
	dest := mediaBase + lang + ext
	out, err := os.Create(dest)
	if err != nil {
		writeErr(w, err)
		return
	}
	defer out.Close()
	if _, err := io.Copy(out, io.LimitReader(file, 10<<20)); err != nil {
		writeErr(w, err)
		return
	}
	s.log.Info("subtitle uploaded", "item", id, "path", dest)
	writeJSON(w, http.StatusOK, map[string]string{"status": "saved", "path": dest})
}

func (s *server) deleteSubtitle(w http.ResponseWriter, r *http.Request) {
	if !currentUser(r).CanManageSubtitles() {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "subtitle management not allowed"})
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	var req struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Path == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path required"})
		return
	}
	detail, err := s.deps.Library.GetItem(id, 0)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "item not found"})
		return
	}
	allowed := false
	for _, f := range detail.Files {
		for _, sub := range library.SubtitlesForFile(f.Path) {
			if sub.Path == req.Path {
				allowed = true
			}
		}
	}
	if !allowed {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path is not a subtitle of this item"})
		return
	}
	if err := os.Remove(req.Path); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}
