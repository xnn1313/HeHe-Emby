package scrape

import (
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Match confidence (batch 4c).
//
// A search-based match is only auto-applied when its confidence score
// reaches the threshold (setting scrape_match_threshold, default
// DefaultMatchThreshold). Below it the item stays unmatched, the best
// candidate is recorded for manual review (identify flow), and the
// unmatched backoff schedule applies. Exact-id matches (NFO tmdb id,
// previously matched id, user-chosen identify id) never go through
// scoring and always apply directly.
//
// Score = 0.55*title + 0.35*year + 0.10*type, each component in [0,1]:
//
//   - title: best similarity between the item name and the candidate's
//     localized title or original title (exact normalized match = 1,
//     containment = 0.85, otherwise max of token Jaccard and rune
//     Levenshtein ratio). Checking the original title matters because
//     filenames are usually English/original while TMDB returns a
//     localized (e.g. zh-CN) title.
//   - year: exact = 1, off by one = 0.5, unknown on either side = 0.5
//     (neutral), otherwise 0 — and a known year mismatch of more than
//     one year caps the total score below the default threshold, so a
//     same-title remake from another year is never auto-applied.
//   - type: 1 when the candidate type matches the item type. Search is
//     already endpoint-typed (/search/movie vs /search/tv); a
//     media_type field, when present and different, scores 0 and caps
//     the total below the default threshold like a year mismatch.
const (
	SettingMatchThreshold = "scrape_match_threshold"
	DefaultMatchThreshold = 0.60

	SettingWorkers = "scrape_workers"
	DefaultWorkers = 4
	maxWorkers     = 16
)

// MatchThreshold returns the configured confidence threshold in (0,1].
func (s *Service) MatchThreshold() float64 {
	v, _ := s.holder.Get().GetSetting(SettingMatchThreshold)
	if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && f > 0 && f <= 1 {
		return f
	}
	return DefaultMatchThreshold
}

// Workers returns the configured scrape worker-pool size, clamped to
// [1, maxWorkers].
func (s *Service) Workers() int {
	v, _ := s.holder.Get().GetSetting(SettingWorkers)
	if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
		if n > maxWorkers {
			return maxWorkers
		}
		return n
	}
	return DefaultWorkers
}

// Unmatched backoff schedule: after the n-th consecutive failed or
// unmatched attempt the next scheduled retry waits
// min(1h * 2^(n-1), 7d) — 1h, 2h, 4h, 8h, 16h, 32h, 64h, 128h, then
// capped at 7 days. The schedule is persisted per item
// (scrape_attempts / scrape_next_retry_at); scheduled/library runs skip
// items that are not due, a manual single-item rescrape always runs.
func backoffDelay(attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	d := time.Hour << min(attempts-1, 10)
	if d > 7*24*time.Hour {
		d = 7 * 24 * time.Hour
	}
	return d
}

// scoreCandidate rates one search result against the item being scraped.
func scoreCandidate(itemName string, itemYear int, itemType string, r SearchResult) float64 {
	title := titleSimilarity(itemName, r.DisplayTitle())
	if orig := r.OriginalTitleText(); orig != "" {
		if sim := titleSimilarity(itemName, orig); sim > title {
			title = sim
		}
	}
	candYear := yearOf(r.Date())
	year := 0.5
	yearMismatch := false
	switch {
	case itemYear > 0 && candYear > 0 && itemYear == candYear:
		year = 1
	case itemYear > 0 && candYear > 0 && abs(itemYear-candYear) == 1:
		year = 0.5
	case itemYear > 0 && candYear > 0:
		year = 0
		yearMismatch = true
	}
	typ := 1.0
	if r.MediaType != "" {
		want := "movie"
		if itemType == "series" {
			want = "tv"
		}
		if r.MediaType != want {
			typ = 0
		}
	}
	score := 0.55*title + 0.35*year + 0.10*typ
	if (yearMismatch || typ == 0) && score > DefaultMatchThreshold-0.01 {
		score = DefaultMatchThreshold - 0.01
	}
	return score
}

// bestCandidate returns the highest-scoring result and its score.
func bestCandidate(results []SearchResult, itemName string, itemYear int, itemType string) (*SearchResult, float64) {
	var best *SearchResult
	bestScore := -1.0
	for i := range results {
		if sc := scoreCandidate(itemName, itemYear, itemType, results[i]); sc > bestScore {
			best, bestScore = &results[i], sc
		}
	}
	return best, bestScore
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// normalizeTitle lowercases and drops punctuation/whitespace so
// "Spider-Man: No Way Home" and "spider man no way home" compare equal.
func normalizeTitle(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func titleSimilarity(a, b string) float64 {
	na, nb := normalizeTitle(a), normalizeTitle(b)
	if na == "" || nb == "" {
		return 0
	}
	if na == nb {
		return 1
	}
	sim := levenshteinRatio([]rune(na), []rune(nb))
	if j := tokenJaccard(a, b); j > sim {
		sim = j
	}
	if (strings.Contains(na, nb) || strings.Contains(nb, na)) && min(len([]rune(na)), len([]rune(nb))) >= 2 {
		if sim < 0.85 {
			sim = 0.85
		}
	}
	return sim
}

func tokenJaccard(a, b string) float64 {
	tok := func(s string) map[string]bool {
		out := map[string]bool{}
		for _, f := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r)
		}) {
			out[f] = true
		}
		return out
	}
	ta, tb := tok(a), tok(b)
	if len(ta) == 0 || len(tb) == 0 {
		return 0
	}
	inter := 0
	for t := range ta {
		if tb[t] {
			inter++
		}
	}
	union := len(ta) + len(tb) - inter
	return float64(inter) / float64(union)
}

func levenshteinRatio(a, b []rune) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	dist := prev[len(b)]
	return 1 - float64(dist)/float64(max(len(a), len(b)))
}
