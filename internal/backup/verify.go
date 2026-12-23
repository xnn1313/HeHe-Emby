package backup

// Batch 7: backup validity check. Read-only inspection of an archive:
// manifest sanity, required entries, per-entry SHA-256 and sizes, and
// category summary (database/config/metadata/other). No extraction.

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"strings"
)

// EntryReport is one archive member.
type EntryReport struct {
	Name     string `json:"name"`
	Size     int64  `json:"size"`
	SHA256   string `json:"sha256"`
	Category string `json:"category"`
}

// VerifyReport is the result of Verify.
type VerifyReport struct {
	OK         bool           `json:"ok"`
	Manifest   *Manifest      `json:"manifest,omitempty"`
	Entries    []EntryReport  `json:"entries"`
	Categories map[string]int `json:"categories"`
	Problems   []string       `json:"problems,omitempty"`
}

func categorize(name string) string {
	switch {
	case name == "manifest.json":
		return "manifest"
	case name == "database.snapshot":
		return "database"
	case name == "config.json" || name == "pg_password.txt":
		return "config"
	case strings.HasPrefix(name, "tables/"):
		return "tables"
	case strings.HasPrefix(name, "metadata/"):
		return "metadata"
	default:
		return "other"
	}
}

// Verify inspects the backup archive at zipPath without extracting it.
func Verify(zipPath string) (*VerifyReport, error) {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	rep := &VerifyReport{Categories: map[string]int{}}
	seen := map[string]bool{}
	for _, f := range r.File {
		name := path.Clean(f.Name)
		if strings.HasPrefix(name, "../") || name == ".." || strings.HasPrefix(name, "/") {
			rep.Problems = append(rep.Problems, fmt.Sprintf("unsafe entry path: %s", f.Name))
			continue
		}
		if seen[name] {
			rep.Problems = append(rep.Problems, fmt.Sprintf("duplicate entry: %s", name))
		}
		seen[name] = true
		rc, err := f.Open()
		if err != nil {
			rep.Problems = append(rep.Problems, fmt.Sprintf("cannot open %s: %v", name, err))
			continue
		}
		h := sha256.New()
		var buf []byte
		if name == "manifest.json" {
			buf, err = io.ReadAll(io.TeeReader(rc, h))
		} else {
			_, err = io.Copy(h, rc)
		}
		rc.Close()
		if err != nil {
			rep.Problems = append(rep.Problems, fmt.Sprintf("cannot read %s: %v", name, err))
			continue
		}
		cat := categorize(name)
		rep.Categories[cat]++
		rep.Entries = append(rep.Entries, EntryReport{
			Name: name, Size: int64(f.UncompressedSize64),
			SHA256: hex.EncodeToString(h.Sum(nil)), Category: cat,
		})
		if name == "manifest.json" {
			var m Manifest
			if err := json.Unmarshal(buf, &m); err != nil {
				rep.Problems = append(rep.Problems, "manifest.json is not valid JSON")
			} else {
				rep.Manifest = &m
			}
		}
	}
	if rep.Manifest == nil {
		rep.Problems = append(rep.Problems, "missing or unreadable manifest.json")
	} else {
		if rep.Manifest.Version < 1 {
			rep.Problems = append(rep.Problems, "manifest version invalid")
		}
		if rep.Manifest.DBKind != "sqlite" && rep.Manifest.DBKind != "postgres" {
			rep.Problems = append(rep.Problems, "manifest db_kind unknown: "+rep.Manifest.DBKind)
		}
		if rep.Manifest.IncludeMetadata && rep.Categories["metadata"] == 0 {
			rep.Problems = append(rep.Problems, "manifest claims metadata but archive has none")
		}
	}
	if rep.Categories["database"] == 0 {
		rep.Problems = append(rep.Problems, "missing database.snapshot")
	}
	if rep.Manifest != nil && rep.Manifest.Checksum != "" {
		for _, e := range rep.Entries {
			if e.Name == "database.snapshot" && e.SHA256 != rep.Manifest.Checksum {
				rep.Problems = append(rep.Problems, "database.snapshot checksum mismatch")
			}
		}
	}
	rep.OK = len(rep.Problems) == 0
	return rep, nil
}
