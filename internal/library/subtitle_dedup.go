package library

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// Duplicate subtitle detection (batch 5b, REVERSED by the batch-5
// follow-up 小八对照).
//
// Emby口径: an embedded track and an external sidecar in the same
// language are BOTH legitimate (distinguished by IsExternal /
// DeliveryMethod) and must both be presented. The original 5b rule
// hid the embedded copy of a same-language/same-format sidecar; that
// was wrong and is reversed here.
//
// What IS a duplicate is the same SOURCE presented twice:
//   - the same external file listed twice (same canonical path, or
//     two paths that are the same file: symlink / hardlink), and
//   - a mediainfo stream that is really an external sidecar mixed
//     into the container stream list (the Nova 0.18.5 root cause:
//     mediainfo/SyncMediaInfo contamination producing duplicate
//     tracks, 404s and seek stalls). Such a stream carries the
//     sidecar's filename (ffprobe "filename" field / tag) or, in
//     Emby-style mediainfo, IsExternal/DeliveryMethod=External.
//
// Language, codec family, title, forced/SDH flags are NOT dedup keys:
// Film.chi.srt + Film.zh.srt are two files the user put there, and
// embedded chi + external chi.srt coexist.
//
// Index stability (0.9.0 subtitle index space): indexes are assigned
// first and never renumbered. Embedded tracks keep their ffprobe
// index; external tracks keep base+position in the full sorted
// sidecar list (base = highest container index + 1). Dedup only
// removes entries from presentation, leaving gaps. A kept track's
// Index and DeliveryUrl are identical whether or not a same-source
// duplicate exists, DefaultSubtitleStreamIndex does not drift, and
// the subtitle endpoint keeps decoding index -> full sidecar list,
// so a previously issued DeliveryUrl still serves the same file.
// An index that no longer resolves (file removed) is an explicit
// 404 at the endpoint, never a silent remap to another track.
//
// Stored mediainfo is additionally sanitized on write
// (SanitizeMediainfoJSON): external-subtitle entries are stripped so
// mediainfo only ever describes embedded streams, and re-applying
// the same SyncMediaInfo payload is idempotent (no track growth).
// Legacy contaminated rows are hidden at presentation by the rules
// above and counted by the admin self-check; the repair endpoint
// rewrites them sanitized (dry-run reports first, repair is a
// separate explicit call).

// EmbeddedSubtitle is one subtitle stream inside the container,
// parsed from stored ffprobe mediainfo.
type EmbeddedSubtitle struct {
	Index             int    `json:"index"`
	Codec             string `json:"codec"`
	Language          string `json:"language,omitempty"`
	Title             string `json:"title,omitempty"`
	IsForced          bool   `json:"is_forced,omitempty"`
	IsDefault         bool   `json:"is_default,omitempty"`
	IsHearingImpaired bool   `json:"is_hearing_impaired,omitempty"`
	// Filename is set only on contaminated mediainfo streams that
	// carry the external sidecar's file name.
	Filename string `json:"filename,omitempty"`
}

// KeptExternalSubtitle is a sidecar subtitle that survives dedup,
// with its stable MediaStreams index. EffectiveDefault is the
// presented IsDefault: the file's own default flag, or a default
// transferred from a same-source duplicate entry (same file listed
// twice, once marked default).
type KeptExternalSubtitle struct {
	Subtitle
	Index            int  `json:"index"`
	EffectiveDefault bool `json:"effective_default,omitempty"`
}

// HiddenSubtitle is one same-source duplicate removed from
// presentation; KeptIndex is the surviving entry for that source.
type HiddenSubtitle struct {
	Index        int    `json:"index"`
	External     bool   `json:"external"`
	Language     string `json:"language,omitempty"`
	Codec        string `json:"codec"`
	Title        string `json:"title,omitempty"`
	KeptIndex    int    `json:"kept_index"`
	KeptExternal bool   `json:"kept_external"`
	// Reason: duplicate_external_file | mediainfo_external_subtitle |
	// duplicate_embedded_index.
	Reason string `json:"reason"`
	// Occurrence is the 0-based position among embedded subtitle
	// streams sharing Index (contaminated mediainfo can reuse an
	// index a genuine stream also carries; presentation hides this
	// occurrence only, not the genuine one).
	Occurrence int `json:"occurrence,omitempty"`
}

// SubtitleDedup is the dedup result for one file: kept embedded
// tracks, kept external tracks (stable indexes), and every hidden
// same-source duplicate.
type SubtitleDedup struct {
	Embedded []EmbeddedSubtitle
	External []KeptExternalSubtitle
	Hidden   []HiddenSubtitle
}

// HiddenEmbeddedIndexes is the set of embedded ffprobe indexes to
// omit from MediaStreams (contaminated / duplicate-index streams).
func (d SubtitleDedup) HiddenEmbeddedIndexes() map[int]bool {
	out := map[int]bool{}
	for _, h := range d.Hidden {
		if !h.External {
			out[h.Index] = true
		}
	}
	return out
}

// HiddenEmbeddedOccurrences maps stream index -> set of occurrence
// ordinals to omit from MediaStreams.
func (d SubtitleDedup) HiddenEmbeddedOccurrences() map[int]map[int]bool {
	out := map[int]map[int]bool{}
	for _, h := range d.Hidden {
		if h.External {
			continue
		}
		if out[h.Index] == nil {
			out[h.Index] = map[int]bool{}
		}
		out[h.Index][h.Occurrence] = true
	}
	return out
}

type probeStreamLite struct {
	Index     int    `json:"index"`
	CodecName string `json:"codec_name"`
	CodecType string `json:"codec_type"`
	Filename  string `json:"filename"`
	Tags      struct {
		Language string `json:"language"`
		Title    string `json:"title"`
		Filename string `json:"filename"`
	} `json:"tags"`
	Disposition struct {
		Default         int `json:"default"`
		Forced          int `json:"forced"`
		HearingImpaired int `json:"hearing_impaired"`
	} `json:"disposition"`
}

func (st probeStreamLite) filename() string {
	if st.Filename != "" {
		return st.Filename
	}
	return st.Tags.Filename
}

func parseProbeStreamsLite(mediainfoJSON string) []probeStreamLite {
	if mediainfoJSON == "" {
		return nil
	}
	var probe struct {
		Streams []probeStreamLite `json:"streams"`
	}
	if err := json.Unmarshal([]byte(mediainfoJSON), &probe); err != nil {
		return nil
	}
	return probe.Streams
}

// EmbeddedSubtitles returns the container's subtitle streams from
// stored mediainfo (nil when unprobed), including any contaminated
// external entries (Filename set) so callers can judge them.
func EmbeddedSubtitles(f ItemFile) []EmbeddedSubtitle {
	var out []EmbeddedSubtitle
	for _, st := range parseProbeStreamsLite(f.MediainfoJSON) {
		if st.CodecType != "subtitle" {
			continue
		}
		out = append(out, EmbeddedSubtitle{
			Index:             st.Index,
			Codec:             strings.ToLower(st.CodecName),
			Language:          NormalizeLanguage(st.Tags.Language),
			Title:             st.Tags.Title,
			IsForced:          st.Disposition.Forced == 1,
			IsDefault:         st.Disposition.Default == 1,
			IsHearingImpaired: st.Disposition.HearingImpaired == 1,
			Filename:          st.filename(),
		})
	}
	return out
}

// ExternalSubtitleBase is the MediaStreams Index of the first
// external subtitle: one past the highest container stream index
// (the fallback video stream occupies 0, so unprobed files start at
// 1). Single source for presentation and the subtitle endpoint.
func ExternalSubtitleBase(f ItemFile) int {
	streams := parseProbeStreamsLite(f.MediainfoJSON)
	if len(streams) == 0 {
		return 1
	}
	maxIdx := -1
	for _, st := range streams {
		if st.Index > maxIdx {
			maxIdx = st.Index
		}
	}
	return maxIdx + 1
}

// canonicalSubtitlePath is the same-source identity of a subtitle
// file: absolute, cleaned, symlinks resolved when possible.
func canonicalSubtitlePath(path string) string {
	if path == "" {
		return ""
	}
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	path = filepath.Clean(path)
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	return path
}

// sameSubtitleFile reports whether two paths are the same source
// file (canonical path equal, or same inode via symlink/hardlink).
func sameSubtitleFile(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if canonicalSubtitlePath(a) == canonicalSubtitlePath(b) {
		return true
	}
	ia, errA := os.Stat(a)
	ib, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(ia, ib)
}

// contaminatedSidecarIndex returns the position in subs that a
// mediainfo subtitle stream's filename points at, or -1 when the
// stream is a genuine embedded track. A filename with a subtitle
// extension that matches a sidecar (by resolved path or by exact
// basename in the media directory) marks contamination; a subtitle
// stream carrying any external filename is never a container stream.
func contaminatedSidecarIndex(mediaPath, filename string, subs []Subtitle) int {
	if filename == "" {
		return -1
	}
	if !subtitleExts[strings.ToLower(filepath.Ext(filename))] {
		return -1
	}
	candidate := filename
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(filepath.Dir(mediaPath), candidate)
	}
	for i, sub := range subs {
		if sameSubtitleFile(candidate, sub.Path) ||
			filepath.Base(filename) == filepath.Base(sub.Path) {
			return i
		}
	}
	return -2 // external filename, but no matching sidecar on disk
}

// DedupSubtitles computes the kept/hidden subtitle tracks for one
// file under same-source rules (see header). External indexes are
// assigned from the full sorted sidecar list before any hiding, so
// kept indexes never shift.
func DedupSubtitles(f ItemFile) SubtitleDedup {
	base := ExternalSubtitleBase(f)
	subs := SubtitlesForFile(f.Path)

	var out SubtitleDedup
	// Phase A: same external file listed twice (canonical path /
	// same inode). First in the stable sort order wins; a hidden
	// entry's default flag transfers (it is the same file).
	keptPosBySub := make([]int, len(subs)) // subs position -> kept index, -1 hidden
	for i := range keptPosBySub {
		keptPosBySub[i] = -1
	}
	type keptExt struct {
		kept KeptExternalSubtitle
	}
	var kept []keptExt
	for i, sub := range subs {
		idx := base + i
		dupOf := -1
		for j := range kept {
			if sameSubtitleFile(sub.Path, kept[j].kept.Path) {
				dupOf = j
				break
			}
		}
		if dupOf >= 0 {
			if sub.IsDefault {
				kept[dupOf].kept.EffectiveDefault = true
			}
			out.Hidden = append(out.Hidden, HiddenSubtitle{
				Index: idx, External: true, Language: sub.Language,
				Codec: sub.Format, Title: sub.Title,
				KeptIndex: kept[dupOf].kept.Index, KeptExternal: true,
				Reason: "duplicate_external_file",
			})
			continue
		}
		keptPosBySub[i] = len(kept)
		kept = append(kept, keptExt{kept: KeptExternalSubtitle{
			Subtitle: sub, Index: idx, EffectiveDefault: sub.IsDefault,
		}})
	}

	// Phase B: embedded streams. Genuine embedded tracks are always
	// kept, even when a same-language sidecar exists. Only
	// contaminated external entries and repeated stream indexes
	// (same source twice in mediainfo) are hidden.
	seenIndex := map[int]bool{}
	occurrence := map[int]int{}
	for _, emb := range EmbeddedSubtitles(f) {
		occ := occurrence[emb.Index]
		occurrence[emb.Index]++
		if pos := contaminatedSidecarIndex(f.Path, emb.Filename, subs); pos != -1 {
			keptIndex, keptExternal := -1, true
			if pos >= 0 && keptPosBySub[pos] >= 0 {
				keptIndex = kept[keptPosBySub[pos]].kept.Index
			} else if pos >= 0 {
				// Sidecar itself was a same-source duplicate; point
				// at its surviving entry via the hidden record.
				for _, h := range out.Hidden {
					if h.External && h.Index == base+pos {
						keptIndex = h.KeptIndex
					}
				}
			}
			out.Hidden = append(out.Hidden, HiddenSubtitle{
				Index: emb.Index, External: false, Language: emb.Language,
				Codec: emb.Codec, Title: emb.Title,
				KeptIndex: keptIndex, KeptExternal: keptExternal,
				Reason: "mediainfo_external_subtitle", Occurrence: occ,
			})
			continue
		}
		if seenIndex[emb.Index] {
			out.Hidden = append(out.Hidden, HiddenSubtitle{
				Index: emb.Index, External: false, Language: emb.Language,
				Codec: emb.Codec, Title: emb.Title,
				KeptIndex: emb.Index, KeptExternal: false,
				Reason: "duplicate_embedded_index", Occurrence: occ,
			})
			continue
		}
		seenIndex[emb.Index] = true
		out.Embedded = append(out.Embedded, emb)
	}

	for _, k := range kept {
		out.External = append(out.External, k.kept)
	}
	return out
}

// --- mediainfo sanitization (embedded-only, idempotent) ---

// SanitizeMediainfoJSON strips external-subtitle contamination from
// a mediainfo payload before storage, so stored mediainfo only ever
// describes embedded streams:
//   - ffprobe form: subtitle streams carrying an external filename,
//     and repeated stream indexes, are dropped.
//   - Emby form (MediaSources[].MediaStreams): subtitle entries with
//     IsExternal=true or DeliveryMethod=External, and repeated
//     indexes, are dropped.
//
// Everything else is preserved verbatim. Unparseable payloads and
// payloads without contamination are returned unchanged, and
// sanitizing twice equals sanitizing once (SyncMediaInfo idempotent:
// re-applying the same payload never grows the track list).
// Returns the cleaned JSON and how many entries were removed.
func SanitizeMediainfoJSON(raw string) (string, int) {
	if strings.TrimSpace(raw) == "" {
		return raw, 0
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &root); err != nil {
		return raw, 0
	}
	removed := 0
	changed := false

	if streamsRaw, ok := root["streams"]; ok {
		var streams []map[string]json.RawMessage
		if err := json.Unmarshal(streamsRaw, &streams); err == nil {
			keptStreams := streams[:0]
			seen := map[int]bool{}
			for _, st := range streams {
				var lite probeStreamLite
				rawSt, _ := json.Marshal(st)
				json.Unmarshal(rawSt, &lite)
				if lite.CodecType == "subtitle" &&
					contaminatedSidecarIndex("", lite.filename(), nil) != -1 {
					removed++
					changed = true
					continue
				}
				if seen[lite.Index] && lite.CodecType != "" {
					removed++
					changed = true
					continue
				}
				seen[lite.Index] = true
				keptStreams = append(keptStreams, st)
			}
			if changed {
				if keptStreams == nil {
					keptStreams = []map[string]json.RawMessage{}
				}
				enc, err := json.Marshal(keptStreams)
				if err != nil {
					return raw, 0
				}
				root["streams"] = enc
			}
		}
	}

	if sourcesRaw, ok := root["MediaSources"]; ok {
		var sources []map[string]json.RawMessage
		if err := json.Unmarshal(sourcesRaw, &sources); err == nil {
			sourcesChanged := false
			for _, src := range sources {
				streamsRaw, ok := src["MediaStreams"]
				if !ok {
					continue
				}
				var streams []map[string]json.RawMessage
				if err := json.Unmarshal(streamsRaw, &streams); err != nil {
					continue
				}
				keptStreams := streams[:0]
				seen := map[int]bool{}
				for _, st := range streams {
					var typ, delivery string
					var isExternal bool
					var index int
					json.Unmarshal(st["Type"], &typ)
					json.Unmarshal(st["DeliveryMethod"], &delivery)
					json.Unmarshal(st["IsExternal"], &isExternal)
					json.Unmarshal(st["Index"], &index)
					if strings.EqualFold(typ, "Subtitle") &&
						(isExternal || strings.EqualFold(delivery, "External")) {
						removed++
						sourcesChanged = true
						continue
					}
					if seen[index] && typ != "" {
						removed++
						sourcesChanged = true
						continue
					}
					seen[index] = true
					keptStreams = append(keptStreams, st)
				}
				if keptStreams == nil {
					keptStreams = []map[string]json.RawMessage{}
				}
				enc, err := json.Marshal(keptStreams)
				if err != nil {
					return raw, 0
				}
				src["MediaStreams"] = enc
			}
			if sourcesChanged {
				changed = true
				enc, err := json.Marshal(sources)
				if err != nil {
					return raw, 0
				}
				root["MediaSources"] = enc
			}
		}
	}

	if !changed {
		return raw, 0
	}
	enc, err := json.Marshal(root)
	if err != nil {
		return raw, 0
	}
	return string(enc), removed
}

// MediainfoExternalSubtitleCount counts contaminated external
// subtitle entries in stored mediainfo (self-check / repair dry-run)
// without modifying anything.
func MediainfoExternalSubtitleCount(raw string) int {
	_, removed := SanitizeMediainfoJSON(raw)
	return removed
}
