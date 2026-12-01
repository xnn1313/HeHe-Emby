// Package library implements media libraries: scanning, NFO parsing,
// item storage, browsing queries and image serving.
package library

// Library is one media library.
type Library struct {
	ID             int64    `json:"id"`
	Name           string   `json:"name"`
	Type           string   `json:"type"` // movie | series | mixed
	Mode           string   `json:"mode"` // normal | readonly
	SortOrder      int      `json:"sort_order"`
	ScrapeLanguage string   `json:"scrape_language,omitempty"`
	DynamicRules   string   `json:"dynamic_rules,omitempty"`
	CoverStyle     string   `json:"cover_style,omitempty"`
	Paths          []string `json:"paths"`
	ItemCount      int      `json:"item_count"`
	CoverItemID    int64    `json:"cover_item_id,omitempty"`
	CreatedAt      int64    `json:"created_at"`
}

// Item is one browsable entry (movie / series / season / episode).
type Item struct {
	ID            int64   `json:"id"`
	LibraryID     int64   `json:"library_id"`
	ParentID      int64   `json:"parent_id,omitempty"`
	SeriesID      int64   `json:"series_id,omitempty"`
	Type          string  `json:"type"`
	Name          string  `json:"name"`
	SortName      string  `json:"sort_name,omitempty"`
	Year          int     `json:"year,omitempty"`
	Overview      string  `json:"overview,omitempty"`
	TmdbID        string  `json:"tmdb_id,omitempty"`
	ImdbID        string  `json:"imdb_id,omitempty"`
	SeasonNumber  int     `json:"season_number"`
	EpisodeNumber int     `json:"episode_number"`
	PremiereDate  string  `json:"premiere_date,omitempty"`
	Path          string  `json:"path,omitempty"`
	Rating        float64 `json:"rating,omitempty"`
	DoubanRating  float64 `json:"douban_rating,omitempty"`
	MDBListRating float64 `json:"mdblist_rating,omitempty"`
	DoubanID      string  `json:"douban_id,omitempty"`
	ScrapedAt     int64   `json:"scraped_at,omitempty"`
	Locked        bool    `json:"locked,omitempty"`
	FromNFO       bool    `json:"-"` // scan-time source marker: metadata came from NFO
	CreatedAt     int64   `json:"created_at"`
	UpdatedAt     int64   `json:"updated_at"`
}

// ItemFile is one playable file (a version) of an item.
type ItemFile struct {
	ID            int64  `json:"id"`
	ItemID        int64  `json:"item_id"`
	Path          string `json:"path"`
	Size          int64  `json:"size"`
	Mtime         int64  `json:"mtime"`
	IsStrm        bool   `json:"is_strm"`
	StrmTarget    string `json:"strm_target,omitempty"`
	MediainfoJSON string `json:"-"`
	Bitrate       int64  `json:"bitrate,omitempty"`
}

// ItemImage is one artwork file of an item.
type ItemImage struct {
	ID     int64  `json:"id"`
	ItemID int64  `json:"item_id"`
	Type   string `json:"type"` // Primary | Backdrop | Thumb | Logo
	Path   string `json:"-"`
}

// Person is an actor/director etc.
type Person struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	Role      string `json:"role,omitempty"`
	Character string `json:"character,omitempty"`
	TmdbID    string `json:"tmdb_id,omitempty"`
	ImagePath string `json:"-"`
	HasImage  bool   `json:"has_image,omitempty"`
	Hidden    bool   `json:"hidden,omitempty"`
}

// Tag is a genre/studio/tag label.
type Tag struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"`
}

// UserData is per-user state for an item.
type UserData struct {
	Played        bool  `json:"played"`
	Favorite      bool  `json:"favorite"`
	PositionTicks int64 `json:"position_ticks"`
}

// ItemDetail is the full detail view of an item.
type ItemDetail struct {
	Item
	Files    []ItemFile `json:"files"`
	Images   []string   `json:"images"` // image types available
	People   []Person   `json:"people"`
	Tags     []Tag      `json:"tags"`
	UserData *UserData  `json:"user_data,omitempty"`
	Children []Item     `json:"children,omitempty"` // seasons of a series, episodes of a season
}

// ItemSummary is the list view of an item.
type ItemSummary struct {
	Item
	HasPrimary bool      `json:"has_primary"`
	Versions   int       `json:"versions"`
	UserData   *UserData `json:"user_data,omitempty"`
	AlsoIn     []int64   `json:"also_in,omitempty"` // other library ids after cross-library merge
}

// Scan is one scan run record.
type Scan struct {
	ID         int64  `json:"id"`
	LibraryID  int64  `json:"library_id"`
	StartedAt  int64  `json:"started_at"`
	FinishedAt int64  `json:"finished_at"`
	Status     string `json:"status"`
	Added      int    `json:"added"`
	Updated    int    `json:"updated"`
	Removed    int    `json:"removed"`
	Message    string `json:"message,omitempty"`
}

// ListQuery filters item lists.
type ListQuery struct {
	LibraryID int64
	Type      string
	Search    string
	Genre     string
	Studio    string
	Year      int
	Sort      string // name | year | created
	Limit     int
	Offset    int
	UserID    int64
	Merge     bool // cross-library merge by TMDB id
	// Dynamic-library rule filters (all optional).
	YearMin      int
	YearMax      int
	RatingMin    float64
	RatingSource string // tmdb | douban | mdblist
	GenresAny    []string
}
