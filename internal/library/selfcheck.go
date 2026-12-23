package library

import (
	"os"
	"time"
)

// Admin self-check (batch 5b): a read-only health report over the
// whole catalog (or one library). It only counts and samples; it
// never modifies items, files, or scrape state. Duplicate-subtitle
// and missing-file checks touch the filesystem (sidecar directory
// listing + stat per file), so on a very large library the report
// takes as long as that scan takes; counts are exact, examples are
// capped.

const selfCheckExampleCap = 50

// SelfCheckFileExample identifies one file in a report sample.
type SelfCheckFileExample struct {
	ItemID   int64  `json:"item_id"`
	FileID   int64  `json:"file_id"`
	ItemName string `json:"item_name"`
	Path     string `json:"path"`
}

// SelfCheckDuplicateExample is one hidden duplicate subtitle track.
type SelfCheckDuplicateExample struct {
	SelfCheckFileExample
	HiddenIndex int    `json:"hidden_index"`
	KeptIndex   int    `json:"kept_index"`
	Language    string `json:"language,omitempty"`
	Codec       string `json:"codec"`
	External    bool   `json:"external"`
	Reason      string `json:"reason"`
}

// SelfCheckOrphanExample is one orphaned item.
type SelfCheckOrphanExample struct {
	ItemID int64  `json:"item_id"`
	Name   string `json:"name"`
	Type   string `json:"type"`
	// Issue: missing_file | no_files | parent_missing |
	// series_missing | library_missing.
	Issue  string `json:"issue"`
	Detail string `json:"detail,omitempty"`
}

// SelfCheckReport is the full read-only report. LibraryID 0 = all
// libraries.
type SelfCheckReport struct {
	GeneratedAt int64 `json:"generated_at"`
	LibraryID   int64 `json:"library_id"`
	Totals      struct {
		Libraries int `json:"libraries"`
		Items     int `json:"items"`
		Files     int `json:"files"`
	} `json:"totals"`
	DuplicateSubtitles struct {
		// HiddenTracks counts same-source duplicates dedup hides
		// from presentation (same external file twice + mediainfo
		// external contamination). Embedded + external same
		// language is legitimate and never counted here.
		HiddenTracks  int                         `json:"hidden_tracks"`
		FilesAffected int                         `json:"files_affected"`
		Examples      []SelfCheckDuplicateExample `json:"examples"`
	} `json:"duplicate_subtitles"`
	MediainfoInconsistency struct {
		// Stored mediainfo carrying external-subtitle entries
		// (legacy contamination). RepairMediainfo rewrites these
		// sanitized; the report itself is the dry-run.
		Files           int                    `json:"files"`
		ExternalEntries int                    `json:"external_entries"`
		Examples        []SelfCheckFileExample `json:"examples"`
	} `json:"mediainfo_inconsistency"`
	MissingSubtitles struct {
		// Files with no subtitle track at all (no embedded stream,
		// no sidecar). Unprobed files are not counted: unknown is
		// not missing.
		Files    int                    `json:"files"`
		Examples []SelfCheckFileExample `json:"examples"`
	} `json:"missing_subtitles"`
	MissingMediainfo struct {
		// Files with no stored mediainfo (non-strm only, matching
		// the probe queue definition).
		Files    int                    `json:"files"`
		Examples []SelfCheckFileExample `json:"examples"`
	} `json:"missing_mediainfo"`
	Scrape struct {
		Unmatched            int `json:"unmatched"`
		PendingDue           int `json:"pending_due"`
		WaitingBackoff       int `json:"waiting_backoff"`
		LowConfidencePending int `json:"low_confidence_pending"`
		EpisodeBackfill      int `json:"episode_backfill"`
		Matched              int `json:"matched"`
	} `json:"scrape"`
	Orphans struct {
		MissingFiles          int                      `json:"missing_files"`
		ItemsWithMissingFiles int                      `json:"items_with_missing_files"`
		ItemsWithNoFiles      int                      `json:"items_with_no_files"`
		ParentMissing         int                      `json:"parent_missing"`
		SeriesMissing         int                      `json:"series_missing"`
		LibraryMissing        int                      `json:"library_missing"`
		Examples              []SelfCheckOrphanExample `json:"examples"`
	} `json:"orphans"`
}

// SelfCheck builds the report for one library (0 = all).
func (s *Service) SelfCheck(libraryID int64) (*SelfCheckReport, error) {
	rep := &SelfCheckReport{GeneratedAt: time.Now().Unix(), LibraryID: libraryID}
	rep.DuplicateSubtitles.Examples = []SelfCheckDuplicateExample{}
	rep.MediainfoInconsistency.Examples = []SelfCheckFileExample{}
	rep.MissingSubtitles.Examples = []SelfCheckFileExample{}
	rep.MissingMediainfo.Examples = []SelfCheckFileExample{}
	rep.Orphans.Examples = []SelfCheckOrphanExample{}

	count := func(q string, args ...any) (int, error) {
		var n int
		err := s.db().QueryRow(q, args...).Scan(&n)
		return n, err
	}
	var err error
	if rep.Totals.Libraries, err = count(`SELECT COUNT(*) FROM libraries WHERE (? = 0 OR id = ?)`, libraryID, libraryID); err != nil {
		return nil, err
	}
	if rep.Totals.Items, err = count(`SELECT COUNT(*) FROM items WHERE (? = 0 OR library_id = ?)`, libraryID, libraryID); err != nil {
		return nil, err
	}
	if rep.Totals.Files, err = count(`SELECT COUNT(*) FROM item_files f JOIN items i ON i.id = f.item_id
		WHERE (? = 0 OR i.library_id = ?)`, libraryID, libraryID); err != nil {
		return nil, err
	}

	sc, err := s.ScrapeCounts(libraryID)
	if err != nil {
		return nil, err
	}
	rep.Scrape.PendingDue = sc.Pending
	rep.Scrape.WaitingBackoff = sc.Waiting
	rep.Scrape.Unmatched = sc.Pending + sc.Waiting
	rep.Scrape.LowConfidencePending = sc.NeedsReview
	rep.Scrape.EpisodeBackfill = sc.EpisodeBackfill
	rep.Scrape.Matched = sc.Matched

	// One pass over files: missing mediainfo, missing on disk,
	// duplicate subtitles.
	rows, err := s.db().Query(`SELECT f.id, f.item_id, f.path, f.is_strm, f.mediainfo_json, i.name
		FROM item_files f JOIN items i ON i.id = f.item_id
		WHERE (? = 0 OR i.library_id = ?) ORDER BY f.id`, libraryID, libraryID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	itemsWithMissing := map[int64]bool{}
	for rows.Next() {
		var f ItemFile
		var isStrm int
		var itemName string
		if err := rows.Scan(&f.ID, &f.ItemID, &f.Path, &isStrm, &f.MediainfoJSON, &itemName); err != nil {
			return nil, err
		}
		f.IsStrm = isStrm == 1
		ex := SelfCheckFileExample{ItemID: f.ItemID, FileID: f.ID, ItemName: itemName, Path: f.Path}
		if !f.IsStrm && f.MediainfoJSON == "" {
			rep.MissingMediainfo.Files++
			if len(rep.MissingMediainfo.Examples) < selfCheckExampleCap {
				rep.MissingMediainfo.Examples = append(rep.MissingMediainfo.Examples, ex)
			}
		}
		if _, err := os.Stat(f.Path); os.IsNotExist(err) {
			rep.Orphans.MissingFiles++
			itemsWithMissing[f.ItemID] = true
			if len(rep.Orphans.Examples) < selfCheckExampleCap {
				rep.Orphans.Examples = append(rep.Orphans.Examples, SelfCheckOrphanExample{
					ItemID: f.ItemID, Name: itemName, Issue: "missing_file", Detail: f.Path,
				})
			}
		}
		if n := MediainfoExternalSubtitleCount(f.MediainfoJSON); n > 0 {
			rep.MediainfoInconsistency.Files++
			rep.MediainfoInconsistency.ExternalEntries += n
			if len(rep.MediainfoInconsistency.Examples) < selfCheckExampleCap {
				rep.MediainfoInconsistency.Examples = append(rep.MediainfoInconsistency.Examples, ex)
			}
		}
		dedup := DedupSubtitles(f)
		if f.MediainfoJSON != "" && len(dedup.Embedded) == 0 && len(dedup.External) == 0 {
			rep.MissingSubtitles.Files++
			if len(rep.MissingSubtitles.Examples) < selfCheckExampleCap {
				rep.MissingSubtitles.Examples = append(rep.MissingSubtitles.Examples, ex)
			}
		}
		if len(dedup.Hidden) > 0 {
			rep.DuplicateSubtitles.FilesAffected++
			rep.DuplicateSubtitles.HiddenTracks += len(dedup.Hidden)
			for _, h := range dedup.Hidden {
				if len(rep.DuplicateSubtitles.Examples) >= selfCheckExampleCap {
					break
				}
				rep.DuplicateSubtitles.Examples = append(rep.DuplicateSubtitles.Examples,
					SelfCheckDuplicateExample{
						SelfCheckFileExample: ex, HiddenIndex: h.Index,
						KeptIndex: h.KeptIndex, Language: h.Language,
						Codec: h.Codec, External: h.External, Reason: h.Reason,
					})
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rep.Orphans.ItemsWithMissingFiles = len(itemsWithMissing)

	// Orphan items: no playable file (movie/episode only; series and
	// seasons legitimately have none), dangling parent/series/library.
	orphanChecks := []struct {
		issue string
		where string
		dst   *int
	}{
		{"no_files", `i.type IN ('movie','episode')
			AND NOT EXISTS (SELECT 1 FROM item_files f WHERE f.item_id = i.id)`,
			&rep.Orphans.ItemsWithNoFiles},
		{"parent_missing", `COALESCE(i.parent_id, 0) <> 0
			AND NOT EXISTS (SELECT 1 FROM items p WHERE p.id = i.parent_id)`,
			&rep.Orphans.ParentMissing},
		{"series_missing", `COALESCE(i.series_id, 0) <> 0
			AND NOT EXISTS (SELECT 1 FROM items p WHERE p.id = i.series_id)`,
			&rep.Orphans.SeriesMissing},
		{"library_missing", `NOT EXISTS (SELECT 1 FROM libraries l WHERE l.id = i.library_id)`,
			&rep.Orphans.LibraryMissing},
	}
	for _, chk := range orphanChecks {
		n, err := count(`SELECT COUNT(*) FROM items i
			WHERE (? = 0 OR i.library_id = ?) AND `+chk.where, libraryID, libraryID)
		if err != nil {
			return nil, err
		}
		*chk.dst = n
		if n == 0 || len(rep.Orphans.Examples) >= selfCheckExampleCap {
			continue
		}
		exRows, err := s.db().Query(`SELECT i.id, i.name, i.type FROM items i
			WHERE (? = 0 OR i.library_id = ?) AND `+chk.where+` ORDER BY i.id LIMIT ?`,
			libraryID, libraryID, selfCheckExampleCap-len(rep.Orphans.Examples))
		if err != nil {
			return nil, err
		}
		for exRows.Next() {
			var ex SelfCheckOrphanExample
			ex.Issue = chk.issue
			if err := exRows.Scan(&ex.ItemID, &ex.Name, &ex.Type); err != nil {
				exRows.Close()
				return nil, err
			}
			rep.Orphans.Examples = append(rep.Orphans.Examples, ex)
		}
		exRows.Close()
		if err := exRows.Err(); err != nil {
			return nil, err
		}
	}
	return rep, nil
}

// PendingIdentificationItem is one unmatched item carrying a
// low-confidence scrape candidate awaiting manual identification.
type PendingIdentificationItem struct {
	Item
	LibraryName string `json:"library_name"`
}

// PendingIdentification lists unmatched top-level items with a
// recorded scrape candidate (batch 4c data), best score first.
// libraryID 0 = all libraries. Returns the page and the total.
func (s *Service) PendingIdentification(libraryID int64, limit, offset int) ([]PendingIdentificationItem, int, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	if offset < 0 {
		offset = 0
	}
	where := `scraped_at = 0 AND scrape_candidate_tmdb_id <> ''
		AND type IN ('movie','series') AND (? = 0 OR library_id = ?)`
	var total int
	if err := s.db().QueryRow(`SELECT COUNT(*) FROM items WHERE `+where, libraryID, libraryID).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.db().Query(`SELECT `+itemCols+` FROM items WHERE `+where+`
		ORDER BY scrape_candidate_score DESC, updated_at DESC, id LIMIT ? OFFSET ?`,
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
	// Library names in one small query (itemCols is unqualified, so a
	// JOIN would be ambiguous).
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

// RepairMediainfo rewrites stored mediainfo sanitized (embedded
// streams only), clearing legacy external-subtitle contamination.
// dryRun=true only counts what would change and writes nothing —
// the self-check report and this dry-run are the preview; repair is
// a separate explicit call. Returns files affected and external
// entries removed (or that would be removed).
func (s *Service) RepairMediainfo(libraryID int64, dryRun bool) (files, entries int, err error) {
	rows, err := s.db().Query(`SELECT f.id, f.mediainfo_json
		FROM item_files f JOIN items i ON i.id = f.item_id
		WHERE (? = 0 OR i.library_id = ?) AND f.mediainfo_json <> '' ORDER BY f.id`,
		libraryID, libraryID)
	if err != nil {
		return 0, 0, err
	}
	type fix struct {
		id    int64
		clean string
	}
	var fixes []fix
	for rows.Next() {
		var id int64
		var raw string
		if err := rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return 0, 0, err
		}
		if clean, removed := SanitizeMediainfoJSON(raw); removed > 0 {
			files++
			entries += removed
			fixes = append(fixes, fix{id, clean})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}
	if dryRun {
		return files, entries, nil
	}
	for _, fx := range fixes {
		if _, err := s.db().Exec(`UPDATE item_files SET mediainfo_json = ? WHERE id = ?`, fx.clean, fx.id); err != nil {
			return files, entries, err
		}
	}
	return files, entries, nil
}

// RetryPendingIdentification clears the scrape backoff so the item
// is due on the next scrape pass (candidate kept for reference).
func (s *Service) RetryPendingIdentification(itemID int64) error {
	_, err := s.db().Exec(`UPDATE items SET scrape_next_retry_at = 0, updated_at = ?
		WHERE id = ? AND scraped_at = 0`, time.Now().Unix(), itemID)
	return err
}

// DismissPendingIdentification cancels the pending candidate: the
// item leaves the pending list and waits out a long backoff instead
// of being retried on schedule. Manual identify/search still work.
func (s *Service) DismissPendingIdentification(itemID int64) error {
	_, err := s.db().Exec(`UPDATE items SET scrape_candidate_tmdb_id = '',
		scrape_candidate_name = '', scrape_candidate_score = 0,
		scrape_next_retry_at = ?, updated_at = ?
		WHERE id = ? AND scraped_at = 0`,
		time.Now().Add(365*24*time.Hour).Unix(), time.Now().Unix(), itemID)
	return err
}
