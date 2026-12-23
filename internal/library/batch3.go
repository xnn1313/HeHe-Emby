package library

import (
	"time"

	"hehe-emby/internal/settings"
)

// Batch-3 (scrape status/settings) library queries: probe queue
// counts, the unmatched list, STRM probe targets and probe-failure
// records. Pending-identification data (candidate/confidence/backoff)
// is shared, never swallowed: UnmatchedItems is the superset list.

// ProbeCounts summarizes probe/marker queue state for status.
type ProbeCounts struct {
	LocalPending int `json:"probe_pending"`
	StrmPending  int `json:"strm_pending"`
	ProbeFailed  int `json:"probe_failed"`
	MarkersItems int `json:"markers_items"` // items carrying intro/credits markers
	Unmatched    int `json:"unmatched"`
}

// ProbeCountsFor counts files awaiting probe (local vs STRM), recorded
// probe failures, items with markers and unmatched top-level items.
// libraryID 0 = all libraries (probe failures are global records;
// scoped by joining items when libraryID > 0).
func (s *Service) ProbeCountsFor(libraryID int64) (ProbeCounts, error) {
	var c ProbeCounts
	err := s.db().QueryRow(`SELECT
		COALESCE(SUM(CASE WHEN f.is_strm = 0 THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN f.is_strm = 1 THEN 1 ELSE 0 END), 0)
		FROM item_files f JOIN items i ON i.id = f.item_id
		WHERE f.mediainfo_json = '' AND (? = 0 OR i.library_id = ?)`,
		libraryID, libraryID).Scan(&c.LocalPending, &c.StrmPending)
	if err != nil {
		return c, err
	}
	if libraryID > 0 {
		err = s.db().QueryRow(`SELECT COUNT(*) FROM probe_failures pf
			JOIN items i ON i.id = pf.item_id WHERE i.library_id = ?`, libraryID).Scan(&c.ProbeFailed)
	} else {
		err = s.db().QueryRow(`SELECT COUNT(*) FROM probe_failures`).Scan(&c.ProbeFailed)
	}
	if err != nil {
		return c, err
	}
	err = s.db().QueryRow(`SELECT COUNT(DISTINCT m.item_id) FROM item_markers m
		JOIN items i ON i.id = m.item_id WHERE (? = 0 OR i.library_id = ?)`,
		libraryID, libraryID).Scan(&c.MarkersItems)
	if err != nil {
		return c, err
	}
	err = s.db().QueryRow(`SELECT COUNT(*) FROM items
		WHERE scraped_at = 0 AND type IN ('movie','series') AND (? = 0 OR library_id = ?)`,
		libraryID, libraryID).Scan(&c.Unmatched)
	return c, err
}

// UnmatchedItems lists every unmatched top-level item (with or
// without a low-confidence candidate), candidate-bearing first by
// score, then most-attempted. Retry/cancel reuse the
// pending-identification actions.
func (s *Service) UnmatchedItems(libraryID int64, limit, offset int) ([]PendingIdentificationItem, int, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	if offset < 0 {
		offset = 0
	}
	where := `scraped_at = 0 AND type IN ('movie','series') AND (? = 0 OR library_id = ?)`
	var total int
	if err := s.db().QueryRow(`SELECT COUNT(*) FROM items WHERE `+where, libraryID, libraryID).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.db().Query(`SELECT `+itemCols+` FROM items WHERE `+where+`
		ORDER BY (scrape_candidate_tmdb_id <> '') DESC, scrape_candidate_score DESC,
		scrape_attempts DESC, updated_at DESC, id LIMIT ? OFFSET ?`,
		libraryID, libraryID, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []PendingIdentificationItem{}
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, PendingIdentificationItem{Item: *it})
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	libRows, err := s.db().Query(`SELECT id, name FROM libraries`)
	if err != nil {
		return nil, 0, err
	}
	defer libRows.Close()
	names := map[int64]string{}
	for libRows.Next() {
		var id int64
		var name string
		if err := libRows.Scan(&id, &name); err != nil {
			return nil, 0, err
		}
		names[id] = name
	}
	if err := libRows.Err(); err != nil {
		return nil, 0, err
	}
	for i := range out {
		out[i].LibraryName = names[out[i].LibraryID]
	}
	return out, total, nil
}

// StrmFilesNeedingProbe lists .strm files of a library without
// mediainfo whose target is an http(s) URL (local-path targets are
// probed as local files by path when possible — here only URLs,
// since a local target's own file row/sidecar covers it).
func (s *Service) StrmFilesNeedingProbe(libraryID int64) ([]ItemFile, error) {
	rows, err := s.db().Query(`SELECT f.id, f.item_id, f.path, f.size, f.mtime, f.is_strm, f.strm_target, f.mediainfo_json, f.bitrate
		FROM item_files f JOIN items i ON i.id = f.item_id
		WHERE i.library_id = ? AND f.mediainfo_json = '' AND f.is_strm = 1
		AND (f.strm_target LIKE 'http://%' OR f.strm_target LIKE 'https://%') ORDER BY f.id`, libraryID)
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

// ProbeFailure is one recorded ffprobe failure.
type ProbeFailure struct {
	ID       int64  `json:"id"`
	FileID   int64  `json:"file_id"`
	ItemID   int64  `json:"item_id"`
	ItemName string `json:"item_name,omitempty"`
	Path     string `json:"path"`
	IsStrm   bool   `json:"is_strm"`
	Error    string `json:"error"`
	Attempts int    `json:"attempts"`
	LastAt   int64  `json:"last_at"`
}

// RecordProbeFailure upserts a failure record for a file.
func (s *Service) RecordProbeFailure(f ItemFile, errMsg string) {
	if len(errMsg) > 500 {
		errMsg = errMsg[:500]
	}
	isStrm := 0
	if f.IsStrm {
		isStrm = 1
	}
	s.db().Exec(`INSERT INTO probe_failures(file_id, item_id, path, is_strm, error, attempts, last_at)
		VALUES (?, ?, ?, ?, ?, 1, ?)
		ON CONFLICT(file_id) DO UPDATE SET item_id = excluded.item_id, path = excluded.path,
		is_strm = excluded.is_strm, error = excluded.error,
		attempts = probe_failures.attempts + 1, last_at = excluded.last_at`,
		f.ID, f.ItemID, f.Path, isStrm, errMsg, time.Now().Unix())
}

// ClearProbeFailure removes a file's failure record (after a
// successful probe or an explicit clear).
func (s *Service) ClearProbeFailure(fileID int64) error {
	_, err := s.db().Exec(`DELETE FROM probe_failures WHERE file_id = ?`, fileID)
	return err
}

// ClearAllProbeFailures empties the failure list; returns rows removed.
func (s *Service) ClearAllProbeFailures() (int64, error) {
	res, err := s.db().Exec(`DELETE FROM probe_failures`)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// ListProbeFailures returns failure records, newest first.
func (s *Service) ListProbeFailures(limit, offset int) ([]ProbeFailure, int, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	if offset < 0 {
		offset = 0
	}
	var total int
	if err := s.db().QueryRow(`SELECT COUNT(*) FROM probe_failures`).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.db().Query(`SELECT pf.id, pf.file_id, pf.item_id, COALESCE(i.name, ''), pf.path,
		pf.is_strm, pf.error, pf.attempts, pf.last_at
		FROM probe_failures pf LEFT JOIN items i ON i.id = pf.item_id
		ORDER BY pf.last_at DESC, pf.id DESC LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []ProbeFailure{}
	for rows.Next() {
		var pf ProbeFailure
		var isStrm int
		if err := rows.Scan(&pf.ID, &pf.FileID, &pf.ItemID, &pf.ItemName, &pf.Path,
			&isStrm, &pf.Error, &pf.Attempts, &pf.LastAt); err != nil {
			return nil, 0, err
		}
		pf.IsStrm = isStrm == 1
		out = append(out, pf)
	}
	return out, total, rows.Err()
}

// PruneProbeFailures deletes failure records older than the
// probeHistoryDays setting.
func (s *Service) PruneProbeFailures() {
	days := settings.Int(s.store, "probeHistoryDays")
	if days <= 0 {
		days = 30
	}
	cutoff := time.Now().AddDate(0, 0, -days).Unix()
	s.db().Exec(`DELETE FROM probe_failures WHERE last_at < ?`, cutoff)
}

// CommunityRating resolves the item's headline rating from the
// communityRatingSource setting, falling back to the TMDB rating
// when the chosen source has no score.
func (s *Service) CommunityRating(it Item) float64 {
	switch settings.Str(s.store, "communityRatingSource") {
	case "mdblist":
		if it.MDBListRating > 0 {
			return it.MDBListRating
		}
	case "douban":
		if it.DoubanRating > 0 {
			return it.DoubanRating
		}
	}
	return it.Rating
}

// RatingsUpdatedAt returns when an item's external ratings were last
// refreshed (0 = never).
func (s *Service) RatingsUpdatedAt(itemID int64) int64 {
	var v int64
	s.db().QueryRow(`SELECT ratings_updated_at FROM items WHERE id = ?`, itemID).Scan(&v)
	return v
}
