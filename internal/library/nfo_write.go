package library

import (
	"encoding/xml"
	"fmt"
	"hehe-emby/internal/settings"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// NFO write-back (normal mode only): after a successful scrape the metadata
// is written next to the media in Emby/Kodi NFO format so other servers
// (Emby included) can read it. Readonly libraries never get writes.

type nfoUniqueID struct {
	Type  string `xml:"type,attr"`
	Value string `xml:",chardata"`
}

type nfoWriteActor struct {
	Name      string        `xml:"name"`
	Role      string        `xml:"role,omitempty"`
	Type      string        `xml:"type,omitempty"`
	UniqueIDs []nfoUniqueID `xml:"uniqueid,omitempty"`
}

type nfoWriteMarker struct {
	Type  string `xml:"type,attr"`
	Start string `xml:"start,attr"` // seconds
	End   string `xml:"end,attr"`
}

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
	// Markers (batch 3 markerExport): intro/credits seconds.
	Markers   []nfoWriteMarker `xml:"marker,omitempty"`
	Studios   []string         `xml:"studio,omitempty"`
	UniqueIDs []nfoUniqueID    `xml:"uniqueid,omitempty"`
	Actors    []nfoWriteActor  `xml:"actor,omitempty"`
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
	// Item external ids round-trip as <uniqueid> children, unknown
	// providers included (tmdb, imdb first, then alphabetical).
	itemIDs := mergeIDSets(map[string]string{
		"tmdb": detail.TmdbID, "imdb": detail.ImdbID, "douban": detail.DoubanID,
	}, detail.ProviderIDs)
	if detail.TmdbID != "" {
		itemIDs["tmdb"] = detail.TmdbID
	}
	if detail.ImdbID != "" {
		itemIDs["imdb"] = detail.ImdbID
	}
	for _, k := range sortedProviderKeys(itemIDs) {
		x.UniqueIDs = append(x.UniqueIDs, nfoUniqueID{k, itemIDs[k]})
	}
	for _, p := range detail.People {
		actor := nfoWriteActor{Name: p.Name, Role: p.Character, Type: p.Role}
		// Person external ids round-trip as actor <uniqueid> children
		// (tmdb, imdb first, then the rest alphabetically).
		ids := mergeIDSets(map[string]string{"tmdb": p.TmdbID, "imdb": p.ImdbID}, p.ProviderIDs)
		for _, k := range sortedProviderKeys(ids) {
			actor.UniqueIDs = append(actor.UniqueIDs, nfoUniqueID{k, ids[k]})
		}
		x.Actors = append(x.Actors, actor)
	}
	if settings.Bool(s.store, "markerExport") {
		if markers, err := s.GetMarkers(itemID); err == nil {
			for _, m := range markers {
				x.Markers = append(x.Markers, nfoWriteMarker{
					Type:  m.Type,
					Start: strconv.FormatFloat(float64(m.StartTicks)/1e7, 'f', 3, 64),
					End:   strconv.FormatFloat(float64(m.EndTicks)/1e7, 'f', 3, 64),
				})
			}
		}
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
