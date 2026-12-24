package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"hehe-emby/internal/activity"
	"hehe-emby/internal/display"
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
	// Batch 6: personal OrderedViews order (Configuration), unlisted keep global order.
	if user != nil {
		if ov, ok := user.Configuration["OrderedViews"].([]any); ok && len(ov) > 0 {
			ids := make([]string, 0, len(out))
			byID := map[string]library.Library{}
			for _, l := range out {
				id := strconv.FormatInt(l.ID, 10)
				ids = append(ids, id)
				byID[id] = l
			}
			want := make([]string, 0, len(ov))
			for _, v := range ov {
				want = append(want, fmt.Sprint(v))
			}
			ordered := display.OrderLibraries(ids, want)
			out = out[:0]
			for _, id := range ordered {
				out = append(out, byID[id])
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"libraries": out})
}

// getLibrary returns one library (admin), including options,
// effectiveOptions, last_scan_at and manual_cover.
func (s *server) getLibrary(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	lib, err := s.deps.Library.GetLibrary(id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "library not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"library": lib})
}

// scanRuns returns the library's recent scan history (admin).
func (s *server) scanRuns(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	if _, err := s.deps.Library.GetLibrary(id); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "library not found"})
		return
	}
	runs, err := s.deps.Library.ScanRuns(id, 20)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": runs})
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
		if rules.Chart != nil {
			if err := rules.Chart.Validate(); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
		}
		lib, err := s.deps.Library.CreateDynamicLibrary(req.Name, rules)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		s.log.Info("dynamic library created", "name", lib.Name)
		s.emit(activity.TypeLibraryCreated, "", actorName(r), lib.Name,
			map[string]any{"library_id": lib.ID, "name": lib.Name})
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
	s.emit(activity.TypeLibraryCreated, "", actorName(r), lib.Name,
		map[string]any{"library_id": lib.ID, "name": lib.Name})
	writeJSON(w, http.StatusOK, map[string]any{"library": lib})
}

func (s *server) updateLibrary(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	var req struct {
		Name           string                  `json:"name"`
		Type           string                  `json:"type"`
		Mode           string                  `json:"mode"`
		Paths          []string                `json:"paths"`
		ScrapeLanguage *string                 `json:"scrape_language"`
		DynamicRules   *library.DynamicRules   `json:"dynamic_rules"`
		CoverStyle     *string                 `json:"cover_style"`
		Options        *library.LibraryOptions `json:"options"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		// Options type errors already name the field (options.<field>).
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// Validate options before anything is persisted: an invalid
	// document must leave the library untouched.
	if req.Options != nil {
		if err := req.Options.Validate(); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		// options.metadataMode is authoritative for the mode column.
		req.Mode = req.Options.MetadataMode
	}
	for _, p := range req.Paths {
		if info, err := os.Stat(p); err != nil || !info.IsDir() {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path is not a directory: " + p})
			return
		}
	}
	if req.DynamicRules != nil && req.DynamicRules.Chart != nil {
		if err := req.DynamicRules.Chart.Validate(); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	}
	lib, err := s.deps.Library.UpdateLibraryFull(id, req.Name, req.Type, req.Mode, req.ScrapeLanguage, req.Paths)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if req.Options != nil {
		if err := s.deps.Library.SetLibraryOptions(id, *req.Options); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	}
	if req.DynamicRules != nil {
		s.deps.Library.SetDynamicRules(id, *req.DynamicRules)
	}
	if req.CoverStyle != nil {
		s.deps.Library.SetCoverStyle(id, *req.CoverStyle)
	}
	lib, _ = s.deps.Library.GetLibrary(id)
	s.log.Info("library updated", "id", lib.ID, "name", lib.Name)
	s.emit(activity.TypeLibraryUpdated, "", actorName(r), lib.Name,
		map[string]any{"library_id": lib.ID, "name": lib.Name})
	writeJSON(w, http.StatusOK, map[string]any{"library": lib})
}

func (s *server) deleteLibrary(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	lib, _ := s.deps.Library.GetLibrary(id)
	if err := s.deps.Library.DeleteLibrary(id); err != nil {
		writeErr(w, err)
		return
	}
	name := ""
	if lib != nil {
		name = lib.Name
	}
	s.emit(activity.TypeLibraryDeleted, "", actorName(r), name,
		map[string]any{"library_id": id, "name": name})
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
	// Optional body {"overrides":{...}}: one-scan option overrides,
	// never persisted. An empty body keeps stored options.
	var req struct {
		Overrides *library.ScanOverrides `json:"overrides"`
	}
	if r.Body != nil {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if len(bytes.TrimSpace(body)) > 0 {
			if err := json.Unmarshal(body, &req); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad overrides: " + err.Error()})
				return
			}
		}
	}
	if req.Overrides != nil {
		s.startScanOverrides(id, req.Overrides)
	} else {
		s.startScan(id)
	}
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

// startScanOverrides is startScan with one-scan option overrides.
func (s *server) startScanOverrides(libraryID int64, ov *library.ScanOverrides) {
	s.runScan("lib:"+strconv.FormatInt(libraryID, 10), func() (*library.Scan, error) {
		return s.deps.Library.ScanLibraryWithOverrides(libraryID, ov)
	})
}

// startScanRefreshMode runs a tool-refresh scan honoring the
// library's refreshScan option: quick = scan only (no auto-probe),
// full = scan then force-scrape the library, none = legacy scan
// (scan + auto-probe, the pre-batch-2 behavior).
func (s *server) startScanRefreshMode(lib library.Library) {
	mode := lib.Options.RefreshScan
	s.runScanMode("lib:"+strconv.FormatInt(lib.ID, 10), func() (*library.Scan, error) {
		return s.deps.Library.ScanLibrary(lib.ID)
	}, mode)
}

// startScanDir runs a directory-scoped scan (scan-notify).
func (s *server) startScanDir(libraryID int64, dir string) {
	s.runScan("dir:"+strconv.FormatInt(libraryID, 10)+":"+dir, func() (*library.Scan, error) {
		return s.deps.Library.ScanLibraryPath(libraryID, dir)
	})
}

func (s *server) runScan(key string, fn func() (*library.Scan, error)) {
	s.runScanMode(key, fn, "")
}

func (s *server) runScanMode(key string, fn func() (*library.Scan, error), refreshMode string) {
	s.scanMu.Lock()
	if s.scanning[key] {
		s.scanMu.Unlock()
		return
	}
	s.scanning[key] = true
	s.scanMu.Unlock()
	go func() {
		s.emit(activity.TypeLibraryScanStarted, "", "system", key, map[string]any{"key": key})
		scan, err := fn()
		// Release the scan slot before probing: a long ffprobe pass must
		// not block the next scan of this library.
		s.scanMu.Lock()
		delete(s.scanning, key)
		s.scanMu.Unlock()
		if err != nil {
			s.log.Error("scan failed", "key", key, "err", err)
			s.emit(activity.TypeLibraryScanFailed, "", "system", key,
				map[string]any{"key": key, "error": err.Error()})
			return
		}
		s.log.Info("scan finished", "key", key, "status", scan.Status,
			"added", scan.Added, "updated", scan.Updated, "removed", scan.Removed)
		s.emit(activity.TypeLibraryScanDone, activity.SeverityInfo, "system",
			"library:"+strconv.FormatInt(scan.LibraryID, 10),
			map[string]any{"library_id": scan.LibraryID, "added": scan.Added,
				"updated": scan.Updated, "removed": scan.Removed, "status": scan.Status})
		if scan.Added > 0 {
			s.emit(activity.TypeItemAdded, "", "system",
				"library:"+strconv.FormatInt(scan.LibraryID, 10),
				map[string]any{"library_id": scan.LibraryID, "count": scan.Added})
		}
		if scan.Updated > 0 {
			s.emit(activity.TypeItemUpdated, "", "system",
				"library:"+strconv.FormatInt(scan.LibraryID, 10),
				map[string]any{"library_id": scan.LibraryID, "count": scan.Updated})
		}
		// Auto-probe media info for newly scanned files so players get
		// real codec/duration/bitrate without a manual probe run. Only
		// when the scan actually added/updated files.
		if refreshMode == "full" && scan.LibraryID > 0 && s.deps.Scrape != nil {
			if matched, failed, err := s.deps.Scrape.ScrapeLibrary(scan.LibraryID, true, nil); err == nil {
				s.log.Info("refresh full scrape finished", "library", scan.LibraryID, "matched", matched, "failed", failed)
			}
		}
		if refreshMode != "quick" && scan.LibraryID > 0 && s.deps.Scrape != nil && (scan.Added > 0 || scan.Updated > 0) {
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
			if rules.Chart != nil {
				visible, restricted := visibleFor(currentUser(r))
				items, total, err := s.deps.Library.ChartItemsPage(*rules.Chart, limit, offset, userID, visible, restricted)
				if err != nil {
					writeErr(w, err)
					return
				}
				stripSummaryPaths(items, currentUser(r), s.browseSettings().HidePathNonAdmin)
				writeJSON(w, http.StatusOK, map[string]any{"items": items, "total": total})
				return
			}
			lq := rules.ToQuery(userID, limit, offset)
			restrictQuery(&lq, currentUser(r))
			if q.Get("sort") != "" {
				lq.Sort = normalizeSort(q.Get("sort"))
				lq.SortDesc = sortDescParam(q.Get("sort"), q.Get("order"))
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
			stripSummaryPaths(items, currentUser(r), s.browseSettings().HidePathNonAdmin)
			writeJSON(w, http.StatusOK, map[string]any{"items": items, "total": total})
			return
		}
	}
	lq := library.ListQuery{
		LibraryID: libID, Type: q.Get("type"), Search: q.Get("search"),
		Genre: q.Get("genre"), Studio: q.Get("studio"), Year: year,
		Sort: normalizeSort(q.Get("sort")), SortDesc: sortDescParam(q.Get("sort"), q.Get("order")),
		Limit: limit, Offset: offset, UserID: userID,
	}
	// Merge display gates (batch 2): cross-library merge needs the
	// personal merge preference (merge=1) AND the library's
	// enableMerge; same-library merge follows mergeSame alone.
	if lib, err := s.deps.Library.GetLibrary(libID); err == nil {
		lq.MergeCross = q.Get("merge") == "1" && lib.Options.EnableMerge
		lq.MergeSame = lib.Options.MergeSame
		lq.Merge = lq.MergeCross || lq.MergeSame
	}
	restrictQuery(&lq, currentUser(r))
	items, total, err := s.deps.Library.ListItems(lq)
	if err != nil {
		writeErr(w, err)
		return
	}
	stripSummaryPaths(items, currentUser(r), s.browseSettings().HidePathNonAdmin)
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
	hideStrm := false
	if lib, err := s.deps.Library.GetLibrary(detail.LibraryID); err == nil {
		hideStrm = lib.Options.HideStrmURL
	}
	hideDetailPaths(detail, currentUser(r), hideStrm, s.browseSettings().HidePathNonAdmin)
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
	stripSummaryPaths(items, currentUser(r), s.browseSettings().HidePathNonAdmin)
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
	typ := r.PathValue("type")
	if pid, isPerson := rawPersonID(id); isPerson && strings.EqualFold(typ, "Primary") {
		// Person namespace: never fall through to the colliding item.
		visible, restricted := visibleFor(currentUser(r))
		if !s.deps.Library.PersonVisible(pid, visible, restricted) {
			http.NotFound(w, r)
			return
		}
		path, err := s.deps.Library.PersonImagePath(pid)
		if err != nil || path == "" {
			http.NotFound(w, r)
			return
		}
		s.serveImagePath(w, r, path)
		return
	}
	if !s.canSeeItem(currentUser(r), id) {
		// Person-as-item avatar fetch (see fallback below).
		visible, restricted := visibleFor(currentUser(r))
		if !(strings.EqualFold(typ, "Primary") && s.deps.Library.PersonVisible(id, visible, restricted)) {
			http.NotFound(w, r)
			return
		}
	}
	for _, canon := range []string{"Primary", "Backdrop", "Thumb", "Logo", "Banner", "Art", "Disc"} {
		if strings.EqualFold(typ, canon) {
			typ = canon
			break
		}
	}
	path, err := s.deps.Library.ImagePath(id, typ)
	if err != nil {
		// VidHub/Emby clients fetch cast avatars as
		// /Items/{personId}/Images/Primary; fall back to the person.
		if typ == "Primary" {
			visible, restricted := visibleFor(currentUser(r))
			if s.deps.Library.PersonVisible(id, visible, restricted) {
				if pp, perr := s.deps.Library.PersonImagePath(id); perr == nil && pp != "" {
					path, err = pp, nil
				}
			}
		}
		if err != nil {
			http.NotFound(w, r)
			return
		}
	}
	s.serveImagePath(w, r, path)
}

// serveImagePath serves a local or remote image path, proxying remote
// URLs through the cache (clients may not reach image.tmdb.org).
func (s *server) serveImagePath(w http.ResponseWriter, r *http.Request, path string) {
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
	if maxWidth > 0 || format == "webp" {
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
