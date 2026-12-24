package library

// Batch 10 wiring: chart cache persistence + refresh. Stale cache
// keeps serving while refresh fails; failures drive RefreshDue backoff.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// ChartCacheDDL is the migration statement for the cache table.
const ChartCacheDDL = `CREATE TABLE IF NOT EXISTS chart_cache (
	source TEXT NOT NULL,
	media_type TEXT NOT NULL DEFAULT '',
	entries_json TEXT NOT NULL DEFAULT '[]',
	fetched_at INTEGER NOT NULL DEFAULT 0,
	failures INTEGER NOT NULL DEFAULT 0,
	last_error TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (source, media_type)
)`

// ChartCache is one cached chart.
type ChartCache struct {
	Source    ChartSource  `json:"source"`
	MediaType string       `json:"media_type"`
	Entries   []ChartEntry `json:"entries"`
	FetchedAt int64        `json:"fetched_at"`
	Failures  int          `json:"failures"`
	LastError string       `json:"last_error,omitempty"`
}

// EnsureChartCache creates the table if the migration has not run yet.
func (s *Service) EnsureChartCache() error {
	_, err := s.db().Exec(ChartCacheDDL)
	return err
}

// GetChartCache returns the cached chart, or nil when never fetched.
func (s *Service) GetChartCache(cfg ChartConfig) (*ChartCache, error) {
	if err := s.EnsureChartCache(); err != nil {
		return nil, err
	}
	var raw string
	c := &ChartCache{Source: cfg.Source, MediaType: cfg.MediaType}
	err := s.db().QueryRow(`SELECT entries_json, fetched_at, failures, last_error FROM chart_cache WHERE source=? AND media_type=?`,
		string(cfg.Source), cfg.MediaType).Scan(&raw, &c.FetchedAt, &c.Failures, &c.LastError)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(raw), &c.Entries)
	if c.Entries == nil {
		c.Entries = []ChartEntry{}
	}
	return c, nil
}

func (s *Service) saveChartCache(c *ChartCache) error {
	raw, _ := json.Marshal(c.Entries)
	_, err := s.db().Exec(`INSERT INTO chart_cache(source, media_type, entries_json, fetched_at, failures, last_error)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(source, media_type) DO UPDATE SET entries_json=excluded.entries_json,
		fetched_at=excluded.fetched_at, failures=excluded.failures, last_error=excluded.last_error`,
		string(c.Source), c.MediaType, string(raw), c.FetchedAt, c.Failures, c.LastError)
	return err
}

// RefreshChart fetches and caches a chart. On failure the previous
// entries are kept, failures increments, and the error is recorded.
func (s *Service) RefreshChart(ctx context.Context, cfg ChartConfig, apiKey string, fetcher ChartFetcher) (*ChartCache, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if fetcher == nil {
		var err error
		fetcher, err = FetcherFor(cfg.Source, nil)
		if err != nil {
			return nil, err
		}
	}
	prev, err := s.GetChartCache(cfg)
	if err != nil {
		return nil, err
	}
	entries, ferr := fetcher(ctx, cfg, apiKey)
	if ferr != nil {
		c := prev
		if c == nil {
			c = &ChartCache{Source: cfg.Source, MediaType: cfg.MediaType, Entries: []ChartEntry{}}
		}
		c.Failures++
		c.LastError = ferr.Error()
		_ = s.saveChartCache(c)
		return c, ferr
	}
	c := &ChartCache{Source: cfg.Source, MediaType: cfg.MediaType, Entries: entries,
		FetchedAt: time.Now().Unix(), Failures: 0, LastError: ""}
	if err := s.saveChartCache(c); err != nil {
		return nil, err
	}
	return c, nil
}

// ChartDue reports whether the cached chart should refresh now.
func (s *Service) ChartDue(cfg ChartConfig, now time.Time) (bool, error) {
	c, err := s.GetChartCache(cfg)
	if err != nil {
		return false, err
	}
	if c == nil {
		return true, nil
	}
	return RefreshDue(now, time.Unix(c.FetchedAt, 0), c.Failures, cfg.EffectiveRefresh()), nil
}

// LocalProviderIndex builds provider:id -> item_id for matching.
func (s *Service) LocalProviderIndex() (LocalIndex, error) {
	rows, err := s.db().Query(`SELECT id, tmdb_id, imdb_id FROM items WHERE type IN ('movie','series') AND (tmdb_id <> '' OR imdb_id <> '')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	index := LocalIndex{}
	for rows.Next() {
		var id int64
		var tmdb, imdb string
		if err := rows.Scan(&id, &tmdb, &imdb); err != nil {
			return nil, err
		}
		if tmdb != "" {
			index[ProviderKey("tmdb", tmdb)] = id
		}
		if imdb != "" {
			index[ProviderKey("imdb", imdb)] = id
		}
	}
	return index, rows.Err()
}

// ChartPage is one page of matched chart results.
type ChartPage struct {
	Results   []MatchResult `json:"results"`
	Total     int           `json:"total"`
	Matched   int           `json:"matched"`
	MatchRate float64       `json:"match_rate"`
	FetchedAt int64         `json:"fetched_at"`
	LastError string        `json:"last_error,omitempty"`
}

// ChartLibraryPage serves a chart library: match in rank order, then
// paginate. Unmatched entries are dropped unless ShowUnmatched.
func (s *Service) ChartLibraryPage(cfg ChartConfig, limit, offset int) (*ChartPage, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	cache, err := s.GetChartCache(cfg)
	if err != nil {
		return nil, err
	}
	page := &ChartPage{Results: []MatchResult{}}
	if cache == nil {
		return page, nil
	}
	page.FetchedAt, page.LastError = cache.FetchedAt, cache.LastError
	index, err := s.LocalProviderIndex()
	if err != nil {
		return nil, err
	}
	all := MatchChart(cache.Entries, index, cfg.EffectiveLimit())
	for _, r := range all {
		if r.Matched {
			page.Matched++
		}
	}
	if len(all) > 0 {
		page.MatchRate = float64(page.Matched) / float64(len(all))
	}
	visible := all
	if !cfg.ShowUnmatched {
		visible = visible[:0:0]
		for _, r := range all {
			if r.Matched {
				visible = append(visible, r)
			}
		}
	}
	page.Total = len(visible)
	if offset < 0 {
		offset = 0
	}
	if offset > len(visible) {
		offset = len(visible)
	}
	end := len(visible)
	if limit > 0 && offset+limit < end {
		end = offset + limit
	}
	page.Results = visible[offset:end]
	return page, nil
}
