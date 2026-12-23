// Package scrape fetches online metadata (TMDB) and media info (ffprobe)
// for library items and applies it through the library service.
package scrape

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"hehe-emby/internal/settings"
	"hehe-emby/internal/store"
)

// Client is a minimal TMDB API v3 client.
type Client struct {
	base      string
	imageBase string
	apiKey    string
	language  string
	// Batch-2 library options: region (metadataCountry) rides on
	// every request; imageLanguage drives include_image_language
	// ("none" = textless only, "" = follow language).
	region        string
	imageLanguage string
	http          *http.Client
	lastReq       time.Time
	// Batch 3: usage counting + rate limit + adult flag, wired by
	// Service.clientFor (nil holder = no counting, legacy throttle).
	holder       *store.Holder
	minInterval  time.Duration
	includeAdult bool
}

// withLanguage returns a copy of the client speaking another
// language (titleLanguage title fetch).
func (c *Client) withLanguage(lang string) *Client {
	cp := *c
	cp.language = lang
	return &cp
}

// NewClient builds a TMDB client. Base URLs can be overridden with
// HEHE_TMDB_BASE_URL / HEHE_TMDB_IMAGE_BASE (used by tests).
func NewClient(apiKey, language string) *Client {
	return NewClientWithBases(apiKey, language, "", "")
}

// NewClientWithBases builds a client with explicit base URLs (settings page
// reverse-proxy addresses). Environment overrides win over explicit bases.
func NewClientWithBases(apiKey, language, base, imageBase string) *Client {
	if v := os.Getenv("HEHE_TMDB_BASE_URL"); v != "" {
		base = v
	}
	if base == "" {
		base = "https://api.themoviedb.org/3"
	}
	if v := os.Getenv("HEHE_TMDB_IMAGE_BASE"); v != "" {
		imageBase = v
	}
	if imageBase == "" {
		imageBase = "https://image.tmdb.org/t/p"
	}
	if language == "" {
		language = "zh-CN"
	}
	return &Client{
		base:      strings.TrimSuffix(base, "/"),
		imageBase: strings.TrimSuffix(imageBase, "/"),
		apiKey:    apiKey,
		language:  language,
		http:      &http.Client{Timeout: 30 * time.Second},
	}
}

func (c *Client) get(path string, params url.Values, out any) error {
	interval := c.minInterval
	if interval <= 0 {
		interval = 250 * time.Millisecond
	}
	if d := time.Since(c.lastReq); d < interval {
		time.Sleep(interval - d)
	}
	c.lastReq = time.Now()
	if c.holder != nil {
		settings.RecordUsage(c.holder, "tmdb")
	}
	if params == nil {
		params = url.Values{}
	}
	params.Set("language", c.language)
	if c.region != "" {
		params.Set("region", c.region)
	}
	u := c.base + path + "?" + params.Encode()
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return err
	}
	// v4 read tokens are JWTs (contain dots); v3 keys go in the query.
	if strings.Contains(c.apiKey, ".") {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	} else {
		q := req.URL.Query()
		q.Set("api_key", c.apiKey)
		req.URL.RawQuery = q.Encode()
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("tmdb %s: status %d: %s", path, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// SearchResult is one TMDB search hit (movie or TV).
type SearchResult struct {
	ID            int     `json:"id"`
	Title         string  `json:"title"`
	Name          string  `json:"name"`
	OriginalTitle string  `json:"original_title"`
	OriginalName  string  `json:"original_name"`
	MediaType     string  `json:"media_type"`
	ReleaseDate   string  `json:"release_date"`
	FirstAirDate  string  `json:"first_air_date"`
	Overview      string  `json:"overview"`
	PosterPath    string  `json:"poster_path"`
	BackdropPath  string  `json:"backdrop_path"`
	VoteAverage   float64 `json:"vote_average"`
	Popularity    float64 `json:"popularity"`
}

// DisplayTitle returns title (movie) or name (TV).
func (r SearchResult) DisplayTitle() string {
	if r.Title != "" {
		return r.Title
	}
	return r.Name
}

// OriginalTitleText returns original_title (movie) or original_name (TV).
func (r SearchResult) OriginalTitleText() string {
	if r.OriginalTitle != "" {
		return r.OriginalTitle
	}
	return r.OriginalName
}

// Date returns release/first-air date.
func (r SearchResult) Date() string {
	if r.ReleaseDate != "" {
		return r.ReleaseDate
	}
	return r.FirstAirDate
}

type searchResponse struct {
	Results []SearchResult `json:"results"`
}

// SearchMovie searches movies by title (+year when known).
func (c *Client) SearchMovie(query string, year int) ([]SearchResult, error) {
	p := url.Values{"query": {query}}
	if c.includeAdult {
		p.Set("include_adult", "true")
	}
	if year > 0 {
		p.Set("year", fmt.Sprint(year))
	}
	var out searchResponse
	if err := c.get("/search/movie", p, &out); err != nil {
		return nil, err
	}
	return out.Results, nil
}

// SearchTV searches TV shows by title (+year when known).
func (c *Client) SearchTV(query string, year int) ([]SearchResult, error) {
	p := url.Values{"query": {query}}
	if c.includeAdult {
		p.Set("include_adult", "true")
	}
	if year > 0 {
		p.Set("first_air_date_year", fmt.Sprint(year))
	}
	var out searchResponse
	if err := c.get("/search/tv", p, &out); err != nil {
		return nil, err
	}
	return out.Results, nil
}

// Named is a TMDB {id, name} pair.
type Named struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// CastMember is one credits.cast entry.
type CastMember struct {
	ID          int    `json:"id"`
	Name        string `json:"name"`
	Character   string `json:"character"`
	ProfilePath string `json:"profile_path"`
	Order       int    `json:"order"`
}

// CrewMember is one credits.crew entry.
type CrewMember struct {
	ID          int    `json:"id"`
	Name        string `json:"name"`
	Job         string `json:"job"`
	ProfilePath string `json:"profile_path"`
}

// Credits holds cast+crew.
type Credits struct {
	Cast []CastMember `json:"cast"`
	Crew []CrewMember `json:"crew"`
}

// MovieDetails is /movie/{id} with credits appended.
type MovieDetails struct {
	ID                  int     `json:"id"`
	Title               string  `json:"title"`
	OriginalTitle       string  `json:"original_title"`
	Overview            string  `json:"overview"`
	ReleaseDate         string  `json:"release_date"`
	PosterPath          string  `json:"poster_path"`
	BackdropPath        string  `json:"backdrop_path"`
	VoteAverage         float64 `json:"vote_average"`
	ImdbID              string  `json:"imdb_id"`
	Genres              []Named `json:"genres"`
	ProductionCompanies []Named `json:"production_companies"`
	Credits             Credits `json:"credits"`
}

// MovieDetails fetches one movie with credits.
func (c *Client) MovieDetails(id int) (*MovieDetails, error) {
	var out MovieDetails
	p := url.Values{"append_to_response": {"credits"}}
	if err := c.get(fmt.Sprintf("/movie/%d", id), p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// TVDetails is /tv/{id} with credits + external ids appended.
type TVDetails struct {
	ID           int     `json:"id"`
	Name         string  `json:"name"`
	OriginalName string  `json:"original_name"`
	Overview     string  `json:"overview"`
	FirstAirDate string  `json:"first_air_date"`
	PosterPath   string  `json:"poster_path"`
	BackdropPath string  `json:"backdrop_path"`
	VoteAverage  float64 `json:"vote_average"`
	Genres       []Named `json:"genres"`
	Networks     []Named `json:"networks"`
	Credits      Credits `json:"credits"`
	ExternalIDs  struct {
		ImdbID string `json:"imdb_id"`
		TvdbID int    `json:"tvdb_id"`
	} `json:"external_ids"`
}

// TVDetails fetches one show with credits.
func (c *Client) TVDetails(id int) (*TVDetails, error) {
	var out TVDetails
	p := url.Values{"append_to_response": {"credits,external_ids"}}
	if err := c.get(fmt.Sprintf("/tv/%d", id), p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ExternalIDs is a TMDB external_ids block (person or title). Only
// non-empty fields become provider ids.
type ExternalIDs struct {
	ImdbID      string `json:"imdb_id"`
	WikidataID  string `json:"wikidata_id"`
	FacebookID  string `json:"facebook_id"`
	InstagramID string `json:"instagram_id"`
	TwitterID   string `json:"twitter_id"`
}

// ProviderIDs converts the block to lowercase provider keys.
func (e ExternalIDs) ProviderIDs() map[string]string {
	out := map[string]string{}
	for k, v := range map[string]string{
		"imdb": e.ImdbID, "wikidata": e.WikidataID, "facebook": e.FacebookID,
		"instagram": e.InstagramID, "twitter": e.TwitterID,
	} {
		if strings.TrimSpace(v) != "" {
			out[k] = strings.TrimSpace(v)
		}
	}
	return out
}

// PersonDetails is /person/{id} with external ids appended. Credits
// entries only carry the TMDB id and profile path; the IMDb id (and
// other external ids) live here.
type PersonDetails struct {
	ID           int         `json:"id"`
	Name         string      `json:"name"`
	ImdbID       string      `json:"imdb_id"`
	ProfilePath  string      `json:"profile_path"`
	Birthday     string      `json:"birthday"`
	Deathday     string      `json:"deathday"`
	PlaceOfBirth string      `json:"place_of_birth"`
	ExternalIDs  ExternalIDs `json:"external_ids"`
}

// PersonDetails fetches one person with external ids.
func (c *Client) PersonDetails(id int) (*PersonDetails, error) {
	var out PersonDetails
	p := url.Values{"append_to_response": {"external_ids"}}
	if err := c.get(fmt.Sprintf("/person/%d", id), p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Episode is one episode in a season response.
type Episode struct {
	ID            int    `json:"id"`
	Name          string `json:"name"`
	Overview      string `json:"overview"`
	AirDate       string `json:"air_date"`
	EpisodeNumber int    `json:"episode_number"`
	SeasonNumber  int    `json:"season_number"`
	StillPath     string `json:"still_path"`
}

// SeasonDetails is /tv/{id}/season/{n}.
type SeasonDetails struct {
	ID         int       `json:"id"`
	Name       string    `json:"name"`
	Overview   string    `json:"overview"`
	PosterPath string    `json:"poster_path"`
	Episodes   []Episode `json:"episodes"`
}

// SeasonDetails fetches one season with episodes.
func (c *Client) SeasonDetails(tvID, season int) (*SeasonDetails, error) {
	var out SeasonDetails
	if err := c.get(fmt.Sprintf("/tv/%d/season/%d", tvID, season), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ImageInfo is one entry of a TMDB /images response.
type ImageInfo struct {
	FilePath  string  `json:"file_path"`
	ISO639    *string `json:"iso_639_1"`
	VoteAvg   float64 `json:"vote_average"`
	VoteCount int     `json:"vote_count"`
}

// ImagesResponse holds posters/backdrops for one title.
type ImagesResponse struct {
	Posters   []ImageInfo `json:"posters"`
	Backdrops []ImageInfo `json:"backdrops"`
}

// Images fetches image lists for a movie ("movie") or show ("tv"),
// including textless (null-language) art.
func (c *Client) Images(kind string, id int) (*ImagesResponse, error) {
	var out ImagesResponse
	langs := "null," + c.language + ",en"
	switch c.imageLanguage {
	case "none":
		langs = "null" // textless art only
	case "":
		// follow metadata language (default above)
	default:
		langs = "null," + c.imageLanguage + "," + c.language + ",en"
	}
	p := url.Values{"include_image_language": {langs}}
	if err := c.get(fmt.Sprintf("/%s/%d/images", kind, id), p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// PickTextless returns the best textless image path, or "" if none.
func PickTextless(images []ImageInfo) string {
	best := ""
	bestScore := -1.0
	for _, im := range images {
		if im.ISO639 != nil && *im.ISO639 != "" {
			continue
		}
		score := im.VoteAvg*100 + float64(im.VoteCount)
		if score > bestScore {
			bestScore = score
			best = im.FilePath
		}
	}
	return best
}

// ImageURL builds the remote URL for a TMDB image path (link mode).
func (c *Client) ImageURL(path, size string) string {
	if path == "" {
		return ""
	}
	if size == "" {
		size = "original"
	}
	return c.imageBase + "/" + size + path
}

// DownloadImage downloads a TMDB image (e.g. size "w780") to dest.
func (c *Client) DownloadImage(path, size, dest string) error {
	if path == "" {
		return fmt.Errorf("empty image path")
	}
	u := c.ImageURL(path, size)
	if c.holder != nil {
		settings.RecordUsage(c.holder, "image")
	}
	resp, err := c.http.Get(u)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("image %s: status %d", path, resp.StatusCode)
	}
	f, err := os.Create(dest)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(f, resp.Body)
	return err
}
