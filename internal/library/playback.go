package library

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Subtitle is one external subtitle file beside a media file.
type Subtitle struct {
	Path     string `json:"path"`
	Language string `json:"language,omitempty"`
	Format   string `json:"format"` // srt | ass | ssa | vtt | sub
	// Title carries extra filename tokens after the language
	// (Film.chi.双语.srt -> "双语"); used by duplicate detection.
	Title             string `json:"title,omitempty"`
	IsForced          bool   `json:"is_forced,omitempty"`
	IsDefault         bool   `json:"is_default,omitempty"`
	IsHearingImpaired bool   `json:"is_hearing_impaired,omitempty"`
}

var subtitleExts = map[string]bool{".srt": true, ".ass": true, ".ssa": true, ".vtt": true, ".sub": true}

// SubtitlesForFile finds sidecar subtitle files for a media file:
// <base>.<ext> and <base>.<lang>.<ext> in the same directory.
func SubtitlesForFile(filePath string) []Subtitle {
	dir := filepath.Dir(filePath)
	base := strings.TrimSuffix(filepath.Base(filePath), filepath.Ext(filePath))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []Subtitle
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(e.Name()))
		if !subtitleExts[ext] {
			continue
		}
		name := strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))
		if name == base {
			out = append(out, Subtitle{Path: filepath.Join(dir, e.Name()), Format: ext[1:]})
		} else if strings.HasPrefix(name, base+".") {
			// Suffix tokens: <lang>[.forced][.default][.sdh][.<title>...]
			// in any order. The first unrecognized token is the
			// language; later ones form the title (Film.chi.双语.srt).
			// "hi" is NOT an SDH marker here: it is Hindi's code.
			sub := Subtitle{Path: filepath.Join(dir, e.Name()), Format: ext[1:]}
			var titleParts []string
			for _, tok := range strings.Split(strings.TrimPrefix(name, base+"."), ".") {
				switch strings.ToLower(tok) {
				case "forced":
					sub.IsForced = true
				case "default":
					sub.IsDefault = true
				case "sdh", "cc":
					sub.IsHearingImpaired = true
				default:
					if sub.Language == "" {
						sub.Language = NormalizeLanguage(tok)
					} else if tok != "" {
						titleParts = append(titleParts, tok)
					}
				}
			}
			sub.Title = strings.Join(titleParts, " ")
			out = append(out, sub)
		}
	}
	// Stable order (language, forced last, filename) so external subtitle
	// indexes don't change across rescans/restarts/clients.
	sort.Slice(out, func(i, j int) bool {
		if out[i].Language != out[j].Language {
			return out[i].Language < out[j].Language
		}
		if out[i].IsForced != out[j].IsForced {
			return !out[i].IsForced
		}
		return out[i].Path < out[j].Path
	})
	return out
}

// RuntimeTicks extracts a duration from stored mediainfo JSON (Emby-style
// sibling files). Returns 0 when unknown. 1 second = 10^7 ticks.
func RuntimeTicks(f ItemFile) int64 {
	if f.MediainfoJSON == "" {
		return 0
	}
	var v any
	if err := json.Unmarshal([]byte(f.MediainfoJSON), &v); err != nil {
		return 0
	}
	if ticks := findTicks(v); ticks > 0 {
		return ticks
	}
	if secs := findDurationSeconds(v); secs > 0 {
		return int64(secs * 1e7)
	}
	return 0
}

func findTicks(v any) int64 {
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			if strings.EqualFold(k, "runtimeticks") {
				if n, ok := val.(float64); ok && n > 0 {
					return int64(n)
				}
			}
		}
		for _, val := range t {
			if n := findTicks(val); n > 0 {
				return n
			}
		}
	case []any:
		for _, val := range t {
			if n := findTicks(val); n > 0 {
				return n
			}
		}
	}
	return 0
}

func findDurationSeconds(v any) float64 {
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			lk := strings.ToLower(k)
			if lk == "duration" || lk == "durationseconds" || lk == "length" || lk == "runtime" {
				if n := asFloat(val); n > 0 {
					return n
				}
			}
		}
		for _, val := range t {
			if n := findDurationSeconds(val); n > 0 {
				return n
			}
		}
	case []any:
		for _, val := range t {
			if n := findDurationSeconds(val); n > 0 {
				return n
			}
		}
	}
	return 0
}

// asFloat accepts JSON numbers and numeric strings (ffprobe style).
func asFloat(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case string:
		f, _ := strconv.ParseFloat(n, 64)
		return f
	}
	return 0
}

// FileByID returns one item file by id.
func (s *Service) FileByID(fileID int64) (*ItemFile, error) {
	var f ItemFile
	var isStrm int
	err := s.db().QueryRow(`SELECT id, item_id, path, size, mtime, is_strm, strm_target, mediainfo_json, bitrate
		FROM item_files WHERE id = ?`, fileID).
		Scan(&f.ID, &f.ItemID, &f.Path, &f.Size, &f.Mtime, &isStrm, &f.StrmTarget, &f.MediainfoJSON, &f.Bitrate)
	if err != nil {
		return nil, err
	}
	f.IsStrm = isStrm == 1
	return &f, nil
}

// DeleteItem removes an item (and its subtree) from the database. With
// deep=true it also deletes the media files from disk; for .strm files with
// a local target, the target file is deleted too (HeHe-Emby-style deep delete).
// Parent directories are removed when they become empty.
func (s *Service) DeleteItem(itemID int64, deep bool) error {
	detail, err := s.GetItem(itemID, 0)
	if err != nil {
		return err
	}
	var files []ItemFile
	files = append(files, detail.Files...)
	// Collect descendant files (seasons/episodes) before the cascade delete.
	var walk func(it Item) error
	walk = func(it Item) error {
		d, err := s.GetItem(it.ID, 0)
		if err != nil {
			return err
		}
		files = append(files, d.Files...)
		for _, c := range d.Children {
			if err := walk(c); err != nil {
				return err
			}
		}
		return nil
	}
	for _, c := range detail.Children {
		if err := walk(c); err != nil {
			return err
		}
	}

	if _, err := s.db().Exec(`DELETE FROM items WHERE id = ?`, itemID); err != nil {
		return err
	}
	if !deep {
		return nil
	}
	for _, f := range files {
		if f.IsStrm && f.StrmTarget != "" && !isHTTPURL(f.StrmTarget) {
			os.Remove(f.StrmTarget)
			os.Remove(filepath.Dir(f.StrmTarget)) // only succeeds when empty
		}
		os.Remove(f.Path)
		os.Remove(filepath.Dir(f.Path)) // only succeeds when empty
	}
	if detail.Path != "" {
		os.Remove(detail.Path) // title dir, only when empty
	}
	return nil
}

func isHTTPURL(s string) bool {
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://")
}

// ContainerOf returns the file container (extension) for playback info.
func ContainerOf(path string) string {
	return strings.TrimPrefix(strings.ToLower(filepath.Ext(path)), ".")
}

// NormalizeLanguage maps common 2-letter codes to ISO 639-2 three-letter
// codes Emby clients expect; already-3-letter codes pass through.
func NormalizeLanguage(code string) string {
	switch strings.ToLower(code) {
	case "zh", "cn":
		return "chi"
	case "en":
		return "eng"
	case "ja", "jp":
		return "jpn"
	case "ko", "kr":
		return "kor"
	case "fr":
		return "fra"
	case "de":
		return "deu"
	case "es":
		return "spa"
	case "ru":
		return "rus"
	case "pt":
		return "por"
	case "it":
		return "ita"
	case "ar":
		return "ara"
	case "hi":
		return "hin"
	case "th":
		return "tha"
	case "vi":
		return "vie"
	default:
		return strings.ToLower(code)
	}
}
