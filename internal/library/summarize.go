package library

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
)

// summarize enriches a page of items with image tags, version/child
// counts, runtime, genre/studio tags, series/season names and user
// data. Batch 4a: every enrichment is preloaded for the whole page
// with IN queries (chunked at 400 ids), so a page costs a bounded
// ~8 queries instead of ~10 per item. Output is identical to the old
// per-item implementation, including nil-vs-empty distinctions:
// ImageTags/ParentImageTags/SeriesImageTags are non-nil maps when
// present, GenreItems/StudioItems stay nil without tags, UserData is
// a non-nil zero struct for a logged-in user with no row.
func (s *Service) summarize(items []*Item, userID int64, alsoIn map[int64][]int64) []ItemSummary {
	out := []ItemSummary{}
	if len(items) == 0 {
		return out
	}
	ids := make([]int64, 0, len(items))
	imageIDs := make([]int64, 0, len(items)*2)
	nameIDs := []int64{}
	seriesIDs := []int64{}
	for _, it := range items {
		ids = append(ids, it.ID)
		imageIDs = append(imageIDs, it.ID, it.ParentID, it.SeriesID)
		nameIDs = append(nameIDs, it.ParentID, it.SeriesID)
		if it.Type == "series" {
			seriesIDs = append(seriesIDs, it.ID)
		}
	}
	ids = dedupeIDs(ids)

	imageTags := s.ImageTagsBatch(imageIDs)
	versions := s.countByID(`SELECT item_id, COUNT(*) FROM item_files WHERE item_id IN (%s) GROUP BY item_id`, ids)
	childCounts := s.countByID(`SELECT parent_id, COUNT(*) FROM items WHERE parent_id IN (%s) GROUP BY parent_id`, ids)
	episodeCounts := s.countByID(`SELECT series_id, COUNT(*) FROM items WHERE series_id IN (%s) AND type = 'episode' GROUP BY series_id`, dedupeIDs(seriesIDs))
	runtimes := s.runtimeByID(ids)
	names := s.namesByID(dedupeIDs(nameIDs))
	genres, studios := s.tagsByID(ids)
	var userData map[int64]*UserData
	if userID > 0 {
		userData = s.userDataByID(userID, ids)
	}

	for _, it := range items {
		sum := ItemSummary{Item: *it, ImageTags: imageTags[it.ID]}
		if sum.ImageTags == nil {
			sum.ImageTags = map[string]string{}
		}
		sum.HasPrimary = sum.ImageTags["Primary"] != ""
		sum.Versions = versions[it.ID]
		sum.ChildCount = childCounts[it.ID]
		switch it.Type {
		case "series":
			sum.RecursiveItemCount = episodeCounts[it.ID]
		case "season":
			sum.RecursiveItemCount = sum.ChildCount
		}
		sum.RunTimeTicks = runtimes[it.ID]
		if it.SeriesID > 0 {
			sum.SeriesName = names[it.SeriesID]
		}
		if it.Type == "episode" && it.ParentID > 0 {
			sum.SeasonName = names[it.ParentID]
		}
		sum.GenreItems = genres[it.ID]
		sum.StudioItems = studios[it.ID]
		if it.ParentID > 0 {
			sum.ParentImageTags = imageTags[it.ParentID]
			if sum.ParentImageTags == nil {
				sum.ParentImageTags = map[string]string{}
			}
		}
		if it.SeriesID > 0 {
			sum.SeriesImageTags = imageTags[it.SeriesID]
			if sum.SeriesImageTags == nil {
				sum.SeriesImageTags = map[string]string{}
			}
		}
		if userID > 0 {
			sum.UserData = userData[it.ID]
			if sum.UserData == nil {
				sum.UserData = &UserData{}
			}
		}
		if alsoIn != nil {
			sum.AlsoIn = alsoIn[it.ID]
		}
		out = append(out, sum)
	}
	return out
}

// countByID runs a "SELECT <id>, COUNT(*) ... WHERE <id> IN (%s)
// GROUP BY <id>" template over id chunks.
func (s *Service) countByID(template string, ids []int64) map[int64]int {
	out := map[int64]int{}
	inChunks(ids, func(chunk []int64) {
		rows, err := s.db().Query(fmt.Sprintf(template, placeholders(len(chunk))), anyIDs(chunk)...)
		if err != nil {
			return
		}
		for rows.Next() {
			var id sql.NullInt64
			var n int
			if rows.Scan(&id, &n) == nil && id.Valid {
				out[id.Int64] = n
			}
		}
		rows.Close()
	})
	return out
}

// runtimeByID returns RunTimeTicks from each item's best mediainfo
// file (highest bitrate, then size — same pick as the old per-item
// LIMIT 1 query; ROW_NUMBER keeps one row per item so a page does
// not haul every version's mediainfo JSON).
func (s *Service) runtimeByID(ids []int64) map[int64]int64 {
	out := map[int64]int64{}
	inChunks(ids, func(chunk []int64) {
		rows, err := s.db().Query(`SELECT item_id, mediainfo_json FROM (
			SELECT item_id, mediainfo_json,
				ROW_NUMBER() OVER (PARTITION BY item_id ORDER BY bitrate DESC, size DESC) AS rn
			FROM item_files WHERE item_id IN (`+placeholders(len(chunk))+`) AND mediainfo_json <> ''
		) ranked WHERE rn = 1`, anyIDs(chunk)...)
		if err != nil {
			return
		}
		for rows.Next() {
			var id int64
			var mediainfo string
			if rows.Scan(&id, &mediainfo) == nil {
				out[id] = RuntimeTicks(ItemFile{MediainfoJSON: mediainfo})
			}
		}
		rows.Close()
	})
	return out
}

// namesByID loads item names (series/season display names) in bulk.
func (s *Service) namesByID(ids []int64) map[int64]string {
	out := map[int64]string{}
	inChunks(ids, func(chunk []int64) {
		rows, err := s.db().Query(`SELECT id, name FROM items WHERE id IN (`+placeholders(len(chunk))+`)`, anyIDs(chunk)...)
		if err != nil {
			return
		}
		for rows.Next() {
			var id int64
			var name string
			if rows.Scan(&id, &name) == nil {
				out[id] = name
			}
		}
		rows.Close()
	})
	return out
}

// tagsByID loads genre/studio tags per item, ordered by kind, name
// within each item exactly like the old per-item query.
func (s *Service) tagsByID(ids []int64) (genres, studios map[int64][]Tag) {
	genres = map[int64][]Tag{}
	studios = map[int64][]Tag{}
	inChunks(ids, func(chunk []int64) {
		rows, err := s.db().Query(`SELECT it.item_id, t.id, t.name, t.kind FROM item_tags it
			JOIN tags t ON t.id = it.tag_id WHERE it.item_id IN (`+placeholders(len(chunk))+`)
			ORDER BY it.item_id, t.kind, t.name`, anyIDs(chunk)...)
		if err != nil {
			return
		}
		for rows.Next() {
			var itemID int64
			var tg Tag
			if rows.Scan(&itemID, &tg.ID, &tg.Name, &tg.Kind) == nil {
				if tg.Kind == "genre" {
					genres[itemID] = append(genres[itemID], tg)
				} else if tg.Kind == "studio" {
					studios[itemID] = append(studios[itemID], tg)
				}
			}
		}
		rows.Close()
	})
	return genres, studios
}

// userDataByID loads one user's state for a page of items.
func (s *Service) userDataByID(userID int64, ids []int64) map[int64]*UserData {
	out := map[int64]*UserData{}
	inChunks(ids, func(chunk []int64) {
		args := append([]any{userID}, anyIDs(chunk)...)
		rows, err := s.db().Query(`SELECT item_id, played, favorite, position_ticks, updated_at
			FROM user_data WHERE user_id = ? AND item_id IN (`+placeholders(len(chunk))+`)`, args...)
		if err != nil {
			return
		}
		for rows.Next() {
			var itemID, pos, updated int64
			var played, fav int
			if rows.Scan(&itemID, &played, &fav, &pos, &updated) == nil {
				out[itemID] = &UserData{Played: played == 1, Favorite: fav == 1, PositionTicks: pos, UpdatedAt: updated}
			}
		}
		rows.Close()
	})
	return out
}

// ImageTags returns type -> tag for an item's artwork. The tag hashes
// path+size+mtime so replacing a poster invalidates client caches
// (the old hardcoded "1" never did).
func (s *Service) ImageTags(itemID int64) map[string]string {
	tags := s.ImageTagsBatch([]int64{itemID})[itemID]
	if tags == nil {
		return map[string]string{}
	}
	return tags
}

// ImageTagsBatch is ImageTags for many items in one query (chunked):
// item id -> type -> tag. Items without artwork are absent from the
// map. Shared parents/series are stat'ed once.
func (s *Service) ImageTagsBatch(itemIDs []int64) map[int64]map[string]string {
	out := map[int64]map[string]string{}
	inChunks(dedupeIDs(itemIDs), func(chunk []int64) {
		rows, err := s.db().Query(`SELECT ii.item_id, ii.type, ii.path, i.type FROM item_images ii
			JOIN items i ON i.id = ii.item_id
			WHERE ii.item_id IN (`+placeholders(len(chunk))+`) ORDER BY ii.item_id, ii.type, ii.id`, anyIDs(chunk)...)
		if err != nil {
			return
		}
		type img struct {
			itemID          int64
			typ, path, kind string
		}
		var imgs []img
		for rows.Next() {
			var im img
			if rows.Scan(&im.itemID, &im.typ, &im.path, &im.kind) == nil {
				imgs = append(imgs, im)
			}
		}
		rows.Close()
		for _, im := range imgs {
			tags := out[im.itemID]
			if tags == nil {
				tags = map[string]string{}
				out[im.itemID] = tags
			}
			if _, dup := tags[im.typ]; dup {
				continue // first image per type wins (Backdrop may have several)
			}
			key := "img-v2|" + im.path
			if info, err := os.Stat(im.path); err == nil {
				key = fmt.Sprintf("%s|%d|%d", im.path, info.Size(), info.ModTime().UnixNano())
			}
			sum := sha256.Sum256([]byte(key))
			tags[im.typ] = hex.EncodeToString(sum[:8])
		}
		// Episode stills are stored as Thumb (sidecar .jpg), but Emby
		// clients (Hills continue-watching) look for Primary. Alias
		// Primary<->Thumb for episodes; ImagePath already falls back.
		for _, im := range imgs {
			if im.kind != "episode" {
				continue
			}
			tags := out[im.itemID]
			if tags["Primary"] == "" && tags["Thumb"] != "" {
				tags["Primary"] = tags["Thumb"]
			}
			if tags["Thumb"] == "" && tags["Primary"] != "" {
				tags["Thumb"] = tags["Primary"]
			}
		}
	})
	return out
}

// FirstUnwatchedEpisode returns the first unwatched episode of a
// series in one query (batch 4a; the NextUp handler used to walk
// seasons/episodes with a GetItem per node). Specials (S00) sort
// after regular seasons and never block them. UserData is nil when
// userID is 0, a zero struct when the user has no row — matching
// GetItem. sql.ErrNoRows when everything is played / no episodes.
func (s *Service) FirstUnwatchedEpisode(seriesID, userID int64) (*Item, *UserData, bool, error) {
	row := s.db().QueryRow("SELECT "+prefixCols("i", itemCols)+`,
		ud.played, ud.favorite, ud.position_ticks, ud.updated_at,
		CASE WHEN EXISTS (SELECT 1 FROM item_images im WHERE im.item_id = i.id AND im.type = 'Primary') THEN 1 ELSE 0 END
		FROM items i
		LEFT JOIN user_data ud ON ud.item_id = i.id AND ud.user_id = ?
		WHERE i.type = 'episode'
		AND (i.series_id = ? OR i.parent_id IN (SELECT id FROM items WHERE parent_id = ? AND type = 'season'))
		AND COALESCE(ud.played, 0) = 0
		ORDER BY CASE WHEN i.season_number = 0 THEN 1 ELSE 0 END,
			i.season_number, i.episode_number, i.sort_name, i.id
		LIMIT 1`, userID, seriesID, seriesID)
	var hasPrimary int
	var played, fav sql.NullInt64
	var pos, updated sql.NullInt64
	itp, err := scanItemExtra(row, &played, &fav, &pos, &updated, &hasPrimary)
	if err != nil {
		return nil, nil, false, err
	}
	it := *itp
	var ud *UserData
	if userID > 0 {
		ud = &UserData{Played: played.Int64 == 1, Favorite: fav.Int64 == 1,
			PositionTicks: pos.Int64, UpdatedAt: updated.Int64}
	}
	return &it, ud, hasPrimary == 1, nil
}

// NextUpEpisodes returns up to limit unwatched episodes of one series
// starting at the first unwatched (the user's next episode), in
// season/episode order; specials sort after regular seasons. Hills'
// detail continue-watching rail renders this list, so SeriesId
// NextUp must not stop at a single episode. No progress -> S01E01 on.
func (s *Service) NextUpEpisodes(seriesID, userID int64, limit, startIndex int) ([]ItemSummary, int, error) {
	if limit <= 0 {
		limit = 10
	}
	if limit > 500 {
		limit = 500
	}
	if startIndex < 0 {
		startIndex = 0
	}
	rows, err := s.db().Query("SELECT "+prefixCols("i", itemCols)+`
		FROM items i
		LEFT JOIN user_data ud ON ud.item_id = i.id AND ud.user_id = ?
		WHERE i.type = 'episode'
		AND (i.series_id = ? OR i.parent_id IN (SELECT id FROM items WHERE parent_id = ? AND type = 'season'))
		AND COALESCE(ud.played, 0) = 0
		ORDER BY CASE WHEN i.season_number = 0 THEN 1 ELSE 0 END,
			i.season_number, i.episode_number, i.sort_name, i.id`, userID, seriesID, seriesID)
	if err != nil {
		return nil, 0, err
	}
	var all []*Item
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			rows.Close()
			return nil, 0, err
		}
		all = append(all, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	total := len(all)
	if startIndex > total {
		startIndex = total
	}
	end := startIndex + limit
	if end > total {
		end = total
	}
	return s.summarize(all[startIndex:end], userID, nil), total, nil
}
