package library

import (
	"database/sql"
	"encoding/json"
	"fmt"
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
			WHERE i.library_id = ? AND i.parent_id = 0 AND im.type IN ('Backdrop','Primary')
			ORDER BY i.added_at DESC LIMIT 1`, id).Scan(&coverID)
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
		&it.DoubanRating, &it.MDBListRating, &it.DoubanID)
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
	douban_rating, mdblist_rating, douban_id`

// ListItems returns filtered items (top-level movies/series by default).
func (s *Service) ListItems(q ListQuery) ([]ItemSummary, int, error) {
	if q.Limit <= 0 || q.Limit > 500 {
		q.Limit = 100
	}
	where := []string{"1=1"}
	args := []any{}
	if q.LibraryID > 0 {
		where = append(where, "i.library_id = ?")
		args = append(args, q.LibraryID)
	}
	if q.Type != "" {
		where = append(where, "i.type = ?")
		args = append(args, q.Type)
	} else {
		where = append(where, "i.type IN ('movie','series')")
	}
	if q.Search != "" {
		where = append(where, "i.name "+s.db().Dialect().LikeOp()+" ?")
		args = append(args, "%"+q.Search+"%")
	}
	if q.Year > 0 {
		where = append(where, "i.year = ?")
		args = append(args, q.Year)
	}
	if q.Genre != "" {
		where = append(where, "EXISTS (SELECT 1 FROM item_tags it JOIN tags t ON t.id = it.tag_id WHERE it.item_id = i.id AND t.kind='genre' AND t.name = ?)")
		args = append(args, q.Genre)
	}
	if q.Studio != "" {
		where = append(where, "EXISTS (SELECT 1 FROM item_tags it JOIN tags t ON t.id = it.tag_id WHERE it.item_id = i.id AND t.kind='studio' AND t.name = ?)")
		args = append(args, q.Studio)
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
		ph := make([]string, len(q.GenresAny))
		for i, g := range q.GenresAny {
			ph[i] = "?"
			args = append(args, g)
		}
		where = append(where, "EXISTS (SELECT 1 FROM item_tags it JOIN tags t ON t.id = it.tag_id WHERE it.item_id = i.id AND t.kind='genre' AND t.name IN ("+strings.Join(ph, ",")+"))")
	}
	order := "i.sort_name ASC"
	switch q.Sort {
	case "year":
		order = "i.year DESC, i.sort_name ASC"
	case "created":
		order = "i.created_at DESC"
	case "rating":
		order = "i.rating DESC, i.sort_name ASC"
	}
	w := strings.Join(where, " AND ")

	// Cross-library merge: fetch a wide window, dedupe by TMDB id in memory,
	// then paginate. (Libraries are small enough for this to be exact.)
	if q.Merge {
		rows, err := s.db().Query("SELECT "+prefixCols("i", itemCols)+" FROM items i WHERE "+w+" ORDER BY "+order+" LIMIT 2000", args...)
		if err != nil {
			return nil, 0, err
		}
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
		merged, alsoIn := mergeByTMDB(items)
		total := len(merged)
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
	out := []ItemSummary{}
	for _, it := range items {
		sum := ItemSummary{Item: *it}
		var imgCount, fileCount int
		s.db().QueryRow(`SELECT COUNT(*) FROM item_images WHERE item_id = ? AND type='Primary'`, it.ID).Scan(&imgCount)
		s.db().QueryRow(`SELECT COUNT(*) FROM item_files WHERE item_id = ?`, it.ID).Scan(&fileCount)
		sum.HasPrimary = imgCount > 0
		sum.Versions = fileCount
		if q.UserID > 0 {
			sum.UserData = s.getUserData(q.UserID, it.ID)
		}
		out = append(out, sum)
	}
	return out, total, nil
}

// summarize enriches items with image/version counts and user data.
func (s *Service) summarize(items []*Item, userID int64, alsoIn map[int64][]int64) []ItemSummary {
	out := []ItemSummary{}
	for _, it := range items {
		sum := ItemSummary{Item: *it}
		var imgCount, fileCount int
		s.db().QueryRow(`SELECT COUNT(*) FROM item_images WHERE item_id = ? AND type='Primary'`, it.ID).Scan(&imgCount)
		s.db().QueryRow(`SELECT COUNT(*) FROM item_files WHERE item_id = ?`, it.ID).Scan(&fileCount)
		sum.HasPrimary = imgCount > 0
		sum.Versions = fileCount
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

// SearchHints returns matching items and people for a query.
func (s *Service) SearchHints(query string, limit int) ([]ItemSummary, []Person, error) {
	items, _, err := s.ListItems(ListQuery{Search: query, Limit: limit})
	if err != nil {
		return nil, nil, err
	}
	rows, err := s.db().Query(`SELECT id, name FROM people WHERE name `+s.db().Dialect().LikeOp()+` ? ORDER BY name LIMIT ?`, "%"+query+"%", limit)
	if err != nil {
		return items, nil, nil
	}
	defer rows.Close()
	people := []Person{}
	for rows.Next() {
		var p Person
		if err := rows.Scan(&p.ID, &p.Name); err == nil {
			people = append(people, p)
		}
	}
	return items, people, nil
}

// Facets returns distinct genres/studios/years, optionally per library.
func (s *Service) Facets(libraryID int64) (genres, studios []string, years []int, err error) {
	q := `SELECT DISTINCT t.name FROM tags t JOIN item_tags it ON it.tag_id = t.id JOIN items i ON i.id = it.item_id WHERE t.kind = ?`
	args := []any{}
	if libraryID > 0 {
		q += " AND i.library_id = ?"
		args = append(args, libraryID)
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
	err := s.db().QueryRow(`SELECT played, favorite, position_ticks FROM user_data WHERE user_id = ? AND item_id = ?`, userID, itemID).
		Scan(&played, &fav, &pos)
	if err != nil {
		return &UserData{}
	}
	return &UserData{Played: played == 1, Favorite: fav == 1, PositionTicks: pos}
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
