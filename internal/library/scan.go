package library

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hehe-emby/internal/settings"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

type foundFile struct {
	path  string
	size  int64
	mtime int64
	root  string
	rel   string
}

// ScanLibrary runs a full incremental scan of one library.
func (s *Service) ScanLibrary(libraryID int64) (*Scan, error) {
	return s.scan(libraryID, "", nil)
}

// ScanLibraryWithOverrides is ScanLibrary with one-scan option
// overrides (strictScan/scanRepair/preserveStrmMediaInfo); overrides
// apply to this run only and are never persisted.
func (s *Service) ScanLibraryWithOverrides(libraryID int64, ov *ScanOverrides) (*Scan, error) {
	return s.scan(libraryID, "", ov)
}

// ScanLibraryPath scans only one directory inside a library (scan-notify
// path). Removals are computed only within that directory.
func (s *Service) ScanLibraryPath(libraryID int64, dir string) (*Scan, error) {
	return s.scan(libraryID, filepath.Clean(dir), nil)
}

// executor is the statement surface shared by *store.DB and *store.Tx.
// Scan writes run through a transaction so a round commits atomically.
type executor interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
	Insert(query string, args ...any) (int64, error)
}

func (s *Service) scan(libraryID int64, scopeDir string, ov *ScanOverrides) (*Scan, error) {
	lib, err := s.GetLibrary(libraryID)
	if err != nil {
		return nil, err
	}
	// One-scan overrides ride on the library copy; downstream scan
	// code reads lib.Options, so nothing persists.
	lib.Options = lib.Options.Apply(ov)
	started := time.Now().Unix()
	scanID, err := s.db().Insert(`INSERT INTO scans(library_id, started_at, status) VALUES (?, ?, 'running')`, libraryID, started)
	if err != nil {
		return nil, err
	}
	scan := &Scan{ID: scanID, LibraryID: libraryID, StartedAt: started, Status: "running"}
	if runID, err := s.db().Insert(`INSERT INTO scan_runs(library_id, started_at, status) VALUES (?, ?, 'running')`,
		libraryID, started); err == nil {
		scan.runID = runID
	}
	fail := func(err error) (*Scan, error) {
		scan.Status = "failed"
		scan.Message = err.Error()
		scan.Added, scan.Updated, scan.Removed = 0, 0, 0
		if scan.Errors == 0 {
			scan.Errors = 1
		}
		scan.FinishedAt = time.Now().Unix()
		s.finishScan(scan)
		return scan, err
	}

	// 1. Collect files on disk (outside the transaction: a slow network
	// walk must not hold the write lock). Readonly libraries are never
	// written to; this scanner never writes to media directories at all.
	// Delete protection (hard): if any root/scope is unreachable or any
	// walk error occurs (including a broken media symlink), additions
	// still apply but NO deletions happen this round. A dropped network
	// mount must never cascade-delete items and their user data.
	var found []foundFile
	var unreachable []string
	var walkErrs []string
	for _, root := range lib.Paths {
		root = filepath.Clean(root)
		walkRoot := root
		if scopeDir != "" {
			if scopeDir != root && !strings.HasPrefix(scopeDir, root+string(filepath.Separator)) {
				continue
			}
			walkRoot = scopeDir
		}
		info, err := os.Stat(walkRoot)
		if err != nil || !info.IsDir() {
			unreachable = append(unreachable, walkRoot)
			continue
		}
		w := &walker{root: root, visited: map[string]bool{dirKey(info, walkRoot): true}}
		w.walk(walkRoot)
		found = append(found, w.found...)
		walkErrs = append(walkErrs, w.walkErrs...)
	}

	// 2. Apply the round atomically: existing-file snapshot, item/file
	// upserts, deletions and empty-container cleanup commit together or
	// roll back together. A failure mid-round leaves no partial state.
	tx, err := s.db().Begin()
	if err != nil {
		return fail(err)
	}
	if err := s.applyScan(tx, lib, scopeDir, found, unreachable, walkErrs, scan); err != nil {
		tx.Rollback()
		return fail(err)
	}
	if err := tx.Commit(); err != nil {
		return fail(err)
	}
	scan.FinishedAt = time.Now().Unix()
	s.finishScan(scan)
	return scan, nil
}

func (s *Service) applyScan(tx executor, lib *Library, scopeDir string, found []foundFile, unreachable, walkErrs []string, scan *Scan) error {
	// Existing files in DB for this library (scoped when dir-scan).
	existing := map[string]ItemFile{}
	rows, err := tx.Query(`SELECT f.id, f.item_id, f.path, f.size, f.mtime, f.is_strm, f.strm_target, f.bitrate,
		f.content_hash, CASE WHEN f.mediainfo_json <> '' THEN 1 ELSE 0 END
		FROM item_files f JOIN items i ON i.id = f.item_id WHERE i.library_id = ?`, lib.ID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var f ItemFile
		var isStrm, hasMediainfo int
		if err := rows.Scan(&f.ID, &f.ItemID, &f.Path, &f.Size, &f.Mtime, &isStrm, &f.StrmTarget, &f.Bitrate,
			&f.ContentHash, &hasMediainfo); err != nil {
			rows.Close()
			return err
		}
		f.IsStrm = isStrm == 1
		f.HasMediainfo = hasMediainfo == 1
		if scopeDir != "" && f.Path != scopeDir && !strings.HasPrefix(f.Path, scopeDir+string(filepath.Separator)) {
			continue
		}
		existing[f.Path] = f
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	// Walk problems count as scan errors (scan_runs.errors).
	scan.Errors += len(unreachable) + len(walkErrs)

	// Parallel file preparation (fingerprints, strm targets, sidecar
	// mediainfo) bounded by options.scanConcurrency; the DB apply
	// below stays serial inside the transaction.
	prep := s.prepareFiles(lib, found, existing)

	// Group files into titles and upsert items and files.
	foundPaths := map[string]bool{}
	for _, g := range groupFiles(lib, found) {
		if err := s.upsertGroup(tx, lib, g, existing, scan, prep); err != nil {
			return err
		}
		for _, f := range g.files {
			foundPaths[f.path] = true
		}
	}

	// scanRepair: stored mediainfo that no longer parses is retried
	// from its sidecar, else cleared so the file re-enters the probe
	// queue (non-strm) instead of serving broken stream data forever.
	if lib.Options.ScanRepair {
		if err := s.repairStoredMediainfo(tx, lib, scopeDir, scan); err != nil {
			return err
		}
	}

	// Removals with delete protection (guards preserved from 0.9.0):
	// unreachable root / any walk error blocks deletions outright; a
	// missing fraction above the ratio (with >10 known files) blocks too.
	var removed []ItemFile
	for path, f := range existing {
		if !foundPaths[path] {
			removed = append(removed, f)
		}
	}
	if len(unreachable) > 0 || len(walkErrs) > 0 {
		scan.Status = "delete_blocked"
		parts := []string{}
		if len(unreachable) > 0 {
			parts = append(parts, "unreachable roots: "+strings.Join(unreachable, ", "))
		}
		if len(walkErrs) > 0 {
			shown := walkErrs
			if len(shown) > 3 {
				shown = shown[:3]
			}
			parts = append(parts, fmt.Sprintf("%d walk errors (first: %s)", len(walkErrs), strings.Join(shown, "; ")))
		}
		scan.Message = "delete protection: " + strings.Join(parts, "; ") + "; deletions skipped"
	} else if len(existing) > 10 && len(removed) > 0 &&
		float64(len(removed))/float64(len(existing)) > s.DeleteProtectionRatio {
		scan.Status = "delete_blocked"
		scan.Message = fmt.Sprintf("delete protection: %d of %d files missing (%.0f%%), deletions skipped",
			len(removed), len(existing), 100*float64(len(removed))/float64(len(existing)))
	} else {
		for _, f := range removed {
			if _, err := tx.Exec(`DELETE FROM item_files WHERE id = ?`, f.ID); err != nil {
				return err
			}
			scan.Removed++
		}
		if err := s.cleanupEmptyItems(tx, lib.ID); err != nil {
			return err
		}
		scan.Status = "done"
	}
	// Empty season/series containers are always cleaned (they hold no
	// files or user data); this also merges away duplicate seasons left
	// by older scans once their episodes reparent to the merged season.
	// It cannot delete anything delete-protection is guarding: a season
	// or series whose episodes still exist is by definition not empty.
	return s.cleanupEmptyContainers(tx, lib.ID)
}

// walker collects video files under one root, following symlinked
// directories and files (115/网盘 soft-link layouts) with cycle
// protection: each real directory (device+inode) is entered once, so a
// symlink loop or a second link to an already-walked tree is skipped
// rather than recursing forever or double-counting files. Real entries
// are processed before symlinks at each level, so when both a real dir
// and a link to it exist, items key on the real path deterministically.
type walker struct {
	root     string
	visited  map[string]bool
	found    []foundFile
	walkErrs []string
}

func dirKey(info os.FileInfo, path string) string {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return fmt.Sprintf("%v:%v", st.Dev, st.Ino)
	}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	return path
}

func (w *walker) walk(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		w.walkErrs = append(w.walkErrs, dir+": "+err.Error())
		return
	}
	sort.SliceStable(entries, func(i, j int) bool {
		iLink := entries[i].Type()&fs.ModeSymlink != 0
		jLink := entries[j].Type()&fs.ModeSymlink != 0
		return !iLink && jLink
	})
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		info, err := os.Stat(path) // follows symlinks
		if err != nil {
			// Broken symlink: if it could be media (video name or an
			// extensionless would-be directory), it is a walk error and
			// delete protection blocks removals this round — the target
			// mount may simply be down. A dangling poster/nfo link is
			// not media and must not block deletions forever.
			if e.Type()&fs.ModeSymlink != 0 && !IsVideoFile(path) && filepath.Ext(path) != "" {
				continue
			}
			w.walkErrs = append(w.walkErrs, path+": "+err.Error())
			continue
		}
		if info.IsDir() {
			if strings.HasPrefix(e.Name(), ".") {
				continue // hidden dir
			}
			if extraDirNames[strings.ToLower(strings.TrimSpace(e.Name()))] {
				continue // extras/trailers/... never become main items
			}
			key := dirKey(info, path)
			if w.visited[key] {
				continue // cycle or duplicate link to a walked tree
			}
			w.visited[key] = true
			w.walk(path)
			continue
		}
		if !IsVideoFile(path) {
			continue
		}
		rel, err := filepath.Rel(w.root, path)
		if err != nil {
			continue
		}
		if IsExtraFile(rel) {
			continue
		}
		w.found = append(w.found, foundFile{path: path, size: info.Size(), mtime: info.ModTime().Unix(), root: w.root, rel: rel})
	}
}

func (s *Service) finishScan(scan *Scan) {
	if scan.repaired > 0 {
		note := fmt.Sprintf("scanRepair: %d repaired", scan.repaired)
		if scan.Message != "" {
			scan.Message += "; " + note
		} else {
			scan.Message = note
		}
	}
	s.db().Exec(`UPDATE scans SET finished_at = ?, status = ?, added = ?, updated = ?, removed = ?, message = ? WHERE id = ?`,
		scan.FinishedAt, scan.Status, scan.Added, scan.Updated, scan.Removed, scan.Message, scan.ID)
	if scan.runID > 0 {
		s.db().Exec(`UPDATE scan_runs SET finished_at = ?, added = ?, updated = ?, deleted = ?, errors = ?, status = ? WHERE id = ?`,
			scan.FinishedAt, scan.Added, scan.Updated, scan.Removed, scan.Errors, scan.Status, scan.runID)
	}
}

func (s *Service) cleanupEmptyItems(exec executor, libraryID int64) error {
	// Movies/episodes with no files, then empty seasons, then empty series.
	if _, err := exec.Exec(`DELETE FROM items WHERE library_id = ? AND type IN ('movie','episode')
		AND id NOT IN (SELECT item_id FROM item_files)`, libraryID); err != nil {
		return err
	}
	return s.cleanupEmptyContainers(exec, libraryID)
}

func (s *Service) cleanupEmptyContainers(exec executor, libraryID int64) error {
	if _, err := exec.Exec(`DELETE FROM items WHERE library_id = ? AND type = 'season'
		AND id NOT IN (SELECT parent_id FROM items WHERE parent_id IS NOT NULL)`, libraryID); err != nil {
		return err
	}
	_, err := exec.Exec(`DELETE FROM items WHERE library_id = ? AND type = 'series'
		AND id NOT IN (SELECT series_id FROM items WHERE series_id IS NOT NULL)`, libraryID)
	return err
}

type fileGroup struct {
	kind  string // movie | series
	key   string // group directory (movie dir or show dir) or file path for loose files
	root  string
	files []foundFile
}

// groupFiles assigns each found file to a movie or series group.
//
// Mixed libraries classify per file, not per top-level directory (the
// old rule — any SxxEyy anywhere under a top dir makes the whole dir a
// series — swallowed standalone movies sharing a folder with a show,
// and merged sibling shows into one). A file is an episode when its
// name carries S/E numbering, it sits in (or under) a season directory,
// or an ancestor directory declares itself a show via tvshow.nfo; the
// show directory is the season dir's parent, the tvshow.nfo dir, or
// the episode file's own directory. Everything else is a movie grouped
// by its directory (loose files stand alone), so a movie next to a
// show's seasons stays a movie and an episode next to movies stays an
// episode. Unnumbered files inside a season dir are episodes; an
// unnumbered file directly in a show dir without tvshow.nfo is treated
// as a standalone movie (with tvshow.nfo it is an episode).
func groupFiles(lib *Library, found []foundFile) []fileGroup {
	groups := map[string]*fileGroup{}
	var order []string
	add := func(kind, key, root string, f foundFile) {
		gk := kind + "\x00" + key
		g, ok := groups[gk]
		if !ok {
			g = &fileGroup{kind: kind, key: key, root: root}
			groups[gk] = g
			order = append(order, gk)
		}
		g.files = append(g.files, f)
	}
	addMovie := func(f foundFile) {
		if dir := filepath.Dir(f.path); dir == f.root {
			add("movie", f.path, f.root, f)
		} else {
			add("movie", dir, f.root, f)
		}
	}

	// tvshow.nfo presence per directory, cached (mixed classification).
	nfoShow := map[string]bool{}
	hasShowNFO := func(dir string) bool {
		if v, ok := nfoShow[dir]; ok {
			return v
		}
		v := fileExists(filepath.Join(dir, "tvshow.nfo"))
		nfoShow[dir] = v
		return v
	}

	for _, f := range found {
		parts := strings.Split(f.rel, string(filepath.Separator))
		dir := filepath.Dir(f.path)
		// Blu-ray folder: <Title>/BDMV/STREAM/*.m2ts — group by title dir.
		if bdmvTitle := bdmvTitleDir(f); bdmvTitle != "" {
			add("movie", bdmvTitle, f.root, f)
			continue
		}
		switch lib.Type {
		case "movie":
			addMovie(f)
		case "series":
			if len(parts) >= 2 {
				add("series", filepath.Join(f.root, parts[0]), f.root, f)
			} else {
				// Loose episode file at root: show name from cleaned title.
				title, _ := CleanTitle(filepath.Base(f.path))
				add("series", filepath.Join(f.root, title), f.root, f)
			}
		default: // mixed
			season, episode := ParseSeasonEpisode(filepath.Base(f.path))
			episodeLike := season >= 0 || episode >= 0
			if len(parts) == 1 {
				if episodeLike {
					title, _ := CleanTitle(filepath.Base(f.path))
					add("series", filepath.Join(f.root, title), f.root, f)
				} else {
					addMovie(f)
				}
				continue
			}
			// Season directory in the ancestor chain (nearest wins):
			// its parent is the show directory.
			showDir := ""
			for d := dir; d != f.root && strings.HasPrefix(d, f.root); d = filepath.Dir(d) {
				if ParseSeasonDir(filepath.Base(d)) >= 0 {
					showDir = filepath.Dir(d)
					break
				}
			}
			if showDir == "" {
				// tvshow.nfo on an ancestor declares a show; a Movies/
				// subfolder inside it still holds standalone movies.
				for d := dir; d != f.root && strings.HasPrefix(d, f.root); d = filepath.Dir(d) {
					if hasShowNFO(d) {
						if !hasMovieSubdir(f.root, d, dir) {
							showDir = d
						}
						break
					}
				}
			}
			if showDir == "" && episodeLike {
				showDir = dir
			}
			if showDir != "" {
				add("series", showDir, f.root, f)
			} else {
				addMovie(f)
			}
		}
	}

	out := make([]fileGroup, 0, len(order))
	for _, k := range order {
		g := groups[k]
		sort.Slice(g.files, func(i, j int) bool { return g.files[i].path < g.files[j].path })
		// BDMV: keep only the largest stream (the feature), drop extras.
		if len(g.files) > 1 && bdmvTitleDir(g.files[0]) != "" {
			biggest := g.files[0]
			for _, f := range g.files[1:] {
				if f.size > biggest.size {
					biggest = f
				}
			}
			g.files = []foundFile{biggest}
		}
		out = append(out, *g)
	}
	return out
}

// hasMovieSubdir reports whether dir is inside a Movies/-style subfolder
// of showDir (standalone movies kept inside a show folder).
func hasMovieSubdir(root, showDir, dir string) bool {
	rel, err := filepath.Rel(showDir, dir)
	if err != nil || rel == "." {
		return false
	}
	for _, p := range strings.Split(rel, string(filepath.Separator)) {
		switch strings.ToLower(p) {
		case "movies", "movie", "films", "film", "电影":
			return true
		}
	}
	return false
}

// bdmvTitleDir returns the title directory when f is inside a Blu-ray
// BDMV/STREAM folder, else "".
func bdmvTitleDir(f foundFile) string {
	parts := strings.Split(f.rel, string(filepath.Separator))
	for i := 0; i+1 < len(parts); i++ {
		if strings.EqualFold(parts[i], "BDMV") && strings.EqualFold(parts[i+1], "STREAM") {
			if i == 0 {
				return f.root
			}
			return filepath.Join(append([]string{f.root}, parts[:i]...)...)
		}
	}
	return ""
}

func (s *Service) upsertGroup(exec executor, lib *Library, g fileGroup, existing map[string]ItemFile, scan *Scan, prep map[string]*filePrep) error {
	if g.kind == "series" {
		return s.upsertSeries(exec, lib, g, existing, scan, prep)
	}
	return s.upsertMovie(exec, lib, g, existing, scan, prep)
}

var genericFileTitles = map[string]bool{
	"movie": true, "video": true, "index": true, "film": true, "main": true,
}

func (s *Service) upsertMovie(exec executor, lib *Library, g fileGroup, existing map[string]ItemFile, scan *Scan, prep map[string]*filePrep) error {
	first := g.files[0]
	isLoose := g.key == first.path
	dir := filepath.Dir(first.path)
	nameSrc := filepath.Base(dir)
	if isLoose {
		nameSrc = filepath.Base(first.path)
	}
	// BDMV: title comes from the folder above BDMV, NFO lives there too.
	nfoDir := dir
	if strings.EqualFold(nameSrc, "STREAM") {
		nameSrc = filepath.Base(g.key)
		nfoDir = g.key
	}
	title, year := CleanTitle(nameSrc)
	if !isLoose && nameSrc != "STREAM" {
		// A standalone movie inside a container folder (franchise /
		// collection / Movies subfolder) takes its title from the file
		// name; a proper movie folder matches its file's title anyway.
		// A dated folder with an undated generic file keeps the folder
		// title ("My Movie (2020)/movie.mkv").
		if fileTitle, fileYear := CleanTitle(filepath.Base(first.path)); fileTitle != "" &&
			!strings.EqualFold(fileTitle, title) && !(year > 0 && fileYear == 0) &&
			!(fileYear == 0 && genericFileTitles[strings.ToLower(fileTitle)]) {
			title, year = fileTitle, fileYear
		}
	}

	// NFO: <dir>/movie.nfo or <basename>.nfo
	nfo := s.parseNFOForScan(lib, filepath.Join(nfoDir, "movie.nfo"), scan)
	if nfo == nil {
		base := strings.TrimSuffix(first.path, filepath.Ext(first.path))
		nfo = s.parseNFOForScan(lib, base+".nfo", scan)
	}
	it := &Item{LibraryID: lib.ID, Type: "movie", Name: title, Year: year, Path: g.key,
		SeasonNumber: -1, EpisodeNumber: -1}
	applyNFO(it, nfo)
	it.SortName = SortName(it.Name)

	itemID, err := s.upsertItem(exec, it)
	if err != nil {
		return err
	}
	if nfo != nil {
		if err := s.replacePeopleTags(exec, itemID, nfo); err != nil {
			return err
		}
	}
	if err := s.upsertImages(exec, itemID, dir, first.path, false); err != nil {
		return err
	}
	for _, f := range g.files {
		if err := s.upsertFile(exec, lib, itemID, f, existing, scan, prep[f.path]); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) upsertSeries(exec executor, lib *Library, g fileGroup, existing map[string]ItemFile, scan *Scan, prep map[string]*filePrep) error {
	showDir := g.key
	title, year := CleanTitle(filepath.Base(showDir))
	nfo := s.parseNFOForScan(lib, filepath.Join(showDir, "tvshow.nfo"), scan)
	show := &Item{LibraryID: lib.ID, Type: "series", Name: title, Year: year, Path: showDir,
		SeasonNumber: -1, EpisodeNumber: -1}
	applyNFO(show, nfo)
	show.SortName = SortName(show.Name)
	showID, err := s.upsertItem(exec, show)
	if err != nil {
		return err
	}
	if nfo != nil {
		if err := s.replacePeopleTags(exec, showID, nfo); err != nil {
			return err
		}
	}
	if err := s.upsertImages(exec, showID, showDir, "", false); err != nil {
		return err
	}

	// Group episode files by (season, episode) for multi-version support.
	// Files without an episode number each get their own sequential number
	// after the highest explicit one; grouping them all as E0 would merge
	// distinct videos into one episode with multiple "versions".
	type epKey struct{ season, episode int }
	type parsedFile struct {
		f       foundFile
		season  int
		episode int
		nfo     *NFO
	}
	var parsed []parsedFile
	maxEp := map[int]int{}
	for _, f := range g.files {
		season, episode := ParseSeasonEpisode(filepath.Base(f.path))
		if season < 0 {
			// Nearest season directory in the ancestor chain up to the
			// show dir ("Season 1", "第1季", "S01" all merge by number).
			for d := filepath.Dir(f.path); ; d = filepath.Dir(d) {
				if n := ParseSeasonDir(filepath.Base(d)); n >= 0 {
					season = n
					break
				}
				if d == showDir || filepath.Dir(d) == d {
					break
				}
			}
		}
		if season < 0 {
			season = 1
		}
		// Episode NFO season/episode overrides apply before grouping, so
		// an NFO-corrected episode lands in the right season item instead
		// of being reparented after grouping (which merged wrongly).
		base := strings.TrimSuffix(f.path, filepath.Ext(f.path))
		epNFO := s.parseNFOForScan(lib, base+".nfo", scan)
		if epNFO != nil {
			if epNFO.Season >= 0 {
				season = epNFO.Season
			}
			if epNFO.Episode >= 0 {
				episode = epNFO.Episode
			}
		}
		if episode > maxEp[season] {
			maxEp[season] = episode
		}
		parsed = append(parsed, parsedFile{f, season, episode, epNFO})
	}
	sort.Slice(parsed, func(i, j int) bool { return parsed[i].f.path < parsed[j].f.path })
	eps := map[epKey][]parsedFile{}
	var epOrder []epKey
	for _, pf := range parsed {
		episode := pf.episode
		if episode < 0 {
			maxEp[pf.season]++
			episode = maxEp[pf.season]
		}
		k := epKey{pf.season, episode}
		if _, ok := eps[k]; !ok {
			epOrder = append(epOrder, k)
		}
		eps[k] = append(eps[k], pf)
	}
	sort.Slice(epOrder, func(i, j int) bool {
		if epOrder[i].season != epOrder[j].season {
			return epOrder[i].season < epOrder[j].season
		}
		return epOrder[i].episode < epOrder[j].episode
	})

	seasonIDs := map[int]int64{}
	for _, k := range epOrder {
		pfiles := eps[k]
		files := make([]foundFile, len(pfiles))
		for i, pf := range pfiles {
			files[i] = pf.f
		}
		seasonID, ok := seasonIDs[k.season]
		if !ok {
			seasonDir := filepath.Dir(files[0].path)
			season := &Item{LibraryID: lib.ID, ParentID: showID, SeriesID: showID, Type: "season",
				Name: fmt.Sprintf("Season %d", k.season), Path: seasonDir,
				SeasonNumber: k.season, EpisodeNumber: -1}
			season.SortName = season.Name
			seasonID, err = s.upsertSeason(exec, season)
			if err != nil {
				return err
			}
			seasonIDs[k.season] = seasonID
		}

		first := files[0]
		epTitle, _ := CleanTitle(filepath.Base(first.path))
		if epTitle == "" || epTitle == title {
			epTitle = fmt.Sprintf("Episode %d", k.episode)
		}
		epNFO := pfiles[0].nfo
		ep := &Item{LibraryID: lib.ID, ParentID: seasonID, SeriesID: showID, Type: "episode",
			Name: epTitle, Path: first.path, SeasonNumber: k.season, EpisodeNumber: k.episode}
		applyNFO(ep, epNFO)
		ep.SortName = ep.Name
		epID, err := s.upsertEpisode(exec, ep)
		if err != nil {
			return err
		}
		if epNFO != nil {
			if err := s.replacePeopleTags(exec, epID, epNFO); err != nil {
				return err
			}
		}
		if err := s.upsertImages(exec, epID, filepath.Dir(first.path), first.path, true); err != nil {
			return err
		}
		for _, f := range files {
			if err := s.upsertFile(exec, lib, epID, f, existing, scan, prep[f.path]); err != nil {
				return err
			}
		}
	}
	return nil
}

func applyNFO(it *Item, nfo *NFO) {
	if nfo == nil {
		return
	}
	it.FromNFO = true
	if nfo.Title != "" {
		it.Name = nfo.Title
	}
	if nfo.OriginalTitle != "" {
		it.OriginalName = nfo.OriginalTitle
	}
	if nfo.Year > 0 {
		it.Year = nfo.Year
	}
	if nfo.Plot != "" {
		it.Overview = nfo.Plot
	}
	if nfo.TmdbID != "" {
		it.TmdbID = nfo.TmdbID
	}
	if nfo.ImdbID != "" {
		it.ImdbID = nfo.ImdbID
	}
	if nfo.Premiered != "" {
		it.PremiereDate = nfo.Premiered
	}
	// Unknown-provider uniqueids ride along; upsert merges them with
	// whatever the stored row already knows (never empty-overwrite).
	if len(nfo.ProviderIDs) > 0 {
		it.ProviderIDs = mergeIDSets(nfo.ProviderIDs, it.ProviderIDs)
	}
}

// mergedItemProviderIDsJSON unions incoming external ids with the
// stored set for an upsert: refresh never empty-overwrites, and a
// source that only knows TMDB keeps the stored IMDb/unknown ids.
// Incoming wins on conflict only from NFO (field priority); otherwise
// stored values win. Resolved hot columns always sync into the JSON.
func mergedItemProviderIDsJSON(it *Item, exRaw, tmdb, imdb string) string {
	existing := parseProviderIDs(exRaw, "", "")
	var merged map[string]string
	if it.FromNFO {
		merged = mergeIDSets(it.ProviderIDs, existing)
	} else {
		merged = mergeIDSets(existing, it.ProviderIDs)
	}
	if merged == nil {
		merged = map[string]string{}
	}
	if tmdb != "" {
		merged["tmdb"] = tmdb
	}
	if imdb != "" {
		merged["imdb"] = imdb
	}
	if it.DoubanID != "" {
		merged["douban"] = it.DoubanID
	} else if v := existing["douban"]; v != "" {
		merged["douban"] = v
	}
	return providerIDsJSON(merged)
}

// upsertItem inserts or updates an item keyed by (library_id, path, type).
// Metadata writes are graded by source (field priority: locked > NFO >
// online scrape > filename): locked items keep their metadata; NFO values
// overwrite; filename-derived values only fill empty fields once an item
// has been scraped.
func (s *Service) upsertItem(exec executor, it *Item) (int64, error) {
	var id int64
	var exLocked int
	var exScraped int64
	var exName, exOverview, exTmdb, exImdb, exPremiere, exProviderIDs string
	var exYear int
	err := exec.QueryRow(`SELECT id, locked, scraped_at, name, overview, tmdb_id, imdb_id, premiere_date, year, provider_ids
		FROM items WHERE library_id = ? AND path = ? AND type = ?`,
		it.LibraryID, it.Path, it.Type).Scan(&id, &exLocked, &exScraped, &exName, &exOverview, &exTmdb, &exImdb, &exPremiere, &exYear, &exProviderIDs)
	if err != nil && err != sql.ErrNoRows {
		return 0, err
	}
	now := time.Now().Unix()
	if err == nil {
		name, overview, tmdb, imdb, premiere, year := it.Name, it.Overview, it.TmdbID, it.ImdbID, it.PremiereDate, it.Year
		if exLocked == 1 {
			name, overview, tmdb, imdb, premiere, year = exName, exOverview, exTmdb, exImdb, exPremiere, exYear
		} else if !it.FromNFO && exScraped > 0 {
			if exName != "" {
				name = exName
			}
			if exOverview != "" {
				overview = exOverview
			}
			if exTmdb != "" {
				tmdb = exTmdb
			}
			if exImdb != "" {
				imdb = exImdb
			}
			if exPremiere != "" {
				premiere = exPremiere
			}
			if exYear > 0 {
				year = exYear
			}
		}
		// An empty incoming value never clears an existing one (an NFO
		// without an imdbid must not wipe a scraped one).
		if name == "" {
			name = exName
		}
		if overview == "" {
			overview = exOverview
		}
		if tmdb == "" {
			tmdb = exTmdb
		}
		if imdb == "" {
			imdb = exImdb
		}
		if premiere == "" {
			premiere = exPremiere
		}
		if year == 0 {
			year = exYear
		}
		_, err = exec.Exec(`UPDATE items SET parent_id = ?, series_id = ?, name = ?, sort_name = ?, year = ?,
			overview = ?, tmdb_id = ?, imdb_id = ?, season_number = ?, episode_number = ?, premiere_date = ?,
			original_name = CASE WHEN ? <> '' THEN ? ELSE original_name END, provider_ids = ?, updated_at = ?
			WHERE id = ?`,
			nullID(it.ParentID), nullID(it.SeriesID), name, SortName(name), year,
			overview, tmdb, imdb, it.SeasonNumber, it.EpisodeNumber, premiere,
			it.OriginalName, it.OriginalName, mergedItemProviderIDsJSON(it, exProviderIDs, tmdb, imdb), now, id)
		return id, err
	}
	id, err = exec.Insert(`INSERT INTO items(library_id, parent_id, series_id, type, name, sort_name, year, overview,
		tmdb_id, imdb_id, season_number, episode_number, premiere_date, path, created_at, updated_at, original_name, provider_ids)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		it.LibraryID, nullID(it.ParentID), nullID(it.SeriesID), it.Type, it.Name, it.SortName, it.Year, it.Overview,
		it.TmdbID, it.ImdbID, it.SeasonNumber, it.EpisodeNumber, it.PremiereDate, it.Path, now, now, it.OriginalName,
		mergedItemProviderIDsJSON(it, "{}", it.TmdbID, it.ImdbID))
	if err != nil {
		return 0, err
	}
	return id, nil
}

// upsertEpisode keys episodes by (series, season, episode) so file renames
// do not duplicate them.
func (s *Service) upsertEpisode(exec executor, ep *Item) (int64, error) {
	var id int64
	var exLocked int
	var exScraped int64
	var exName, exOverview, exTmdb, exImdb, exPremiere, exProviderIDs string
	err := exec.QueryRow(`SELECT id, locked, scraped_at, name, overview, tmdb_id, imdb_id, premiere_date, provider_ids
		FROM items WHERE series_id = ? AND type = 'episode' AND season_number = ? AND episode_number = ?`,
		ep.SeriesID, ep.SeasonNumber, ep.EpisodeNumber).Scan(&id, &exLocked, &exScraped, &exName, &exOverview, &exTmdb, &exImdb, &exPremiere, &exProviderIDs)
	if err != nil && err != sql.ErrNoRows {
		return 0, err
	}
	if err == nil {
		ep.ID = id
		name, overview, tmdb, imdb, premiere := ep.Name, ep.Overview, ep.TmdbID, ep.ImdbID, ep.PremiereDate
		if exLocked == 1 {
			name, overview, tmdb, imdb, premiere = exName, exOverview, exTmdb, exImdb, exPremiere
		} else if !ep.FromNFO && exScraped > 0 {
			if exName != "" {
				name = exName
			}
			if exOverview != "" {
				overview = exOverview
			}
			if exTmdb != "" {
				tmdb = exTmdb
			}
			if exImdb != "" {
				imdb = exImdb
			}
			if exPremiere != "" {
				premiere = exPremiere
			}
		}
		if name == "" {
			name = exName
		}
		if overview == "" {
			overview = exOverview
		}
		if tmdb == "" {
			tmdb = exTmdb
		}
		if imdb == "" {
			imdb = exImdb
		}
		if premiere == "" {
			premiere = exPremiere
		}
		_, err = exec.Exec(`UPDATE items SET parent_id = ?, name = ?, sort_name = ?, overview = ?,
			tmdb_id = ?, imdb_id = ?, premiere_date = ?, path = ?, provider_ids = ?, updated_at = ? WHERE id = ?`,
			ep.ParentID, name, SortName(name), overview, tmdb, imdb, premiere, ep.Path,
			mergedItemProviderIDsJSON(ep, exProviderIDs, tmdb, imdb), time.Now().Unix(), id)
		return id, err
	}
	return s.upsertItem(exec, ep)
}

// upsertSeason keys seasons by (series, season number), not by path:
// "Season 1", "第1季" and "S01" folders of one show merge into a single
// season item (the surviving row keeps its metadata/user data; the
// recorded path follows the first folder seen this round). Duplicate
// season rows left by older path-keyed scans lose their episodes to the
// merged row and are removed by cleanupEmptyContainers.
func (s *Service) upsertSeason(exec executor, season *Item) (int64, error) {
	var id int64
	err := exec.QueryRow(`SELECT id FROM items WHERE series_id = ? AND type = 'season' AND season_number = ? ORDER BY id LIMIT 1`,
		season.SeriesID, season.SeasonNumber).Scan(&id)
	if err != nil && err != sql.ErrNoRows {
		return 0, err
	}
	if err == nil {
		_, err = exec.Exec(`UPDATE items SET parent_id = ?, path = ?, updated_at = ? WHERE id = ?`,
			season.ParentID, season.Path, time.Now().Unix(), id)
		return id, err
	}
	return s.upsertItem(exec, season)
}

func nullID(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

// filePrep is the per-file scan preparation done in parallel before
// the serial DB apply: fingerprint, strm target and sidecar mediainfo.
type filePrep struct {
	fingerprint    string
	target         string
	mediainfo      string
	bitrate        int64
	sidecarInvalid bool // sibling -mediainfo.json exists but is not valid JSON
}

// prepareFiles fingerprints every found file and reads sidecar
// mediainfo for new/changed ones, bounded by the library's effective
// scanConcurrency semaphore. Results are keyed by path; ordering of
// the apply phase is unaffected, so scans stay deterministic.
func (s *Service) prepareFiles(lib *Library, found []foundFile, existing map[string]ItemFile) map[string]*filePrep {
	opts := lib.Options
	conc := lib.EffectiveOptions.ScanConcurrency
	if conc < 1 {
		conc = DefaultScanConcurrency
	}
	if conc > 64 {
		conc = 64
	}
	prep := make(map[string]*filePrep, len(found))
	var mu sync.Mutex
	run := func(jobs []foundFile, fn func(f foundFile, p *filePrep)) {
		sem := make(chan struct{}, conc)
		var wg sync.WaitGroup
		for _, f := range jobs {
			wg.Add(1)
			sem <- struct{}{}
			go func(f foundFile) {
				defer wg.Done()
				defer func() { <-sem }()
				if s.scanPrepHook != nil {
					s.scanPrepHook()
				}
				mu.Lock()
				p := prep[f.path]
				if p == nil {
					p = &filePrep{}
					prep[f.path] = p
				}
				mu.Unlock()
				fn(f, p)
			}(f)
		}
		wg.Wait()
	}
	// Phase 1: fingerprints + strm targets for everything.
	run(found, func(f foundFile, p *filePrep) {
		isStrm := strings.EqualFold(filepath.Ext(f.path), ".strm")
		p.fingerprint, p.target = fileFingerprint(f.path, isStrm, opts)
	})
	// Phase 2: sidecar mediainfo only where the file is new/changed
	// (unchanged files keep their stored mediainfo untouched).
	var changed []foundFile
	for _, f := range found {
		old, known := existing[f.path]
		if !known || old.Size != f.size || old.Mtime != f.mtime ||
			old.ContentHash != prep[f.path].fingerprint {
			changed = append(changed, f)
		}
	}
	if settings.Bool(s.store, "mediaInfoRead") {
		run(changed, func(f foundFile, p *filePrep) {
			isStrm := strings.EqualFold(filepath.Ext(f.path), ".strm")
			p.mediainfo, p.bitrate, p.sidecarInvalid = readSidecarMediainfo(f, isStrm, opts)
		})
	}
	return prep
}

// readSidecarMediainfo loads the sibling -mediainfo.json for a file.
// For .strm files the sidecar is adopted too (115 layouts ship one),
// except under strictScan, where the sidecar's mtime must be strictly
// newer than the .strm's or it is distrusted and dropped (the stored
// mediainfo is then cleared; strm files are not ffprobe-queued).
// Invalid-JSON sidecars are flagged; they are only adopted verbatim
// for non-strm files outside scanRepair (legacy behavior).
func readSidecarMediainfo(f foundFile, isStrm bool, opts LibraryOptions) (string, int64, bool) {
	base := strings.TrimSuffix(f.path, filepath.Ext(f.path))
	sidecar := base + "-mediainfo.json"
	info, err := os.Stat(sidecar)
	if err != nil || info.IsDir() {
		return "", 0, false
	}
	if isStrm && opts.StrictScan && info.ModTime().Unix() <= f.mtime {
		return "", 0, false // stale sidecar: strictly-newer required
	}
	data, err := os.ReadFile(sidecar)
	if err != nil {
		return "", 0, false
	}
	if !json.Valid(data) {
		if isStrm || opts.ScanRepair {
			return "", 0, true
		}
		return string(data), 0, true
	}
	clean, _ := SanitizeMediainfoJSON(string(data))
	return clean, extractBitrate(data), false
}

// upsertFile inserts/updates one file row, skipping truly unchanged
// files. Staleness is size+mtime plus a content fingerprint:
//   - .strm: sha256 of the file content. A refreshed 115 direct link
//     often keeps the same length and tools preserve mtime, so
//     size+mtime alone would keep the dead link forever. A sibling
//     -mediainfo.json stat rides along when present.
//   - other files: sibling -mediainfo.json size+mtime, so a changed
//     sidecar is re-read even when the video itself is untouched.
//
// Mediainfo preservation: when no sibling JSON exists and the video
// size is unchanged (touch-only, or the sidecar was deleted), existing
// ffprobe/sidecar mediainfo is kept instead of being cleared; when the
// size changed, mediainfo is cleared so the file re-enters
// FilesNeedingProbe. For .strm files, preserveStrmMediaInfo keeps the
// stored mediainfo when only the target link changed. Unchanged files
// are not re-probed or re-read beyond the fingerprint stat/hash above.
func (s *Service) upsertFile(exec executor, lib *Library, itemID int64, f foundFile, existing map[string]ItemFile, scan *Scan, prep *filePrep) error {
	opts := lib.Options
	isStrm := strings.EqualFold(filepath.Ext(f.path), ".strm")
	if prep == nil {
		prep = &filePrep{}
		prep.fingerprint, prep.target = fileFingerprint(f.path, isStrm, opts)
		if settings.Bool(s.store, "mediaInfoRead") {
			prep.mediainfo, prep.bitrate, prep.sidecarInvalid = readSidecarMediainfo(f, isStrm, opts)
		}
	}
	fingerprint, target := prep.fingerprint, prep.target
	old, known := existing[f.path]
	if known && old.Size == f.size && old.Mtime == f.mtime && old.ItemID == itemID && old.ContentHash == fingerprint {
		return nil // unchanged
	}
	mediainfo, bitrate := prep.mediainfo, prep.bitrate
	if opts.ScanRepair && prep.sidecarInvalid {
		scan.Errors++
		scan.repaired++ // broken sidecar dropped; stored copy cleared below
	}
	preserve := false
	if known && mediainfo == "" && old.HasMediainfo {
		switch {
		case !isStrm && old.Size == f.size:
			preserve = true
		case isStrm && opts.PreserveStrmMediaInfo && old.StrmTarget != target:
			// Link refreshed, stream unchanged: keep stream info.
			preserve = true
		}
	}
	_, err := exec.Exec(`INSERT INTO item_files(item_id, path, size, mtime, is_strm, strm_target, mediainfo_json, bitrate, content_hash)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(path) DO UPDATE SET item_id = excluded.item_id, size = excluded.size, mtime = excluded.mtime,
		is_strm = excluded.is_strm, strm_target = excluded.strm_target,
		mediainfo_json = CASE WHEN ? = 1 THEN item_files.mediainfo_json ELSE excluded.mediainfo_json END,
		bitrate = CASE WHEN ? = 1 THEN item_files.bitrate ELSE excluded.bitrate END,
		content_hash = excluded.content_hash`,
		itemID, f.path, f.size, f.mtime, boolInt(isStrm), target, mediainfo, bitrate, fingerprint,
		boolInt(preserve), boolInt(preserve))
	if err != nil {
		return err
	}
	if known {
		scan.Updated++
	} else {
		scan.Added++
	}
	return nil
}

// fileFingerprint returns the staleness fingerprint for a file and, for
// .strm, its current target (first line). Unreadable .strm content
// yields an empty fingerprint/target; the size/mtime check still applies
// and a later readable scan refreshes it. Option markers (|strict,
// |repair) are appended only when those options are on, so toggling
// them forces one re-evaluation round while default scans keep the
// historical fingerprint format (zero-rescan upgrade).
func fileFingerprint(path string, isStrm bool, opts LibraryOptions) (fingerprint, strmTarget string) {
	markers := ""
	if opts.StrictScan {
		markers += "|strict"
	}
	if opts.ScanRepair {
		markers += "|repair"
	}
	base := strings.TrimSuffix(path, filepath.Ext(path))
	sidecarStat := ""
	if info, err := os.Stat(base + "-mediainfo.json"); err == nil && !info.IsDir() {
		sidecarStat = fmt.Sprintf("mi:%d:%d", info.Size(), info.ModTime().UnixNano())
	}
	if isStrm {
		// A .strm is a text pointer; cap the read so a misnamed large
		// file is fingerprinted by stat instead of hashed whole.
		if info, err := os.Stat(path); err == nil && info.Size() > 1<<20 {
			fp := fmt.Sprintf("strm-big:%d:%d", info.Size(), info.ModTime().UnixNano())
			if sidecarStat != "" {
				fp += "|" + sidecarStat
			}
			return fp + markers, ""
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return markers, ""
		}
		sum := sha256.Sum256(data)
		fp := "strm:" + hex.EncodeToString(sum[:])
		if sidecarStat != "" {
			fp += "|" + sidecarStat
		}
		return fp + markers,
			strings.TrimSpace(strings.SplitN(string(data), "\n", 2)[0])
	}
	return sidecarStat + markers, ""
}

// repairStoredMediainfo is the scanRepair pass over stored mediainfo:
// rows whose JSON no longer parses are retried from their sidecar;
// when the sidecar cannot provide valid JSON either, the stored copy
// is cleared (bitrate too) so non-strm files re-enter the probe queue.
func (s *Service) repairStoredMediainfo(tx executor, lib *Library, scopeDir string, scan *Scan) error {
	rows, err := tx.Query(`SELECT f.id, f.path, f.is_strm, f.mediainfo_json
		FROM item_files f JOIN items i ON i.id = f.item_id
		WHERE i.library_id = ? AND f.mediainfo_json <> ''`, lib.ID)
	if err != nil {
		return err
	}
	type broken struct {
		id     int64
		path   string
		isStrm bool
	}
	var bad []broken
	for rows.Next() {
		var id int64
		var path, raw string
		var isStrm int
		if err := rows.Scan(&id, &path, &isStrm, &raw); err != nil {
			rows.Close()
			return err
		}
		if scopeDir != "" && path != scopeDir && !strings.HasPrefix(path, scopeDir+string(filepath.Separator)) {
			continue
		}
		if !json.Valid([]byte(raw)) {
			bad = append(bad, broken{id, path, isStrm == 1})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, b := range bad {
		scan.Errors++
		mediainfo, bitrate := "", int64(0)
		if mi, br, invalid := readSidecarMediainfo(foundFile{path: b.path}, b.isStrm, lib.Options); !invalid {
			mediainfo, bitrate = mi, br
		}
		if _, err := tx.Exec(`UPDATE item_files SET mediainfo_json = ?, bitrate = ? WHERE id = ?`,
			mediainfo, bitrate, b.id); err != nil {
			return err
		}
		scan.repaired++
		scan.Updated++
	}
	return nil
}

// parseNFOForScan parses an NFO during scan. Outside scanRepair this
// is exactly ParseNFO (missing/unparsable -> nil, silent). With
// scanRepair, an existing-but-unparsable NFO is retried with lenient
// sanitization (BOM / invalid XML chars / bare ampersands); on
// success the repaired document replaces the broken file (normal
// mode only — readonly libraries are never written to) and the fix
// is counted; on failure the error is counted in scan.Errors.
func (s *Service) parseNFOForScan(lib *Library, path string, scan *Scan) *NFO {
	if !lib.Options.ScanRepair {
		return ParseNFO(path)
	}
	nfo, repaired, err := ParseNFORepair(path)
	if err != nil {
		scan.Errors++
		return nil
	}
	if repaired != nil {
		scan.repaired++
		if lib.Mode == "normal" {
			// Replace the broken file with the sanitized document.
			os.WriteFile(path, repaired, 0o644)
		}
	}
	return nfo
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// readMediainfo loads a sibling -mediainfo.json (神医助手 export) if present.
func readMediainfo(videoPath string) (string, int64) {
	base := strings.TrimSuffix(videoPath, filepath.Ext(videoPath))
	data, err := os.ReadFile(base + "-mediainfo.json")
	if err != nil {
		return "", 0
	}
	// Embedded-only: strip any external sidecars mixed into the
	// sibling mediainfo before it is stored (batch-5 follow-up).
	clean, _ := SanitizeMediainfoJSON(string(data))
	return clean, extractBitrate(data)
}

func extractBitrate(data []byte) int64 {
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		return 0
	}
	var walk func(x any) int64
	walk = func(x any) int64 {
		switch t := x.(type) {
		case map[string]any:
			for k, val := range t {
				lk := strings.ToLower(k)
				if lk == "bitrate" || lk == "overallbitrate" || lk == "bit_rate" {
					if n := asFloat(val); n > 0 {
						return int64(n)
					}
				}
			}
			for _, val := range t {
				if n := walk(val); n > 0 {
					return n
				}
			}
		case []any:
			for _, val := range t {
				if n := walk(val); n > 0 {
					return n
				}
			}
		}
		return 0
	}
	return walk(v)
}

// IsLocked reports whether an item's metadata is locked.
func (s *Service) IsLocked(itemID int64) bool {
	locked, err := isLocked(s.db(), itemID)
	return err == nil && locked
}

func isLocked(exec executor, itemID int64) (bool, error) {
	var locked int
	err := exec.QueryRow(`SELECT locked FROM items WHERE id = ?`, itemID).Scan(&locked)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return locked == 1, err
}

// SetLocked locks or unlocks an item's metadata (locked items are not
// touched by scans or scrapes).
func (s *Service) SetLocked(itemID int64, locked bool) error {
	_, err := s.db().Exec(`UPDATE items SET locked = ? WHERE id = ?`, boolInt(locked), itemID)
	return err
}

func (s *Service) replacePeopleTags(exec executor, itemID int64, nfo *NFO) error {
	locked, err := isLocked(exec, itemID)
	if err != nil {
		return err
	}
	if locked {
		return nil
	}
	if _, err := exec.Exec(`DELETE FROM item_people WHERE item_id = ?`, itemID); err != nil {
		return err
	}
	if _, err := exec.Exec(`DELETE FROM item_tags WHERE item_id = ?`, itemID); err != nil {
		return err
	}
	for i, a := range nfo.Actors {
		// External ids from the NFO actor entry drive identity:
		// same-name homonyms stay apart, renamed duplicates merge.
		pid, err := s.upsertPersonExec(exec, a.Name, a.ProviderIDs)
		if err != nil {
			return err
		}
		if a.Thumb != "" {
			// NFO actor thumb is the only avatar source when the item
			// was never TMDB-scraped (MoviePilot libraries): store the
			// remote URL; person image serving redirects to it. Never
			// overwrite a locally downloaded avatar.
			exec.Exec(`UPDATE people SET image_path = ? WHERE id = ? AND (image_path = '' OR image_path LIKE 'http%')`, a.Thumb, pid)
		}
		if _, err := exec.Exec(`INSERT INTO item_people(item_id, person_id, role, character_name, sort_order) VALUES (?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`,
			itemID, pid, a.Role, a.Character, i); err != nil {
			return err
		}
	}
	addTags := func(names []string, kind string) error {
		for _, name := range names {
			var tid int64
			err := exec.QueryRow(`SELECT id FROM tags WHERE name = ? AND kind = ?`, name, kind).Scan(&tid)
			if err == sql.ErrNoRows {
				tid, err = exec.Insert(`INSERT INTO tags(name, kind) VALUES (?, ?)`, name, kind)
			}
			if err != nil {
				return err
			}
			if _, err := exec.Exec(`INSERT INTO item_tags(item_id, tag_id) VALUES (?, ?) ON CONFLICT DO NOTHING`, itemID, tid); err != nil {
				return err
			}
		}
		return nil
	}
	if err := addTags(nfo.Genres, "genre"); err != nil {
		return err
	}
	return addTags(nfo.Studios, "studio")
}

var imageNames = []struct {
	names []string
	typ   string
}{
	{[]string{"poster", "folder", "cover"}, "Primary"},
	{[]string{"fanart", "backdrop", "background"}, "Backdrop"},
	{[]string{"logo"}, "Logo"},
	{[]string{"thumb"}, "Thumb"},
}

var imageExts = []string{".jpg", ".jpeg", ".png", ".webp"}

// upsertImages registers artwork found next to the media. It only reads the
// media directory; nothing is written there in either mode.
func (s *Service) upsertImages(exec executor, itemID int64, dir, videoPath string, isEpisode bool) error {
	found := map[string]string{} // type -> path (first match wins)
	add := func(typ, path string) {
		if _, ok := found[typ]; !ok {
			found[typ] = path
		}
	}
	if videoPath != "" {
		base := strings.TrimSuffix(videoPath, filepath.Ext(videoPath))
		if isEpisode {
			for _, ext := range imageExts {
				if fileExists(base + "-thumb" + ext) {
					add("Thumb", base+"-thumb"+ext)
				}
				if fileExists(base + ext) {
					add("Thumb", base+ext)
				}
			}
		} else {
			for _, ext := range imageExts {
				if fileExists(base + "-poster" + ext) {
					add("Primary", base+"-poster"+ext)
				}
				if fileExists(base + "-fanart" + ext) {
					add("Backdrop", base+"-fanart"+ext)
				}
			}
		}
	}
	if !isEpisode {
		for _, spec := range imageNames {
			for _, name := range spec.names {
				for _, ext := range imageExts {
					p := filepath.Join(dir, name+ext)
					if fileExists(p) {
						add(spec.typ, p)
					}
				}
			}
		}
	}
	// Replace this item's image set with what exists now.
	if _, err := exec.Exec(`DELETE FROM item_images WHERE item_id = ?`, itemID); err != nil {
		return err
	}
	for typ, p := range found {
		if _, err := exec.Exec(`INSERT INTO item_images(item_id, type, path) VALUES (?, ?, ?) ON CONFLICT DO NOTHING`, itemID, typ, p); err != nil {
			return err
		}
	}
	return nil
}

func fileExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}
