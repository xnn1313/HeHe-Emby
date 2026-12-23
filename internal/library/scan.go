package library

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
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
	return s.scan(libraryID, "")
}

// ScanLibraryPath scans only one directory inside a library (scan-notify
// path). Removals are computed only within that directory.
func (s *Service) ScanLibraryPath(libraryID int64, dir string) (*Scan, error) {
	return s.scan(libraryID, filepath.Clean(dir))
}

func (s *Service) scan(libraryID int64, scopeDir string) (*Scan, error) {
	lib, err := s.GetLibrary(libraryID)
	if err != nil {
		return nil, err
	}
	started := time.Now().Unix()
	scanID, err := s.db().Insert(`INSERT INTO scans(library_id, started_at, status) VALUES (?, ?, 'running')`, libraryID, started)
	if err != nil {
		return nil, err
	}
	scan := &Scan{ID: scanID, LibraryID: libraryID, StartedAt: started, Status: "running"}
	fail := func(err error) (*Scan, error) {
		scan.Status = "failed"
		scan.Message = err.Error()
		scan.FinishedAt = time.Now().Unix()
		s.finishScan(scan)
		return scan, err
	}

	// 1. Collect files on disk. Readonly libraries are never written to
	// (this scanner never writes to media directories at all; artwork
	// fallback lives under the config dir).
	var found []foundFile
	// Delete protection (hard): if any root/scope is unreachable or any
	// walk error occurs, additions still apply but NO deletions happen
	// this round. A dropped network mount must never cascade-delete
	// items and their user data (progress/favorites).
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
		if info, err := os.Stat(walkRoot); err != nil || !info.IsDir() {
			unreachable = append(unreachable, walkRoot)
			continue
		}
		err := filepath.WalkDir(walkRoot, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				walkErrs = append(walkErrs, path+": "+err.Error())
				if d != nil && d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				if path != root && strings.HasPrefix(d.Name(), ".") {
					return filepath.SkipDir
				}
				return nil
			}
			if !IsVideoFile(path) {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				walkErrs = append(walkErrs, path+": "+err.Error())
				return nil
			}
			rel, _ := filepath.Rel(root, path)
			found = append(found, foundFile{path: path, size: info.Size(), mtime: info.ModTime().Unix(), root: root, rel: rel})
			return nil
		})
		if err != nil {
			return fail(fmt.Errorf("walk %s: %w", root, err))
		}
	}

	// 2. Existing files in DB for this library (scoped when dir-scan).
	existing := map[string]ItemFile{}
	rows, err := s.db().Query(`SELECT f.id, f.item_id, f.path, f.size, f.mtime, f.is_strm, f.strm_target, f.bitrate
		FROM item_files f JOIN items i ON i.id = f.item_id WHERE i.library_id = ?`, libraryID)
	if err != nil {
		return fail(err)
	}
	for rows.Next() {
		var f ItemFile
		var isStrm int
		if err := rows.Scan(&f.ID, &f.ItemID, &f.Path, &f.Size, &f.Mtime, &isStrm, &f.StrmTarget, &f.Bitrate); err == nil {
			f.IsStrm = isStrm == 1
			if scopeDir != "" && f.Path != scopeDir && !strings.HasPrefix(f.Path, scopeDir+string(filepath.Separator)) {
				continue
			}
			existing[f.Path] = f
		}
	}
	rows.Close()

	// 3. Group files into titles.
	groups := groupFiles(lib, found)

	// 4. Upsert items and files.
	foundPaths := map[string]bool{}
	for _, g := range groups {
		if err := s.upsertGroup(lib, g, existing, scan); err != nil {
			return fail(err)
		}
		for _, f := range g.files {
			foundPaths[f.path] = true
		}
	}

	// 5. Removals with delete protection.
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
			if _, err := s.db().Exec(`DELETE FROM item_files WHERE id = ?`, f.ID); err == nil {
				scan.Removed++
			}
		}
		s.cleanupEmptyItems(libraryID)
		scan.Status = "done"
	}
	scan.FinishedAt = time.Now().Unix()
	s.finishScan(scan)
	return scan, nil
}

func (s *Service) finishScan(scan *Scan) {
	s.db().Exec(`UPDATE scans SET finished_at = ?, status = ?, added = ?, updated = ?, removed = ?, message = ? WHERE id = ?`,
		scan.FinishedAt, scan.Status, scan.Added, scan.Updated, scan.Removed, scan.Message, scan.ID)
}

func (s *Service) cleanupEmptyItems(libraryID int64) {
	// Movies/episodes with no files, then empty seasons, then empty series.
	s.db().Exec(`DELETE FROM items WHERE library_id = ? AND type IN ('movie','episode')
		AND id NOT IN (SELECT item_id FROM item_files)`, libraryID)
	s.db().Exec(`DELETE FROM items WHERE library_id = ? AND type = 'season'
		AND id NOT IN (SELECT parent_id FROM items WHERE parent_id IS NOT NULL)`, libraryID)
	s.db().Exec(`DELETE FROM items WHERE library_id = ? AND type = 'series'
		AND id NOT IN (SELECT series_id FROM items WHERE series_id IS NOT NULL)`, libraryID)
}

type fileGroup struct {
	kind  string // movie | series
	key   string // group directory (movie dir or show dir) or file path for loose files
	root  string
	files []foundFile
}

func groupFiles(lib *Library, found []foundFile) []fileGroup {
	// First pass for mixed: decide per top-level dir whether it is a series.
	seriesTop := map[string]bool{}
	if lib.Type == "mixed" {
		for _, f := range found {
			parts := strings.Split(f.rel, string(filepath.Separator))
			if len(parts) < 2 {
				continue
			}
			top := filepath.Join(f.root, parts[0])
			if season, _ := ParseSeasonEpisode(filepath.Base(f.path)); season >= 0 {
				seriesTop[top] = true
			}
			for _, p := range parts[1 : len(parts)-1] {
				if ParseSeasonDir(p) >= 0 {
					seriesTop[top] = true
				}
			}
		}
	}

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
			if dir == f.root {
				add("movie", f.path, f.root, f)
			} else {
				add("movie", dir, f.root, f)
			}
		case "series":
			if len(parts) >= 2 {
				add("series", filepath.Join(f.root, parts[0]), f.root, f)
			} else {
				// Loose episode file at root: show name from cleaned title.
				title, _ := CleanTitle(filepath.Base(f.path))
				add("series", filepath.Join(f.root, title), f.root, f)
			}
		default: // mixed
			if len(parts) >= 2 {
				top := filepath.Join(f.root, parts[0])
				if seriesTop[top] {
					add("series", top, f.root, f)
				} else if dir == f.root {
					add("movie", f.path, f.root, f)
				} else {
					add("movie", dir, f.root, f)
				}
			} else {
				add("movie", f.path, f.root, f)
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

func (s *Service) upsertGroup(lib *Library, g fileGroup, existing map[string]ItemFile, scan *Scan) error {
	if g.kind == "series" {
		return s.upsertSeries(lib, g, existing, scan)
	}
	return s.upsertMovie(lib, g, existing, scan)
}

func (s *Service) upsertMovie(lib *Library, g fileGroup, existing map[string]ItemFile, scan *Scan) error {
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

	// NFO: <dir>/movie.nfo or <basename>.nfo
	nfo := ParseNFO(filepath.Join(nfoDir, "movie.nfo"))
	if nfo == nil {
		base := strings.TrimSuffix(first.path, filepath.Ext(first.path))
		nfo = ParseNFO(base + ".nfo")
	}
	it := &Item{LibraryID: lib.ID, Type: "movie", Name: title, Year: year, Path: g.key,
		SeasonNumber: -1, EpisodeNumber: -1}
	applyNFO(it, nfo)
	it.SortName = SortName(it.Name)

	itemID, err := s.upsertItem(it)
	if err != nil {
		return err
	}
	if nfo != nil {
		s.replacePeopleTags(itemID, nfo)
	}
	s.upsertImages(itemID, dir, first.path, false)
	for _, f := range g.files {
		s.upsertFile(itemID, f, existing, scan)
	}
	return nil
}

func (s *Service) upsertSeries(lib *Library, g fileGroup, existing map[string]ItemFile, scan *Scan) error {
	showDir := g.key
	title, year := CleanTitle(filepath.Base(showDir))
	nfo := ParseNFO(filepath.Join(showDir, "tvshow.nfo"))
	show := &Item{LibraryID: lib.ID, Type: "series", Name: title, Year: year, Path: showDir,
		SeasonNumber: -1, EpisodeNumber: -1}
	applyNFO(show, nfo)
	show.SortName = SortName(show.Name)
	showID, err := s.upsertItem(show)
	if err != nil {
		return err
	}
	if nfo != nil {
		s.replacePeopleTags(showID, nfo)
	}
	s.upsertImages(showID, showDir, "", false)

	// Group episode files by (season, episode) for multi-version support.
	// Files without an episode number each get their own sequential number
	// after the highest explicit one; grouping them all as E0 would merge
	// distinct videos into one episode with multiple "versions".
	type epKey struct{ season, episode int }
	type parsedFile struct {
		f       foundFile
		season  int
		episode int
	}
	var parsed []parsedFile
	maxEp := map[int]int{}
	for _, f := range g.files {
		season, episode := ParseSeasonEpisode(filepath.Base(f.path))
		if season < 0 {
			season = ParseSeasonDir(filepath.Base(filepath.Dir(f.path)))
		}
		if season < 0 {
			season = 1
		}
		if episode > maxEp[season] {
			maxEp[season] = episode
		}
		parsed = append(parsed, parsedFile{f, season, episode})
	}
	sort.Slice(parsed, func(i, j int) bool { return parsed[i].f.path < parsed[j].f.path })
	eps := map[epKey][]foundFile{}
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
		eps[k] = append(eps[k], pf.f)
	}
	sort.Slice(epOrder, func(i, j int) bool {
		if epOrder[i].season != epOrder[j].season {
			return epOrder[i].season < epOrder[j].season
		}
		return epOrder[i].episode < epOrder[j].episode
	})

	seasonIDs := map[int]int64{}
	for _, k := range epOrder {
		files := eps[k]
		seasonID, ok := seasonIDs[k.season]
		if !ok {
			seasonDir := filepath.Dir(files[0].path)
			season := &Item{LibraryID: lib.ID, ParentID: showID, SeriesID: showID, Type: "season",
				Name: fmt.Sprintf("Season %d", k.season), Path: seasonDir,
				SeasonNumber: k.season, EpisodeNumber: -1}
			season.SortName = season.Name
			seasonID, err = s.upsertItem(season)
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
		base := strings.TrimSuffix(first.path, filepath.Ext(first.path))
		epNFO := ParseNFO(base + ".nfo")
		ep := &Item{LibraryID: lib.ID, ParentID: seasonID, SeriesID: showID, Type: "episode",
			Name: epTitle, Path: first.path, SeasonNumber: k.season, EpisodeNumber: k.episode}
		applyNFO(ep, epNFO)
		if epNFO != nil {
			if epNFO.Season >= 0 {
				ep.SeasonNumber = epNFO.Season
			}
			if epNFO.Episode >= 0 {
				ep.EpisodeNumber = epNFO.Episode
			}
		}
		ep.SortName = ep.Name
		epID, err := s.upsertEpisode(ep)
		if err != nil {
			return err
		}
		if epNFO != nil {
			s.replacePeopleTags(epID, epNFO)
		}
		s.upsertImages(epID, filepath.Dir(first.path), first.path, true)
		for _, f := range files {
			s.upsertFile(epID, f, existing, scan)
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
}

// upsertItem inserts or updates an item keyed by (library_id, path, type).
// Metadata writes are graded by source (field priority: locked > NFO >
// online scrape > filename): locked items keep their metadata; NFO values
// overwrite; filename-derived values only fill empty fields once an item
// has been scraped.
func (s *Service) upsertItem(it *Item) (int64, error) {
	var id int64
	var exLocked int
	var exScraped int64
	var exName, exOverview, exTmdb, exImdb, exPremiere string
	var exYear int
	err := s.db().QueryRow(`SELECT id, locked, scraped_at, name, overview, tmdb_id, imdb_id, premiere_date, year
		FROM items WHERE library_id = ? AND path = ? AND type = ?`,
		it.LibraryID, it.Path, it.Type).Scan(&id, &exLocked, &exScraped, &exName, &exOverview, &exTmdb, &exImdb, &exPremiere, &exYear)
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
		_, err = s.db().Exec(`UPDATE items SET parent_id = ?, series_id = ?, name = ?, sort_name = ?, year = ?,
			overview = ?, tmdb_id = ?, imdb_id = ?, season_number = ?, episode_number = ?, premiere_date = ?,
			original_name = CASE WHEN ? <> '' THEN ? ELSE original_name END, updated_at = ?
			WHERE id = ?`,
			nullID(it.ParentID), nullID(it.SeriesID), name, SortName(name), year,
			overview, tmdb, imdb, it.SeasonNumber, it.EpisodeNumber, premiere,
			it.OriginalName, it.OriginalName, now, id)
		return id, err
	}
	id, err = s.db().Insert(`INSERT INTO items(library_id, parent_id, series_id, type, name, sort_name, year, overview,
		tmdb_id, imdb_id, season_number, episode_number, premiere_date, path, created_at, updated_at, original_name)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		it.LibraryID, nullID(it.ParentID), nullID(it.SeriesID), it.Type, it.Name, it.SortName, it.Year, it.Overview,
		it.TmdbID, it.ImdbID, it.SeasonNumber, it.EpisodeNumber, it.PremiereDate, it.Path, now, now, it.OriginalName)
	if err != nil {
		return 0, err
	}
	return id, nil
}

// upsertEpisode keys episodes by (series, season, episode) so file renames
// do not duplicate them.
func (s *Service) upsertEpisode(ep *Item) (int64, error) {
	var id int64
	var exLocked int
	var exScraped int64
	var exName, exOverview, exTmdb, exImdb, exPremiere string
	err := s.db().QueryRow(`SELECT id, locked, scraped_at, name, overview, tmdb_id, imdb_id, premiere_date
		FROM items WHERE series_id = ? AND type = 'episode' AND season_number = ? AND episode_number = ?`,
		ep.SeriesID, ep.SeasonNumber, ep.EpisodeNumber).Scan(&id, &exLocked, &exScraped, &exName, &exOverview, &exTmdb, &exImdb, &exPremiere)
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
		_, err = s.db().Exec(`UPDATE items SET parent_id = ?, name = ?, sort_name = ?, overview = ?,
			tmdb_id = ?, imdb_id = ?, premiere_date = ?, path = ?, updated_at = ? WHERE id = ?`,
			ep.ParentID, name, SortName(name), overview, tmdb, imdb, premiere, ep.Path,
			time.Now().Unix(), id)
		return id, err
	}
	return s.upsertItem(ep)
}

func nullID(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

func (s *Service) upsertFile(itemID int64, f foundFile, existing map[string]ItemFile, scan *Scan) {
	if old, ok := existing[f.path]; ok && old.Size == f.size && old.Mtime == f.mtime && old.ItemID == itemID {
		return // unchanged
	}
	isStrm := strings.EqualFold(filepath.Ext(f.path), ".strm")
	target := ""
	if isStrm {
		if data, err := os.ReadFile(f.path); err == nil {
			target = strings.TrimSpace(strings.SplitN(string(data), "\n", 2)[0])
		}
	}
	mediainfo, bitrate := readMediainfo(f.path)
	_, err := s.db().Exec(`INSERT INTO item_files(item_id, path, size, mtime, is_strm, strm_target, mediainfo_json, bitrate)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(path) DO UPDATE SET item_id = excluded.item_id, size = excluded.size, mtime = excluded.mtime,
		is_strm = excluded.is_strm, strm_target = excluded.strm_target, mediainfo_json = excluded.mediainfo_json,
		bitrate = excluded.bitrate`,
		itemID, f.path, f.size, f.mtime, boolInt(isStrm), target, mediainfo, bitrate)
	if err != nil {
		return
	}
	if _, ok := existing[f.path]; ok {
		scan.Updated++
	} else {
		scan.Added++
	}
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
	return string(data), extractBitrate(data)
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
	var locked int
	if err := s.db().QueryRow(`SELECT locked FROM items WHERE id = ?`, itemID).Scan(&locked); err != nil {
		return false
	}
	return locked == 1
}

// SetLocked locks or unlocks an item's metadata (locked items are not
// touched by scans or scrapes).
func (s *Service) SetLocked(itemID int64, locked bool) error {
	_, err := s.db().Exec(`UPDATE items SET locked = ? WHERE id = ?`, boolInt(locked), itemID)
	return err
}

func (s *Service) replacePeopleTags(itemID int64, nfo *NFO) {
	if s.IsLocked(itemID) {
		return
	}
	s.db().Exec(`DELETE FROM item_people WHERE item_id = ?`, itemID)
	s.db().Exec(`DELETE FROM item_tags WHERE item_id = ?`, itemID)
	for i, a := range nfo.Actors {
		var pid int64
		err := s.db().QueryRow(`SELECT id FROM people WHERE name = ?`, a.Name).Scan(&pid)
		if err != nil {
			pid, err = s.db().Insert(`INSERT INTO people(name) VALUES (?)`, a.Name)
			if err != nil {
				continue
			}
		}
		s.db().Exec(`INSERT INTO item_people(item_id, person_id, role, character_name, sort_order) VALUES (?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`,
			itemID, pid, a.Role, a.Character, i)
	}
	addTags := func(names []string, kind string) {
		for _, name := range names {
			var tid int64
			err := s.db().QueryRow(`SELECT id FROM tags WHERE name = ? AND kind = ?`, name, kind).Scan(&tid)
			if err != nil {
				tid, err = s.db().Insert(`INSERT INTO tags(name, kind) VALUES (?, ?)`, name, kind)
				if err != nil {
					continue
				}
			}
			s.db().Exec(`INSERT INTO item_tags(item_id, tag_id) VALUES (?, ?) ON CONFLICT DO NOTHING`, itemID, tid)
		}
	}
	addTags(nfo.Genres, "genre")
	addTags(nfo.Studios, "studio")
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
func (s *Service) upsertImages(itemID int64, dir, videoPath string, isEpisode bool) {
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
	s.db().Exec(`DELETE FROM item_images WHERE item_id = ?`, itemID)
	for typ, p := range found {
		s.db().Exec(`INSERT INTO item_images(item_id, type, path) VALUES (?, ?, ?) ON CONFLICT DO NOTHING`, itemID, typ, p)
	}
}

func fileExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}
