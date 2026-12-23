// Package display implements batch 6 display/brand/browse settings:
// two-layer display preferences (site default + per-user override),
// brand info with sanitized custom CSS, and browse settings validation.
// It is intentionally storage-agnostic: callers persist the JSON blobs
// (settings KV for defaults/brand/browse, user row for overrides).
package display

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// Settings is the display preference set. Pointer fields distinguish
// "unset" (inherit) from an explicit zero value in the user layer.
type Settings struct {
	Language           *string `json:"language,omitempty"`
	DateFormat         *string `json:"dateFormat,omitempty"`
	TimeFormat         *string `json:"timeFormat,omitempty"`
	Theme              *string `json:"theme,omitempty"` // light|dark|auto
	Accent             *string `json:"accent,omitempty"`
	PosterSize         *string `json:"posterSize,omitempty"`       // small|medium|large
	LibraryCoverSize   *string `json:"libraryCoverSize,omitempty"` // small|medium|large
	Density            *string `json:"density,omitempty"`          // compact|comfortable
	EpisodeCount       *int    `json:"episodeCount,omitempty"`
	BadgeCap           *int    `json:"badgeCap,omitempty"`
	ResumeEpisodeImage *string `json:"resumeEpisodeImage,omitempty"` // backdrop|thumb|poster
	RefreshIntervalSec *int    `json:"refreshIntervalSec,omitempty"`
}

// Accents are the 8 supported accent colors.
var Accents = []string{"blue", "teal", "green", "orange", "red", "pink", "purple", "gray"}

// Defaults returns the built-in site defaults.
func Defaults() Settings {
	s := func(v string) *string { return &v }
	i := func(v int) *int { return &v }
	return Settings{
		Language: s("zh-CN"), DateFormat: s("2006-01-02"), TimeFormat: s("15:04"),
		Theme: s("auto"), Accent: s("blue"), PosterSize: s("medium"),
		LibraryCoverSize: s("medium"), Density: s("comfortable"),
		EpisodeCount: i(20), BadgeCap: i(3), ResumeEpisodeImage: s("backdrop"),
		RefreshIntervalSec: i(30),
	}
}

// Validate checks enum/range constraints; nil fields are allowed (inherit).
func (s Settings) Validate() error {
	enum := func(name string, v *string, allowed ...string) error {
		if v == nil {
			return nil
		}
		for _, a := range allowed {
			if *v == a {
				return nil
			}
		}
		return fmt.Errorf("%s: invalid value %q", name, *v)
	}
	if err := enum("theme", s.Theme, "light", "dark", "auto"); err != nil {
		return err
	}
	if err := enum("accent", s.Accent, Accents...); err != nil {
		return err
	}
	if err := enum("posterSize", s.PosterSize, "small", "medium", "large"); err != nil {
		return err
	}
	if err := enum("libraryCoverSize", s.LibraryCoverSize, "small", "medium", "large"); err != nil {
		return err
	}
	if err := enum("density", s.Density, "compact", "comfortable"); err != nil {
		return err
	}
	if err := enum("resumeEpisodeImage", s.ResumeEpisodeImage, "backdrop", "thumb", "poster"); err != nil {
		return err
	}
	rng := func(name string, v *int, lo, hi int) error {
		if v != nil && (*v < lo || *v > hi) {
			return fmt.Errorf("%s: out of range %d..%d", name, lo, hi)
		}
		return nil
	}
	if err := rng("episodeCount", s.EpisodeCount, 1, 200); err != nil {
		return err
	}
	if err := rng("badgeCap", s.BadgeCap, 0, 10); err != nil {
		return err
	}
	if err := rng("refreshIntervalSec", s.RefreshIntervalSec, 0, 3600); err != nil {
		return err
	}
	for name, v := range map[string]*string{"language": s.Language, "dateFormat": s.DateFormat, "timeFormat": s.TimeFormat} {
		if v != nil && len(*v) > 64 {
			return fmt.Errorf("%s: too long", name)
		}
	}
	return nil
}

// Effective merges user override over site default over built-in defaults.
// It also returns, per JSON field name, which layer supplied the value:
// "user", "site" or "builtin".
func Effective(site, user Settings) (Settings, map[string]string) {
	out := Defaults()
	src := map[string]string{}
	apply := func(layer Settings, name string) {
		fields := []struct {
			key string
			dst **string
			val *string
		}{
			{"language", &out.Language, layer.Language},
			{"dateFormat", &out.DateFormat, layer.DateFormat},
			{"timeFormat", &out.TimeFormat, layer.TimeFormat},
			{"theme", &out.Theme, layer.Theme},
			{"accent", &out.Accent, layer.Accent},
			{"posterSize", &out.PosterSize, layer.PosterSize},
			{"libraryCoverSize", &out.LibraryCoverSize, layer.LibraryCoverSize},
			{"density", &out.Density, layer.Density},
			{"resumeEpisodeImage", &out.ResumeEpisodeImage, layer.ResumeEpisodeImage},
		}
		for _, f := range fields {
			if f.val != nil {
				v := *f.val
				*f.dst = &v
				src[f.key] = name
			}
		}
		ints := []struct {
			key string
			dst **int
			val *int
		}{
			{"episodeCount", &out.EpisodeCount, layer.EpisodeCount},
			{"badgeCap", &out.BadgeCap, layer.BadgeCap},
			{"refreshIntervalSec", &out.RefreshIntervalSec, layer.RefreshIntervalSec},
		}
		for _, f := range ints {
			if f.val != nil {
				v := *f.val
				*f.dst = &v
				src[f.key] = name
			}
		}
	}
	for _, k := range []string{"language", "dateFormat", "timeFormat", "theme", "accent", "posterSize", "libraryCoverSize", "density", "resumeEpisodeImage", "episodeCount", "badgeCap", "refreshIntervalSec"} {
		src[k] = "builtin"
	}
	apply(site, "site")
	apply(user, "user")
	return out, src
}

// OrderLibraries sorts library IDs by the user's OrderedViews preference;
// IDs not listed keep their global order after the listed ones.
func OrderLibraries(globalOrder, orderedViews []string) []string {
	pos := map[string]int{}
	for i, id := range orderedViews {
		if _, dup := pos[id]; !dup {
			pos[id] = i
		}
	}
	out := append([]string(nil), globalOrder...)
	sort.SliceStable(out, func(i, j int) bool {
		pi, oki := pos[out[i]]
		pj, okj := pos[out[j]]
		if oki && okj {
			return pi < pj
		}
		return oki && !okj
	})
	return out
}

// Brand is the public branding shown on the login page and header.
type Brand struct {
	ServerName  string `json:"serverName"`
	LogoLight   string `json:"logoLight,omitempty"`
	LogoDark    string `json:"logoDark,omitempty"`
	LoginNotice string `json:"loginNotice,omitempty"`
	CustomCSS   string `json:"customCss,omitempty"`
}

// Validate checks brand fields; CustomCSS is sanitized separately.
func (b Brand) Validate() error {
	if len(b.ServerName) > 100 {
		return fmt.Errorf("serverName: too long")
	}
	if len(b.LoginNotice) > 2000 {
		return fmt.Errorf("loginNotice: too long")
	}
	for name, v := range map[string]string{"logoLight": b.LogoLight, "logoDark": b.LogoDark} {
		if v != "" && !strings.HasPrefix(v, "/") && !strings.HasPrefix(v, "https://") {
			return fmt.Errorf("%s: must be a local path or https URL", name)
		}
	}
	return nil
}

// Browse holds admin browse settings (batch 6).
type Browse struct {
	ServerDomains         []string `json:"serverDomains,omitempty"`
	ImageResize           bool     `json:"imageResize"`
	ImageMaxWidth         int      `json:"imageMaxWidth,omitempty"`
	ImageWebP             bool     `json:"imageWebp"`
	ImageCacheLimitMB     int      `json:"imageCacheLimitMb,omitempty"`
	MergeVersions         bool     `json:"mergeVersions"`
	VersionNameStyle      string   `json:"versionNameStyle,omitempty"` // suffix|badge|hidden
	CountIncludesVersions bool     `json:"countIncludesVersions"`
	SerialBadge           bool     `json:"serialBadge"`
	ShowDetailInfo        bool     `json:"showDetailInfo"`
	ShowPosterInfo        bool     `json:"showPosterInfo"`
	ShowEpisodeInfo       bool     `json:"showEpisodeInfo"`
	HidePathNonAdmin      bool     `json:"hidePathNonAdmin"`
	SubtitleStrictAuth    bool     `json:"subtitleStrictAuth"`
	AllowUserHomeCustom   bool     `json:"allowUserHomeCustom"`
	HomeHidePlayer        bool     `json:"homeHidePlayer"`
	HomeHideResume        bool     `json:"homeHideResume"`
	HomeHideNextEpisode   bool     `json:"homeHideNextEpisode"`
	HomeHiddenLibraries   []string `json:"homeHiddenLibraries,omitempty"`
	HomeCountMode         string   `json:"homeCountMode,omitempty"` // items|versions|none
	BadgeEnabled          bool     `json:"badgeEnabled"`
	BadgeThumb            bool     `json:"badgeThumb"`
	BadgeEpisode          bool     `json:"badgeEpisode"`
	BadgeStudio           bool     `json:"badgeStudio"`
	BadgeVideo            bool     `json:"badgeVideo"`
	BadgeAudio            bool     `json:"badgeAudio"`
	BadgeDuration         bool     `json:"badgeDuration"`
	BadgeRating           bool     `json:"badgeRating"`
	BadgeBilingual        bool     `json:"badgeBilingual"`
	BadgeLibraries        []string `json:"badgeLibraries,omitempty"`
}

// Validate checks browse settings constraints.
func (b Browse) Validate() error {
	if b.ImageMaxWidth < 0 || b.ImageMaxWidth > 4096 {
		return fmt.Errorf("imageMaxWidth: out of range 0..4096")
	}
	if b.ImageCacheLimitMB < 0 || b.ImageCacheLimitMB > 102400 {
		return fmt.Errorf("imageCacheLimitMb: out of range")
	}
	for _, d := range b.ServerDomains {
		if !strings.HasPrefix(d, "https://") && !strings.HasPrefix(d, "http://") {
			return fmt.Errorf("serverDomains: %q must start with http(s)://", d)
		}
	}
	switch b.VersionNameStyle {
	case "", "suffix", "badge", "hidden":
	default:
		return fmt.Errorf("versionNameStyle: invalid value %q", b.VersionNameStyle)
	}
	switch b.HomeCountMode {
	case "", "items", "versions", "none":
	default:
		return fmt.Errorf("homeCountMode: invalid value %q", b.HomeCountMode)
	}
	return nil
}

// Marshal is a small helper for persisting settings blobs.
func Marshal(v any) (string, error) {
	b, err := json.Marshal(v)
	return string(b), err
}

// ParseSettings decodes a stored settings blob; empty means unset.
func ParseSettings(s string) (Settings, error) {
	var out Settings
	if strings.TrimSpace(s) == "" {
		return out, nil
	}
	err := json.Unmarshal([]byte(s), &out)
	return out, err
}
