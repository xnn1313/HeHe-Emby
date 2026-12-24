package library

// Batch 10 module 2: chart fetchers. Parsing is pure and tested;
// HTTP is injected so tests never touch the network.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ChartFetcher fetches one chart. apiKey may be empty for AniList.
type ChartFetcher func(ctx context.Context, cfg ChartConfig, apiKey string) ([]ChartEntry, error)

// HTTPDoer is the minimal HTTP surface fetchers need.
type HTTPDoer interface {
	Do(*http.Request) (*http.Response, error)
}

func getJSON(ctx context.Context, doer HTTPDoer, url string, headers map[string]string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := doer.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("chart fetch %s: %s %s", url, resp.Status, strings.TrimSpace(string(body)))
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(out)
}

type tmdbListResponse struct {
	Results []struct {
		ID           int    `json:"id"`
		Title        string `json:"title"`
		Name         string `json:"name"`
		ReleaseDate  string `json:"release_date"`
		FirstAirDate string `json:"first_air_date"`
	} `json:"results"`
}

// ParseTMDBList converts a TMDB list payload into ranked entries.
func ParseTMDBList(data []byte) ([]ChartEntry, error) {
	var r tmdbListResponse
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, err
	}
	out := make([]ChartEntry, 0, len(r.Results))
	for i, it := range r.Results {
		title := it.Title
		if title == "" {
			title = it.Name
		}
		date := it.ReleaseDate
		if date == "" {
			date = it.FirstAirDate
		}
		year := 0
		if len(date) >= 4 {
			year, _ = strconv.Atoi(date[:4])
		}
		out = append(out, ChartEntry{
			Rank: i + 1, Title: title, Year: year,
			ProviderIDs: map[string]string{"tmdb": strconv.Itoa(it.ID)},
		})
	}
	return out, nil
}

func tmdbPath(cfg ChartConfig) (string, error) {
	media := cfg.MediaType
	if media == "" {
		media = "movie"
	}
	kind := "movie"
	if media == "series" {
		kind = "tv"
	}
	switch cfg.Source {
	case ChartTMDBTrending:
		return "/trending/" + kind + "/week", nil
	case ChartTMDBTopRated:
		return "/" + kind + "/top_rated", nil
	case ChartTMDBPopular:
		return "/" + kind + "/popular", nil
	}
	return "", fmt.Errorf("not a TMDB chart source: %s", cfg.Source)
}

// FetchTMDBChart pages TMDB until limit entries are collected.
func FetchTMDBChart(doer HTTPDoer) ChartFetcher {
	return func(ctx context.Context, cfg ChartConfig, apiKey string) ([]ChartEntry, error) {
		if apiKey == "" {
			return nil, fmt.Errorf("TMDB chart requires the scraping TMDB API key")
		}
		path, err := tmdbPath(cfg)
		if err != nil {
			return nil, err
		}
		limit := cfg.EffectiveLimit()
		var out []ChartEntry
		for page := 1; len(out) < limit && page <= 25; page++ {
			url := fmt.Sprintf("https://api.themoviedb.org/3%s?api_key=%s&page=%d", path, apiKey, page)
			var raw json.RawMessage
			if err := getJSON(ctx, doer, url, nil, &raw); err != nil {
				return nil, err
			}
			entries, err := ParseTMDBList(raw)
			if err != nil {
				return nil, err
			}
			if len(entries) == 0 {
				break
			}
			for _, e := range entries {
				e.Rank = len(out) + 1
				out = append(out, e)
			}
		}
		if len(out) > limit {
			out = out[:limit]
		}
		return out, nil
	}
}

type anilistResponse struct {
	Data struct {
		Page struct {
			Media []struct {
				ID    int `json:"id"`
				Title struct {
					Romaji  string `json:"romaji"`
					English string `json:"english"`
					Native  string `json:"native"`
				} `json:"title"`
				SeasonYear int `json:"seasonYear"`
				IDMal      int `json:"idMal"`
			} `json:"media"`
		} `json:"Page"`
	} `json:"data"`
}

// ParseAniList converts an AniList GraphQL payload into ranked entries.
func ParseAniList(data []byte) ([]ChartEntry, error) {
	var r anilistResponse
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, err
	}
	out := make([]ChartEntry, 0, len(r.Data.Page.Media))
	for i, m := range r.Data.Page.Media {
		title := m.Title.English
		if title == "" {
			title = m.Title.Romaji
		}
		if title == "" {
			title = m.Title.Native
		}
		out = append(out, ChartEntry{
			Rank: i + 1, Title: title, Year: m.SeasonYear,
			ProviderIDs: map[string]string{"anilist": strconv.Itoa(m.ID)},
		})
	}
	return out, nil
}

const anilistQuery = `query ($page: Int, $perPage: Int) { Page(page: $page, perPage: $perPage) { media(sort: TRENDING_DESC, type: ANIME) { id idMal seasonYear title { romaji english native } } } }`

// FetchAniListChart queries the public AniList GraphQL API (no key).
func FetchAniListChart(doer HTTPDoer) ChartFetcher {
	return func(ctx context.Context, cfg ChartConfig, _ string) ([]ChartEntry, error) {
		limit := cfg.EffectiveLimit()
		var out []ChartEntry
		for page := 1; len(out) < limit && page <= 10; page++ {
			perPage := min(50, limit-len(out))
			payload, _ := json.Marshal(map[string]any{
				"query":     anilistQuery,
				"variables": map[string]any{"page": page, "perPage": perPage},
			})
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://graphql.anilist.co", strings.NewReader(string(payload)))
			if err != nil {
				return nil, err
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json")
			resp, err := doer.Do(req)
			if err != nil {
				return nil, err
			}
			body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
			resp.Body.Close()
			if err != nil {
				return nil, err
			}
			if resp.StatusCode != http.StatusOK {
				return nil, fmt.Errorf("anilist chart: %s", resp.Status)
			}
			entries, err := ParseAniList(body)
			if err != nil {
				return nil, err
			}
			if len(entries) == 0 {
				break
			}
			for _, e := range entries {
				e.Rank = len(out) + 1
				out = append(out, e)
			}
		}
		return out, nil
	}
}

// FetcherFor returns the fetcher for a source; greyed sources error.
func FetcherFor(source ChartSource, doer HTTPDoer) (ChartFetcher, error) {
	if doer == nil {
		doer = &http.Client{Timeout: 30 * time.Second}
	}
	switch source {
	case ChartTMDBTrending, ChartTMDBTopRated, ChartTMDBPopular:
		return FetchTMDBChart(doer), nil
	case ChartAniList:
		return FetchAniListChart(doer), nil
	case ChartDouban:
		return nil, fmt.Errorf("douban chart source is not available (no compliant public source)")
	}
	return nil, fmt.Errorf("unknown chart source %q", source)
}
