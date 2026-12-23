package library

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"hehe-emby/internal/store"
)

// Service is the library data + scan service.
type Service struct {
	store *store.Holder
	// DeleteProtectionRatio: abort deletions when removed files exceed this
	// fraction of the library's existing files (and >10 files exist).
	DeleteProtectionRatio float64
	// MetadataDir is the fallback dir for artwork (config/metadata).
	MetadataDir string
	// ImageCacheDir caches resized images.
	ImageCacheDir string
	// ImageCacheMaxMB caps the image cache size (0 = 512 MB).
	ImageCacheMaxMB int
}

// NewService creates the library service.
func NewService(h *store.Holder) *Service {
	return &Service{store: h, DeleteProtectionRatio: 0.5}
}

func (s *Service) db() *store.DB { return s.store.Get().DB }

// visibleClause builds a library-visibility WHERE fragment for alias
// (e.g. "i"). restricted=false means unrestricted (admin/all folders).
func visibleClause(alias string, visible []int64, restricted bool) (string, []any) {
	if !restricted {
		return "", nil
	}
	if len(visible) == 0 {
		return "1=0", nil
	}
	ph := make([]string, len(visible))
	args := make([]any, len(visible))
	for i, id := range visible {
		ph[i] = "?"
		args[i] = id
	}
	return alias + ".library_id IN (" + strings.Join(ph, ",") + ")", args
}

// ItemLibraryID returns the owning library of an item.
func (s *Service) ItemLibraryID(itemID int64) (int64, error) {
	var libID int64
	err := s.db().QueryRow(`SELECT library_id FROM items WHERE id = ?`, itemID).Scan(&libID)
	return libID, err
}

// --- libraries ---

// CreateLibrary creates a library with its paths.
func (s *Service) CreateLibrary(name, typ, mode string, paths []string) (*Library, error) {
	return s.createLibrary(name, typ, mode, paths, "")
}

// CreateDynamicLibrary creates a rule-based virtual library (no paths).
func (s *Service) CreateDynamicLibrary(name string, rules DynamicRules) (*Library, error) {
	raw, err := json.Marshal(rules)
	if err != nil {
		return nil, err
	}
	return s.createLibrary(name, "dynamic", "readonly", nil, string(raw))
}

func (s *Service) createLibrary(name, typ, mode string, paths []string, dynamicRules string) (*Library, error) {
	if typ != "movie" && typ != "series" && typ != "mixed" && typ != "dynamic" {
		return nil, fmt.Errorf("type must be movie, series, mixed or dynamic")
	}
	if mode != "normal" && mode != "readonly" {
		return nil, fmt.Errorf("mode must be normal or readonly")
	}
	if strings.TrimSpace(name) == "" || (typ != "dynamic" && len(paths) == 0) {
		return nil, fmt.Errorf("name and at least one path are required")
	}
	now := time.Now().Unix()
	id, err := s.db().Insert(`INSERT INTO libraries(name, type, mode, dynamic_rules, created_at) VALUES (?, ?, ?, ?, ?)`, name, typ, mode, dynamicRules, now)
	if err != nil {
		return nil, err
	}
	for _, p := range paths {
		if _, err := s.db().Exec(`INSERT INTO library_paths(library_id, path) VALUES (?, ?) ON CONFLICT DO NOTHING`, id, p); err != nil {
			return nil, err
		}
	}
	return s.GetLibrary(id)
}

// GetLibrary returns one library with paths and item count.
func (s *Service) GetLibrary(id int64) (*Library, error) {
	var l Library
	err := s.db().QueryRow(`SELECT id, name, type, mode, sort_order, scrape_language, dynamic_rules, cover_style, created_at FROM libraries WHERE id = ?`, id).
		Scan(&l.ID, &l.Name, &l.Type, &l.Mode, &l.SortOrder, &l.ScrapeLanguage, &l.DynamicRules, &l.CoverStyle, &l.CreatedAt)
	if err != nil {
		return nil, err
	}
	rows, err := s.db().Query(`SELECT path FROM library_paths WHERE library_id = ? ORDER BY id`, id)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err == nil {
			l.Paths = append(l.Paths, p)
		}
	}
	rows.Close()
	if rules, ok := ParseDynamicRules(l.DynamicRules); ok {
		l.ItemCount, _ = s.DynamicCount(rules)
	} else {
		s.db().QueryRow(`SELECT COUNT(*) FROM items WHERE library_id = ? AND type IN ('movie','series')`, id).Scan(&l.ItemCount)
	}
	return &l, nil
}

// ListLibraries returns all libraries in display order.
func (s *Service) ListLibraries() ([]Library, error) {
	rows, err := s.db().Query(`SELECT id FROM libraries ORDER BY sort_order, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	out := []Library{}
	for _, id := range ids {
		l, err := s.GetLibrary(id)
		if err != nil {
			return nil, err
		}
		// Cover: first top-level item that has a backdrop or primary image.
		var coverID int64
		s.db().QueryRow(`SELECT i.id FROM items i JOIN item_images im ON im.item_id = i.id
			WHERE i.library_id = ? AND (i.parent_id IS NULL OR i.parent_id = 0) AND im.type IN ('Backdrop','Primary')
			ORDER BY CASE im.type WHEN 'Backdrop' THEN 0 ELSE 1 END, i.created_at DESC, i.id DESC LIMIT 1`, id).Scan(&coverID)
		l.CoverItemID = coverID
		out = append(out, *l)
	}
	return out, nil
}

// SetDynamicRules updates a dynamic library's rules.
func (s *Service) SetDynamicRules(id int64, rules DynamicRules) error {
	raw, err := json.Marshal(rules)
	if err != nil {
		return err
	}
	_, err = s.db().Exec(`UPDATE libraries SET dynamic_rules = ? WHERE id = ?`, string(raw), id)
	return err
}

// SetCoverStyle updates a library's cover-generation style JSON.
func (s *Service) SetCoverStyle(id int64, style string) error {
	_, err := s.db().Exec(`UPDATE libraries SET cover_style = ? WHERE id = ?`, style, id)
	return err
}

// UpdateLibrary edits a library's name/type/mode/paths.
func (s *Service) UpdateLibrary(id int64, name, typ, mode string, paths []string) (*Library, error) {
	return s.updateLibrary(id, name, typ, mode, nil, paths)
}

// UpdateLibraryFull also edits the per-library scrape language (nil keeps it).
func (s *Service) UpdateLibraryFull(id int64, name, typ, mode string, scrapeLanguage *string, paths []string) (*Library, error) {
	return s.updateLibrary(id, name, typ, mode, scrapeLanguage, paths)
}

func (s *Service) updateLibrary(id int64, name, typ, mode string, scrapeLanguage *string, paths []string) (*Library, error) {
	if typ != "movie" && typ != "series" && typ != "mixed" && typ != "dynamic" {
		return nil, fmt.Errorf("type must be movie, series, mixed or dynamic")
	}
	if mode != "normal" && mode != "readonly" {
		return nil, fmt.Errorf("mode must be normal or readonly")
	}
	if strings.TrimSpace(name) == "" || (typ != "dynamic" && len(paths) == 0) {
		return nil, fmt.Errorf("name and at least one path are required")
	}
	if scrapeLanguage != nil {
		if _, err := s.db().Exec(`UPDATE libraries SET name = ?, type = ?, mode = ?, scrape_language = ? WHERE id = ?`, name, typ, mode, *scrapeLanguage, id); err != nil {
			return nil, err
		}
	} else if _, err := s.db().Exec(`UPDATE libraries SET name = ?, type = ?, mode = ? WHERE id = ?`, name, typ, mode, id); err != nil {
		return nil, err
	}
	if _, err := s.db().Exec(`DELETE FROM library_paths WHERE library_id = ?`, id); err != nil {
		return nil, err
	}
	for _, p := range paths {
		if _, err := s.db().Exec(`INSERT INTO library_paths(library_id, path) VALUES (?, ?) ON CONFLICT DO NOTHING`, id, p); err != nil {
			return nil, err
		}
	}
	return s.GetLibrary(id)
}

// DeleteLibrary removes a library and all its items (files on disk untouched).
func (s *Service) DeleteLibrary(id int64) error {
	_, err := s.db().Exec(`DELETE FROM libraries WHERE id = ?`, id)
	return err
}

// SetLibraryOrder sets display order for the given ids.
func (s *Service) SetLibraryOrder(ids []int64) error {
	for i, id := range ids {
		if _, err := s.db().Exec(`UPDATE libraries SET sort_order = ? WHERE id = ?`, i, id); err != nil {
			return err
		}
	}
	return nil
}

// --- browsing ---

func scanItem(row interface{ Scan(...any) error }) (*Item, error) {
	var it Item
	var parent, series sql.NullInt64
	var locked int
	err := row.Scan(&it.ID, &it.LibraryID, &parent, &series, &it.Type, &it.Name, &it.SortName,
		&it.Year, &it.Overview, &it.TmdbID, &it.ImdbID, &it.SeasonNumber, &it.EpisodeNumber,
		&it.PremiereDate, &it.Path, &it.Rating, &it.ScrapedAt, &locked, &it.CreatedAt, &it.UpdatedAt,
		&it.DoubanRating, &it.MDBListRating, &it.DoubanID, &it.OriginalName)
	if err != nil {
		return nil, err
	}
	it.ParentID = parent.Int64
	it.SeriesID = series.Int64
	it.Locked = locked == 1
	return &it, nil
}

const itemCols = `id, library_id, parent_id, series_id, type, name, sort_name, year, overview,
	tmdb_id, imdb_id, season_number, episode_number, premiere_date, path, rating, scraped_at, locked, created_at, updated_at,
	douban_rating, mdblist_rating, douban_id, original_name`

// ListItems returns filtered items (top-level movies/series by default).
func (s *Service) ListItems(q ListQuery) ([]ItemSummary, int, error) {
	if q.Limit == 0 {
		q.Limit = 100
	}
	// Limit < 0 = count only (Emby Limit=0): empty page, real total.
	if q.Limit > 500 {
		q.Limit = 500
	}
	where := []string{"1=1"}
	args := []any{}
	ph := func(n int) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = "?"
		}
		return strings.Join(parts, ",")
	}
	if q.LibraryID > 0 {
		where = append(where, "i.library_id = ?")
		args = append(args, q.LibraryID)
	}
	if clause, cargs := visibleClause("i", q.VisibleLibraryIDs, q.RestrictLibraries); clause != "" {
		where = append(where, clause)
		args = append(args, cargs...)
	}
	if len(q.IDs) > 0 {
		where = append(where, "i.id IN ("+ph(len(q.IDs))+")")
		for _, id := range q.IDs {
			args = append(args, id)
		}
	}
	if q.ParentID > 0 {
		if q.Recursive {
			// All descendants: seasons+episodes of a series (series_id),
			// episodes of a season (parent_id), plus direct children.
			where = append(where, "(i.parent_id = ? OR i.series_id = ?)")
			args = append(args, q.ParentID, q.ParentID)
		} else {
			where = append(where, "i.parent_id = ?")
			args = append(args, q.ParentID)
		}
	}
	switch {
	case len(q.Types) > 0:
		where = append(where, "i.type IN ("+ph(len(q.Types))+")")
		for _, t := range q.Types {
			args = append(args, t)
		}
	case q.Type != "":
		where = append(where, "i.type = ?")
		args = append(args, q.Type)
	case q.ParentID > 0 || q.Recursive:
		// Children/descendants/recursive library listing: any type.
	default:
		where = append(where, "i.type IN ('movie','series')")
	}
	if len(q.ExcludeTypes) > 0 {
		where = append(where, "i.type NOT IN ("+ph(len(q.ExcludeTypes))+")")
		for _, t := range q.ExcludeTypes {
			args = append(args, t)
		}
	}
	if q.Search != "" {
		like := s.db().Dialect().LikeOp()
		term := strings.TrimSpace(q.Search)
		// TMDB ID search: "tmdb:123" / "tmdb=123" exact, pure digits
		// match tmdb_id or title (Nova 0.17.83 syntax unpublished).
		tmdbID := ""
		for _, pre := range []string{"tmdb:", "tmdb=", "tmdbid:", "tmdbid="} {
			if strings.HasPrefix(strings.ToLower(term), pre) {
				tmdbID = strings.TrimSpace(term[len(pre):])
			}
		}
		isDigits := term != ""
		for _, c := range term {
			if c < '0' || c > '9' {
				isDigits = false
			}
		}
		switch {
		case tmdbID != "":
			where = append(where, "i.tmdb_id = ?")
			args = append(args, tmdbID)
		case isDigits:
			where = append(where, "(i.tmdb_id = ? OR i.name "+like+" ?)")
			args = append(args, term, "%"+term+"%")
		default:
			// Multi-word AND: every word must hit title/original/sort
			// name or a person name (actor search, Nova 0.17.94).
			for _, word := range strings.Fields(term) {
				where = append(where, "(i.name "+like+" ? OR i.original_name "+like+" ? OR i.sort_name "+like+
					" ? OR EXISTS (SELECT 1 FROM item_people ip JOIN people pp ON pp.id = ip.person_id WHERE ip.item_id = i.id AND pp.name "+like+" ?))")
				w := "%" + word + "%"
				args = append(args, w, w, w, w)
			}
		}
	}
	if q.NamePrefix != "" {
		like := s.db().Dialect().LikeOp()
		where = append(where, "(i.name "+like+" ? OR i.sort_name "+like+" ?)")
		args = append(args, q.NamePrefix+"%", q.NamePrefix+"%")
	}
	if q.Year > 0 {
		where = append(where, "i.year = ?")
		args = append(args, q.Year)
	}
	if len(q.Years) > 0 {
		where = append(where, "i.year IN ("+ph(len(q.Years))+")")
		for _, y := range q.Years {
			args = append(args, y)
		}
	}
	if q.Genre != "" {
		where = append(where, "EXISTS (SELECT 1 FROM item_tags it JOIN tags t ON t.id = it.tag_id WHERE it.item_id = i.id AND t.kind='genre' AND t.name = ?)")
		args = append(args, q.Genre)
	}
	if q.Studio != "" {
		where = append(where, "EXISTS (SELECT 1 FROM item_tags it JOIN tags t ON t.id = it.tag_id WHERE it.item_id = i.id AND t.kind='studio' AND t.name = ?)")
		args = append(args, q.Studio)
	}
	if len(q.GenreIDs) > 0 {
		where = append(where, "EXISTS (SELECT 1 FROM item_tags it WHERE it.item_id = i.id AND it.tag_id IN ("+ph(len(q.GenreIDs))+"))")
		for _, id := range q.GenreIDs {
			args = append(args, id)
		}
	}
	if len(q.GenreNames) > 0 {
		where = append(where, "EXISTS (SELECT 1 FROM item_tags it JOIN tags t ON t.id = it.tag_id WHERE it.item_id = i.id AND t.kind='genre' AND t.name IN ("+ph(len(q.GenreNames))+"))")
		for _, n := range q.GenreNames {
			args = append(args, n)
		}
	}
	if len(q.PersonIDs) > 0 {
		where = append(where, "EXISTS (SELECT 1 FROM item_people ip WHERE ip.item_id = i.id AND ip.person_id IN ("+ph(len(q.PersonIDs))+"))")
		for _, id := range q.PersonIDs {
			args = append(args, id)
		}
	}
	if len(q.PersonNames) > 0 {
		where = append(where, "EXISTS (SELECT 1 FROM item_people ip JOIN people pp ON pp.id = ip.person_id WHERE ip.item_id = i.id AND pp.name IN ("+ph(len(q.PersonNames))+"))")
		for _, n := range q.PersonNames {
			args = append(args, n)
		}
	}
	// Per-user state filters (Filters/IsPlayed/IsFavorite). No user_data
	// row means unplayed/unfavorite.
	udCond := func(col string, want *bool) {
		if want == nil {
			return
		}
		if *want {
			where = append(where, "EXISTS (SELECT 1 FROM user_data ud WHERE ud.item_id = i.id AND ud.user_id = ? AND ud."+col+" = 1)")
		} else {
			where = append(where, "NOT EXISTS (SELECT 1 FROM user_data ud WHERE ud.item_id = i.id AND ud.user_id = ? AND ud."+col+" = 1)")
		}
		args = append(args, q.UserID)
	}
	udCond("played", q.IsPlayed)
	udCond("favorite", q.IsFavorite)
	if q.IsResumable {
		where = append(where, "EXISTS (SELECT 1 FROM user_data ud WHERE ud.item_id = i.id AND ud.user_id = ? AND ud.position_ticks > 0 AND ud.played = 0)")
		args = append(args, q.UserID)
	}
	if q.YearMin > 0 {
		where = append(where, "i.year >= ?")
		args = append(args, q.YearMin)
	}
	if q.YearMax > 0 {
		where = append(where, "i.year <= ?")
		args = append(args, q.YearMax)
	}
	if q.RatingMin > 0 {
		col := "i.rating"
		switch q.RatingSource {
		case "douban":
			col = "i.douban_rating"
		case "mdblist":
			col = "i.mdblist_rating"
		}
		where = append(where, col+" >= ?")
		args = append(args, q.RatingMin)
	}
	if len(q.GenresAny) > 0 {
		where = append(where, "EXISTS (SELECT 1 FROM item_tags it JOIN tags t ON t.id = it.tag_id WHERE it.item_id = i.id AND t.kind='genre' AND t.name IN ("+ph(len(q.GenresAny))+"))")
		for _, g := range q.GenresAny {
			args = append(args, g)
		}
	}
	dir := func(defDesc bool) string {
		desc := defDesc
		if q.SortDesc != nil {
			desc = *q.SortDesc
		}
		if desc {
			return "DESC"
		}
		return "ASC"
	}
	order := "i.sort_name " + dir(false) + ", i.id ASC"
	switch q.Sort {
	case "year":
		order = "i.year " + dir(true) + ", i.sort_name ASC, i.id ASC"
	case "created":
		order = "i.created_at " + dir(true) + ", i.sort_name ASC, i.id ASC"
	case "rating":
		order = "i.rating " + dir(true) + ", i.sort_name ASC, i.id ASC"
	case "premiere":
		order = "i.premiere_date " + dir(true) + ", i.sort_name ASC, i.id ASC"
	case "random":
		order = "RANDOM()"
	case "dateplayed":
		order = "(SELECT COALESCE(MAX(ud.updated_at),0) FROM user_data ud WHERE ud.item_id = i.id AND ud.user_id = " + fmt.Sprint(q.UserID) + ") " + dir(true) + ", i.sort_name ASC, i.id ASC"
	case "episode":
		order = "i.season_number ASC, i.episode_number ASC, i.sort_name ASC, i.id ASC"
	}
	w := strings.Join(where, " AND ")

	// Cross-library merge: fetch in batches (no fixed cap; the old
	// LIMIT 2000 silently truncated large libraries), dedupe by TMDB
	// id in memory, then paginate.
	if q.Merge {
		var items []*Item
		const batch = 2000
		for offset := 0; ; offset += batch {
			rows, err := s.db().Query("SELECT "+prefixCols("i", itemCols)+" FROM items i WHERE "+w+" ORDER BY "+order+" LIMIT ? OFFSET ?",
				append(append([]any{}, args...), batch, offset)...)
			if err != nil {
				return nil, 0, err
			}
			n := 0
			for rows.Next() {
				it, err := scanItem(rows)
				if err != nil {
					rows.Close()
					return nil, 0, err
				}
				items = append(items, it)
				n++
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return nil, 0, err
			}
			if n < batch {
				break
			}
		}
		merged, alsoIn := mergeByTMDB(items)
		total := len(merged)
		if q.Limit < 0 {
			return []ItemSummary{}, total, nil
		}
		if q.Offset > total {
			return []ItemSummary{}, total, nil
		}
		end := q.Offset + q.Limit
		if end > total {
			end = total
		}
		return s.summarize(merged[q.Offset:end], q.UserID, alsoIn), total, nil
	}

	var total int
	if err := s.db().QueryRow("SELECT COUNT(*) FROM items i WHERE "+w, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	if q.Limit < 0 {
		return []ItemSummary{}, total, nil
	}
	rows, err := s.db().Query("SELECT "+prefixCols("i", itemCols)+" FROM items i WHERE "+w+" ORDER BY "+order+" LIMIT ? OFFSET ?",
		append(args, q.Limit, q.Offset)...)
	if err != nil {
		return nil, 0, err
	}
	// Collect first: the pool has a single connection, so no other query may
	// run while rows are open.
	var items []*Item
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			rows.Close()
			return nil, 0, err
		}
		items = append(items, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return s.summarize(items, q.UserID, nil), total, nil
}

// summarize enriches items with image tags, version/child counts,
// runtime, series/season names and user data.
func (s *Service) summarize(items []*Item, userID int64, alsoIn map[int64][]int64) []ItemSummary {
	out := []ItemSummary{}
	for _, it := range items {
		sum := ItemSummary{Item: *it, ImageTags: s.ImageTags(it.ID)}
		sum.HasPrimary = sum.ImageTags["Primary"] != ""
		s.db().QueryRow(`SELECT COUNT(*) FROM item_files WHERE item_id = ?`, it.ID).Scan(&sum.Versions)
		s.db().QueryRow(`SELECT COUNT(*) FROM items WHERE parent_id = ?`, it.ID).Scan(&sum.ChildCount)
		switch it.Type {
		case "series":
			s.db().QueryRow(`SELECT COUNT(*) FROM items WHERE series_id = ? AND type = 'episode'`, it.ID).Scan(&sum.RecursiveItemCount)
		case "season":
			sum.RecursiveItemCount = sum.ChildCount
		}
		var mediainfo string
		if err := s.db().QueryRow(`SELECT mediainfo_json FROM item_files WHERE item_id = ? AND mediainfo_json <> '' ORDER BY bitrate DESC, size DESC LIMIT 1`, it.ID).Scan(&mediainfo); err == nil {
			sum.RunTimeTicks = RuntimeTicks(ItemFile{MediainfoJSON: mediainfo})
		}
		if it.SeriesID > 0 {
			s.db().QueryRow(`SELECT name FROM items WHERE id = ?`, it.SeriesID).Scan(&sum.SeriesName)
		}
		if it.Type == "episode" && it.ParentID > 0 {
			s.db().QueryRow(`SELECT name FROM items WHERE id = ?`, it.ParentID).Scan(&sum.SeasonName)
		}
		if trows, err := s.db().Query(`SELECT t.id, t.name, t.kind FROM item_tags it JOIN tags t ON t.id = it.tag_id WHERE it.item_id = ? ORDER BY t.kind, t.name`, it.ID); err == nil {
			for trows.Next() {
				var tg Tag
				if trows.Scan(&tg.ID, &tg.Name, &tg.Kind) == nil {
					if tg.Kind == "genre" {
						sum.GenreItems = append(sum.GenreItems, tg)
					} else if tg.Kind == "studio" {
						sum.StudioItems = append(sum.StudioItems, tg)
					}
				}
			}
			trows.Close()
		}
		if it.ParentID > 0 {
			sum.ParentImageTags = s.ImageTags(it.ParentID)
		}
		if it.SeriesID > 0 {
			sum.SeriesImageTags = s.ImageTags(it.SeriesID)
		}
		if userID > 0 {
			sum.UserData = s.getUserData(userID, it.ID)
		}
		if alsoIn != nil {
			sum.AlsoIn = alsoIn[it.ID]
		}
		out = append(out, sum)
	}
	return out
}

// ImageTags returns type -> tag for an item's artwork. The tag hashes
// path+size+mtime so replacing a poster invalidates client caches
// (the old hardcoded "1" never did).
func (s *Service) ImageTags(itemID int64) map[string]string {
	rows, err := s.db().Query(`SELECT type, path FROM item_images WHERE item_id = ? ORDER BY type, id`, itemID)
	if err != nil {
		return map[string]string{}
	}
	type img struct{ typ, path string }
	var imgs []img
	for rows.Next() {
		var im img
		if rows.Scan(&im.typ, &im.path) == nil {
			imgs = append(imgs, im)
		}
	}
	rows.Close()
	out := map[string]string{}
	for _, im := range imgs {
		if _, dup := out[im.typ]; dup {
			continue // first image per type wins (Backdrop may have several)
		}
		key := im.path
		if info, err := os.Stat(im.path); err == nil {
			key = fmt.Sprintf("%s|%d|%d", im.path, info.Size(), info.ModTime().UnixNano())
		}
		sum := sha256.Sum256([]byte(key))
		out[im.typ] = hex.EncodeToString(sum[:8])
	}
	return out
}

// TagList returns tags of a kind (genre/studio) with item counts,
// optionally restricted to a library. Backs Emby Genres/Studios.
func (s *Service) TagList(kind string, libraryID int64) ([]Tag, []int, error) {
	return s.TagListVisible(kind, libraryID, nil, false)
}

// TagListVisible is TagList restricted to visible libraries.
func (s *Service) TagListVisible(kind string, libraryID int64, visible []int64, restricted bool) ([]Tag, []int, error) {
	q := `SELECT t.id, t.name, COUNT(DISTINCT i.id) FROM tags t
		JOIN item_tags it ON it.tag_id = t.id JOIN items i ON i.id = it.item_id
		WHERE t.kind = ?`
	args := []any{kind}
	if libraryID > 0 {
		q += " AND i.library_id = ?"
		args = append(args, libraryID)
	}
	if clause, cargs := visibleClause("i", visible, restricted); clause != "" {
		q += " AND " + clause
		args = append(args, cargs...)
	}
	q += " GROUP BY t.id, t.name ORDER BY t.name"
	rows, err := s.db().Query(q, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	tags := []Tag{}
	counts := []int{}
	for rows.Next() {
		var t Tag
		var n int
		if rows.Scan(&t.ID, &t.Name, &n) == nil {
			t.Kind = kind
			tags = append(tags, t)
			counts = append(counts, n)
		}
	}
	return tags, counts, rows.Err()
}

// PeopleList returns people (optionally only those in a library),
// name-ordered and paginated. Backs Emby Persons.
func (s *Service) PeopleList(libraryID int64, search string, limit, offset int) ([]Person, int, error) {
	return s.PeopleListVisible(libraryID, search, limit, offset, nil, false)
}

// PeopleListVisible is PeopleList restricted to people appearing in
// visible libraries (when restricted).
func (s *Service) PeopleListVisible(libraryID int64, search string, limit, offset int, visible []int64, restricted bool) ([]Person, int, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	where := []string{"p.hidden = 0"}
	args := []any{}
	if libraryID > 0 {
		where = append(where, "EXISTS (SELECT 1 FROM item_people ip JOIN items i ON i.id = ip.item_id WHERE ip.person_id = p.id AND i.library_id = ?)")
		args = append(args, libraryID)
	}
	if restricted {
		if len(visible) == 0 {
			where = append(where, "1=0")
		} else {
			ph := make([]string, len(visible))
			for i, id := range visible {
				ph[i] = "?"
				args = append(args, id)
			}
			where = append(where, "EXISTS (SELECT 1 FROM item_people ip JOIN items i ON i.id = ip.item_id WHERE ip.person_id = p.id AND i.library_id IN ("+strings.Join(ph, ",")+"))")
		}
	}
	if search != "" {
		where = append(where, "p.name "+s.db().Dialect().LikeOp()+" ?")
		args = append(args, "%"+search+"%")
	}
	w := strings.Join(where, " AND ")
	var total int
	if err := s.db().QueryRow("SELECT COUNT(*) FROM people p WHERE "+w, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.db().Query("SELECT p.id, p.name, p.tmdb_id, p.image_path FROM people p WHERE "+w+" ORDER BY p.name LIMIT ? OFFSET ?",
		append(args, limit, offset)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []Person{}
	for rows.Next() {
		var p Person
		if rows.Scan(&p.ID, &p.Name, &p.TmdbID, &p.ImagePath) == nil {
			p.HasImage = p.ImagePath != ""
			out = append(out, p)
		}
	}
	return out, total, rows.Err()
}

// PersonVisible reports whether a person appears in a visible library.
func (s *Service) PersonVisible(personID int64, visible []int64, restricted bool) bool {
	if !restricted {
		return true
	}
	if len(visible) == 0 {
		return false
	}
	ph := make([]string, len(visible))
	args := []any{personID}
	for i, id := range visible {
		ph[i] = "?"
		args = append(args, id)
	}
	var n int
	err := s.db().QueryRow(`SELECT COUNT(*) FROM item_people ip JOIN items i ON i.id = ip.item_id
		WHERE ip.person_id = ? AND i.library_id IN (`+strings.Join(ph, ",")+`)`, args...).Scan(&n)
	return err == nil && n > 0
}

// mergeByTMDB collapses items sharing a non-empty TMDB id (same type),
// keeping the first and recording the other items' library ids.
func mergeByTMDB(items []*Item) ([]*Item, map[int64][]int64) {
	seen := map[string]*Item{}
	alsoIn := map[int64][]int64{}
	out := []*Item{}
	for _, it := range items {
		if it.TmdbID == "" {
			out = append(out, it)
			continue
		}
		key := it.Type + "|" + it.TmdbID
		if first, ok := seen[key]; ok {
			if it.LibraryID != first.LibraryID {
				alsoIn[first.ID] = append(alsoIn[first.ID], it.LibraryID)
			}
			continue
		}
		seen[key] = it
		out = append(out, it)
	}
	return out, alsoIn
}

func prefixCols(prefix, cols string) string {
	parts := strings.Split(cols, ",")
	for i, p := range parts {
		parts[i] = prefix + "." + strings.TrimSpace(p)
	}
	return strings.Join(parts, ", ")
}

// GetItem returns the full detail of an item.
func (s *Service) GetItem(id, userID int64) (*ItemDetail, error) {
	it, err := scanItem(s.db().QueryRow("SELECT "+itemCols+" FROM items WHERE id = ?", id))
	if err != nil {
		return nil, err
	}
	d := &ItemDetail{Item: *it, Files: []ItemFile{}, Images: []string{}, People: []Person{}, Tags: []Tag{}}

	rows, err := s.db().Query(`SELECT id, item_id, path, size, mtime, is_strm, strm_target, mediainfo_json, bitrate FROM item_files WHERE item_id = ? ORDER BY bitrate DESC, size DESC`, id)
	if err == nil {
		for rows.Next() {
			var f ItemFile
			var isStrm int
			if err := rows.Scan(&f.ID, &f.ItemID, &f.Path, &f.Size, &f.Mtime, &isStrm, &f.StrmTarget, &f.MediainfoJSON, &f.Bitrate); err == nil {
				f.IsStrm = isStrm == 1
				d.Files = append(d.Files, f)
			}
		}
		rows.Close()
	}
	irows, err := s.db().Query(`SELECT DISTINCT type FROM item_images WHERE item_id = ?`, id)
	if err == nil {
		for irows.Next() {
			var t string
			if err := irows.Scan(&t); err == nil {
				d.Images = append(d.Images, t)
			}
		}
		irows.Close()
	}
	prows, err := s.db().Query(`SELECT p.id, p.name, ip.role, ip.character_name, p.tmdb_id, p.image_path FROM item_people ip JOIN people p ON p.id = ip.person_id WHERE ip.item_id = ? AND p.hidden = 0 ORDER BY ip.sort_order`, id)
	if err == nil {
		for prows.Next() {
			var p Person
			if err := prows.Scan(&p.ID, &p.Name, &p.Role, &p.Character, &p.TmdbID, &p.ImagePath); err == nil {
				p.HasImage = p.ImagePath != ""
				d.People = append(d.People, p)
			}
		}
		prows.Close()
	}
	trows, err := s.db().Query(`SELECT t.id, t.name, t.kind FROM item_tags it JOIN tags t ON t.id = it.tag_id WHERE it.item_id = ? ORDER BY t.kind, t.name`, id)
	if err == nil {
		for trows.Next() {
			var t Tag
			if err := trows.Scan(&t.ID, &t.Name, &t.Kind); err == nil {
				d.Tags = append(d.Tags, t)
			}
		}
		trows.Close()
	}
	if it.Type == "series" || it.Type == "season" {
		crows, err := s.db().Query("SELECT "+itemCols+" FROM items WHERE parent_id = ? ORDER BY season_number, episode_number, sort_name", id)
		if err == nil {
			for crows.Next() {
				if child, err := scanItem(crows); err == nil {
					d.Children = append(d.Children, *child)
				}
			}
			crows.Close()
		}
	}
	if userID > 0 {
		d.UserData = s.getUserData(userID, id)
	}
	return d, nil
}

// ResumeItems returns unfinished movies/episodes with a saved position,
// most recently played first. Progress lives on episodes, so series
// top-level items are intentionally not returned here.
func (s *Service) ResumeItems(userID int64, limit int) ([]ItemSummary, error) {
	return s.ResumeItemsVisible(userID, limit, nil, false)
}

// ResumeItemsVisible is ResumeItems restricted to visible libraries.
func (s *Service) ResumeItemsVisible(userID int64, limit int, visible []int64, restricted bool) ([]ItemSummary, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	clause, cargs := visibleClause("i", visible, restricted)
	extra := ""
	if clause != "" {
		extra = " AND " + clause
	}
	rows, err := s.db().Query("SELECT "+prefixCols("i", itemCols)+` FROM items i
		JOIN user_data ud ON ud.item_id = i.id AND ud.user_id = ?
		WHERE i.type IN ('movie','episode') AND ud.position_ticks > 0 AND ud.played = 0`+extra+`
		ORDER BY ud.updated_at DESC, i.id DESC LIMIT ?`, append([]any{userID}, append(cargs, limit)...)...)
	if err != nil {
		return nil, err
	}
	var items []*Item
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		items = append(items, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return s.summarize(items, userID, nil), nil
}

// NextUpItems returns, per series the user has started, the first
// unwatched episode (specials/S00 never block regular seasons),
// ordered by most recent viewing activity in that series.
func (s *Service) NextUpItems(userID int64, limit int) ([]ItemSummary, error) {
	return s.NextUpItemsVisible(userID, limit, nil, false)
}

// NextUpItemsVisible is NextUpItems restricted to visible libraries.
func (s *Service) NextUpItemsVisible(userID int64, limit int, visible []int64, restricted bool) ([]ItemSummary, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	// Activity = any played/position user_data on an episode of the series.
	clause, cargs := visibleClause("i", visible, restricted)
	extra := ""
	if clause != "" {
		extra = " AND " + clause
	}
	rows, err := s.db().Query("SELECT "+prefixCols("i", itemCols)+` FROM items i
		LEFT JOIN user_data ud ON ud.item_id = i.id AND ud.user_id = ?
		WHERE i.type = 'episode' AND i.series_id IS NOT NULL
		AND COALESCE(ud.played, 0) = 0`+extra+`
		AND EXISTS (SELECT 1 FROM user_data a JOIN items ae ON ae.id = a.item_id
			WHERE a.user_id = ? AND ae.series_id = i.series_id
			AND (a.played = 1 OR a.position_ticks > 0))
		ORDER BY i.series_id,
			CASE WHEN i.season_number = 0 THEN 1 ELSE 0 END,
			i.season_number, i.episode_number, i.id`, append([]any{userID}, append(cargs, userID)...)...)
	if err != nil {
		return nil, err
	}
	var candidates []*Item
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		candidates = append(candidates, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// First candidate per series wins; then order series by last activity.
	first := map[int64]*Item{}
	var seriesOrder []int64
	for _, it := range candidates {
		if _, ok := first[it.SeriesID]; !ok {
			first[it.SeriesID] = it
			seriesOrder = append(seriesOrder, it.SeriesID)
		}
	}
	activity := map[int64]int64{}
	arows, err := s.db().Query(`SELECT ae.series_id, MAX(a.updated_at) FROM user_data a
		JOIN items ae ON ae.id = a.item_id
		WHERE a.user_id = ? AND ae.series_id IS NOT NULL GROUP BY ae.series_id`, userID)
	if err == nil {
		for arows.Next() {
			var sid, ts int64
			if arows.Scan(&sid, &ts) == nil {
				activity[sid] = ts
			}
		}
		arows.Close()
	}
	sort.SliceStable(seriesOrder, func(i, j int) bool {
		return activity[seriesOrder[i]] > activity[seriesOrder[j]]
	})
	var items []*Item
	for _, sid := range seriesOrder {
		items = append(items, first[sid])
		if len(items) >= limit {
			break
		}
	}
	return s.summarize(items, userID, nil), nil
}

// ItemCounts returns real per-type counts across all libraries.
func (s *Service) ItemCounts() (map[string]int, error) {
	return s.ItemCountsVisible(nil, false)
}

// ItemCountsVisible counts only visible libraries when restricted.
func (s *Service) ItemCountsVisible(visible []int64, restricted bool) (map[string]int, error) {
	clause, cargs := visibleClause("items", visible, restricted)
	q := `SELECT type, COUNT(*) FROM items`
	if clause != "" {
		q += " WHERE " + clause
	}
	q += " GROUP BY type"
	rows, err := s.db().Query(q, cargs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{"movie": 0, "series": 0, "season": 0, "episode": 0}
	total := 0
	for rows.Next() {
		var typ string
		var n int
		if err := rows.Scan(&typ, &n); err != nil {
			return nil, err
		}
		out[typ] = n
		total += n
	}
	out["total"] = total
	return out, rows.Err()
}

// SimilarItems returns same-type items sharing genres with the given item
// (most shared genres first, then rating). Without genre data it falls
// back to same-library items ordered by rating/year proximity.
func (s *Service) SimilarItems(itemID, userID int64, limit int) ([]ItemSummary, error) {
	return s.SimilarItemsVisible(itemID, userID, limit, nil, false)
}

// SimilarItemsVisible is SimilarItems restricted to visible libraries.
func (s *Service) SimilarItemsVisible(itemID, userID int64, limit int, visible []int64, restricted bool) ([]ItemSummary, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 500 {
		limit = 500
	}
	detail, err := s.GetItem(itemID, userID)
	if err != nil {
		return nil, err
	}
	var genres []string
	for _, t := range detail.Tags {
		if t.Kind == "genre" {
			genres = append(genres, t.Name)
		}
	}
	var rows interface {
		Next() bool
		Scan(...any) error
		Close() error
		Err() error
	}
	if len(genres) > 0 {
		ph := make([]string, len(genres))
		args := []any{}
		for i, g := range genres {
			ph[i] = "?"
			args = append(args, g)
		}
		// Shared-genre count as a correlated subquery for ordering.
		clause, cargs := visibleClause("i", visible, restricted)
		extra := ""
		if clause != "" {
			extra = " AND " + clause
		}
		q := "SELECT " + prefixCols("i", itemCols) + ` FROM items i
			WHERE i.type = ? AND i.id <> ?` + extra + `
			AND EXISTS (SELECT 1 FROM item_tags it JOIN tags t ON t.id = it.tag_id
				WHERE it.item_id = i.id AND t.kind = 'genre' AND t.name IN (` + strings.Join(ph, ",") + `))
			ORDER BY (SELECT COUNT(*) FROM item_tags it2 JOIN tags t2 ON t2.id = it2.tag_id
				WHERE it2.item_id = i.id AND t2.kind = 'genre' AND t2.name IN (` + strings.Join(ph, ",") + `)) DESC,
				i.rating DESC, i.sort_name ASC LIMIT ?`
		args = append(append([]any{detail.Type, itemID}, cargs...), args...)
		for _, g := range genres {
			args = append(args, g)
		}
		args = append(args, limit)
		r, err := s.db().Query(q, args...)
		if err != nil {
			return nil, err
		}
		rows = r
	} else {
		r, err := s.db().Query("SELECT "+prefixCols("i", itemCols)+` FROM items i
			WHERE i.type = ? AND i.id <> ? AND i.library_id = ?
			ORDER BY i.rating DESC, ABS(i.year - ?) ASC, i.sort_name ASC LIMIT ?`,
			detail.Type, itemID, detail.LibraryID, detail.Year, limit)
		if err != nil {
			return nil, err
		}
		rows = r
	}
	defer rows.Close()
	var items []*Item
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return s.summarize(items, userID, nil), nil
}

// SearchHints returns matching items and people for a query.
func (s *Service) SearchHints(query string, limit int) ([]ItemSummary, []Person, error) {
	return s.SearchHintsVisible(query, limit, nil, false)
}

// SearchHintsVisible is SearchHints restricted to visible libraries.
func (s *Service) SearchHintsVisible(query string, limit int, visible []int64, restricted bool) ([]ItemSummary, []Person, error) {
	items, _, err := s.ListItems(ListQuery{Search: query, Limit: limit, VisibleLibraryIDs: visible, RestrictLibraries: restricted})
	if err != nil {
		return nil, nil, err
	}
	people, _, perr := s.PeopleListVisible(0, query, limit, 0, visible, restricted)
	if perr != nil {
		return items, nil, nil
	}
	return items, people, nil
}

// Facets returns distinct genres/studios/years, optionally per library.
func (s *Service) Facets(libraryID int64) (genres, studios []string, years []int, err error) {
	return s.FacetsVisible(libraryID, nil, false)
}

// FacetsVisible is Facets restricted to visible libraries.
func (s *Service) FacetsVisible(libraryID int64, visible []int64, restricted bool) (genres, studios []string, years []int, err error) {
	q := `SELECT DISTINCT t.name FROM tags t JOIN item_tags it ON it.tag_id = t.id JOIN items i ON i.id = it.item_id WHERE t.kind = ?`
	args := []any{}
	if libraryID > 0 {
		q += " AND i.library_id = ?"
		args = append(args, libraryID)
	}
	if clause, cargs := visibleClause("i", visible, restricted); clause != "" {
		q += " AND " + clause
		args = append(args, cargs...)
	}
	q += " ORDER BY t.name"
	for _, kind := range []string{"genre", "studio"} {
		rows, e := s.db().Query(q, append([]any{kind}, args...)...)
		if e != nil {
			return nil, nil, nil, e
		}
		var names []string
		for rows.Next() {
			var n string
			if rows.Scan(&n) == nil {
				names = append(names, n)
			}
		}
		rows.Close()
		if kind == "genre" {
			genres = names
		} else {
			studios = names
		}
	}
	yq := `SELECT DISTINCT year FROM items WHERE year > 0 AND type IN ('movie','series')`
	yargs := []any{}
	if libraryID > 0 {
		yq += " AND library_id = ?"
		yargs = append(yargs, libraryID)
	}
	if clause, cargs := visibleClause("items", visible, restricted); clause != "" {
		yq += " AND " + clause
		yargs = append(yargs, cargs...)
	}
	yq += " ORDER BY year DESC"
	rows, e := s.db().Query(yq, yargs...)
	if e != nil {
		return genres, studios, nil, e
	}
	defer rows.Close()
	for rows.Next() {
		var y int
		if rows.Scan(&y) == nil {
			years = append(years, y)
		}
	}
	return genres, studios, years, nil
}

// --- user data ---

func (s *Service) getUserData(userID, itemID int64) *UserData {
	var played, fav int
	var pos int64
	var updated int64
	err := s.db().QueryRow(`SELECT played, favorite, position_ticks, updated_at FROM user_data WHERE user_id = ? AND item_id = ?`, userID, itemID).
		Scan(&played, &fav, &pos, &updated)
	if err != nil {
		return &UserData{}
	}
	return &UserData{Played: played == 1, Favorite: fav == 1, PositionTicks: pos, UpdatedAt: updated}
}

// SetUserData upserts per-user state for an item.
func (s *Service) SetUserData(userID, itemID int64, played, favorite *bool, positionTicks *int64) (*UserData, error) {
	cur := s.getUserData(userID, itemID)
	if played != nil {
		cur.Played = *played
	}
	if favorite != nil {
		cur.Favorite = *favorite
	}
	if positionTicks != nil {
		cur.PositionTicks = *positionTicks
	}
	b2i := func(b bool) int {
		if b {
			return 1
		}
		return 0
	}
	_, err := s.db().Exec(`INSERT INTO user_data(user_id, item_id, played, favorite, position_ticks, updated_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(user_id, item_id) DO UPDATE SET played = excluded.played, favorite = excluded.favorite,
		position_ticks = excluded.position_ticks, updated_at = excluded.updated_at`,
		userID, itemID, b2i(cur.Played), b2i(cur.Favorite), cur.PositionTicks, time.Now().Unix())
	return cur, err
}

// LatestScan returns the most recent scan of a library.
func (s *Service) LatestScan(libraryID int64) (*Scan, error) {
	var sc Scan
	err := s.db().QueryRow(`SELECT id, library_id, started_at, finished_at, status, added, updated, removed, message
		FROM scans WHERE library_id = ? ORDER BY id DESC LIMIT 1`, libraryID).
		Scan(&sc.ID, &sc.LibraryID, &sc.StartedAt, &sc.FinishedAt, &sc.Status, &sc.Added, &sc.Updated, &sc.Removed, &sc.Message)
	if err != nil {
		return nil, err
	}
	return &sc, nil
}

// GetSummary returns the enriched summary for one item.
func (s *Service) GetSummary(id, userID int64) (*ItemSummary, error) {
	it, err := scanItem(s.db().QueryRow("SELECT "+itemCols+" FROM items WHERE id = ?", id))
	if err != nil {
		return nil, err
	}
	out := s.summarize([]*Item{it}, userID, nil)
	return &out[0], nil
}
