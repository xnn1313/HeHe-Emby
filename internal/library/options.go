package library

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// LibraryOptions is the per-library options document (batch 2, stored
// as JSON in libraries.options_json; ” = all defaults). Unknown
// fields are preserved verbatim in Extra so a newer frontend's fields
// round-trip through an older backend untouched.
//
// Field semantics (defaults in DefaultLibraryOptions):
//   - MetadataMode mirrors the libraries.mode column (mode column wins
//     on read; writing options writes the column back).
//   - TitleLanguage "" follows MetadataLanguage; MetadataLanguage ""
//     follows the legacy per-library scrape_language, then the global
//     tmdb_language setting, then zh-CN.
//   - ImageLanguage: follow | none (textless art only) | language code.
//   - ScanConcurrency 0 follows the global default
//     (DefaultScanConcurrency; there is no global scan-concurrency
//     setting yet).
type LibraryOptions struct {
	MetadataMode               string   `json:"metadataMode"`
	StrictScan                 bool     `json:"strictScan"`
	ScanRepair                 bool     `json:"scanRepair"`
	PreserveStrmMediaInfo      bool     `json:"preserveStrmMediaInfo"`
	HideStrmURL                bool     `json:"hideStrmUrl"`
	AllowStrmRelay             bool     `json:"allowStrmRelay"`
	TitleLanguage              string   `json:"titleLanguage"`
	MetadataLanguage           string   `json:"metadataLanguage"`
	MetadataCountry            string   `json:"metadataCountry"`
	ImageLanguage              string   `json:"imageLanguage"`
	RetryExternalEpisodeTitles bool     `json:"retryExternalEpisodeTitles"`
	ScanConcurrency            int      `json:"scanConcurrency"`
	VersionSort                string   `json:"versionSort"`
	VersionSortReverse         bool     `json:"versionSortReverse"`
	EnableMerge                bool     `json:"enableMerge"`
	MergeSame                  bool     `json:"mergeSame"`
	MarkersEnabled             bool     `json:"markersEnabled"`
	MarkerOnline               bool     `json:"markerOnline"`
	MarkerDetection            bool     `json:"markerDetection"`
	MetadataPlugins            []string `json:"metadataPlugins"`
	SubtitleFetching           bool     `json:"subtitleFetching"`
	SubtitleUseMetadata        bool     `json:"subtitleUseMetadata"`
	SubtitleSources            []string `json:"subtitleSources"`
	RefreshScan                string   `json:"refreshScan"`

	// Extra holds unknown fields verbatim (round-trip preservation).
	Extra map[string]json.RawMessage `json:"-"`
}

// DefaultScanConcurrency is the effective scan file-processing
// parallelism when options.scanConcurrency is 0 (follow global; no
// global setting exists yet, so this constant is the global value).
const DefaultScanConcurrency = 4

// DefaultMetadataLanguage is the last-resort scrape language.
const DefaultMetadataLanguage = "zh-CN"

// DefaultLibraryOptions returns the all-defaults options document.
func DefaultLibraryOptions() LibraryOptions {
	return LibraryOptions{
		MetadataMode:  "normal",
		ImageLanguage: "follow",
		VersionSort:   "dynamicRange",
		// HideStrmURL/EnableMerge default true (deviation from Nova
		// schema defaults): preserves hehe's pre-batch-2 behavior —
		// strm targets were always hidden from non-admins, and the
		// per-user merge preference alone enabled cross-library merge.
		HideStrmURL:         true,
		EnableMerge:         true,
		MarkersEnabled:      true,
		MarkerOnline:        true,
		MetadataPlugins:     []string{},
		SubtitleUseMetadata: true,
		SubtitleSources:     []string{},
		RefreshScan:         "none",
	}
}

// optionsWire is the known-field JSON shape (no custom marshalers).
type optionsWire struct {
	MetadataMode               string   `json:"metadataMode"`
	StrictScan                 bool     `json:"strictScan"`
	ScanRepair                 bool     `json:"scanRepair"`
	PreserveStrmMediaInfo      bool     `json:"preserveStrmMediaInfo"`
	HideStrmURL                bool     `json:"hideStrmUrl"`
	AllowStrmRelay             bool     `json:"allowStrmRelay"`
	TitleLanguage              string   `json:"titleLanguage"`
	MetadataLanguage           string   `json:"metadataLanguage"`
	MetadataCountry            string   `json:"metadataCountry"`
	ImageLanguage              string   `json:"imageLanguage"`
	RetryExternalEpisodeTitles bool     `json:"retryExternalEpisodeTitles"`
	ScanConcurrency            int      `json:"scanConcurrency"`
	VersionSort                string   `json:"versionSort"`
	VersionSortReverse         bool     `json:"versionSortReverse"`
	EnableMerge                bool     `json:"enableMerge"`
	MergeSame                  bool     `json:"mergeSame"`
	MarkersEnabled             bool     `json:"markersEnabled"`
	MarkerOnline               bool     `json:"markerOnline"`
	MarkerDetection            bool     `json:"markerDetection"`
	MetadataPlugins            []string `json:"metadataPlugins"`
	SubtitleFetching           bool     `json:"subtitleFetching"`
	SubtitleUseMetadata        bool     `json:"subtitleUseMetadata"`
	SubtitleSources            []string `json:"subtitleSources"`
	RefreshScan                string   `json:"refreshScan"`
}

func (o LibraryOptions) wire() optionsWire {
	w := optionsWire{
		MetadataMode: o.MetadataMode, StrictScan: o.StrictScan, ScanRepair: o.ScanRepair,
		PreserveStrmMediaInfo: o.PreserveStrmMediaInfo, HideStrmURL: o.HideStrmURL,
		AllowStrmRelay: o.AllowStrmRelay, TitleLanguage: o.TitleLanguage,
		MetadataLanguage: o.MetadataLanguage, MetadataCountry: o.MetadataCountry,
		ImageLanguage: o.ImageLanguage, RetryExternalEpisodeTitles: o.RetryExternalEpisodeTitles,
		ScanConcurrency: o.ScanConcurrency, VersionSort: o.VersionSort,
		VersionSortReverse: o.VersionSortReverse, EnableMerge: o.EnableMerge,
		MergeSame: o.MergeSame, MarkersEnabled: o.MarkersEnabled, MarkerOnline: o.MarkerOnline,
		MarkerDetection: o.MarkerDetection, MetadataPlugins: o.MetadataPlugins,
		SubtitleFetching: o.SubtitleFetching, SubtitleUseMetadata: o.SubtitleUseMetadata,
		SubtitleSources: o.SubtitleSources, RefreshScan: o.RefreshScan,
	}
	if w.MetadataPlugins == nil {
		w.MetadataPlugins = []string{}
	}
	if w.SubtitleSources == nil {
		w.SubtitleSources = []string{}
	}
	return w
}

var knownOptionFields = map[string]bool{
	"metadataMode": true, "strictScan": true, "scanRepair": true,
	"preserveStrmMediaInfo": true, "hideStrmUrl": true, "allowStrmRelay": true,
	"titleLanguage": true, "metadataLanguage": true, "metadataCountry": true,
	"imageLanguage": true, "retryExternalEpisodeTitles": true,
	"scanConcurrency": true, "versionSort": true, "versionSortReverse": true,
	"enableMerge": true, "mergeSame": true, "markersEnabled": true,
	"markerOnline": true, "markerDetection": true, "metadataPlugins": true,
	"subtitleFetching": true, "subtitleUseMetadata": true,
	"subtitleSources": true, "refreshScan": true,
}

// MarshalJSON emits all 24 known fields plus any unknown Extra fields
// (known fields win on a key collision).
func (o LibraryOptions) MarshalJSON() ([]byte, error) {
	known, err := json.Marshal(o.wire())
	if err != nil {
		return nil, err
	}
	if len(o.Extra) == 0 {
		return known, nil
	}
	merged := map[string]json.RawMessage{}
	for k, v := range o.Extra {
		merged[k] = v
	}
	var knownMap map[string]json.RawMessage
	if err := json.Unmarshal(known, &knownMap); err != nil {
		return nil, err
	}
	for k, v := range knownMap {
		merged[k] = v
	}
	return json.Marshal(merged)
}

// UnmarshalJSON parses an options document over the defaults,
// preserving unknown fields. Type errors name the offending field as
// options.<field> so API validation responses can point at it.
func (o *LibraryOptions) UnmarshalJSON(data []byte) error {
	parsed, err := ParseLibraryOptions(string(data))
	if err != nil {
		return err
	}
	*o = parsed
	return nil
}

// ParseLibraryOptions parses stored/requested options JSON. Empty
// input yields all defaults. Present known fields override defaults
// (so an explicit markersEnabled:false beats the true default);
// unknown fields land in Extra.
func ParseLibraryOptions(raw string) (LibraryOptions, error) {
	o := DefaultLibraryOptions()
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return o, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &fields); err != nil {
		return o, fmt.Errorf("options: %v", err)
	}
	// Decode known fields one by one so a type error names its field.
	known := map[string]json.RawMessage{}
	for k, v := range fields {
		if knownOptionFields[k] {
			known[k] = v
		} else {
			if o.Extra == nil {
				o.Extra = map[string]json.RawMessage{}
			}
			o.Extra[k] = v
		}
	}
	// Start from defaults, then overlay only the present known fields:
	// marshal defaults, merge present fields over them, decode wire.
	base, _ := json.Marshal(o.wire())
	var merged map[string]json.RawMessage
	json.Unmarshal(base, &merged)
	for k, v := range known {
		merged[k] = v
	}
	blob, _ := json.Marshal(merged)
	var w optionsWire
	if err := json.Unmarshal(blob, &w); err != nil {
		// Find which field failed by decoding each present field alone.
		for k, v := range known {
			probe := map[string]json.RawMessage{k: v}
			pb, _ := json.Marshal(probe)
			var pw optionsWire
			if ferr := json.Unmarshal(pb, &pw); ferr != nil {
				return o, fmt.Errorf("options.%s: %v", k, ferr)
			}
		}
		return o, fmt.Errorf("options: %v", err)
	}
	extra := o.Extra
	o = LibraryOptions{
		MetadataMode: w.MetadataMode, StrictScan: w.StrictScan, ScanRepair: w.ScanRepair,
		PreserveStrmMediaInfo: w.PreserveStrmMediaInfo, HideStrmURL: w.HideStrmURL,
		AllowStrmRelay: w.AllowStrmRelay, TitleLanguage: w.TitleLanguage,
		MetadataLanguage: w.MetadataLanguage, MetadataCountry: w.MetadataCountry,
		ImageLanguage: w.ImageLanguage, RetryExternalEpisodeTitles: w.RetryExternalEpisodeTitles,
		ScanConcurrency: w.ScanConcurrency, VersionSort: w.VersionSort,
		VersionSortReverse: w.VersionSortReverse, EnableMerge: w.EnableMerge,
		MergeSame: w.MergeSame, MarkersEnabled: w.MarkersEnabled, MarkerOnline: w.MarkerOnline,
		MarkerDetection: w.MarkerDetection, MetadataPlugins: w.MetadataPlugins,
		SubtitleFetching: w.SubtitleFetching, SubtitleUseMetadata: w.SubtitleUseMetadata,
		SubtitleSources: w.SubtitleSources, RefreshScan: w.RefreshScan,
		Extra: extra,
	}
	if o.MetadataPlugins == nil {
		o.MetadataPlugins = []string{}
	}
	if o.SubtitleSources == nil {
		o.SubtitleSources = []string{}
	}
	return o, nil
}

var (
	languageRe = regexp.MustCompile(`^[A-Za-z]{2,3}(-[A-Za-z0-9]{2,8})*$`)
	countryRe  = regexp.MustCompile(`^[A-Za-z]{2}$`)
)

// Validate checks enums/ranges. Errors name the field as
// options.<field> (API contract: 400 with the field name in error).
func (o LibraryOptions) Validate() error {
	switch o.MetadataMode {
	case "normal", "readonly":
	default:
		return fmt.Errorf("options.metadataMode: must be normal or readonly")
	}
	if o.ScanConcurrency < 0 || o.ScanConcurrency > 64 {
		return fmt.Errorf("options.scanConcurrency: must be between 0 and 64")
	}
	switch o.VersionSort {
	case "dynamicRange", "bitrate", "resolution", "fileSize", "versionName":
	default:
		return fmt.Errorf("options.versionSort: must be dynamicRange, bitrate, resolution, fileSize or versionName")
	}
	switch o.RefreshScan {
	case "quick", "full", "none":
	default:
		return fmt.Errorf("options.refreshScan: must be quick, full or none")
	}
	for _, f := range []struct{ name, v string }{
		{"titleLanguage", o.TitleLanguage},
		{"metadataLanguage", o.MetadataLanguage},
	} {
		if f.v != "" && !languageRe.MatchString(f.v) {
			return fmt.Errorf("options.%s: invalid language code %q", f.name, f.v)
		}
	}
	if o.MetadataCountry != "" && !countryRe.MatchString(o.MetadataCountry) {
		return fmt.Errorf("options.metadataCountry: must be a 2-letter country code")
	}
	if o.ImageLanguage != "follow" && o.ImageLanguage != "none" && !languageRe.MatchString(o.ImageLanguage) {
		return fmt.Errorf("options.imageLanguage: must be follow, none or a language code")
	}
	if len(o.SubtitleSources) > 2 {
		return fmt.Errorf("options.subtitleSources: at most 2 sources")
	}
	for _, s := range o.SubtitleSources {
		if strings.TrimSpace(s) == "" || len(s) > 64 {
			return fmt.Errorf("options.subtitleSources: entries must be non-empty names")
		}
	}
	for _, p := range o.MetadataPlugins {
		if strings.TrimSpace(p) == "" || len(p) > 128 {
			return fmt.Errorf("options.metadataPlugins: entries must be non-empty plugin names")
		}
	}
	return nil
}

// Effective resolves follow-global fields against the global values:
// metadataLanguage (options > legacy scrape_language > global >
// zh-CN), titleLanguage (empty follows metadata), imageLanguage
// (follow resolves to the metadata language; none stays "none"),
// metadataCountry (upper-cased), scanConcurrency (0 -> global
// default). All other fields pass through, Extra included.
func (o LibraryOptions) Effective(globalLanguage, legacyScrapeLanguage string) LibraryOptions {
	e := o
	if e.MetadataLanguage == "" {
		e.MetadataLanguage = legacyScrapeLanguage
	}
	if e.MetadataLanguage == "" {
		e.MetadataLanguage = globalLanguage
	}
	if e.MetadataLanguage == "" {
		e.MetadataLanguage = DefaultMetadataLanguage
	}
	if e.TitleLanguage == "" {
		e.TitleLanguage = e.MetadataLanguage
	}
	if e.ImageLanguage == "follow" || e.ImageLanguage == "" {
		e.ImageLanguage = e.MetadataLanguage
	}
	e.MetadataCountry = strings.ToUpper(e.MetadataCountry)
	if e.ScanConcurrency <= 0 {
		e.ScanConcurrency = DefaultScanConcurrency
	}
	return e
}

// ScanOverrides are one-scan option overrides (POST scan body): nil
// fields keep the library's stored value; overrides never persist.
type ScanOverrides struct {
	StrictScan            *bool `json:"strictScan"`
	ScanRepair            *bool `json:"scanRepair"`
	PreserveStrmMediaInfo *bool `json:"preserveStrmMediaInfo"`
}

// Apply returns o with the non-nil overrides applied.
func (o LibraryOptions) Apply(ov *ScanOverrides) LibraryOptions {
	if ov == nil {
		return o
	}
	if ov.StrictScan != nil {
		o.StrictScan = *ov.StrictScan
	}
	if ov.ScanRepair != nil {
		o.ScanRepair = *ov.ScanRepair
	}
	if ov.PreserveStrmMediaInfo != nil {
		o.PreserveStrmMediaInfo = *ov.PreserveStrmMediaInfo
	}
	return o
}

// --- multi-version ordering (versionSort) ---

// dynamicRangeRank scores a file's dynamic range from its mediainfo:
// Dolby Vision 4, HDR10+ 3.5, HDR10/HLG 3, SDR 1, unknown 0.
func dynamicRangeRank(f ItemFile) float64 {
	mi := strings.ToLower(f.MediainfoJSON)
	switch {
	case strings.Contains(mi, "dolby vision") || strings.Contains(mi, "dovi") ||
		strings.Contains(mi, "dvhe") || strings.Contains(mi, "dvh1") ||
		strings.Contains(mi, "dv_profile") || strings.Contains(mi, "dv_bl"):
		return 4
	case strings.Contains(mi, "hdr10+") || strings.Contains(mi, "hdr10plus"):
		return 3.5
	case strings.Contains(mi, "smpte2084") || strings.Contains(mi, "arib-std-b67") ||
		strings.Contains(mi, "\"hdr\"") || strings.Contains(mi, "hdr10") ||
		strings.Contains(mi, "hlg"):
		return 3
	case mi != "":
		return 1
	}
	// Filename tokens when unprobed.
	name := strings.ToLower(filepath.Base(f.Path))
	switch {
	case strings.Contains(name, "dolby") || strings.Contains(name, ".dv.") || strings.Contains(name, " dv "):
		return 4
	case strings.Contains(name, "hdr"):
		return 3
	}
	return 0
}

// resolutionPixels returns width*height from mediainfo, falling back
// to filename tokens (2160p/4k, 1080p, 720p, 480p).
func resolutionPixels(f ItemFile) int64 {
	var probe struct {
		Streams []struct {
			CodecType string `json:"codec_type"`
			Width     int    `json:"width"`
			Height    int    `json:"height"`
		} `json:"streams"`
	}
	if f.MediainfoJSON != "" && json.Unmarshal([]byte(f.MediainfoJSON), &probe) == nil {
		var best int64
		for _, st := range probe.Streams {
			if st.CodecType == "video" && st.Width > 0 && st.Height > 0 {
				if px := int64(st.Width) * int64(st.Height); px > best {
					best = px
				}
			}
		}
		if best > 0 {
			return best
		}
	}
	name := strings.ToLower(filepath.Base(f.Path))
	switch {
	case strings.Contains(name, "2160") || strings.Contains(name, "4k") || strings.Contains(name, "uhd"):
		return 3840 * 2160
	case strings.Contains(name, "1080"):
		return 1920 * 1080
	case strings.Contains(name, "720"):
		return 1280 * 720
	case strings.Contains(name, "480"):
		return 854 * 480
	}
	return 0
}

func fileBitrate(f ItemFile) int64 {
	if f.Bitrate > 0 {
		return f.Bitrate
	}
	var probe struct {
		Format struct {
			BitRate string `json:"bit_rate"`
		} `json:"format"`
	}
	if f.MediainfoJSON != "" && json.Unmarshal([]byte(f.MediainfoJSON), &probe) == nil {
		if n, err := strconv.ParseInt(probe.Format.BitRate, 10, 64); err == nil {
			return n
		}
	}
	return 0
}

// SortItemFiles orders an item's versions by the library's versionSort
// option; the first entry is the default version. Quality keys sort
// best-first, versionName A-Z; VersionSortReverse flips the primary
// key only. Ties break by bitrate desc, size desc, path asc so the
// order is deterministic.
func SortItemFiles(files []ItemFile, o LibraryOptions) {
	if len(files) < 2 {
		return
	}
	key := o.VersionSort
	if key == "" {
		key = "dynamicRange"
	}
	primary := func(a, b ItemFile) int {
		cmpF := func(x, y float64) int {
			switch {
			case x > y:
				return -1 // descending: bigger first
			case x < y:
				return 1
			}
			return 0
		}
		cmpI := func(x, y int64) int { return cmpF(float64(x), float64(y)) }
		switch key {
		case "bitrate":
			return cmpI(fileBitrate(a), fileBitrate(b))
		case "resolution":
			return cmpI(resolutionPixels(a), resolutionPixels(b))
		case "fileSize":
			return cmpI(a.Size, b.Size)
		case "versionName":
			return strings.Compare(strings.ToLower(filepath.Base(a.Path)),
				strings.ToLower(filepath.Base(b.Path)))
		default: // dynamicRange
			return cmpF(dynamicRangeRank(a), dynamicRangeRank(b))
		}
	}
	sort.SliceStable(files, func(i, j int) bool {
		a, b := files[i], files[j]
		if c := primary(a, b); c != 0 {
			if o.VersionSortReverse {
				return c > 0
			}
			return c < 0
		}
		if ba, bb := fileBitrate(a), fileBitrate(b); ba != bb {
			return ba > bb
		}
		if a.Size != b.Size {
			return a.Size > b.Size
		}
		return a.Path < b.Path
	})
}
