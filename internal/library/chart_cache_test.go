package library

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestChartCacheRefreshAndPage(t *testing.T) {
	svc := newTestService(t)
	cfg := ChartConfig{Source: ChartTMDBTrending, MediaType: "movie", Limit: 10}
	okFetcher := func(ctx context.Context, c ChartConfig, key string) ([]ChartEntry, error) {
		return []ChartEntry{
			{Rank: 1, Title: "A", ProviderIDs: map[string]string{"tmdb": "10"}},
			{Rank: 2, Title: "B", ProviderIDs: map[string]string{"tmdb": "99"}},
		}, nil
	}
	cache, err := svc.RefreshChart(context.Background(), cfg, "k", okFetcher)
	if err != nil || len(cache.Entries) != 2 || cache.Failures != 0 {
		t.Fatalf("refresh = %+v err=%v", cache, err)
	}
	// Failure keeps stale entries and records the error.
	failFetcher := func(ctx context.Context, c ChartConfig, key string) ([]ChartEntry, error) {
		return nil, errors.New("boom")
	}
	cache, err = svc.RefreshChart(context.Background(), cfg, "k", failFetcher)
	if err == nil || len(cache.Entries) != 2 || cache.Failures != 1 || cache.LastError != "boom" {
		t.Fatalf("stale = %+v err=%v", cache, err)
	}
	page, err := svc.ChartLibraryPage(cfg, 20, 0)
	if err != nil || page.Total != 0 || page.Matched != 0 || page.MatchRate != 0 {
		t.Fatalf("page (no local items) = %+v err=%v", page, err)
	}
	cfg.ShowUnmatched = true
	page, err = svc.ChartLibraryPage(cfg, 1, 1)
	if err != nil || page.Total != 2 || len(page.Results) != 1 || page.Results[0].Entry.Title != "B" {
		t.Fatalf("unmatched page = %+v err=%v", page, err)
	}
	due, err := svc.ChartDue(cfg, time.Now())
	if err != nil || due {
		t.Fatalf("due right after fetch = %v err=%v", due, err)
	}
	if _, err := svc.RefreshChart(context.Background(), ChartConfig{Source: "bogus"}, "", okFetcher); err == nil {
		t.Fatal("unknown source must error")
	}
}
