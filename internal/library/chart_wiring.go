package library

import (
	"context"
	"time"
)

// ChartConfigsInUse collects distinct chart configs from dynamic libraries.
func (s *Service) ChartConfigsInUse() []ChartConfig {
	libs, err := s.ListLibraries()
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var out []ChartConfig
	for _, l := range libs {
		rules, ok := ParseDynamicRules(l.DynamicRules)
		if !ok || rules.Chart == nil {
			continue
		}
		key := string(rules.Chart.Source) + "|" + rules.Chart.MediaType
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, *rules.Chart)
	}
	return out
}

// RefreshDueCharts refreshes every in-use chart that is due; failures
// keep stale cache serving (RefreshChart records backoff state).
func (s *Service) RefreshDueCharts(ctx context.Context, apiKey string) (refreshed, failed int) {
	for _, cfg := range s.ChartConfigsInUse() {
		due, err := s.ChartDue(cfg, time.Now())
		if err != nil || !due {
			continue
		}
		if _, err := s.RefreshChart(ctx, cfg, apiKey, nil); err != nil {
			failed++
		} else {
			refreshed++
		}
	}
	return refreshed, failed
}

// ChartItemsPage returns library-listing summaries in chart rank order.
// Unmatched entries become placeholder summaries only when ShowUnmatched.
func (s *Service) ChartItemsPage(cfg ChartConfig, limit, offset int, userID int64, visible []int64, restricted bool) ([]ItemSummary, int, error) {
	page, err := s.ChartLibraryPage(cfg, 0, 0)
	if err != nil {
		return nil, 0, err
	}
	// Fetch matched summaries in one batch, then restore rank order.
	var ids []int64
	for _, r := range page.Results {
		if r.Matched {
			ids = append(ids, r.ItemID)
		}
	}
	byID := map[int64]ItemSummary{}
	if len(ids) > 0 {
		q := ListQuery{IDs: ids, Limit: len(ids), UserID: userID, Merge: true}
		q.VisibleLibraryIDs, q.RestrictLibraries = visible, restricted
		items, _, err := s.ListItems(q)
		if err != nil {
			return nil, 0, err
		}
		for _, it := range items {
			byID[it.ID] = it
		}
	}
	var all []ItemSummary
	for _, r := range page.Results {
		if r.Matched {
			if it, ok := byID[r.ItemID]; ok {
				all = append(all, it)
			}
		} else if cfg.ShowUnmatched {
			ph := ItemSummary{}
			ph.Name = r.Entry.Title
			ph.Year = r.Entry.Year
			ph.Type = "movie"
			if cfg.MediaType == "series" {
				ph.Type = "series"
			}
			all = append(all, ph)
		}
	}
	total := len(all)
	if offset < 0 {
		offset = 0
	}
	if offset > total {
		offset = total
	}
	end := total
	if limit > 0 && offset+limit < end {
		end = offset + limit
	}
	if all == nil {
		all = []ItemSummary{}
	}
	return all[offset:end], total, nil
}
