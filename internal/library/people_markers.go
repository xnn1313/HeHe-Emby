package library

import (
	"encoding/json"
	"fmt"
)

// --- people admin: list / merge / hide ---

// ListPeople returns all people with hidden flags.
func (s *Service) ListPeople() ([]Person, error) {
	rows, err := s.db().Query(`SELECT id, name, tmdb_id, image_path, hidden FROM people ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Person{}
	for rows.Next() {
		var p Person
		var hidden int
		if err := rows.Scan(&p.ID, &p.Name, &p.TmdbID, &p.ImagePath, &hidden); err != nil {
			return nil, err
		}
		p.HasImage = p.ImagePath != ""
		p.Hidden = hidden == 1
		out = append(out, p)
	}
	return out, rows.Err()
}

// PersonItems returns items linked to a person.
func (s *Service) PersonItems(personID int64) ([]Item, error) {
	rows, err := s.db().Query(`SELECT i.id FROM items i JOIN item_people ip ON ip.item_id = i.id
		WHERE ip.person_id = ? ORDER BY i.year DESC, i.sort_name LIMIT 200`, personID)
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
	out := []Item{}
	for _, id := range ids {
		it, err := s.GetItem(id, 0)
		if err == nil {
			out = append(out, it.Item)
		}
	}
	return out, nil
}

// GetPerson returns one person by id.
func (s *Service) GetPerson(id int64) (*Person, error) {
	var p Person
	var hidden int
	err := s.db().QueryRow(`SELECT id, name, tmdb_id, image_path, hidden FROM people WHERE id = ?`, id).
		Scan(&p.ID, &p.Name, &p.TmdbID, &p.ImagePath, &hidden)
	if err != nil {
		return nil, err
	}
	p.Hidden = hidden == 1
	p.HasImage = p.ImagePath != ""
	return &p, nil
}

// MergePeople merges person fromID into toID: item links move over
// (duplicates dropped), missing tmdb/image on the target are filled from
// the source, then the source row is deleted.
func (s *Service) MergePeople(fromID, toID int64) error {
	if fromID == toID {
		return fmt.Errorf("cannot merge a person into themselves")
	}
	var fromTmdb, fromImg, toTmdb, toImg string
	if err := s.db().QueryRow(`SELECT tmdb_id, image_path FROM people WHERE id = ?`, fromID).Scan(&fromTmdb, &fromImg); err != nil {
		return fmt.Errorf("source person not found")
	}
	if err := s.db().QueryRow(`SELECT tmdb_id, image_path FROM people WHERE id = ?`, toID).Scan(&toTmdb, &toImg); err != nil {
		return fmt.Errorf("target person not found")
	}
	if _, err := s.db().Exec(`INSERT INTO item_people(item_id, person_id, role, character_name, sort_order)
		SELECT item_id, ?, role, character_name, sort_order FROM item_people WHERE person_id = ?
		ON CONFLICT DO NOTHING`, toID, fromID); err != nil {
		return err
	}
	if _, err := s.db().Exec(`DELETE FROM item_people WHERE person_id = ?`, fromID); err != nil {
		return err
	}
	if toTmdb == "" && fromTmdb != "" {
		s.db().Exec(`UPDATE people SET tmdb_id = ? WHERE id = ?`, fromTmdb, toID)
	}
	if toImg == "" && fromImg != "" {
		s.db().Exec(`UPDATE people SET image_path = ? WHERE id = ?`, fromImg, toID)
	}
	_, err := s.db().Exec(`DELETE FROM people WHERE id = ?`, fromID)
	return err
}

// SetPersonHidden hides or unhides a person (hidden people are omitted from
// item details).
func (s *Service) SetPersonHidden(personID int64, hidden bool) error {
	_, err := s.db().Exec(`UPDATE people SET hidden = ? WHERE id = ?`, boolInt(hidden), personID)
	return err
}

// --- markers (intro/credits) ---

// Marker is a skippable segment of an item.
type Marker struct {
	Type       string `json:"type"` // intro | credits
	StartTicks int64  `json:"start_ticks"`
	EndTicks   int64  `json:"end_ticks"`
}

// SetMarker upserts one marker for an item.
func (s *Service) SetMarker(itemID int64, m Marker) error {
	if m.Type != "intro" && m.Type != "credits" {
		return fmt.Errorf("marker type must be intro or credits")
	}
	_, err := s.db().Exec(`INSERT INTO item_markers(item_id, type, start_ticks, end_ticks) VALUES (?, ?, ?, ?)
		ON CONFLICT(item_id, type) DO UPDATE SET start_ticks = excluded.start_ticks, end_ticks = excluded.end_ticks`,
		itemID, m.Type, m.StartTicks, m.EndTicks)
	return err
}

// GetMarkers returns an item's markers.
func (s *Service) GetMarkers(itemID int64) ([]Marker, error) {
	rows, err := s.db().Query(`SELECT type, start_ticks, end_ticks FROM item_markers WHERE item_id = ? ORDER BY start_ticks`, itemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Marker{}
	for rows.Next() {
		var m Marker
		if err := rows.Scan(&m.Type, &m.StartTicks, &m.EndTicks); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// DeleteMarker removes one marker.
func (s *Service) DeleteMarker(itemID int64, typ string) error {
	_, err := s.db().Exec(`DELETE FROM item_markers WHERE item_id = ? AND type = ?`, itemID, typ)
	return err
}

// --- chapters from ffprobe mediainfo ---

// Chapter is one chapter entry.
type Chapter struct {
	Name       string `json:"name"`
	StartTicks int64  `json:"start_ticks"`
	EndTicks   int64  `json:"end_ticks"`
}

// Chapters extracts chapter info from stored ffprobe JSON.
func Chapters(f ItemFile) []Chapter {
	if f.MediainfoJSON == "" {
		return nil
	}
	var v struct {
		Chapters []struct {
			StartTime string `json:"start_time"`
			EndTime   string `json:"end_time"`
			Tags      struct {
				Title string `json:"title"`
			} `json:"tags"`
		} `json:"chapters"`
	}
	if err := json.Unmarshal([]byte(f.MediainfoJSON), &v); err != nil {
		return nil
	}
	out := []Chapter{}
	for _, c := range v.Chapters {
		out = append(out, Chapter{
			Name:       c.Tags.Title,
			StartTicks: int64(asFloat(c.StartTime) * 1e7),
			EndTicks:   int64(asFloat(c.EndTime) * 1e7),
		})
	}
	return out
}
