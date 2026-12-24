package library

import (
	"bytes"
	"encoding/xml"
	"os"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// NFO is the parsed subset of an Emby/Kodi NFO file.
type NFO struct {
	Title         string
	OriginalTitle string
	Year          int
	Plot          string
	Premiered     string
	TmdbID        string
	ImdbID        string
	// ProviderIDs holds every <uniqueid type="..."> (lowercase keys),
	// including unknown providers, so they round-trip (batch-5 follow-up).
	ProviderIDs map[string]string
	Genres      []string
	Studios     []string
	Actors      []NFOActor
	Season      int
	Episode     int
}

// NFOActor is one actor entry. ProviderIDs holds the actor's external
// ids from <uniqueid type="tmdb|imdb|..."> children (lowercase keys),
// plus <tmdbid>/<imdbid> child elements some writers emit.
type NFOActor struct {
	Name        string
	Role        string
	Character   string
	Thumb       string // <thumb> profile image URL (MoviePilot/Emby NFO)
	ProviderIDs map[string]string
}

type nfoXML struct {
	XMLName       xml.Name `xml:""`
	Title         string   `xml:"title"`
	OriginalTitle string   `xml:"originaltitle"`
	Year          string   `xml:"year"`
	Plot          string   `xml:"plot"`
	Premiered     string   `xml:"premiered"`
	Season        string   `xml:"season"`
	Episode       string   `xml:"episode"`
	Genres        []string `xml:"genre"`
	Studios       []string `xml:"studio"`
	UniqueIDs     []struct {
		Type  string `xml:"type,attr"`
		Value string `xml:",chardata"`
	} `xml:"uniqueid"`
	TmdbID string `xml:"tmdbid"`
	ImdbID string `xml:"imdbid"`
	Actors []struct {
		Name      string `xml:"name"`
		Role      string `xml:"role"`
		Type      string `xml:"type"`
		UniqueIDs []struct {
			Type  string `xml:"type,attr"`
			Value string `xml:",chardata"`
		} `xml:"uniqueid"`
		TmdbID string `xml:"tmdbid"`
		ImdbID string `xml:"imdbid"`
		Thumb  string `xml:"thumb"`
	} `xml:"actor"`
}

// ParseNFO reads an NFO file; returns nil without error if missing/unparsable.
func ParseNFO(path string) *NFO {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	n, err := parseNFOData(data)
	if err != nil {
		return nil
	}
	return n
}

var entityRe = regexp.MustCompile(`^(amp|lt|gt|quot|apos|#[0-9]+|#x[0-9a-fA-F]+);`)

// escapeBareAmps escapes & that does not start a valid XML entity.
func escapeBareAmps(data []byte) []byte {
	var out bytes.Buffer
	for i := 0; i < len(data); i++ {
		if data[i] == '&' && !entityRe.Match(data[i+1:]) {
			out.WriteString("&amp;")
			continue
		}
		out.WriteByte(data[i])
	}
	return out.Bytes()
}

// ParseNFORepair is ParseNFO with scanRepair semantics: a missing
// file is (nil, nil, nil); an existing file that fails strict XML
// parsing is retried after lenient sanitization (UTF-8 BOM, invalid
// XML characters, bare ampersands). On a successful repair it returns
// the parsed NFO plus the sanitized document bytes so the caller can
// replace the broken file; if repair also fails it returns the error.
func ParseNFORepair(path string) (nfo *NFO, repaired []byte, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, nil // missing NFO is not an error
	}
	if n, perr := parseNFOData(data); perr == nil {
		return n, nil, nil
	}
	clean := bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	// Drop runes that are illegal in XML 1.0.
	clean = bytes.Map(func(r rune) rune {
		if r == utf8.RuneError {
			return -1
		}
		if r < 0x20 && r != '\t' && r != '\n' && r != '\r' {
			return -1
		}
		return r
	}, clean)
	clean = escapeBareAmps(clean)
	n, perr := parseNFOData(clean)
	if perr != nil {
		return nil, nil, perr
	}
	return n, clean, nil
}

func parseNFOData(data []byte) (*NFO, error) {
	var x nfoXML
	if err := xml.Unmarshal(data, &x); err != nil {
		return nil, err
	}
	n := &NFO{
		Title:         strings.TrimSpace(x.Title),
		OriginalTitle: strings.TrimSpace(x.OriginalTitle),
		Plot:          strings.TrimSpace(x.Plot),
		Premiered:     strings.TrimSpace(x.Premiered),
		TmdbID:        strings.TrimSpace(x.TmdbID),
		ImdbID:        strings.TrimSpace(x.ImdbID),
		Season:        -1,
		Episode:       -1,
	}
	n.Year, _ = strconv.Atoi(strings.TrimSpace(x.Year))
	if n.Year == 0 && len(n.Premiered) >= 4 {
		n.Year, _ = strconv.Atoi(n.Premiered[:4])
	}
	if v, err := strconv.Atoi(strings.TrimSpace(x.Season)); err == nil {
		n.Season = v
	}
	if v, err := strconv.Atoi(strings.TrimSpace(x.Episode)); err == nil {
		n.Episode = v
	}
	ids := map[string]string{}
	for _, u := range x.UniqueIDs {
		if t := strings.ToLower(strings.TrimSpace(u.Type)); t != "" {
			ids[t] = strings.TrimSpace(u.Value)
		}
	}
	if n.TmdbID != "" {
		ids["tmdb"] = n.TmdbID
	}
	if n.ImdbID != "" {
		ids["imdb"] = n.ImdbID
	}
	n.ProviderIDs = NormalizeProviderIDs(ids)
	n.TmdbID = n.ProviderIDs["tmdb"]
	n.ImdbID = n.ProviderIDs["imdb"]
	for _, g := range x.Genres {
		if g = strings.TrimSpace(g); g != "" {
			n.Genres = append(n.Genres, g)
		}
	}
	for _, s := range x.Studios {
		if s = strings.TrimSpace(s); s != "" {
			n.Studios = append(n.Studios, s)
		}
	}
	for _, a := range x.Actors {
		name := strings.TrimSpace(a.Name)
		if name == "" {
			continue
		}
		role := strings.TrimSpace(a.Type)
		if role == "" {
			role = "Actor"
		}
		ids := map[string]string{}
		for _, u := range a.UniqueIDs {
			if t := strings.ToLower(strings.TrimSpace(u.Type)); t != "" {
				ids[t] = strings.TrimSpace(u.Value)
			}
		}
		if v := strings.TrimSpace(a.TmdbID); v != "" {
			ids["tmdb"] = v
		}
		if v := strings.TrimSpace(a.ImdbID); v != "" {
			ids["imdb"] = v
		}
		thumb := strings.TrimSpace(a.Thumb)
		if !strings.HasPrefix(thumb, "http://") && !strings.HasPrefix(thumb, "https://") {
			thumb = ""
		}
		n.Actors = append(n.Actors, NFOActor{Name: name, Role: role, Character: strings.TrimSpace(a.Role),
			Thumb: thumb, ProviderIDs: NormalizeProviderIDs(ids)})
	}
	return n, nil
}
