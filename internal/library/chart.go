package library

// Batch 10: dynamic-library chart sources. A chart library is backed
// by an external ranked list (TMDB trending/top rated, AniList, ...)
// matched against local items by provider ID. This file is the pure
// core: config validation, matching/ordering, refresh policy.

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// ChartSource identifies an external ranked-list provider.
type ChartSource string

const (
	ChartTMDBTrending ChartSource = "tmdb_trending"
	ChartTMDBTopRated ChartSource = "tmdb_top_rated"
	ChartTMDBPopular  ChartSource = "tmdb_popular"
	ChartAniList      ChartSource = "anilist_trending"
	ChartDouban       ChartSource = "douban_top250" // greyed until a compliant source exists
)

var chartSources = map[ChartSource]bool{
	ChartTMDBTrending: true, ChartTMDBTopRated: true, ChartTMDBPopular: true,
	ChartAniList: true, ChartDouban: true,
}

// ChartConfig is stored in dynamic_rules JSON under "chart".
type ChartConfig struct {
	Source        ChartSource `json:"source"`
	MediaType     string      `json:"media_type,omitempty"`    // movie|series|"" both
	Limit         int         `json:"limit,omitempty"`         // default 100, max 500
	RefreshHours  int         `json:"refresh_hours,omitempty"` // default 24, min 1
	OnlyInLibrary bool        `json:"only_in_library"`         // hide unmatched (default true semantics at UI)
	ShowUnmatched bool        `json:"show_unmatched,omitempty"`
}

// Validate checks the config; unknown sources are rejected, never
// silently treated as another source.
func (c ChartConfig) Validate() error {
	if !chartSources[c.Source] {
		return fmt.Errorf("chart.source: unknown source %q", c.Source)
	}
	if c.MediaType != "" && c.MediaType != "movie" && c.MediaType != "series" {
		return fmt.Errorf("chart.media_type: must be movie or series")
	}
	if c.Limit < 0 || c.Limit > 500 {
		return fmt.Errorf("chart.limit: 0-500")
	}
	if c.RefreshHours < 0 || (c.RefreshHours > 0 && c.RefreshHours < 1) {
		return fmt.Errorf("chart.refresh_hours: >=1")
	}
	return nil
}

// EffectiveLimit applies defaults.
func (c ChartConfig) EffectiveLimit() int {
	if c.Limit <= 0 {
		return 100
	}
	return c.Limit
}

// EffectiveRefresh applies defaults.
func (c ChartConfig) EffectiveRefresh() time.Duration {
	if c.RefreshHours <= 0 {
		return 24 * time.Hour
	}
	return time.Duration(c.RefreshHours) * time.Hour
}

// ChartEntry is one ranked external item.
type ChartEntry struct {
	Rank        int               `json:"rank"`
	Title       string            `json:"title"`
	Year        int               `json:"year,omitempty"`
	ProviderIDs map[string]string `json:"provider_ids,omitempty"` // tmdb/imdb/anilist
}

// MatchResult pairs a chart entry with a local item when found.
type MatchResult struct {
	Entry   ChartEntry `json:"entry"`
	ItemID  int64      `json:"item_id,omitempty"`
	Matched bool       `json:"matched"`
}

// LocalIndex maps provider ID ("tmdb:123") to local item ID.
type LocalIndex map[string]int64

// ProviderKey normalizes a provider/id pair for indexing.
func ProviderKey(provider, id string) string {
	return strings.ToLower(strings.TrimSpace(provider)) + ":" + strings.TrimSpace(id)
}

// MatchChart matches entries against the local index, preserving chart
// rank order. Provider priority: tmdb, imdb, anilist.
func MatchChart(entries []ChartEntry, index LocalIndex, limit int) []MatchResult {
	sorted := append([]ChartEntry(nil), entries...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Rank < sorted[j].Rank })
	if limit > 0 && len(sorted) > limit {
		sorted = sorted[:limit]
	}
	out := make([]MatchResult, 0, len(sorted))
	for _, e := range sorted {
		r := MatchResult{Entry: e}
		for _, prov := range []string{"tmdb", "imdb", "anilist"} {
			if id, ok := e.ProviderIDs[prov]; ok && id != "" {
				if itemID, found := index[ProviderKey(prov, id)]; found {
					r.ItemID, r.Matched = itemID, true
					break
				}
			}
		}
		out = append(out, r)
	}
	return out
}

// RefreshDue decides whether a cached chart should refresh, with
// exponential backoff after failures (1h,2h,4h,... capped 24h).
// Stale cache keeps serving while refresh fails.
func RefreshDue(now, fetchedAt time.Time, failures int, interval time.Duration) bool {
	if fetchedAt.IsZero() {
		return true
	}
	wait := interval
	if failures > 0 {
		backoff := time.Hour << min(failures-1, 5)
		if backoff > 24*time.Hour {
			backoff = 24 * time.Hour
		}
		if backoff > wait {
			wait = backoff
		}
	}
	return !now.Before(fetchedAt.Add(wait))
}
