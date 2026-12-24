package library

import (
	"testing"
	"time"
)

func TestMatchChartRankAndProviders(t *testing.T) {
	entries := []ChartEntry{
		{Rank: 2, Title: "B", ProviderIDs: map[string]string{"imdb": "tt2"}},
		{Rank: 1, Title: "A", ProviderIDs: map[string]string{"tmdb": "10", "imdb": "ttX"}},
		{Rank: 3, Title: "C", ProviderIDs: map[string]string{"tmdb": "99"}},
	}
	index := LocalIndex{ProviderKey("tmdb", "10"): 100, ProviderKey("imdb", "tt2"): 200, ProviderKey("imdb", "ttX"): 999}
	got := MatchChart(entries, index, 0)
	if len(got) != 3 || got[0].ItemID != 100 || got[1].ItemID != 200 || got[2].Matched {
		t.Fatalf("match = %+v", got)
	}
	if limited := MatchChart(entries, index, 2); len(limited) != 2 {
		t.Fatalf("limit = %d", len(limited))
	}
}

func TestChartConfigAndRefresh(t *testing.T) {
	if err := (ChartConfig{Source: "bogus"}).Validate(); err == nil {
		t.Fatal("unknown source accepted")
	}
	c := ChartConfig{Source: ChartTMDBTrending}
	if c.EffectiveLimit() != 100 || c.EffectiveRefresh() != 24*time.Hour {
		t.Fatal("defaults wrong")
	}
	now := time.Unix(100000, 0)
	if !RefreshDue(now, time.Time{}, 0, time.Hour) {
		t.Fatal("never fetched must refresh")
	}
	if RefreshDue(now, now.Add(-30*time.Minute), 3, time.Hour) {
		t.Fatal("backoff not applied")
	}
	if !RefreshDue(now, now.Add(-25*time.Hour), 9, time.Hour) {
		t.Fatal("cap 24h backoff should be due")
	}
}
