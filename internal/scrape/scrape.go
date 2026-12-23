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

	statsMu sync.Mutex
	queued  int
	running int
	done    int // cumulative since process start
	failed  int // cumulative since process start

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
	return &Service{holder: h, lib: lib, metadataDir: metadataDir, log: log.With("module", "scrape"), now: time.Now}
}

// Configured reports whether a TMDB API key is set.
func (s *Service) Configured() bool {
	key, _ := s.holder.Get().GetSetting(SettingAPIKey)
	return key != ""
}

// FFprobeEnabled reports the ffprobe toggle (default on when binary exists).
func (s *Service) FFprobeEnabled() bool {
	v, _ := s.holder.Get().GetSetting(SettingFFprobe)
	return v != "0" && FFprobeAvailable()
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
	st := s.holder.Get()
	key, _ := st.GetSetting(SettingAPIKey)
	lang, _ := st.GetSetting(SettingLanguage)
	base, _ := st.GetSetting(SettingBaseURL)
	imgBase, _ := st.GetSetting(SettingImageBase)
	c := NewClientWithBases(key, lang, base, imgBase)
	if libraryID > 0 {
		if lib, err := s.lib.GetLibrary(libraryID); err == nil {
			eff := lib.EffectiveOptions
			c.language = eff.MetadataLanguage
			c.region = eff.MetadataCountry
			c.imageLanguage = eff.ImageLanguage
		}
	}
	return c
}

// titleLanguageFor returns the library's effective title language
// when it differs from the metadata language ("" = same, no extra
// fetch needed).
func (s *Service) titleLanguageFor(libraryID int64, c *Client) string {
	lib, err := s.lib.GetLibrary(libraryID)
	if err != nil {
		return ""
	}
	if tl := lib.EffectiveOptions.TitleLanguage; tl != "" && tl != c.language {
		return tl
	}
	return ""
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
	if tl := s.titleLanguageFor(detail.LibraryID, c); tl != "" {
		if td, err := c.withLanguage(tl).MovieDetails(tmdbID); err == nil && td.Title != "" {
			md.Title = td.Title
		}
	}
	poster, backdrop := s.preferTextless(c, "movie", tmdbID, md.PosterPath, md.BackdropPath)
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
		Images:       s.images(c, detail.ID, poster, backdrop),
		Force:        force,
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
	if tl := s.titleLanguageFor(detail.LibraryID, c); tl != "" {
		if xd, err := c.withLanguage(tl).TVDetails(tmdbID); err == nil && xd.Name != "" {
			td.Name = xd.Name
		}
	}
	poster, backdrop := s.preferTextless(c, "tv", tmdbID, td.PosterPath, td.BackdropPath)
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
		Images:       s.images(c, detail.ID, poster, backdrop),
		Force:        force,
	}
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
			imgs := s.images(c, season.ID, sd.PosterPath, "")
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
			imgs := s.images(c, season.ID, sd.PosterPath, "")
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

// preferTextless swaps in textless (no-language) poster/backdrop art when
// TMDB has it; falls back to the detail paths on any failure.
func (s *Service) preferTextless(c *Client, kind string, tmdbID int, poster, backdrop string) (string, string) {
	imgs, err := c.Images(kind, tmdbID)
	if err != nil {
		return poster, backdrop
	}
	if p := PickTextless(imgs.Posters); p != "" {
		poster = p
	}
	if b := PickTextless(imgs.Backdrops); b != "" {
		backdrop = b
	}
	return poster, backdrop
}

// episodeStill downloads the TMDB still for an episode, or screenshots the
// file with ffmpeg when TMDB has none. Returns the local path ("" on failure).
func (s *Service) episodeStill(c *Client, epItem library.Item, ep Episode) string {
	dir := filepath.Join(s.metadataDir, "items", strconv.FormatInt(epItem.ID, 10))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return ""
	}
	dest := filepath.Join(dir, "still.jpg")
	if ep.StillPath != "" {
		if err := c.DownloadImage(ep.StillPath, "w780", dest); err == nil {
			return dest
		} else {
			s.log.Warn("still download failed", "item", epItem.ID, "err", err)
		}
	}
	// Screenshot fallback.
	detail, err := s.lib.GetItem(epItem.ID, 0)
	if err != nil || len(detail.Files) == 0 {
		return ""
	}
	f := detail.Files[0]
	if f.IsStrm {
		return ""
	}
	// Probe first when duration is unknown so the seek lands inside.
	if library.RuntimeTicks(f) == 0 && s.FFprobeEnabled() {
		if raw, bitrate, err := ProbeFile(f.Path); err == nil {
			s.lib.SetFileMediainfo(f.ID, raw, bitrate)
			f.MediainfoJSON = raw
		}
	}
	at := 30.0
	if rt := library.RuntimeTicks(f); rt > 0 {
		dur := float64(rt) / 1e7
		at = dur * 0.1
		if at < 1 {
			at = dur * 0.5
		}
		if at > 120 {
			at = 120
		}
		if at >= dur {
			at = dur * 0.5
		}
	}
	if err := Screenshot(f.Path, at, dest); err != nil {
		s.log.Warn("screenshot failed", "item", epItem.ID, "err", err)
		return ""
	}
	return dest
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
	if len(cast) > maxCast {
		cast = cast[:maxCast]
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
	if profilePath == "" {
		return ""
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
	dir := filepath.Join(s.metadataDir, "people")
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

// images downloads poster/backdrop for an item and returns local paths.
func (s *Service) images(c *Client, itemID int64, posterPath, backdropPath string) map[string]string {
	out := map[string]string{}
	dir := filepath.Join(s.metadataDir, "items", strconv.FormatInt(itemID, 10))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return out
	}
	if posterPath != "" {
		dest := filepath.Join(dir, "poster.jpg")
		if err := c.DownloadImage(posterPath, "w780", dest); err != nil {
			s.log.Warn("poster download failed", "item", itemID, "err", err)
		} else {
			out["Primary"] = dest
		}
	}
	if backdropPath != "" {
		dest := filepath.Join(dir, "backdrop.jpg")
		if err := c.DownloadImage(backdropPath, "w1280", dest); err != nil {
			s.log.Warn("backdrop download failed", "item", itemID, "err", err)
		} else {
			out["Backdrop"] = dest
		}
	}
	return out
}

// probeFiles fills mediainfo for files that lack it (when ffprobe enabled).
func (s *Service) probeFiles(files []library.ItemFile) {
	if !s.FFprobeEnabled() {
		return
	}
	for _, f := range files {
		if f.MediainfoJSON != "" || f.IsStrm {
			continue
		}
		s.ProbeFile(f)
	}
}

// ProbeFile probes one file and stores the result.
func (s *Service) ProbeFile(f library.ItemFile) bool {
	raw, bitrate, err := ProbeFile(f.Path)
	if err != nil {
		s.log.Warn("ffprobe failed", "path", f.Path, "err", err)
		return false
	}
	if err := s.lib.SetFileMediainfo(f.ID, raw, bitrate); err != nil {
		s.log.Warn("store mediainfo failed", "path", f.Path, "err", err)
		return false
	}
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

// ScrapeLibrary scrapes all due items of a library through a bounded
// worker pool (setting scrape_workers, default 4), reporting progress.
// Unmatched items inside their backoff window are not queued unless
// force is set.
func (s *Service) ScrapeLibrary(libraryID int64, force bool, progress func(done, total, matched, failed int)) (matched, failed int, err error) {
	items, err := s.lib.ItemsNeedingScrape(libraryID, force)
	if err != nil {
		return 0, 0, err
	}
	workers := min(s.Workers(), max(len(items), 1))
	var doneN, matchedN, failedN atomic.Int64
	var progressMu sync.Mutex
	s.statsMu.Lock()
	s.queued += len(items)
	s.statsMu.Unlock()

	jobs := make(chan library.Item)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for it := range jobs {
				s.statsMu.Lock()
				s.queued--
				s.running++
				s.statsMu.Unlock()

				res, serr := s.ScrapeItem(it.ID, force)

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
				d := doneN.Add(1)
				if progress != nil {
					progressMu.Lock()
					progress(int(d), len(items), int(matchedN.Load()), int(failedN.Load()))
					progressMu.Unlock()
				}
			}
		}()
	}
	for _, it := range items {
		jobs <- it
	}
	close(jobs)
	wg.Wait()
	return int(matchedN.Load()), int(failedN.Load()), nil
}

// ProbeLibrary probes all files of a library lacking mediainfo.
func (s *Service) ProbeLibrary(libraryID int64, progress func(done, total, ok, failed int)) (ok, failed int, err error) {
	if !FFprobeAvailable() {
		return 0, 0, fmt.Errorf("ffprobe not found on PATH")
	}
	files, err := s.lib.FilesNeedingProbe(libraryID)
	if err != nil {
		return 0, 0, err
	}
	for i, f := range files {
		if s.ProbeFile(f) {
			ok++
		} else {
			failed++
		}
		if progress != nil {
			progress(i+1, len(files), ok, failed)
		}
	}
	return ok, failed, nil
}
