package scrape

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"hehe-emby/internal/library"
	"hehe-emby/internal/settings"
	"hehe-emby/internal/store"
)

// Settings keys.
const (
	SettingAPIKey    = "tmdb_api_key"
	SettingLanguage  = "tmdb_language"
	SettingBaseURL   = "tmdb_base_url"
	SettingImageBase = "tmdb_image_base"
	SettingFFprobe   = "ffprobe_enabled"
	DefaultLanguage  = "zh-CN"
	maxCast          = 20
	maxDirectors     = 3
)

// Service scrapes metadata for library items.
type Service struct {
	holder      *store.Holder
	lib         *library.Service
	metadataDir string
	log         *slog.Logger
	now         func() time.Time // injectable clock (backoff tests)

	statsMu      sync.Mutex
	queued       int
	running      int
	done         int // cumulative since process start
	failed       int // cumulative since process start
	probeRunning int

	// Batch 3: STRM probe circuit breaker + completion rate windows.
	breaker    *strmBreaker
	scrapeRate *rateRing
	probeRate  *rateRing

	// personCache memoizes successful TMDB person-detail lookups
	// (external ids + profile path) by TMDB person id for the process
	// lifetime, so a prolific actor is fetched once, not per title.
	personMu    sync.Mutex
	personCache map[int]personEnrichment
}

// personEnrichment is what a TMDB person detail adds over a credits
// entry: the external id set and a profile path fallback.
type personEnrichment struct {
	providerIDs  map[string]string
	profilePath  string
	birthday     string
	deathday     string
	placeOfBirth string
}

// NewService builds the scrape service. Downloaded images go under
// metadataDir (inside the config dir, never into media directories).
func NewService(h *store.Holder, lib *library.Service, metadataDir string, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	svc := &Service{holder: h, lib: lib, metadataDir: metadataDir, log: log.With("module", "scrape"), now: time.Now}
	svc.breaker = newStrmBreaker(svc.now)
	svc.scrapeRate = &rateRing{now: svc.now}
	svc.probeRate = &rateRing{now: svc.now}
	return svc
}

// Configured reports whether a TMDB API key is set.
func (s *Service) Configured() bool {
	return settings.Str(s.holder, "tmdbApiKey") != ""
}

// FFprobeEnabled reports the ffprobe toggle (default on when binary exists).
func (s *Service) FFprobeEnabled() bool {
	return settings.Bool(s.holder, "ffprobeEnabled") && FFprobeAvailable()
}

func (s *Service) client() *Client {
	return s.clientFor(0)
}

// clientFor builds a TMDB client from the library's effective
// options (batch 2): metadataLanguage (options > legacy
// scrape_language > global tmdb_language > zh-CN), metadataCountry
// as region, imageLanguage for artwork requests. The title language
// is applied at apply time (see titleLanguageFor).
func (s *Service) clientFor(libraryID int64) *Client {
	c := NewClientWithBases(
		settings.Str(s.holder, "tmdbApiKey"),
		settings.Str(s.holder, "language"),
		settings.Str(s.holder, "tmdbApiUrl"),
		settings.Str(s.holder, "tmdbImageUrl"),
	)
	c.holder = s.holder
	c.includeAdult = settings.Bool(s.holder, "includeAdult")
	if rate := settings.Int(s.holder, "tmdbRateLimit"); rate > 0 {
		c.minInterval = 10 * time.Second / time.Duration(rate)
	}
	c.http = settings.HTTPClient(s.holder, 30*time.Second, "")
	// Global defaults (batch 3); per-library options override below.
	c.region = settings.Str(s.holder, "country")
	c.imageLanguage = settings.Str(s.holder, "imageLanguage")
	if libraryID > 0 {
		if lib, err := s.lib.GetLibrary(libraryID); err == nil {
			eff := lib.EffectiveOptions
			c.language = eff.MetadataLanguage
			if eff.MetadataCountry != "" {
				c.region = eff.MetadataCountry
			}
			// EffectiveOptions resolves imageLanguage follow -> the
			// metadata language; a global imageLanguage only applies
			// when the library did not pin its own (raw option empty
			// or follow).
			if lib.Options.ImageLanguage != "" && lib.Options.ImageLanguage != "follow" {
				c.imageLanguage = eff.ImageLanguage
			} else if c.imageLanguage == "" {
				c.imageLanguage = eff.ImageLanguage
			}
		}
	}
	return c
}

// titleLanguageFor returns the library's effective title language
// when it differs from the metadata language ("" = same, no extra
// fetch needed).
func (s *Service) titleLanguageFor(libraryID int64, c *Client) string {
	langs := s.titleLanguagesFor(libraryID, c)
	if len(langs) > 0 {
		return langs[0]
	}
	return ""
}

// titleLanguagesFor returns the ordered title languages to try when
// they differ from the metadata language: library option first, then
// the global titleLanguage, then the global titleLanguages list.
func (s *Service) titleLanguagesFor(libraryID int64, c *Client) []string {
	var out []string
	seen := map[string]bool{c.language: true, "": true}
	add := func(l string) {
		if !seen[l] {
			seen[l] = true
			out = append(out, l)
		}
	}
	if lib, err := s.lib.GetLibrary(libraryID); err == nil && lib.Options.TitleLanguage != "" {
		add(lib.Options.TitleLanguage)
	}
	add(settings.Str(s.holder, "titleLanguage"))
	for _, l := range settings.List(s.holder, "titleLanguages") {
		add(l)
	}
	return out
}

// Result summarizes one item scrape.
type Result struct {
	Matched bool   `json:"matched"`
	Name    string `json:"name,omitempty"`
	TmdbID  string `json:"tmdb_id,omitempty"`
	// NeedsReview: a search candidate existed but scored below the
	// confidence threshold, so nothing was applied; the candidate is
	// recorded on the item for manual identification.
	NeedsReview     bool    `json:"needs_review,omitempty"`
	Score           float64 `json:"score,omitempty"`
	CandidateTmdbID string  `json:"candidate_tmdb_id,omitempty"`
	CandidateName   string  `json:"candidate_name,omitempty"`
	NextRetryAt     int64   `json:"next_retry_at,omitempty"`
	// EpisodesBackfilled counts episodes that received metadata in an
	// already-matched series without a full series rescrape.
	EpisodesBackfilled int `json:"episodes_backfilled,omitempty"`
}

// recordMiss persists the backoff schedule (and review candidate, when
// given) after an unmatched/failed attempt and returns the next retry
// time. detail carries the attempt count from before this attempt.
func (s *Service) recordMiss(detail *library.ItemDetail, candidate *SearchResult, score float64) int64 {
	attempts := detail.ScrapeAttempts + 1
	next := s.now().Add(backoffDelay(attempts)).Unix()
	candID, candName := "", ""
	if candidate != nil {
		candID = strconv.Itoa(candidate.ID)
		candName = candidate.DisplayTitle()
	}
	if err := s.lib.RecordScrapeMiss(detail.ID, candID, candName, score, next); err != nil {
		s.log.Warn("record scrape miss failed", "item", detail.ID, "err", err)
	}
	return next
}

// ScrapeItem scrapes one item (movie/series; season/episode go through the
// parent series). Already-scraped items are skipped unless force is set,
// except that a matched series with new unscraped episodes gets an
// episode-metadata backfill. A direct call is a manual rescrape: it
// always runs, ignoring the unmatched backoff schedule (scheduled and
// library runs filter by next_retry_at before queueing).
func (s *Service) ScrapeItem(itemID int64, force bool) (*Result, error) {
	if !s.Configured() {
		return nil, fmt.Errorf("TMDB API key not configured (set it in admin settings)")
	}
	detail, err := s.lib.GetItem(itemID, 0)
	if err != nil {
		return nil, err
	}
	if detail.Locked {
		return nil, fmt.Errorf("item is locked; unlock it before scraping")
	}
	c := s.clientFor(detail.LibraryID)
	var res *Result
	switch detail.Type {
	case "movie":
		if detail.ScrapedAt > 0 && !force {
			return &Result{Matched: detail.TmdbID != "", Name: detail.Name, TmdbID: detail.TmdbID}, nil
		}
		res, err = s.scrapeMovie(c, detail, force, 0)
	case "series":
		if detail.ScrapedAt > 0 && !force {
			if detail.TmdbID != "" && s.lib.SeriesHasUnscrapedEpisodes(detail.ID) {
				res, err = s.backfillEpisodes(c, detail)
				break
			}
			// retryExternalEpisodeTitles: re-fetch titles for
			// episodes stuck with generic "Episode N" names even
			// though the series is already matched.
			if detail.TmdbID != "" && s.retryEpisodeTitlesEnabled(detail.LibraryID) {
				if n := s.genericTitleEpisodes(detail); n > 0 {
					res, err = s.retryEpisodeTitles(c, detail)
					break
				}
			}
			return &Result{Matched: detail.TmdbID != "", Name: detail.Name, TmdbID: detail.TmdbID}, nil
		}
		res, err = s.scrapeSeries(c, detail, force, 0)
	case "season", "episode":
		if detail.SeriesID > 0 {
			return s.ScrapeItem(detail.SeriesID, force)
		}
		return nil, fmt.Errorf("item %d has no series", itemID)
	default:
		return nil, fmt.Errorf("unsupported item type %q", detail.Type)
	}
	if err != nil {
		// Provider/apply failure: engage the same backoff schedule so
		// scheduled runs do not hammer a permanently failing item.
		// (Unmatched/low-confidence results record their own miss.)
		s.recordMiss(detail, nil, 0)
		return nil, err
	}
	return res, nil
}

// IdentifySearch searches TMDB candidates for manual identification.
func (s *Service) IdentifySearch(itemID int64, query string, year int) ([]SearchResult, error) {
	if !s.Configured() {
		return nil, fmt.Errorf("TMDB API key not configured (set it in admin settings)")
	}
	detail, err := s.lib.GetItem(itemID, 0)
	if err != nil {
		return nil, err
	}
	if query == "" {
		query = detail.Name
	}
	if year == 0 {
		year = detail.Year
	}
	c := s.clientFor(detail.LibraryID)
	if detail.Type == "series" || detail.Type == "season" || detail.Type == "episode" {
		return c.SearchTV(query, year)
	}
	return c.SearchMovie(query, year)
}

// IdentifyApply scrapes an item with a user-chosen TMDB id.
func (s *Service) IdentifyApply(itemID int64, tmdbID int) (*Result, error) {
	if !s.Configured() {
		return nil, fmt.Errorf("TMDB API key not configured (set it in admin settings)")
	}
	detail, err := s.lib.GetItem(itemID, 0)
	if err != nil {
		return nil, err
	}
	if detail.Locked {
		return nil, fmt.Errorf("item is locked; unlock it before scraping")
	}
	c := s.clientFor(detail.LibraryID)
	switch detail.Type {
	case "movie":
		return s.scrapeMovie(c, detail, true, tmdbID)
	case "series":
		return s.scrapeSeries(c, detail, true, tmdbID)
	case "season", "episode":
		if detail.SeriesID > 0 {
			return s.IdentifyApply(detail.SeriesID, tmdbID)
		}
	}
	return nil, fmt.Errorf("unsupported item type %q", detail.Type)
}

// searchMatch scores search results and returns the TMDB id to apply
// when the best candidate reaches the confidence threshold. Otherwise it
// records the miss (backoff + review candidate) and returns the
// unmatched/needs-review Result to hand back; nothing is applied.
func (s *Service) searchMatch(detail *library.ItemDetail, results []SearchResult) (int, *Result) {
	best, score := bestCandidate(results, detail.Name, detail.Year, detail.Type)
	if best == nil {
		s.log.Info("no TMDB match", "item", detail.Name)
		next := s.recordMiss(detail, nil, 0)
		return 0, &Result{Matched: false, Name: detail.Name, NextRetryAt: next}
	}
	if score < s.MatchThreshold() {
		s.log.Info("low-confidence TMDB match not applied", "item", detail.Name,
			"candidate", best.DisplayTitle(), "candidate_tmdb", best.ID, "score", score)
		next := s.recordMiss(detail, best, score)
		return 0, &Result{Matched: false, Name: detail.Name, NeedsReview: true,
			Score: score, CandidateTmdbID: strconv.Itoa(best.ID),
			CandidateName: best.DisplayTitle(), NextRetryAt: next}
	}
	return best.ID, nil
}

func yearOf(date string) int {
	if len(date) >= 4 {
		y, _ := strconv.Atoi(date[:4])
		return y
	}
	return 0
}

func (s *Service) scrapeMovie(c *Client, detail *library.ItemDetail, force bool, forceTMDBID int) (*Result, error) {
	tmdbID := forceTMDBID
	if tmdbID == 0 && detail.TmdbID != "" {
		tmdbID, _ = strconv.Atoi(detail.TmdbID)
	}
	if tmdbID == 0 {
		results, err := c.SearchMovie(detail.Name, detail.Year)
		if err != nil {
			return nil, err
		}
		var miss *Result
		if tmdbID, miss = s.searchMatch(detail, results); miss != nil {
			return miss, nil
		}
	}
	md, err := c.MovieDetails(tmdbID)
	if err != nil {
		return nil, err
	}
	for _, tl := range s.titleLanguagesFor(detail.LibraryID, c) {
		if td, err := c.withLanguage(tl).MovieDetails(tmdbID); err == nil && td.Title != "" {
			md.Title = td.Title
			break
		}
	}
	poster, backdrops := s.fetchArtwork(c, "movie", tmdbID, md.PosterPath, md.BackdropPath)
	data := library.ScrapeData{
		Name:         md.Title,
		OriginalName: md.OriginalTitle,
		Overview:     md.Overview,
		PremiereDate: md.ReleaseDate,
		TmdbID:       strconv.Itoa(md.ID),
		ImdbID:       md.ImdbID,
		Year:         yearOf(md.ReleaseDate),
		Rating:       md.VoteAverage,
		Genres:       names(md.Genres),
		Studios:      names(md.ProductionCompanies),
		People:       s.people(c, md.Credits),
		Force:        force,
	}
	data.Images, data.ExtraImages = s.images(c, detail, poster, backdrops)
	if len(data.Images) == 0 && settings.Bool(s.holder, "screenshotMovies") {
		if shot := s.screenshotFallback(detail); shot != "" {
			data.Images = map[string]string{"Primary": shot}
		}
	}
	if err := s.lib.ApplyScrape(detail.ID, data); err != nil {
		return nil, err
	}
	s.writeBack(detail)
	s.probeFiles(detail.Files)
	s.log.Info("scraped movie", "item", detail.ID, "name", md.Title, "tmdb", md.ID)
	return &Result{Matched: true, Name: md.Title, TmdbID: data.TmdbID}, nil
}

func (s *Service) scrapeSeries(c *Client, detail *library.ItemDetail, force bool, forceTMDBID int) (*Result, error) {
	tmdbID := forceTMDBID
	if tmdbID == 0 && detail.TmdbID != "" {
		tmdbID, _ = strconv.Atoi(detail.TmdbID)
	}
	if tmdbID == 0 {
		results, err := c.SearchTV(detail.Name, detail.Year)
		if err != nil {
			return nil, err
		}
		var miss *Result
		if tmdbID, miss = s.searchMatch(detail, results); miss != nil {
			return miss, nil
		}
	}
	td, err := c.TVDetails(tmdbID)
	if err != nil {
		return nil, err
	}
	for _, tl := range s.titleLanguagesFor(detail.LibraryID, c) {
		if xd, err := c.withLanguage(tl).TVDetails(tmdbID); err == nil && xd.Name != "" {
			td.Name = xd.Name
			break
		}
	}
	poster, backdrops := s.fetchArtwork(c, "tv", tmdbID, td.PosterPath, td.BackdropPath)
	data := library.ScrapeData{
		Name:         td.Name,
		OriginalName: td.OriginalName,
		Overview:     td.Overview,
		PremiereDate: td.FirstAirDate,
		TmdbID:       strconv.Itoa(td.ID),
		ImdbID:       td.ExternalIDs.ImdbID,
		ProviderIDs:  tvProviderIDs(td),
		Year:         yearOf(td.FirstAirDate),
		Rating:       td.VoteAverage,
		Genres:       names(td.Genres),
		Studios:      names(td.Networks),
		People:       s.people(c, td.Credits),
		Force:        force,
	}
	data.Images, data.ExtraImages = s.images(c, detail, poster, backdrops)
	if err := s.lib.ApplyScrape(detail.ID, data); err != nil {
		return nil, err
	}
	s.writeBack(detail)

	// Seasons + episodes.
	for _, season := range detail.Children {
		sd, err := c.SeasonDetails(tmdbID, season.SeasonNumber)
		if err != nil {
			s.log.Warn("season fetch failed", "series", detail.ID, "season", season.SeasonNumber, "err", err)
			continue
		}
		if sd.PosterPath != "" {
			seasonDetail, _ := s.lib.GetItem(season.ID, 0)
			imgs, _ := s.images(c, seasonDetail, sd.PosterPath, nil)
			s.lib.ApplyScrape(season.ID, library.ScrapeData{Images: imgs, Force: force})
		}
		s.applySeasonEpisodes(c, detail, season, sd, false, force)
	}
	s.log.Info("scraped series", "item", detail.ID, "name", td.Name, "tmdb", td.ID)
	return &Result{Matched: true, Name: td.Name, TmdbID: data.TmdbID}, nil
}

// applySeasonEpisodes writes episode title/overview/air date/still from
// one season response. With onlyUnscraped, episodes that already have
// metadata are left untouched. Returns how many episodes were updated
// and how many considered episodes had no TMDB counterpart.
func (s *Service) applySeasonEpisodes(c *Client, series *library.ItemDetail, season library.Item, sd *SeasonDetails, onlyUnscraped, force bool) (updated, missing int) {
	seasonDetail, err := s.lib.GetItem(season.ID, 0)
	if err != nil {
		return 0, 0
	}
	byNum := map[int]Episode{}
	for _, ep := range sd.Episodes {
		byNum[ep.EpisodeNumber] = ep
	}
	for _, epItem := range seasonDetail.Children {
		if onlyUnscraped && epItem.ScrapedAt > 0 {
			continue
		}
		ep, ok := byNum[epItem.EpisodeNumber]
		if !ok {
			missing++
			continue
		}
		s.lib.UpdateEpisodeMeta(epItem.ID, ep.Name, ep.Overview, ep.AirDate)
		if still := s.episodeStill(c, epItem, ep); still != "" {
			s.lib.ApplyScrape(epItem.ID, library.ScrapeData{
				Images: map[string]string{"Primary": still}, Force: force,
			})
		}
		s.writeBackItem(epItem.ID, series.LibraryID)
		updated++
	}
	return updated, missing
}

// backfillEpisodes scrapes metadata for new episodes of an
// already-matched series: only seasons containing unscraped episodes
// are fetched, and the series itself (title/people/images) is not
// rescraped. Episodes with no TMDB counterpart yet engage the backoff
// schedule on the series so scheduled runs do not refetch every time.
func (s *Service) backfillEpisodes(c *Client, detail *library.ItemDetail) (*Result, error) {
	tmdbID, _ := strconv.Atoi(detail.TmdbID)
	if tmdbID == 0 {
		return &Result{Matched: false, Name: detail.Name}, nil
	}
	updated, missing := 0, 0
	for _, season := range detail.Children {
		seasonDetail, err := s.lib.GetItem(season.ID, 0)
		if err != nil {
			continue
		}
		pending := false
		for _, ep := range seasonDetail.Children {
			if ep.ScrapedAt == 0 {
				pending = true
				break
			}
		}
		if !pending {
			continue
		}
		sd, err := c.SeasonDetails(tmdbID, season.SeasonNumber)
		if err != nil {
			return nil, err // caller records backoff on the series
		}
		if season.ScrapedAt == 0 && sd.PosterPath != "" {
			seasonDetail, _ := s.lib.GetItem(season.ID, 0)
			imgs, _ := s.images(c, seasonDetail, sd.PosterPath, nil)
			s.lib.ApplyScrape(season.ID, library.ScrapeData{Images: imgs})
		}
		u, m := s.applySeasonEpisodes(c, detail, season, sd, true, false)
		updated += u
		missing += m
	}
	if missing > 0 {
		s.recordMiss(detail, nil, 0)
	} else {
		s.lib.ClearScrapeBackoff(detail.ID)
	}
	s.log.Info("episode backfill", "series", detail.ID, "updated", updated, "missing", missing)
	return &Result{Matched: true, Name: detail.Name, TmdbID: detail.TmdbID, EpisodesBackfilled: updated}, nil
}

// retryEpisodeTitlesEnabled reports the library's
// retryExternalEpisodeTitles option.
func (s *Service) retryEpisodeTitlesEnabled(libraryID int64) bool {
	lib, err := s.lib.GetLibrary(libraryID)
	return err == nil && lib.Options.RetryExternalEpisodeTitles
}

// genericTitleEpisodes counts episodes whose name is still the
// scan-time generic "Episode N" placeholder.
func (s *Service) genericTitleEpisodes(detail *library.ItemDetail) int {
	n := 0
	for _, season := range detail.Children {
		sd, err := s.lib.GetItem(season.ID, 0)
		if err != nil {
			continue
		}
		for _, ep := range sd.Children {
			if ep.Name == fmt.Sprintf("Episode %d", ep.EpisodeNumber) {
				n++
			}
		}
	}
	return n
}

// retryEpisodeTitles re-fetches season data and applies episode
// metadata to generic-titled episodes only, at most 15 per run
// (the option's preview bound).
func (s *Service) retryEpisodeTitles(c *Client, detail *library.ItemDetail) (*Result, error) {
	tmdbID, _ := strconv.Atoi(detail.TmdbID)
	updated := 0
	for _, season := range detail.Children {
		if updated >= 15 {
			break
		}
		sd0, err := s.lib.GetItem(season.ID, 0)
		if err != nil {
			continue
		}
		pending := false
		for _, ep := range sd0.Children {
			if ep.Name == fmt.Sprintf("Episode %d", ep.EpisodeNumber) {
				pending = true
				break
			}
		}
		if !pending {
			continue
		}
		sd, err := c.SeasonDetails(tmdbID, season.SeasonNumber)
		if err != nil {
			return nil, err
		}
		byNum := map[int]Episode{}
		for _, ep := range sd.Episodes {
			byNum[ep.EpisodeNumber] = ep
		}
		for _, epItem := range sd0.Children {
			if updated >= 15 {
				break
			}
			if epItem.Name != fmt.Sprintf("Episode %d", epItem.EpisodeNumber) {
				continue
			}
			ep, ok := byNum[epItem.EpisodeNumber]
			if !ok || ep.Name == "" {
				continue
			}
			s.lib.UpdateEpisodeMeta(epItem.ID, ep.Name, ep.Overview, ep.AirDate)
			s.writeBackItem(epItem.ID, detail.LibraryID)
			updated++
		}
	}
	s.log.Info("episode title retry", "series", detail.ID, "updated", updated)
	return &Result{Matched: true, Name: detail.Name, TmdbID: detail.TmdbID, EpisodesBackfilled: updated}, nil
}

// writeBack writes the NFO next to the media in normal mode (readonly
// libraries never get writes into media directories).
func (s *Service) writeBack(detail *library.ItemDetail) {
	s.writeBackItem(detail.ID, detail.LibraryID)
}

func (s *Service) writeBackItem(itemID, libraryID int64) {
	lib, err := s.lib.GetLibrary(libraryID)
	if err != nil || lib.Mode != "normal" {
		return
	}
	if err := s.lib.WriteNFOForItem(itemID); err != nil {
		s.log.Warn("NFO write-back failed", "item", itemID, "err", err)
	}
}

// fetchArtwork swaps in textless (no-language) poster art when TMDB
// has it and collects up to maxBackdrops backdrop paths (textless
// first, then best-voted). Falls back to the detail paths on failure.
func (s *Service) fetchArtwork(c *Client, kind string, tmdbID int, poster, backdrop string) (string, []string) {
	maxBackdrops := settings.Int(s.holder, "maxBackdrops")
	imgs, err := c.Images(kind, tmdbID)
	if err != nil {
		if backdrop != "" && maxBackdrops > 0 {
			return poster, []string{backdrop}
		}
		return poster, nil
	}
	if p := PickTextless(imgs.Posters); p != "" {
		poster = p
	}
	if maxBackdrops <= 0 {
		return poster, nil
	}
	sorted := append([]ImageInfo{}, imgs.Backdrops...)
	sort.SliceStable(sorted, func(i, j int) bool {
		ti := sorted[i].ISO639 == nil || *sorted[i].ISO639 == ""
		tj := sorted[j].ISO639 == nil || *sorted[j].ISO639 == ""
		if ti != tj {
			return ti
		}
		return sorted[i].VoteAvg*100+float64(sorted[i].VoteCount) > sorted[j].VoteAvg*100+float64(sorted[j].VoteCount)
	})
	var backdrops []string
	seen := map[string]bool{}
	for _, b := range sorted {
		if b.FilePath == "" || seen[b.FilePath] {
			continue
		}
		seen[b.FilePath] = true
		backdrops = append(backdrops, b.FilePath)
		if len(backdrops) >= maxBackdrops {
			break
		}
	}
	if len(backdrops) == 0 && backdrop != "" {
		backdrops = []string{backdrop}
	}
	return poster, backdrops
}

// episodeStill returns the episode thumb: TMDB still download
// (downloadThumb) and/or ffmpeg screenshot (screenshotEpisodes),
// ordered by screenshotReplaceWithTmdb. Link image mode stores the
// remote still URL instead of downloading. Returns path/URL or "".
func (s *Service) episodeStill(c *Client, epItem library.Item, ep Episode) string {
	download := func() string {
		if ep.StillPath == "" || !settings.Bool(s.holder, "downloadThumb") {
			return ""
		}
		if settings.Str(s.holder, "imageMode") == "link" {
			return c.ImageURL(ep.StillPath, s.imageSize())
		}
		dir := filepath.Join(s.metadataDir, "items", strconv.FormatInt(epItem.ID, 10))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return ""
		}
		dest := filepath.Join(dir, "still.jpg")
		if err := c.DownloadImage(ep.StillPath, s.imageSize(), dest); err != nil {
			s.log.Warn("still download failed", "item", epItem.ID, "err", err)
			return ""
		}
		return dest
	}
	shot := func() string {
		if !settings.Bool(s.holder, "screenshotEpisodes") {
			return ""
		}
		detail, err := s.lib.GetItem(epItem.ID, 0)
		if err != nil {
			return ""
		}
		return s.screenshotFallback(detail)
	}
	if settings.Bool(s.holder, "screenshotReplaceWithTmdb") {
		if v := download(); v != "" {
			return v
		}
		return shot()
	}
	if v := shot(); v != "" {
		return v
	}
	return download()
}

// imageSize is the configured TMDB image size segment.
func (s *Service) imageSize() string {
	if v := settings.Str(s.holder, "imageSize"); v != "" {
		return v
	}
	return "original"
}

// screenshotFallback grabs one frame from the item's first file at
// the configured position (screenshotSeconds, else
// screenshotPercent of duration), scaled to screenshotMaxWidth.
// STRM targets only when screenshotStrm is on.
func (s *Service) screenshotFallback(detail *library.ItemDetail) string {
	if detail == nil || len(detail.Files) == 0 || !FFmpegAvailable() {
		return ""
	}
	f := detail.Files[0]
	src := f.Path
	if f.IsStrm {
		if !settings.Bool(s.holder, "screenshotStrm") || f.StrmTarget == "" {
			return ""
		}
		src = f.StrmTarget
	}
	dir := filepath.Join(s.metadataDir, "items", strconv.FormatInt(detail.ID, 10))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return ""
	}
	dest := filepath.Join(dir, "still.jpg")
	// Probe first when duration is unknown so the seek lands inside.
	if library.RuntimeTicks(f) == 0 && s.FFprobeEnabled() && !f.IsStrm {
		if raw, bitrate, err := ProbeFileTimeout(f.Path, s.probeTimeout()); err == nil {
			s.lib.SetFileMediainfo(f.ID, raw, bitrate)
			f.MediainfoJSON = raw
		}
	}
	at := 30.0
	if sec := settings.Int(s.holder, "screenshotSeconds"); sec > 0 {
		at = float64(sec)
	} else if rt := library.RuntimeTicks(f); rt > 0 {
		dur := float64(rt) / 1e7
		at = dur * float64(settings.Int(s.holder, "screenshotPercent")) / 100
		if at < 1 {
			at = dur * 0.5
		}
		if at >= dur {
			at = dur * 0.5
		}
	}
	release := settings.FFmpegAcquire(s.holder)
	err := ScreenshotScaled(src, at, dest, settings.Int(s.holder, "screenshotMaxWidth"))
	release()
	if err != nil {
		s.log.Warn("screenshot failed", "item", detail.ID, "err", err)
		return ""
	}
	return dest
}

// probeTimeout is the configured ffprobe timeout.
func (s *Service) probeTimeout() time.Duration {
	sec := settings.Int(s.holder, "probeTimeoutSec")
	if sec <= 0 {
		sec = 30
	}
	return time.Duration(sec) * time.Second
}

func names(in []Named) []string {
	out := []string{}
	for _, n := range in {
		if n.Name != "" {
			out = append(out, n.Name)
		}
	}
	return out
}

// people converts credits to ScrapedPerson, enriching each entry with
// external ids from the TMDB person detail and downloading profile
// images keyed by external id.
func (s *Service) people(c *Client, credits Credits) []library.ScrapedPerson {
	cast := append([]CastMember{}, credits.Cast...)
	sort.Slice(cast, func(i, j int) bool { return cast[i].Order < cast[j].Order })
	if limit := settings.Int(s.holder, "maxCast"); limit > 0 && len(cast) > limit {
		cast = cast[:limit]
	}
	out := []library.ScrapedPerson{}
	for _, m := range cast {
		out = append(out, s.scrapedPerson(c, m.Name, m.ID, m.ProfilePath, "Actor", m.Character))
	}
	directors := 0
	for _, m := range credits.Crew {
		if m.Job != "Director" || directors >= maxDirectors {
			continue
		}
		directors++
		out = append(out, s.scrapedPerson(c, m.Name, m.ID, m.ProfilePath, "Director", ""))
	}
	return out
}

func (s *Service) scrapedPerson(c *Client, name string, tmdbID int, profilePath, role, character string) library.ScrapedPerson {
	ids, profile, bio := s.enrichPerson(c, tmdbID, profilePath)
	return library.ScrapedPerson{
		Name: name, TmdbID: ids["tmdb"], ImdbID: ids["imdb"], ProviderIDs: ids,
		Role: role, Character: character,
		ImagePath:    s.personImage(c, ids, profile),
		Birthday:     bio.birthday,
		Deathday:     bio.deathday,
		PlaceOfBirth: bio.placeOfBirth,
	}
}

// tvProviderIDs is the series external-id set (tmdb/imdb/tvdb).
func tvProviderIDs(td *TVDetails) map[string]string {
	ids := map[string]string{}
	if td.ID > 0 {
		ids["tmdb"] = strconv.Itoa(td.ID)
	}
	if td.ExternalIDs.ImdbID != "" {
		ids["imdb"] = td.ExternalIDs.ImdbID
	}
	if td.ExternalIDs.TvdbID > 0 {
		ids["tvdb"] = strconv.Itoa(td.ExternalIDs.TvdbID)
	}
	return ids
}

// enrichPerson returns the full external id set for a credits entry.
// Credits only carry the TMDB id, so the IMDb id (and wikidata etc.)
// come from /person/{id}; the fetch is skipped when the stored person
// already has an IMDb id, and successful fetches are cached for the
// process. A failed fetch is non-fatal: the TMDB id alone still
// identifies the person, and the next scrape retries the detail.
func (s *Service) enrichPerson(c *Client, tmdbID int, profilePath string) (map[string]string, string, personEnrichment) {
	ids := map[string]string{}
	if tmdbID > 0 {
		ids["tmdb"] = strconv.Itoa(tmdbID)
	}
	if tmdbID <= 0 {
		return ids, profilePath, personEnrichment{}
	}
	if known, err := s.lib.PersonByProviderID("tmdb", ids["tmdb"]); err == nil && known.ImdbID != "" && known.Birthday != "" {
		for k, v := range known.ProviderIDs {
			ids[k] = v
		}
		return ids, profilePath, personEnrichment{
			birthday: known.Birthday, deathday: known.Deathday, placeOfBirth: known.PlaceOfBirth,
		}
	}
	if !settings.Bool(s.holder, "peopleOnline") {
		return ids, profilePath, personEnrichment{}
	}
	s.personMu.Lock()
	cached, ok := s.personCache[tmdbID]
	s.personMu.Unlock()
	if !ok {
		detail, err := c.PersonDetails(tmdbID)
		if err != nil {
			s.log.Warn("person detail fetch failed", "tmdb", tmdbID, "err", err)
			return ids, profilePath, personEnrichment{}
		}
		cached = personEnrichment{providerIDs: detail.ExternalIDs.ProviderIDs(), profilePath: detail.ProfilePath,
			birthday: detail.Birthday, deathday: detail.Deathday, placeOfBirth: detail.PlaceOfBirth}
		if detail.ImdbID != "" {
			cached.providerIDs["imdb"] = detail.ImdbID
		}
		s.personMu.Lock()
		if s.personCache == nil {
			s.personCache = map[int]personEnrichment{}
		}
		s.personCache[tmdbID] = cached
		s.personMu.Unlock()
	}
	for k, v := range cached.providerIDs {
		ids[k] = v
	}
	if profilePath == "" {
		profilePath = cached.profilePath
	}
	return ids, profilePath, cached
}

// personImage downloads a profile image to a file keyed by external
// id (people/<tmdb>.jpg, falling back to people/imdb-<id>.jpg), so
// homonyms never share an avatar file and re-scrapes reuse it.
func (s *Service) personImage(c *Client, ids map[string]string, profilePath string) string {
	if profilePath == "" || !settings.Bool(s.holder, "peopleAuto") {
		return ""
	}
	if settings.Str(s.holder, "imageMode") == "link" {
		return c.ImageURL(profilePath, "w185")
	}
	key := ids["tmdb"]
	if key == "" && ids["imdb"] != "" {
		key = "imdb-" + ids["imdb"]
	}
	if key == "" {
		return ""
	}
	// External ids are provider-controlled strings; keep the file
	// name to a safe alphabet.
	key = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '-'
	}, key)
	dir := settings.Str(s.holder, "embyPeopleDir")
	if dir == "" {
		dir = filepath.Join(s.metadataDir, "people")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return ""
	}
	dest := filepath.Join(dir, key+".jpg")
	if _, err := os.Stat(dest); err == nil {
		return dest
	}
	if err := c.DownloadImage(profilePath, "w185", dest); err != nil {
		s.log.Warn("person image download failed", "person", key, "err", err)
		return ""
	}
	return dest
}

// images materializes poster + backdrops for an item: download mode
// fetches files (imageConcurrency parallel, metadataSave location),
// link mode stores remote URLs. Returns primary images and extra
// backdrops beyond the first.
func (s *Service) images(c *Client, detail *library.ItemDetail, posterPath string, backdropPaths []string) (map[string]string, map[string][]string) {
	out := map[string]string{}
	var extra map[string][]string
	if detail == nil {
		return out, nil
	}
	type job struct {
		typ, tmdbPath, fileName string
		extra                   bool
	}
	var jobs []job
	if posterPath != "" {
		jobs = append(jobs, job{"Primary", posterPath, "poster.jpg", false})
	}
	for i, bp := range backdropPaths {
		name := "backdrop.jpg"
		if i > 0 {
			name = "backdrop" + strconv.Itoa(i) + ".jpg"
		}
		jobs = append(jobs, job{"Backdrop", bp, name, i > 0})
	}
	if len(jobs) == 0 {
		return out, nil
	}
	if settings.Str(s.holder, "imageMode") == "link" {
		for _, j := range jobs {
			u := c.ImageURL(j.tmdbPath, s.imageSize())
			if j.extra {
				if extra == nil {
					extra = map[string][]string{}
				}
				extra[j.typ] = append(extra[j.typ], u)
			} else {
				out[j.typ] = u
			}
		}
		return out, extra
	}
	dir := filepath.Join(s.metadataDir, "items", strconv.FormatInt(detail.ID, 10))
	if settings.Str(s.holder, "metadataSave") == "media" && len(detail.Files) > 0 && !detail.Files[0].IsStrm {
		if lib, err := s.lib.GetLibrary(detail.LibraryID); err == nil && lib.Mode == "normal" {
			dir = filepath.Dir(detail.Files[0].Path)
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return out, nil
	}
	conc := settings.Int(s.holder, "imageConcurrency")
	if conc < 1 {
		conc = 1
	}
	sem := make(chan struct{}, conc)
	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, j := range jobs {
		wg.Add(1)
		go func(j job) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			dest := filepath.Join(dir, j.fileName)
			if err := c.DownloadImage(j.tmdbPath, s.imageSize(), dest); err != nil {
				s.log.Warn("image download failed", "item", detail.ID, "type", j.typ, "err", err)
				return
			}
			mu.Lock()
			if j.extra {
				if extra == nil {
					extra = map[string][]string{}
				}
				extra[j.typ] = append(extra[j.typ], dest)
			} else {
				out[j.typ] = dest
			}
			mu.Unlock()
		}(j)
	}
	wg.Wait()
	return out, extra
}

// probeFiles fills mediainfo for files that lack it (when ffprobe
// enabled and probing not paused). STRM files go through the STRM
// probe path when strmProbe is on.
func (s *Service) probeFiles(files []library.ItemFile) {
	if !s.FFprobeEnabled() || settings.Paused(s.holder, "pauseProbe") {
		return
	}
	for _, f := range files {
		if f.MediainfoJSON != "" {
			continue
		}
		if f.IsStrm && !settings.Bool(s.holder, "strmProbe") {
			continue
		}
		s.ProbeFile(f)
	}
}

// ProbeFile probes one file and stores the result. STRM files probe
// their target URL through the circuit breaker with retries;
// failures are recorded for the probe-failure list, successes clear
// any prior record and run export/chapter-marker side effects.
func (s *Service) ProbeFile(f library.ItemFile) bool {
	target := f.Path
	if f.IsStrm {
		if f.StrmTarget == "" {
			return false
		}
		target = f.StrmTarget
		if !s.breaker.admit() {
			s.log.Info("strm probe skipped: breaker open", "path", f.Path)
			return false
		}
	}
	attempts := 1
	if f.IsStrm {
		attempts += settings.Int(s.holder, "strmProbeRetries")
	}
	var raw string
	var bitrate int64
	var err error
	for i := 0; i < attempts; i++ {
		raw, bitrate, err = ProbeFileTimeout(target, s.probeTimeout())
		if err == nil {
			break
		}
	}
	s.probeRate.add()
	if err != nil {
		s.log.Warn("ffprobe failed", "path", f.Path, "err", err)
		s.lib.RecordProbeFailure(f, err.Error())
		if f.IsStrm {
			s.breaker.record(false,
				settings.Int(s.holder, "strmProbeBreakerThreshold"),
				time.Duration(settings.Int(s.holder, "strmProbeBreakerCooldownMin"))*time.Minute)
		}
		return false
	}
	if err := s.lib.SetFileMediainfo(f.ID, raw, bitrate); err != nil {
		s.log.Warn("store mediainfo failed", "path", f.Path, "err", err)
		s.lib.RecordProbeFailure(f, err.Error())
		return false
	}
	s.lib.ClearProbeFailure(f.ID)
	if f.IsStrm {
		s.breaker.record(true,
			settings.Int(s.holder, "strmProbeBreakerThreshold"),
			time.Duration(settings.Int(s.holder, "strmProbeBreakerCooldownMin"))*time.Minute)
	}
	s.exportMediainfo(f, raw)
	s.markersFromChapters(f, raw)
	return true
}

// QueueStatus is the scrape queue visibility snapshot: live pool counts
// (queued/running, cumulative done/failed since process start) merged
// with database counts (pending/waiting/needs-review/backfill/matched)
// for one library, or all libraries when libraryID is 0.
type QueueStatus struct {
	Workers int `json:"workers"`
	Queued  int `json:"queued"`
	Running int `json:"running"`
	Done    int `json:"done"`
	Failed  int `json:"failed"`
	library.ScrapeCounts
}

// Status returns the current queue snapshot.
func (s *Service) Status(libraryID int64) (QueueStatus, error) {
	counts, err := s.lib.ScrapeCounts(libraryID)
	if err != nil {
		return QueueStatus{}, err
	}
	s.statsMu.Lock()
	defer s.statsMu.Unlock()
	return QueueStatus{
		Workers: s.Workers(), Queued: s.queued, Running: s.running,
		Done: s.done, Failed: s.failed, ScrapeCounts: counts,
	}, nil
}

// runPool feeds jobs to workers honoring a dynamic concurrency
// limit and a pause switch, both re-read on every claim round:
// raising concurrency or resuming takes effect within a round,
// pausing stops new claims while in-flight work finishes. fn runs
// per job; progress (when set) receives the completed count.
func (s *Service) runPool(n int, concurrency func() int, paused func() bool, fn func(i int), progress func(done int)) {
	if n == 0 {
		return
	}
	var doneN atomic.Int64
	var wg sync.WaitGroup
	// Claim gate state, guarded so gate-check + claim + running++
	// is atomic (the concurrency bound is never exceeded).
	var claimMu sync.Mutex
	next, running := 0, 0
	workers := min(64, n)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				claimMu.Lock()
				if next >= n {
					claimMu.Unlock()
					return
				}
				limit := concurrency()
				if limit < 1 {
					limit = 1
				}
				if paused() || running >= limit {
					claimMu.Unlock()
					time.Sleep(100 * time.Millisecond)
					continue
				}
				i := next
				next++
				running++
				claimMu.Unlock()
				fn(i)
				claimMu.Lock()
				running--
				claimMu.Unlock()
				d := doneN.Add(1)
				if progress != nil {
					progress(int(d))
				}
			}
		}()
	}
	wg.Wait()
}

// ScrapeLibrary scrapes all due items of a library through the
// dynamic worker pool (scrapeConcurrency, pause scrapePaused),
// reporting progress. Unmatched items inside their backoff window
// are not queued unless force is set.
func (s *Service) ScrapeLibrary(libraryID int64, force bool, progress func(done, total, matched, failed int)) (matched, failed int, err error) {
	items, err := s.lib.ItemsNeedingScrape(libraryID, force)
	if err != nil {
		return 0, 0, err
	}
	var matchedN, failedN atomic.Int64
	var progressMu sync.Mutex
	s.statsMu.Lock()
	s.queued += len(items)
	s.statsMu.Unlock()
	s.runPool(len(items),
		func() int { return s.Workers() },
		func() bool { return settings.Paused(s.holder, "scrapePaused") },
		func(i int) {
			it := items[i]
			s.statsMu.Lock()
			s.queued--
			s.running++
			s.statsMu.Unlock()

			res, serr := s.ScrapeItem(it.ID, force)
			s.scrapeRate.add()

			s.statsMu.Lock()
			s.running--
			if serr != nil {
				s.failed++
			} else {
				s.done++
			}
			s.statsMu.Unlock()

			if serr != nil {
				failedN.Add(1)
				s.log.Warn("scrape failed", "item", it.ID, "name", it.Name, "err", serr)
			} else if res != nil && res.Matched {
				matchedN.Add(1)
			}
		},
		func(done int) {
			if progress != nil {
				progressMu.Lock()
				progress(done, len(items), int(matchedN.Load()), int(failedN.Load()))
				progressMu.Unlock()
			}
		})
	return int(matchedN.Load()), int(failedN.Load()), nil
}

// ProbeLibrary probes all files of a library lacking mediainfo:
// local files at probeConcurrency, then STRM targets at
// strmProbeConcurrency (when strmProbe is on), both gated by
// pauseProbe. Breaker-skipped STRM files count as failed.
func (s *Service) ProbeLibrary(libraryID int64, progress func(done, total, ok, failed int)) (ok, failed int, err error) {
	if !FFprobeAvailable() {
		return 0, 0, fmt.Errorf("ffprobe not found on PATH")
	}
	s.lib.PruneProbeFailures()
	files, err := s.lib.FilesNeedingProbe(libraryID)
	if err != nil {
		return 0, 0, err
	}
	var strmFiles []library.ItemFile
	if settings.Bool(s.holder, "strmProbe") {
		strmFiles, err = s.lib.StrmFilesNeedingProbe(libraryID)
		if err != nil {
			return 0, 0, err
		}
	}
	total := len(files) + len(strmFiles)
	var okN, failedN atomic.Int64
	var progressMu sync.Mutex
	report := func(done int) {
		if progress != nil {
			progressMu.Lock()
			progress(done, total, int(okN.Load()), int(failedN.Load()))
			progressMu.Unlock()
		}
	}
	probeOne := func(f library.ItemFile) {
		s.statsMu.Lock()
		s.probeRunning++
		s.statsMu.Unlock()
		if s.ProbeFile(f) {
			okN.Add(1)
		} else {
			failedN.Add(1)
		}
		s.statsMu.Lock()
		s.probeRunning--
		s.statsMu.Unlock()
	}
	s.runPool(len(files),
		func() int { return settings.Int(s.holder, "probeConcurrency") },
		func() bool { return settings.Paused(s.holder, "pauseProbe") },
		func(i int) { probeOne(files[i]) }, report)
	interval := time.Duration(settings.Int(s.holder, "strmProbeIntervalMs")) * time.Millisecond
	var lastStartMu sync.Mutex
	var lastStart time.Time
	s.runPool(len(strmFiles),
		func() int { return settings.Int(s.holder, "strmProbeConcurrency") },
		func() bool { return settings.Paused(s.holder, "pauseProbe") },
		func(i int) {
			if interval > 0 {
				lastStartMu.Lock()
				wait := time.Until(lastStart.Add(interval))
				lastStart = time.Now()
				if wait > 0 {
					lastStart = lastStart.Add(wait)
				}
				lastStartMu.Unlock()
				if wait > 0 {
					time.Sleep(wait)
				}
			}
			probeOne(strmFiles[i])
		},
		func(done int) { report(len(files) + done) })
	return int(okN.Load()), int(failedN.Load()), nil
}
