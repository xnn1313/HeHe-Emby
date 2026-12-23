package library

import (
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// VideoExts are file extensions treated as playable media.
var VideoExts = map[string]bool{
	".mkv": true, ".mp4": true, ".avi": true, ".mov": true, ".wmv": true,
	".flv": true, ".ts": true, ".m2ts": true, ".iso": true, ".webm": true,
	".strm": true, ".rmvb": true, ".mpg": true, ".mpeg": true,
}

// IsVideoFile reports whether a path looks like a media file.
func IsVideoFile(path string) bool {
	return VideoExts[strings.ToLower(filepath.Ext(path))]
}

var (
	seasonEpisodeRe = regexp.MustCompile(`(?i)[Ss](\d{1,2})[Ee](\d{1,3})`)
	// 第1季第2集 / 第01集 / 第2话 / 第3期 (Chinese episode naming).
	cnSeasonEpisodeRe = regexp.MustCompile(`第\s*(\d{1,2}|[一二三四五六七八九十]+)\s*季.*?第\s*(\d{1,3})\s*[集话期]`)
	cnEpisodeRe       = regexp.MustCompile(`第\s*(\d{1,3})\s*[集话期]`)
	episodeOnlyRe     = regexp.MustCompile(`(?i)(?:^|[^A-Za-z])(?:EP|E)(\d{1,3})(?:[^0-9]|$)`)
	yearRe            = regexp.MustCompile(`(?:^|[\s(\[])(\d{4})(?:[\s)\]]|$)`)
	// "Season 1" / "Season.01" / "S01" / "Season 1 (2020)".
	seasonDirRe   = regexp.MustCompile(`(?i)^(?:season[\s._-]*|s)(\d{1,2})(?:\s*\(.*\))?$`)
	cnSeasonDirRe = regexp.MustCompile(`^第\s*(\d{1,2}|[一二三四五六七八九十]+)\s*季(?:\s*\(.*\))?$`)
	// junk suffixes commonly appended to release names
	junkRe = regexp.MustCompile(`(?i)[\s._\-\[]+(?:2160p|1080p|720p|480p|4k|uhd|hdr10?\+?|dv|bluray|blu-ray|web-?dl|webrip|hdtv|remux|x26[45]|h\.?26[45]|hevc|avc|aac|dts|truehd|atmos|ddp?\d|flac|proper|repack|internal|extended|uncut|remastered).*$`)
)

// ParseSeasonEpisode extracts S/E numbers from a filename; -1 when absent.
// Recognizes S01E02, 第1季第2集, 第02集, EP02 and bare E02.
func ParseSeasonEpisode(name string) (season, episode int) {
	season, episode = -1, -1
	if m := seasonEpisodeRe.FindStringSubmatch(name); m != nil {
		season, _ = strconv.Atoi(m[1])
		episode, _ = strconv.Atoi(m[2])
		return
	}
	if m := cnSeasonEpisodeRe.FindStringSubmatch(name); m != nil {
		season = parseCnNumber(m[1])
		episode, _ = strconv.Atoi(m[2])
		return
	}
	if m := cnEpisodeRe.FindStringSubmatch(name); m != nil {
		episode, _ = strconv.Atoi(m[1])
		return
	}
	if m := episodeOnlyRe.FindStringSubmatch(name); m != nil {
		episode, _ = strconv.Atoi(m[1])
	}
	return
}

// parseCnNumber parses Arabic digits or a small Chinese numeral (一..九十九).
func parseCnNumber(s string) int {
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	digits := map[rune]int{'一': 1, '二': 2, '三': 3, '四': 4, '五': 5, '六': 6, '七': 7, '八': 8, '九': 9}
	n, pending := 0, 0
	for _, r := range s {
		switch {
		case r == '十':
			if pending == 0 {
				pending = 1
			}
			n += pending * 10
			pending = 0
		default:
			pending = digits[r]
		}
	}
	return n + pending
}

// ParseSeasonDir returns the season number for dirs like "Season 1", "S01",
// "第1季", "第一季"; "Specials"/"特别篇" map to season 0. -1 when not a
// season directory. Duplicate spellings of one season therefore merge.
func ParseSeasonDir(name string) int {
	name = strings.TrimSpace(name)
	switch strings.ToLower(name) {
	case "specials", "special", "特别篇", "特別編", "番外", "番外篇":
		return 0
	}
	if m := seasonDirRe.FindStringSubmatch(name); m != nil {
		n, _ := strconv.Atoi(m[1])
		return n
	}
	if m := cnSeasonDirRe.FindStringSubmatch(name); m != nil {
		return parseCnNumber(m[1])
	}
	return -1
}

// extraDirNames are directory names whose video content is extras, not
// main items (Emby/Kodi convention).
var extraDirNames = map[string]bool{
	"extras": true, "extra": true, "trailers": true, "trailer": true,
	"featurettes": true, "featurette": true, "behind the scenes": true,
	"deleted scenes": true, "interviews": true, "scenes": true,
	"shorts": true, "special features": true, "samples": true,
	"sample": true, "花絮": true, "预告": true, "预告片": true,
	"特辑": true, "删减片段": true, "幕后": true,
}

// extraFileRe matches sample/trailer/featurette filename tokens. The token
// must not lead the name, so "Trailer Park Boys S01E01" stays an episode
// and a movie literally named "Sample (2020)" stays a movie; the common
// release forms "movie-sample.mkv", "movie.trailer.mkv", "sample.mkv"
// (whole basename) match.
var extraFileRe = regexp.MustCompile(`(?i)(?:^|[\s._\-])(sample|trailer|featurette|behindthescenes|deletedscene)(?:[\s._\-]|$)`)

// IsExtraFile reports whether a file (by its path relative to the library
// root) is an extra/sample/trailer that must not become a main item.
// rel uses the OS separator. Episode-numbered files are exempt from the
// filename rule (only an extras directory marks them), since series
// titles can contain those words.
func IsExtraFile(rel string) bool {
	parts := strings.Split(rel, string(filepath.Separator))
	for _, dir := range parts[:len(parts)-1] {
		if extraDirNames[strings.ToLower(strings.TrimSpace(dir))] {
			return true
		}
	}
	base := parts[len(parts)-1]
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	// A trailing -trailer/-sample/-featurette suffix is an extra even on
	// an episode-numbered name ("Show.S01E01-trailer.mkv").
	lower := strings.ToLower(stem)
	for _, suf := range []string{"-trailer", ".trailer", "_trailer", "-sample", ".sample", "_sample",
		"-featurette", ".featurette", "_featurette"} {
		if strings.HasSuffix(lower, suf) {
			return true
		}
	}
	if season, episode := ParseSeasonEpisode(base); season >= 0 || episode >= 0 {
		return false
	}
	if strings.EqualFold(stem, "sample") || strings.EqualFold(stem, "trailer") {
		return true
	}
	// Token must not be the first word of the title.
	loc := extraFileRe.FindStringIndex(stem)
	return loc != nil && loc[0] > 0
}

// CleanTitle turns a file/dir name into a display title and year.
// "The.Matrix.1999.1080p.BluRay" -> ("The Matrix", 1999)
func CleanTitle(raw string) (string, int) {
	name := raw
	if ext := filepath.Ext(name); ext != "" {
		name = strings.TrimSuffix(name, ext)
	}
	// Strip episode numbering ("Root Show S01E01" -> "Root Show").
	if loc := seasonEpisodeRe.FindStringIndex(name); loc != nil {
		name = name[:loc[0]]
	}
	if loc := cnSeasonEpisodeRe.FindStringIndex(name); loc != nil {
		name = name[:loc[0]]
	}
	name = strings.NewReplacer(".", " ", "_", " ").Replace(name)
	year := 0
	if m := yearRe.FindStringSubmatchIndex(name); m != nil {
		year, _ = strconv.Atoi(name[m[2]:m[3]])
		if year < 1900 || year > 2100 {
			year = 0
		} else {
			// Cut everything from the year marker onward (release junk follows).
			name = name[:m[0]]
		}
	}
	name = junkRe.ReplaceAllString(name, "")
	name = strings.Join(strings.Fields(name), " ")
	name = strings.Trim(name, " -[]()")
	return name, year
}

// SortName strips a leading article for sorting.
func SortName(name string) string {
	lower := strings.ToLower(name)
	for _, art := range []string{"the ", "a ", "an "} {
		if strings.HasPrefix(lower, art) {
			return name[len(art):]
		}
	}
	return name
}
