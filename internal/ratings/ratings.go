// Package ratings fetches external ratings (Douban, MDBList) for items.
package ratings

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"hehe-emby/internal/library"
	"hehe-emby/internal/settings"
	"hehe-emby/internal/store"
)

const (
	SettingDoubanEnabled = "douban_enabled"
	SettingMDBListKey    = "mdblist_api_key"
)

type Service struct {
	holder *store.Holder
	lib    *library.Service
	log    *slog.Logger
	client *http.Client

	doubanMu   sync.Mutex
	doubanLast time.Time
}

func NewService(h *store.Holder, lib *library.Service, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{holder: h, lib: lib, log: log, client: &http.Client{Timeout: 20 * time.Second}}
}

func (s *Service) setting(key string) string {
	v, _ := s.holder.Get().GetSetting(key)
	return v
}

func (s *Service) DoubanEnabled() bool { return settings.Bool(s.holder, "doubanEnabled") }
func (s *Service) MDBListKey() string  { return settings.Str(s.holder, "mdblistApiKey") }

func (s *Service) doubanBase() string {
	if v := os.Getenv("HEHE_DOUBAN_BASE"); v != "" {
		return strings.TrimSuffix(v, "/")
	}
	if v := settings.Str(s.holder, "doubanApiUrl"); v != "" {
		return strings.TrimSuffix(v, "/")
	}
	return "https://movie.douban.com"
}

// doubanClient honors doubanProxyMode: none=direct (env proxy only),
// custom=doubanProxy, global=httpProxy.
func (s *Service) doubanClient() *http.Client {
	switch settings.Str(s.holder, "doubanProxyMode") {
	case "custom":
		return settings.HTTPClient(s.holder, 20*time.Second, settings.Str(s.holder, "doubanProxy"))
	case "global":
		return settings.HTTPClient(s.holder, 20*time.Second, "")
	default:
		return &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{Proxy: http.ProxyFromEnvironment}}
	}
}

// doubanThrottle enforces doubanRatePerMin per doubanWindow minutes
// and counts usage.
func (s *Service) doubanThrottle() {
	rate := settings.Int(s.holder, "doubanRatePerMin")
	window := settings.Int(s.holder, "doubanWindow")
	if rate > 0 && window > 0 {
		interval := time.Duration(window) * time.Minute / time.Duration(rate)
		s.doubanMu.Lock()
		if d := time.Since(s.doubanLast); d < interval {
			time.Sleep(interval - d)
		}
		s.doubanLast = time.Now()
		s.doubanMu.Unlock()
	}
	settings.RecordUsage(s.holder, "douban")
}

func mdblistBase() string {
	if v := os.Getenv("HEHE_MDBLIST_BASE"); v != "" {
		return strings.TrimSuffix(v, "/")
	}
	return "https://api.mdblist.com"
}

func (s *Service) getJSON(u string, out any) error {
	return s.getJSONClient(s.client, u, out)
}

func (s *Service) getJSONClient(client *http.Client, u string, out any) error {
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0 Safari/537.36")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, resp.Body)
		return fmt.Errorf("http %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// --- Douban ---

type doubanSuggest struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Year  string `json:"year"`
	Type  string `json:"type"`
}

type doubanAbstract struct {
	Subject struct {
		Rate string `json:"rate"`
	} `json:"subject"`
}

// DoubanRating searches Douban by title (+year) and returns (subjectID, rating).
func (s *Service) DoubanRating(title string, year int, isTV bool) (string, float64, error) {
	var list []doubanSuggest
	u := s.doubanBase() + "/j/search_suggest?q=" + url.QueryEscape(title)
	s.doubanThrottle()
	if err := s.getJSONClient(s.doubanClient(), u, &list); err != nil {
		return "", 0, err
	}
	var pick *doubanSuggest
	for i := range list {
		c := &list[i]
		if isTV && c.Type != "tv" {
			continue
		}
		if !isTV && c.Type == "tv" {
			continue
		}
		if year > 0 && c.Year != "" && c.Year != strconv.Itoa(year) {
			continue
		}
		pick = c
		break
	}
	if pick == nil && len(list) > 0 {
		pick = &list[0]
	}
	if pick == nil {
		return "", 0, fmt.Errorf("douban: no match")
	}
	var abs doubanAbstract
	u = s.doubanBase() + "/j/subject_abstract?subject_id=" + url.QueryEscape(pick.ID)
	s.doubanThrottle()
	if err := s.getJSONClient(s.doubanClient(), u, &abs); err != nil {
		return pick.ID, 0, err
	}
	rating, _ := strconv.ParseFloat(abs.Subject.Rate, 64)
	return pick.ID, rating, nil
}

// --- MDBList ---

type mdblistResp struct {
	Ratings []struct {
		Source string  `json:"source"`
		Value  float64 `json:"value"`
		Score  float64 `json:"score"`
	} `json:"ratings"`
}

// MDBListRating fetches the MDBList score (0-10) for a TMDB id.
func (s *Service) MDBListRating(tmdbID string, isTV bool) (float64, error) {
	key := s.MDBListKey()
	if key == "" {
		return 0, fmt.Errorf("mdblist api key not configured")
	}
	if limit := settings.Int(s.holder, "mdblistDailyLimit"); limit > 0 &&
		settings.UsageToday(s.holder, "mdblist") >= limit {
		return 0, fmt.Errorf("mdblist daily limit reached (%d)", limit)
	}
	settings.RecordUsage(s.holder, "mdblist")
	kind := "movie"
	if isTV {
		kind = "show"
	}
	u := fmt.Sprintf("%s/tmdb/%s/%s?apikey=%s", mdblistBase(), kind, url.PathEscape(tmdbID), url.QueryEscape(key))
	var resp mdblistResp
	if err := s.getJSONClient(settings.HTTPClient(s.holder, 20*time.Second, ""), u, &resp); err != nil {
		return 0, err
	}
	for _, r := range resp.Ratings {
		if r.Source == "mdblist" {
			if r.Score > 0 {
				return r.Score, nil
			}
			return r.Value, nil
		}
	}
	return 0, fmt.Errorf("mdblist: no score")
}

// FetchForItem refreshes external ratings for one item. Returns what was updated.
func (s *Service) FetchForItem(it library.Item) (map[string]any, error) {
	isTV := it.Type == "series"
	out := map[string]any{}
	var firstErr error
	// Douban refresh gating: items already carrying a douban score
	// refresh on the longer stable interval; others on
	// max(ratingsRefreshDays, doubanRefreshDays). 0 = always.
	doubanDue := true
	if updated := s.lib.RatingsUpdatedAt(it.ID); updated > 0 {
		days := settings.Int(s.holder, "doubanRefreshDays")
		if r := settings.Int(s.holder, "ratingsRefreshDays"); r > days {
			days = r
		}
		if it.DoubanRating > 0 {
			if stable := settings.Int(s.holder, "doubanStableRefreshDays"); stable > days {
				days = stable
			}
		}
		if days > 0 && time.Since(time.Unix(updated, 0)) < time.Duration(days)*24*time.Hour {
			doubanDue = false
		}
	}
	if s.DoubanEnabled() && doubanDue {
		id, rating, err := s.DoubanRating(it.Name, it.Year, isTV)
		if err != nil {
			firstErr = err
		} else {
			out["douban_id"] = id
			out["douban_rating"] = rating
			s.lib.SetRatings(it.ID, &rating, nil, &id)
		}
	}
	if s.MDBListKey() != "" && it.TmdbID != "" {
		rating, err := s.MDBListRating(it.TmdbID, isTV)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
		} else {
			out["mdblist_rating"] = rating
			s.lib.SetRatings(it.ID, nil, &rating, nil)
		}
	}
	if len(out) == 0 && firstErr != nil {
		return out, firstErr
	}
	return out, nil
}

// FetchLibrary refreshes ratings for all rated items in a library (0 = all).
func (s *Service) FetchLibrary(libraryID int64, progress func(done, total, ok, failed int)) (ok, failed int, err error) {
	if settings.Paused(s.holder, "pauseToolRefresh") {
		return 0, 0, fmt.Errorf("tool refresh paused (pauseToolRefresh)")
	}
	items, err := s.lib.ItemsNeedingRatings(libraryID)
	if err != nil {
		return 0, 0, err
	}
	// Skip items refreshed inside ratingsRefreshDays (0 = always).
	if days := settings.Int(s.holder, "ratingsRefreshDays"); days > 0 {
		kept := items[:0]
		for _, it := range items {
			if updated := s.lib.RatingsUpdatedAt(it.ID); updated > 0 &&
				time.Since(time.Unix(updated, 0)) < time.Duration(days)*24*time.Hour {
				continue
			}
			kept = append(kept, it)
		}
		items = kept
	}
	for i, it := range items {
		if settings.Paused(s.holder, "pauseToolRefresh") {
			break // stop claiming; in-flight item already finished
		}
		if _, err := s.FetchForItem(it); err != nil {
			failed++
			s.log.Warn("ratings fetch failed", "item", it.ID, "err", err)
		} else {
			ok++
		}
		if progress != nil {
			progress(i+1, len(items), ok, failed)
		}
		time.Sleep(300 * time.Millisecond)
	}
	return ok, failed, nil
}
