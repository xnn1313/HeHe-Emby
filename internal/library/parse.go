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
	episodeOnlyRe   = regexp.MustCompile(`(?i)(?:^|[^A-Za-z])[Ee](\d{1,3})(?:[^0-9]|$)`)
	yearRe          = regexp.MustCompile(`(?:^|[\s(\[])(\d{4})(?:[\s)\]]|$)`)
	seasonDirRe     = regexp.MustCompile(`(?i)^(?:season\s*|s)(\d{1,2})$`)
	// junk suffixes commonly appended to release names
	junkRe = regexp.MustCompile(`(?i)[\s._\-\[]+(?:2160p|1080p|720p|480p|4k|uhd|hdr10?\+?|dv|bluray|blu-ray|web-?dl|webrip|hdtv|remux|x26[45]|h\.?26[45]|hevc|avc|aac|dts|truehd|atmos|ddp?\d|flac|proper|repack|internal|extended|uncut|remastered).*$`)
)

// ParseSeasonEpisode extracts S/E numbers from a filename; -1 when absent.
func ParseSeasonEpisode(name string) (season, episode int) {
	season, episode = -1, -1
	if m := seasonEpisodeRe.FindStringSubmatch(name); m != nil {
		season, _ = strconv.Atoi(m[1])
		episode, _ = strconv.Atoi(m[2])
		return
	}
	if m := episodeOnlyRe.FindStringSubmatch(name); m != nil {
		episode, _ = strconv.Atoi(m[1])
	}
	return
}

// ParseSeasonDir returns the season number for dirs like "Season 1" / "S01".
func ParseSeasonDir(name string) int {
	m := seasonDirRe.FindStringSubmatch(strings.TrimSpace(name))
	if m == nil {
		return -1
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

// CleanTitle turns a file/dir name into a display title and year.
// "The.Matrix.1999.1080p.BluRay" -> ("The Matrix", 1999)
func CleanTitle(raw string) (string, int) {
	name := raw
	if ext := filepath.Ext(name); ext != "" {
		name = strings.TrimSuffix(name, ext)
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
