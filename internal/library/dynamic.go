package library

import (
	"encoding/json"
	"time"
)

// DynamicRules describes a rule-based virtual library.
type DynamicRules struct {
	Type         string       `json:"type,omitempty"` // movie | series | "" (both)
	Genres       []string     `json:"genres,omitempty"`
	YearMin      int          `json:"year_min,omitempty"`
	YearMax      int          `json:"year_max,omitempty"`
	RatingMin    float64      `json:"rating_min,omitempty"`
	RatingSource string       `json:"rating_source,omitempty"` // tmdb | douban | mdblist
	Sort         string       `json:"sort,omitempty"`
	Chart        *ChartConfig `json:"chart,omitempty"` // batch10 chart source; listing switches to rank order
}

// ParseDynamicRules decodes a library's dynamic_rules JSON ("" = not dynamic).
func ParseDynamicRules(raw string) (DynamicRules, bool) {
	if raw == "" {
		return DynamicRules{}, false
	}
	var r DynamicRules
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		return DynamicRules{}, false
	}
	return r, true
}

// ToQuery converts rules into a ListQuery spanning all libraries.
func (r DynamicRules) ToQuery(userID int64, limit, offset int) ListQuery {
	return ListQuery{
		Type:         r.Type,
		YearMin:      r.YearMin,
		YearMax:      r.YearMax,
		RatingMin:    r.RatingMin,
		RatingSource: r.RatingSource,
		GenresAny:    r.Genres,
		Sort:         r.Sort,
		Limit:        limit,
		Offset:       offset,
		UserID:       userID,
		Merge:        true,
	}
}

// DynamicCount counts items matching the rules.
func (s *Service) DynamicCount(r DynamicRules) (int, error) {
	return s.DynamicCountVisible(r, nil, false)
}

// DynamicCountVisible counts only items in visible libraries.
func (s *Service) DynamicCountVisible(r DynamicRules, visible []int64, restricted bool) (int, error) {
	if r.Chart != nil {
		_, total, err := s.ChartItemsPage(*r.Chart, 1, 0, 0, visible, restricted)
		return total, err
	}
	q := r.ToQuery(0, 1, 0)
	q.VisibleLibraryIDs, q.RestrictLibraries = visible, restricted
	_, total, err := s.ListItems(q)
	return total, err
}

// SetRatings stores external ratings for an item (0 = leave unchanged per field via pointers).
func (s *Service) SetRatings(itemID int64, douban *float64, mdblist *float64, doubanID *string) error {
	defer s.db().Exec(`UPDATE items SET ratings_updated_at = ? WHERE id = ?`, time.Now().Unix(), itemID)
	if douban != nil {
		if _, err := s.db().Exec(`UPDATE items SET douban_rating = ? WHERE id = ?`, *douban, itemID); err != nil {
			return err
		}
	}
	if mdblist != nil {
		if _, err := s.db().Exec(`UPDATE items SET mdblist_rating = ? WHERE id = ?`, *mdblist, itemID); err != nil {
			return err
		}
	}
	if doubanID != nil {
		if _, err := s.db().Exec(`UPDATE items SET douban_id = ? WHERE id = ?`, *doubanID, itemID); err != nil {
			return err
		}
	}
	return nil
}

// ItemsNeedingRatings returns top-level items with a TMDB or IMDB id.
func (s *Service) ItemsNeedingRatings(libraryID int64) ([]Item, error) {
	rows, err := s.db().Query(`SELECT `+itemCols+` FROM items WHERE type IN ('movie','series') AND (tmdb_id <> '' OR imdb_id <> '') AND (? = 0 OR library_id = ?) ORDER BY id`, libraryID, libraryID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Item{}
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *it)
	}
	return out, rows.Err()
}
