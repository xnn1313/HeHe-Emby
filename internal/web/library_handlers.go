package web

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"hehe-emby/internal/library"
)

// --- libraries ---

func (s *server) listLibraries(w http.ResponseWriter, r *http.Request) {
	libs, err := s.deps.Library.ListLibraries()
	if err != nil {
		writeErr(w, err)
		return
	}
	user := currentUser(r)
	visible, restricted := visibleFor(user)
	out := []library.Library{}
	for _, l := range libs {
		if !canSeeLibrary(user, l.ID) {
			continue
		}
		if user == nil || !user.IsAdmin {
			l.Paths = nil // real paths are admin-only
		}
		if rules, ok := library.ParseDynamicRules(l.DynamicRules); ok && restricted {
			if n, err := s.deps.Library.DynamicCountVisible(rules, visible, restricted); err == nil {
				l.ItemCount = n
			}
			if l.CoverItemID > 0 && !s.canSeeItem(user, l.CoverItemID) {
				l.CoverItemID = 0
			}
		}
		out = append(out, l)
	}
	writeJSON(w, http.StatusOK, map[string]any{"libraries": out})
}

func (s *server) createLibrary(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name           string                `json:"name"`
		Type           string                `json:"type"`
		Mode           string                `json:"mode"`
		Paths          []string              `json:"paths"`
		ScrapeLanguage *string               `json:"scrape_language"`
		DynamicRules   *library.DynamicRules `json:"dynamic_rules"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	if req.Type == "dynamic" || req.DynamicRules != nil {
		rules := library.DynamicRules{}
		if req.DynamicRules != nil {
			rules = *req.DynamicRules
		}
		lib, err := s.deps.Library.CreateDynamicLibrary(req.Name, rules)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		s.log.Info("dynamic library created", "name", lib.Name)
		writeJSON(w, http.StatusOK, map[string]any{"library": lib})
		return
	}
	for _, p := range req.Paths {
		if info, err := os.Stat(p); err != nil || !info.IsDir() {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path is not a directory: " + p})
			return
		}
	}
	lib, err := s.deps.Library.CreateLibrary(req.Name, req.Type, req.Mode, req.Paths)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	s.log.Info("library created", "name", lib.Name, "type", lib.Type, "mode", lib.Mode)
	writeJSON(w, http.StatusOK, map[string]any{"library": lib})
}

func (s *server) updateLibrary(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	var req struct {
		Name           string                `json:"name"`
		Type           string                `json:"type"`
		Mode           string                `json:"mode"`
		Paths          []string              `json:"paths"`
		ScrapeLanguage *string               `json:"scrape_language"`
		DynamicRules   *library.DynamicRules `json:"dynamic_rules"`
		CoverStyle     *string               `json:"cover_style"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	for _, p := range req.Paths {
		if info, err := os.Stat(p); err != nil || !info.IsDir() {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path is not a directory: " + p})
			return
		}
	}
	lib, err := s.deps.Library.UpdateLibraryFull(id, req.Name, req.Type, req.Mode, req.ScrapeLanguage, req.Paths)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if req.DynamicRules != nil {
		s.deps.Library.SetDynamicRules(id, *req.DynamicRules)
	}
	if req.CoverStyle != nil {
		s.deps.Library.SetCoverStyle(id, *req.CoverStyle)
	}
	lib, _ = s.deps.Library.GetLibrary(id)
	s.log.Info("library updated", "id", lib.ID, "name", lib.Name)
	writeJSON(w, http.StatusOK, map[string]any{"library": lib})
}

func (s *server) deleteLibrary(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	if err := s.deps.Library.DeleteLibrary(id); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *server) orderLibraries(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs []int64 `json:"ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	if err := s.deps.Library.SetLibraryOrder(req.IDs); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *server) scanLibrary(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	if _, err := s.deps.Library.GetLibrary(id); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "library not found"})
		return
	}
	s.startScan(id)
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "started"})
}

func (s *server) scanStatus(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	scan, err := s.deps.Library.LatestScan(id)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"scan": nil})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"scan": scan})
}

// startScan runs a full-library scan in the background, coalescing duplicates.
func (s *server) startScan(libraryID int64) {
	s.runScan("lib:"+strconv.FormatInt(libraryID, 10), func() (*library.Scan, error) {
		return s.deps.Library.ScanLibrary(libraryID)
	})
}

// startScanDir runs a directory-scoped scan (scan-notify).
func (s *server) startScanDir(libraryID int64, dir string) {
	s.runScan("dir:"+strconv.FormatInt(libraryID, 10)+":"+dir, func() (*library.Scan, error) {
		return s.deps.Library.ScanLibraryPath(libraryID, dir)
	})
}

func (s *server) runScan(key string, fn func() (*library.Scan, error)) {
	s.scanMu.Lock()
	if s.scanning[key] {
		s.scanMu.Unlock()
		return
	}
	s.scanning[key] = true
	s.scanMu.Unlock()
	go func() {
		scan, err := fn()
		// Release the scan slot before probing: a long ffprobe pass must
		// not block the next scan of this library.
		s.scanMu.Lock()
		delete(s.scanning, key)
		s.scanMu.Unlock()
		if err != nil {
			s.log.Error("scan failed", "key", key, "err", err)
			return
		}
		s.log.Info("scan finished", "key", key, "status", scan.Status,
			"added", scan.Added, "updated", scan.Updated, "removed", scan.Removed)
		// Auto-probe media info for newly scanned files so players get
		// real codec/duration/bitrate without a manual probe run. Only
		// when the scan actually added/updated files.
		if scan.LibraryID > 0 && s.deps.Scrape != nil && (scan.Added > 0 || scan.Updated > 0) {
			if ok, failed, err := s.deps.Scrape.ProbeLibrary(scan.LibraryID, nil); err == nil && (ok > 0 || failed > 0) {
				s.log.Info("auto probe finished", "library", scan.LibraryID, "ok", ok, "failed", failed)
			}
		}
	}()
}

// --- browsing ---

func (s *server) listItems(w http.ResponseWriter, r *http.Request) {
	libID, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	q := r.URL.Query()
	year, _ := strconv.Atoi(q.Get("year"))
	limit, _ := strconv.Atoi(q.Get("limit"))
	offset, _ := strconv.Atoi(q.Get("offset"))
	var userID int64
	if u := currentUser(r); u != nil {
		userID = u.ID
	}
	if !canSeeLibrary(currentUser(r), libID) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "library not found"})
		return
	}
	// Dynamic library: items come from rules across all libraries.
	if lib, err := s.deps.Library.GetLibrary(libID); err == nil {
		if rules, ok := library.ParseDynamicRules(lib.DynamicRules); ok {
			lq := rules.ToQuery(userID, limit, offset)
			restrictQuery(&lq, currentUser(r))
			if q.Get("sort") != "" {
				lq.Sort = q.Get("sort")
			}
			if q.Get("genre") != "" {
				lq.Genre = q.Get("genre")
			}
			if year > 0 {
				lq.Year = year
			}
			items, total, err := s.deps.Library.ListItems(lq)
			if err != nil {
				writeErr(w, err)
				return
			}
			stripSummaryPaths(items, currentUser(r))
			writeJSON(w, http.StatusOK, map[string]any{"items": items, "total": total})
			return
		}
	}
	lq := library.ListQuery{
		LibraryID: libID, Type: q.Get("type"), Search: q.Get("search"),
		Genre: q.Get("genre"), Studio: q.Get("studio"), Year: year,
		Sort: normalizeSort(q.Get("sort")), Limit: limit, Offset: offset, UserID: userID,
		Merge: q.Get("merge") == "1",
	}
	restrictQuery(&lq, currentUser(r))
	items, total, err := s.deps.Library.ListItems(lq)
	if err != nil {
		writeErr(w, err)
		return
	}
	stripSummaryPaths(items, currentUser(r))
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "total": total})
}

func (s *server) getItem(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	var userID int64
	if u := currentUser(r); u != nil {
		userID = u.ID
	}
	if !s.requireVisibleItem(w, currentUser(r), id) {
		return
	}
	detail, err := s.deps.Library.GetItem(id, userID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "item not found"})
		return
	}
	hideDetailPaths(detail, currentUser(r))
	writeJSON(w, http.StatusOK, map[string]any{"item": detail})
}

func (s *server) searchHints(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	if strings.TrimSpace(q) == "" {
		writeJSON(w, http.StatusOK, map[string]any{"items": []any{}, "people": []any{}})
		return
	}
	visible, restricted := visibleFor(currentUser(r))
	items, people, err := s.deps.Library.SearchHintsVisible(q, 20, visible, restricted)
	if err != nil {
		writeErr(w, err)
		return
	}
	stripSummaryPaths(items, currentUser(r))
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "people": people})
}

func (s *server) facets(w http.ResponseWriter, r *http.Request) {
	libID, _ := strconv.ParseInt(r.URL.Query().Get("library_id"), 10, 64)
	if libID > 0 && !canSeeLibrary(currentUser(r), libID) {
		writeJSON(w, http.StatusOK, map[string]any{"genres": []string{}, "studios": []string{}, "years": []int{}})
		return
	}
	visible, restricted := visibleFor(currentUser(r))
	genres, studios, years, err := s.deps.Library.FacetsVisible(libID, visible, restricted)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"genres": genres, "studios": studios, "years": years})
}

func (s *server) setUserData(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	user := currentUser(r)
	if user == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "login required"})
		return
	}
	var req struct {
		Played        *bool  `json:"played"`
		Favorite      *bool  `json:"favorite"`
		PositionTicks *int64 `json:"position_ticks"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	if !s.requireVisibleItem(w, user, id) {
		return
	}
	ud, err := s.deps.Library.SetUserData(user.ID, id, req.Played, req.Favorite, req.PositionTicks)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"user_data": ud})
}

func (s *server) itemImage(w http.ResponseWriter, r *http.Request) {
	rawID := r.PathValue("id")
	if strings.HasPrefix(rawID, "lib-") {
		if libID, err := strconv.ParseInt(strings.TrimPrefix(rawID, "lib-"), 10, 64); err != nil || !canSeeLibrary(currentUser(r), libID) {
			http.NotFound(w, r)
			return
		}
		// CollectionFolder image: serve the library cover item's art.
		if libID, err := strconv.ParseInt(strings.TrimPrefix(rawID, "lib-"), 10, 64); err == nil {
			if libs, err := s.deps.Library.ListLibraries(); err == nil {
				for _, l := range libs {
					if l.ID == libID && l.CoverItemID > 0 {
						rawID = strconv.FormatInt(l.CoverItemID, 10)
						break
					}
				}
			}
		}
	}
	id, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if !s.canSeeItem(currentUser(r), id) {
		http.NotFound(w, r)
		return
	}
	typ := r.PathValue("type")
	for _, canon := range []string{"Primary", "Backdrop", "Thumb", "Logo", "Banner", "Art", "Disc"} {
		if strings.EqualFold(typ, canon) {
			typ = canon
			break
		}
	}
	path, err := s.deps.Library.ImagePath(id, typ)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	maxWidth, _ := strconv.Atoi(r.URL.Query().Get("maxWidth"))
	if maxWidth > 0 {
		format := r.URL.Query().Get("format")
		if format == "" && strings.Contains(r.Header.Get("Accept"), "image/webp") {
			format = "webp"
		}
		if resized, err := s.deps.Library.ResizedImage(path, maxWidth, format); err == nil {
			path = resized
		}
	}
	w.Header().Set("Cache-Control", "public, max-age=86400")
	http.ServeFile(w, r, path)
}

// --- filesystem picker (admin) ---

func (s *server) fsDirectories(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if path == "" {
		path = "/"
	}
	path = filepath.Clean(path)
	entries, err := os.ReadDir(path)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	type dirEntry struct {
		Name string `json:"name"`
		Path string `json:"path"`
	}
	dirs := []dirEntry{}
	for _, e := range entries {
		if e.IsDir() {
			dirs = append(dirs, dirEntry{Name: e.Name(), Path: filepath.Join(path, e.Name())})
		}
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].Name < dirs[j].Name })
	parent := filepath.Dir(path)
	writeJSON(w, http.StatusOK, map[string]any{"path": path, "parent": parent, "dirs": dirs})
}

// --- scan notifications + path mappings ---

type pathMapping struct {
	From string `json:"from"`
	To   string `json:"to"`
}

func (s *server) loadPathMappings() []pathMapping {
	v, err := s.deps.Store.Get().GetSetting("path_mappings")
	if err != nil || v == "" {
		return nil
	}
	var out []pathMapping
	json.Unmarshal([]byte(v), &out)
	return out
}

func (s *server) applyMapping(path string) string {
	best := ""
	mapped := path
	for _, m := range s.loadPathMappings() {
		if strings.HasPrefix(path, m.From) && len(m.From) > len(best) {
			best = m.From
			mapped = m.To + strings.TrimPrefix(path, m.From)
		}
	}
	return mapped
}

func (s *server) libraryForPath(path string) (int64, bool) {
	libs, err := s.deps.Library.ListLibraries()
	if err != nil {
		return 0, false
	}
	for _, lib := range libs {
		for _, root := range lib.Paths {
			if path == root || strings.HasPrefix(path, root+string(filepath.Separator)) {
				return lib.ID, true
			}
		}
	}
	return 0, false
}

// scanNotify accepts both our format {"paths":[...]} and Emby's
// {"Updates":[{"Path":"..."}]}. Each path is mapped, matched to a library,
// and scanned at directory scope after a 5s debounce.
func (s *server) scanNotify(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Paths   []string `json:"paths"`
		Updates []struct {
			Path string `json:"Path"`
		} `json:"Updates"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	paths := req.Paths
	for _, u := range req.Updates {
		paths = append(paths, u.Path)
	}
	queued := map[int64]bool{}
	for _, p := range paths {
		mapped := s.applyMapping(filepath.Clean(p))
		// Notify paths may point at a file; scan its directory.
		if info, err := os.Stat(mapped); err == nil && !info.IsDir() {
			mapped = filepath.Dir(mapped)
		}
		if libID, ok := s.libraryForPath(mapped); ok {
			s.scheduleScanDir(libID, mapped)
			queued[libID] = true
		}
	}
	ids := make([]int64, 0, len(queued))
	for id := range queued {
		ids = append(ids, id)
	}
	writeJSON(w, http.StatusOK, map[string]any{"queued_libraries": ids})
}

func (s *server) scheduleScanDir(libraryID int64, dir string) {
	key := "dir:" + strconv.FormatInt(libraryID, 10) + ":" + dir
	s.scanMu.Lock()
	defer s.scanMu.Unlock()
	if t, ok := s.scanTimers[key]; ok {
		t.Stop()
	}
	s.scanTimers[key] = time.AfterFunc(5*time.Second, func() { s.startScanDir(libraryID, dir) })
}

func (s *server) getPathMappings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"path_mappings": s.loadPathMappings()})
}

func (s *server) setPathMappings(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Mappings []pathMapping `json:"path_mappings"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	data, _ := json.Marshal(req.Mappings)
	if err := s.deps.Store.Get().SetSetting("path_mappings", string(data)); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *server) testPathMapping(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	mapped := s.applyMapping(filepath.Clean(req.Path))
	libID, ok := s.libraryForPath(mapped)
	writeJSON(w, http.StatusOK, map[string]any{"mapped": mapped, "library_id": libID, "matched": ok})
}
