package library

import (
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// NFO write-back (normal mode only): after a successful scrape the metadata
// is written next to the media in Emby/Kodi NFO format so other servers
// (Emby included) can read it. Readonly libraries never get writes.

type nfoWriteXML struct {
	XMLName   xml.Name `xml:""`
	Title     string   `xml:"title,omitempty"`
	Year      string   `xml:"year,omitempty"`
	Plot      string   `xml:"plot,omitempty"`
	Premiered string   `xml:"premiered,omitempty"`
	Rating    string   `xml:"rating,omitempty"`
	Season    string   `xml:"season,omitempty"`
	Episode   string   `xml:"episode,omitempty"`
	Genres    []string `xml:"genre,omitempty"`
	Studios   []string `xml:"studio,omitempty"`
	UniqueIDs []struct {
		Type  string `xml:"type,attr"`
		Value string `xml:",chardata"`
	} `xml:"uniqueid,omitempty"`
	Actors []struct {
		Name string `xml:"name"`
		Role string `xml:"role,omitempty"`
		Type string `xml:"type,omitempty"`
	} `xml:"actor,omitempty"`
}

// NFOPathForItem returns where an item's NFO belongs (Emby naming).
func NFOPathForItem(detail *ItemDetail) string {
	switch detail.Type {
	case "movie":
		if len(detail.Files) > 0 {
			f := detail.Files[0].Path
			// Loose movie (file directly in library root): <basename>.nfo.
			if detail.Path == f {
				return strings.TrimSuffix(f, filepath.Ext(f)) + ".nfo"
			}
		}
		return filepath.Join(detail.Path, "movie.nfo")
	case "series":
		return filepath.Join(detail.Path, "tvshow.nfo")
	case "season":
		return filepath.Join(detail.Path, "season.nfo")
	case "episode":
		if len(detail.Files) > 0 {
			f := detail.Files[0].Path
			return strings.TrimSuffix(f, filepath.Ext(f)) + ".nfo"
		}
	}
	return ""
}

// WriteNFOForItem writes the item's current metadata as an NFO file.
// The caller is responsible for only calling this in normal mode.
func (s *Service) WriteNFOForItem(itemID int64) error {
	detail, err := s.GetItem(itemID, 0)
	if err != nil {
		return err
	}
	path := NFOPathForItem(detail)
	if path == "" {
		return fmt.Errorf("no NFO path for item type %q", detail.Type)
	}
	root := "movie"
	switch detail.Type {
	case "series":
		root = "tvshow"
	case "season":
		root = "season"
	case "episode":
		root = "episodedetails"
	}
	x := nfoWriteXML{XMLName: xml.Name{Local: root}, Title: detail.Name, Plot: detail.Overview, Premiered: detail.PremiereDate}
	if detail.Year > 0 {
		x.Year = strconv.Itoa(detail.Year)
	}
	if detail.Rating > 0 {
		x.Rating = strconv.FormatFloat(detail.Rating, 'f', 1, 64)
	}
	if detail.Type == "episode" || detail.Type == "season" {
		if detail.SeasonNumber >= 0 {
			x.Season = strconv.Itoa(detail.SeasonNumber)
		}
	}
	if detail.Type == "episode" && detail.EpisodeNumber >= 0 {
		x.Episode = strconv.Itoa(detail.EpisodeNumber)
	}
	for _, t := range detail.Tags {
		if t.Kind == "genre" {
			x.Genres = append(x.Genres, t.Name)
		}
		if t.Kind == "studio" {
			x.Studios = append(x.Studios, t.Name)
		}
	}
	if detail.TmdbID != "" {
		x.UniqueIDs = append(x.UniqueIDs, struct {
			Type  string `xml:"type,attr"`
			Value string `xml:",chardata"`
		}{"tmdb", detail.TmdbID})
	}
	if detail.ImdbID != "" {
		x.UniqueIDs = append(x.UniqueIDs, struct {
			Type  string `xml:"type,attr"`
			Value string `xml:",chardata"`
		}{"imdb", detail.ImdbID})
	}
	for _, p := range detail.People {
		x.Actors = append(x.Actors, struct {
			Name string `xml:"name"`
			Role string `xml:"role,omitempty"`
			Type string `xml:"type,omitempty"`
		}{p.Name, p.Character, p.Role})
	}
	data, err := xml.MarshalIndent(x, "", "  ")
	if err != nil {
		return err
	}
	out := append([]byte(xml.Header), data...)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, out, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
