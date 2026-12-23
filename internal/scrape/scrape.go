package scrape

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"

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
}

// NewService builds the scrape service. Downloaded images go under
// metadataDir (inside the config dir, never into media directories).
func NewService(h *store.Holder, lib *library.Service, metadataDir string, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{holder: h, lib: lib, metadataDir: metadataDir, log: log.With("module", "scrape")}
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

// clientFor builds a TMDB client, preferring the library's own scrape
// language when set.
func (s *Service) clientFor(libraryID int64) *Client {
	st := s.holder.Get()
	key, _ := st.GetSetting(SettingAPIKey)
	lang, _ := st.GetSetting(SettingLanguage)
	base, _ := st.GetSetting(SettingBaseURL)
	imgBase, _ := st.GetSetting(SettingImageBase)
	if libraryID > 0 {
		if lib, err := s.lib.GetLibrary(libraryID); err == nil && lib.ScrapeLanguage != "" {
			lang = lib.ScrapeLanguage
		}
	}
	return NewClientWithBases(key, lang, base, imgBase)
}

// Result summarizes one item scrape.
type Result struct {
	Matched bool   `json:"matched"`
	Name    string `json:"name,omitempty"`
	TmdbID  string `json:"tmdb_id,omitempty"`
}

// ScrapeItem scrapes one item (movie/series; season/episode go through the
// parent series). Already-scraped items are skipped unless force is set.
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
	if detail.ScrapedAt > 0 && !force {
		return &Result{Matched: detail.TmdbID != "", Name: detail.Name, TmdbID: detail.TmdbID}, nil
	}
	c := s.clientFor(detail.LibraryID)
	switch detail.Type {
	case "movie":
		return s.scrapeMovie(c, detail, force, 0)
	case "series":
		return s.scrapeSeries(c, detail, force, 0)
	case "season", "episode":
		if detail.SeriesID > 0 {
			return s.ScrapeItem(detail.SeriesID, force)
		}
		return nil, fmt.Errorf("item %d has no series", itemID)
	}
	return nil, fmt.Errorf("unsupported item type %q", detail.Type)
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

func pickBest(results []SearchResult, year int) *SearchResult {
	if len(results) == 0 {
		return nil
	}
	if year > 0 {
		for i := range results {
			if y := yearOf(results[i].Date()); y == year {
				return &results[i]
			}
		}
	}
	return &results[0]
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
		best := pickBest(results, detail.Year)
		if best == nil {
			s.log.Info("no TMDB match", "item", detail.Name)
			return &Result{Matched: false, Name: detail.Name}, nil
		}
		tmdbID = best.ID
	}
	md, err := c.MovieDetails(tmdbID)
	if err != nil {
		return nil, err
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
		best := pickBest(results, detail.Year)
		if best == nil {
			s.log.Info("no TMDB match", "item", detail.Name)
			return &Result{Matched: false, Name: detail.Name}, nil
		}
		tmdbID = best.ID
	}
	td, err := c.TVDetails(tmdbID)
	if err != nil {
		return nil, err
	}
	poster, backdrop := s.preferTextless(c, "tv", tmdbID, td.PosterPath, td.BackdropPath)
	data := library.ScrapeData{
		Name:         td.Name,
		OriginalName: td.OriginalName,
		Overview:     td.Overview,
		PremiereDate: td.FirstAirDate,
		TmdbID:       strconv.Itoa(td.ID),
		ImdbID:       td.ExternalIDs.ImdbID,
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
		seasonDetail, err := s.lib.GetItem(season.ID, 0)
		if err != nil {
			continue
		}
		byNum := map[int]Episode{}
		for _, ep := range sd.Episodes {
			byNum[ep.EpisodeNumber] = ep
		}
		for _, epItem := range seasonDetail.Children {
			if ep, ok := byNum[epItem.EpisodeNumber]; ok {
				s.lib.UpdateEpisodeMeta(epItem.ID, ep.Name, ep.Overview, ep.AirDate)
				if still := s.episodeStill(c, epItem, ep); still != "" {
					s.lib.ApplyScrape(epItem.ID, library.ScrapeData{
						Images: map[string]string{"Primary": still}, Force: force,
					})
				}
				s.writeBackItem(epItem.ID, detail.LibraryID)
			}
		}
	}
	s.log.Info("scraped series", "item", detail.ID, "name", td.Name, "tmdb", td.ID)
	return &Result{Matched: true, Name: td.Name, TmdbID: data.TmdbID}, nil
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

// people converts credits to ScrapedPerson, downloading profile images.
func (s *Service) people(c *Client, credits Credits) []library.ScrapedPerson {
	cast := append([]CastMember{}, credits.Cast...)
	sort.Slice(cast, func(i, j int) bool { return cast[i].Order < cast[j].Order })
	if len(cast) > maxCast {
		cast = cast[:maxCast]
	}
	out := []library.ScrapedPerson{}
	for _, m := range cast {
		out = append(out, library.ScrapedPerson{
			Name: m.Name, TmdbID: strconv.Itoa(m.ID), Role: "Actor", Character: m.Character,
			ImagePath: s.personImage(c, m.ID, m.ProfilePath),
		})
	}
	directors := 0
	for _, m := range credits.Crew {
		if m.Job != "Director" || directors >= maxDirectors {
			continue
		}
		directors++
		out = append(out, library.ScrapedPerson{
			Name: m.Name, TmdbID: strconv.Itoa(m.ID), Role: "Director",
			ImagePath: s.personImage(c, m.ID, m.ProfilePath),
		})
	}
	return out
}

func (s *Service) personImage(c *Client, tmdbID int, profilePath string) string {
	if profilePath == "" {
		return ""
	}
	dir := filepath.Join(s.metadataDir, "people")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return ""
	}
	dest := filepath.Join(dir, fmt.Sprintf("%d.jpg", tmdbID))
	if _, err := os.Stat(dest); err == nil {
		return dest
	}
	if err := c.DownloadImage(profilePath, "w185", dest); err != nil {
		s.log.Warn("person image download failed", "tmdb", tmdbID, "err", err)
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

// ScrapeLibrary scrapes all pending items of a library, reporting progress.
func (s *Service) ScrapeLibrary(libraryID int64, force bool, progress func(done, total, matched, failed int)) (matched, failed int, err error) {
	items, err := s.lib.ItemsNeedingScrape(libraryID, force)
	if err != nil {
		return 0, 0, err
	}
	for i, it := range items {
		res, err := s.ScrapeItem(it.ID, force)
		if err != nil {
			failed++
			s.log.Warn("scrape failed", "item", it.ID, "name", it.Name, "err", err)
		} else if res != nil && res.Matched {
			matched++
		}
		if progress != nil {
			progress(i+1, len(items), matched, failed)
		}
	}
	return matched, failed, nil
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
