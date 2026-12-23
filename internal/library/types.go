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
	// Batch 2: per-library options (full document, defaults filled,
	// unknown fields preserved), the follow-global-resolved view,
	// last finished scan time (unix seconds, 0 = never scanned) and
	// whether the cover was manually uploaded.
	Options          LibraryOptions `json:"options"`
	EffectiveOptions LibraryOptions `json:"effectiveOptions"`
	LastScanAt       int64          `json:"last_scan_at"`
	ManualCover      bool           `json:"manual_cover"`
}

// Item is one browsable entry (movie / series / season / episode).
type Item struct {
	ID            int64   `json:"id"`
	LibraryID     int64   `json:"library_id"`
	ParentID      int64   `json:"parent_id,omitempty"`
	SeriesID      int64   `json:"series_id,omitempty"`
	Type          string  `json:"type"`
	Name          string  `json:"name"`
	OriginalName  string  `json:"original_name,omitempty"`
	SortName      string  `json:"sort_name,omitempty"`
	Year          int     `json:"year,omitempty"`
	Overview      string  `json:"overview,omitempty"`
	Tagline string `json:"tagline,omitempty"`
	OfficialRating string `json:"official_rating,omitempty"`
	RuntimeMinutes int `json:"runtime_minutes,omitempty"`
	Status string `json:"status,omitempty"`
	EndDate string `json:"end_date,omitempty"`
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
	// ProviderIDs holds every external id (lowercase keys: tmdb, imdb,
	// tvdb, douban, unknown NFO providers...); TmdbID/ImdbID/DoubanID
	// mirror the hot providers from their synced columns.
	ProviderIDs map[string]string `json:"provider_ids,omitempty"`
	ScrapedAt   int64             `json:"scraped_at,omitempty"`
	Locked      bool              `json:"locked,omitempty"`
	// Scrape retry/review state (batch 4c): persisted exponential
	// backoff for unmatched items plus the best low-confidence
	// candidate awaiting manual identification.
	ScrapeAttempts        int     `json:"scrape_attempts,omitempty"`
	ScrapeNextRetryAt     int64   `json:"scrape_next_retry_at,omitempty"`
	ScrapeCandidateTmdbID string  `json:"scrape_candidate_tmdb_id,omitempty"`
	ScrapeCandidateName   string  `json:"scrape_candidate_name,omitempty"`
	ScrapeCandidateScore  float64 `json:"scrape_candidate_score,omitempty"`
	FromNFO               bool    `json:"-"` // scan-time source marker: metadata came from NFO
	CreatedAt             int64   `json:"created_at"`
	UpdatedAt             int64   `json:"updated_at"`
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
	ContentHash   string `json:"-"` // scan staleness fingerprint (strm hash / mediainfo stat)
	HasMediainfo  bool   `json:"-"`
}

// ItemImage is one artwork file of an item.
type ItemImage struct {
	ID     int64  `json:"id"`
	ItemID int64  `json:"item_id"`
	Type   string `json:"type"` // Primary | Backdrop | Thumb | Logo
	Path   string `json:"path,omitempty"`
	SortOrder int `json:"sort_order"`
}

// Person is an actor/director etc. External identity lives in
// ProviderIDs (lowercase provider keys: tmdb, imdb, tvdb, douban,
// wikidata, ...); TmdbID/ImdbID mirror the two hot providers from
// their synced columns.
type Person struct {
	ID          int64             `json:"id"`
	Name        string            `json:"name"`
	Role        string            `json:"role,omitempty"`
	Character   string            `json:"character,omitempty"`
	TmdbID      string            `json:"tmdb_id,omitempty"`
	ImdbID      string            `json:"imdb_id,omitempty"`
	ProviderIDs map[string]string `json:"provider_ids,omitempty"`
	// Birth/death/place (TMDB person detail); DTO maps them to
	// PremiereDate / EndDate / ProductionLocations (Emby Person form).
	Birthday     string `json:"birthday,omitempty"`
	Deathday     string `json:"deathday,omitempty"`
	PlaceOfBirth string `json:"place_of_birth,omitempty"`
	Overview string `json:"overview,omitempty"`
	ImagePath    string `json:"-"`
	HasImage     bool   `json:"has_image,omitempty"`
	Hidden       bool   `json:"hidden,omitempty"`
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
	UpdatedAt     int64 `json:"updated_at,omitempty"`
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
	HasPrimary         bool              `json:"has_primary"`
	Versions           int               `json:"versions"`
	UserData           *UserData         `json:"user_data,omitempty"`
	AlsoIn             []int64           `json:"also_in,omitempty"`    // other library ids after cross-library merge
	ImageTags          map[string]string `json:"image_tags,omitempty"` // type -> content tag (changes with the file)
	ChildCount         int               `json:"child_count,omitempty"`
	RecursiveItemCount int               `json:"recursive_item_count,omitempty"`
	RunTimeTicks       int64             `json:"run_time_ticks,omitempty"`
	SeriesName         string            `json:"series_name,omitempty"`
	SeasonName         string            `json:"season_name,omitempty"`
	GenreItems         []Tag             `json:"genre_items,omitempty"`
	StudioItems        []Tag             `json:"studio_items,omitempty"`
	ParentImageTags    map[string]string `json:"-"` // season/series artwork
	SeriesImageTags    map[string]string `json:"-"`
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
	Errors     int    `json:"errors"`
	Message    string `json:"message,omitempty"`

	// runID is the scan_runs row mirroring this scan (batch 2);
	// repaired counts scanRepair fixes (reported via Message).
	runID    int64
	repaired int
}

// ScanRun is one row of the scan_runs history table (batch 2 API
// shape: deleted mirrors Scan.Removed).
type ScanRun struct {
	ID         int64  `json:"id"`
	LibraryID  int64  `json:"library_id"`
	StartedAt  int64  `json:"started_at"`
	FinishedAt int64  `json:"finished_at"`
	Added      int    `json:"added"`
	Updated    int    `json:"updated"`
	Deleted    int    `json:"deleted"`
	Errors     int    `json:"errors"`
	Status     string `json:"status"`
}

// ListQuery filters item lists.
type ListQuery struct {
	LibraryID    int64
	ParentID     int64 // children of a series/season (or descendants when Recursive)
	Recursive    bool  // with LibraryID: all types in library; with ParentID: all descendants
	Type         string
	Types        []string // multi-type filter (IncludeItemTypes); wins over Type
	ExcludeTypes []string
	Search       string
	Genre        string
	Studio       string
	Year         int
	Years        []int
	GenreIDs     []int64
	PersonIDs    []int64
	GenreNames   []string
	PersonNames  []string
	// PersonProviderIDs filters to items linked to a person carrying
	// all of these external ids (lowercase provider keys).
	PersonProviderIDs map[string]string
	// AnyProviderIDs is Emby AnyProviderIdEquals: the item matches
	// when ANY of these provider.id pairs equals one of its own
	// external ids (OR semantics, unlike PersonProviderIDs' AND).
	AnyProviderIDs []ProviderIDRef
	IsPlayed       *bool
	IsFavorite     *bool
	IsResumable    bool   // has position, not played
	Sort           string // name | year | created | rating | premiere | random | dateplayed
	SortDesc       *bool  // nil keeps the sort key's historical default direction
	Limit          int
	Offset         int
	UserID         int64
	Merge          bool // merge duplicates by TMDB id (see MergeCross/MergeSame)
	MergeCross     bool // collapse duplicates from other libraries (enableMerge)
	MergeSame      bool // collapse duplicates within the same library (mergeSame)
	// Library permission restriction (batch 3): when RestrictLibraries
	// is true only VisibleLibraryIDs are returned (empty = none).
	RestrictLibraries bool
	VisibleLibraryIDs []int64
	IDs               []int64 // Ids= batch fetch; other filters still apply
	NamePrefix        string  // NameStartsWith
	// Dynamic-library rule filters (all optional).
	YearMin      int
	YearMax      int
	RatingMin    float64
	RatingSource string // tmdb | douban | mdblist
	GenresAny    []string
}
