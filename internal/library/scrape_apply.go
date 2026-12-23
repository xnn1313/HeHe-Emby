package library

import (
	"fmt"
	"strings"
	"time"
)

// ScrapedPerson is one cast/crew entry from a metadata source.
type ScrapedPerson struct {
	Name      string
	TmdbID    string
	Role      string // Actor | Director | Writer
	Character string
	ImagePath string // local downloaded profile image, may be empty
}

// ScrapeData is metadata fetched from an online source (TMDB) for one item.
type ScrapeData struct {
	Name         string
	OriginalName string
	Overview     string
	PremiereDate string
	TmdbID       string
	ImdbID       string
	Year         int
	Rating       float64
	Genres       []string
	Studios      []string
	People       []ScrapedPerson
	Images       map[string]string // image type -> local file path
	Force        bool              // replace existing images/tags/people
}

// ApplyScrape writes fetched metadata into an item.
func (s *Service) ApplyScrape(itemID int64, d ScrapeData) error {
	if s.IsLocked(itemID) {
		return fmt.Errorf("item %d is locked", itemID)
	}
	now := time.Now().Unix()
	sets := []string{"scraped_at = ?", "updated_at = ?"}
	args := []any{now, now}
	add := func(col string, val any, ok bool) {
		if ok {
			sets = append(sets, col+" = ?")
			args = append(args, val)
		}
	}
	add("name", d.Name, d.Name != "")
	add("original_name", d.OriginalName, d.OriginalName != "")
	add("overview", d.Overview, d.Overview != "")
	add("premiere_date", d.PremiereDate, d.PremiereDate != "")
	add("tmdb_id", d.TmdbID, d.TmdbID != "")
	add("imdb_id", d.ImdbID, d.ImdbID != "")
	add("year", d.Year, d.Year > 0)
	add("rating", d.Rating, d.Rating > 0)
	args = append(args, itemID)
	if _, err := s.db().Exec(`UPDATE items SET `+strings.Join(sets, ", ")+` WHERE id = ?`, args...); err != nil {
		return err
	}

	if len(d.Genres) > 0 || len(d.Studios) > 0 {
		s.db().Exec(`DELETE FROM item_tags WHERE item_id = ? AND tag_id IN (SELECT id FROM tags WHERE kind IN ('genre','studio'))`, itemID)
		for _, g := range d.Genres {
			s.linkTag(itemID, "genre", g)
		}
		for _, st := range d.Studios {
			s.linkTag(itemID, "studio", st)
		}
	}

	if len(d.People) > 0 {
		s.db().Exec(`DELETE FROM item_people WHERE item_id = ?`, itemID)
		for i, p := range d.People {
			pid, err := s.UpsertPerson(p.Name, p.TmdbID)
			if err != nil {
				continue
			}
			if p.ImagePath != "" {
				s.db().Exec(`UPDATE people SET image_path = ? WHERE id = ? AND (image_path = '' OR ?)`, p.ImagePath, pid, boolInt(d.Force))
			}
			s.db().Exec(`INSERT INTO item_people(item_id, person_id, role, character_name, sort_order) VALUES (?, ?, ?, ?, ?)
				ON CONFLICT DO NOTHING`, itemID, pid, p.Role, p.Character, i)
		}
	}

	for typ, path := range d.Images {
		if path == "" {
			continue
		}
		var existing int
		s.db().QueryRow(`SELECT COUNT(*) FROM item_images WHERE item_id = ? AND type = ?`, itemID, typ).Scan(&existing)
		if existing > 0 && !d.Force {
			continue
		}
		if d.Force {
			s.db().Exec(`DELETE FROM item_images WHERE item_id = ? AND type = ?`, itemID, typ)
		}
		s.db().Exec(`INSERT INTO item_images(item_id, type, path) VALUES (?, ?, ?) ON CONFLICT(item_id, type, path) DO NOTHING`, itemID, typ, path)
	}
	return nil
}

func (s *Service) linkTag(itemID int64, kind, name string) {
	s.db().Exec(`INSERT INTO tags(kind, name) VALUES (?, ?) ON CONFLICT(kind, name) DO NOTHING`, kind, name)
	var tagID int64
	if err := s.db().QueryRow(`SELECT id FROM tags WHERE kind = ? AND name = ?`, kind, name).Scan(&tagID); err != nil {
		return
	}
	s.db().Exec(`INSERT INTO item_tags(item_id, tag_id) VALUES (?, ?) ON CONFLICT(item_id, tag_id) DO NOTHING`, itemID, tagID)
}

// UpsertPerson returns the person id, matching by TMDB id first, then name.
func (s *Service) UpsertPerson(name, tmdbID string) (int64, error) {
	if tmdbID != "" {
		var id int64
		if err := s.db().QueryRow(`SELECT id FROM people WHERE tmdb_id = ?`, tmdbID).Scan(&id); err == nil {
			return id, nil
		}
	}
	s.db().Exec(`INSERT INTO people(name, tmdb_id) VALUES (?, ?) ON CONFLICT(name) DO NOTHING`, name, tmdbID)
	var id int64
	if err := s.db().QueryRow(`SELECT id FROM people WHERE name = ?`, name).Scan(&id); err != nil {
		return 0, err
	}
	if tmdbID != "" {
		s.db().Exec(`UPDATE people SET tmdb_id = ? WHERE id = ? AND tmdb_id = ''`, tmdbID, id)
	}
	return id, nil
}

// PersonImagePath returns the local profile image path for a person.
func (s *Service) PersonImagePath(personID int64) (string, error) {
	var p string
	err := s.db().QueryRow(`SELECT image_path FROM people WHERE id = ?`, personID).Scan(&p)
	if err != nil || p == "" {
		return "", err
	}
	return p, nil
}

// UpdateEpisodeMeta updates an episode's title/overview/air date from scrape data.
func (s *Service) UpdateEpisodeMeta(itemID int64, name, overview, premiereDate string) {
	now := time.Now().Unix()
	sets := []string{"scraped_at = ?", "updated_at = ?"}
	args := []any{now, now}
	if name != "" {
		sets = append(sets, "name = ?")
		args = append(args, name)
	}
	if overview != "" {
		sets = append(sets, "overview = ?")
		args = append(args, overview)
	}
	if premiereDate != "" {
		sets = append(sets, "premiere_date = ?")
		args = append(args, premiereDate)
	}
	args = append(args, itemID)
	s.db().Exec(`UPDATE items SET `+strings.Join(sets, ", ")+` WHERE id = ?`, args...)
}

// ItemsNeedingScrape lists top-level items of a library that have not been
// scraped yet (or all of them when force is set).
func (s *Service) ItemsNeedingScrape(libraryID int64, force bool) ([]Item, error) {
	q := `SELECT ` + itemCols + ` FROM items WHERE library_id = ? AND type IN ('movie','series')`
	if !force {
		q += ` AND scraped_at = 0`
	}
	q += ` ORDER BY id`
	rows, err := s.db().Query(q, libraryID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Item
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *it)
	}
	return out, rows.Err()
}

// FilesNeedingProbe lists files of a library without mediainfo.
func (s *Service) FilesNeedingProbe(libraryID int64) ([]ItemFile, error) {
	rows, err := s.db().Query(`SELECT f.id, f.item_id, f.path, f.size, f.mtime, f.is_strm, f.strm_target, f.mediainfo_json, f.bitrate
		FROM item_files f JOIN items i ON i.id = f.item_id
		WHERE i.library_id = ? AND f.mediainfo_json = '' AND f.is_strm = 0 ORDER BY f.id`, libraryID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ItemFile
	for rows.Next() {
		var f ItemFile
		var isStrm int
		if err := rows.Scan(&f.ID, &f.ItemID, &f.Path, &f.Size, &f.Mtime, &isStrm, &f.StrmTarget, &f.MediainfoJSON, &f.Bitrate); err != nil {
			return nil, err
		}
		f.IsStrm = isStrm == 1
		out = append(out, f)
	}
	return out, rows.Err()
}

// SetFileMediainfo stores probed media info for a file.
func (s *Service) SetFileMediainfo(fileID int64, mediainfoJSON string, bitrate int64) error {
	_, err := s.db().Exec(`UPDATE item_files SET mediainfo_json = ?, bitrate = ? WHERE id = ?`, mediainfoJSON, bitrate, fileID)
	return err
}
