package library

// Batch 9: delete preview. Pure decision logic: given the versions of
// an item and the requested mode, produce exactly what would be
// removed so the UI summary matches the actual deletion.

import (
	"fmt"
	"path/filepath"
	"strings"
)

// DeleteMode selects deletion depth.
type DeleteMode string

const (
	DeleteNormal DeleteMode = "normal" // DB record only
	DeleteDeep   DeleteMode = "deep"   // record + media files (whitelist dirs only)
)

// VersionFile is one media file backing an item version.
type VersionFile struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// DeletePreview is the UI-facing summary.
type DeletePreview struct {
	Mode         DeleteMode    `json:"mode"`
	Files        []VersionFile `json:"files"`     // files that will be removed
	KeptFiles    []VersionFile `json:"keptFiles"` // outside whitelist / normal mode
	TotalBytes   int64         `json:"totalBytes"`
	VersionCount int           `json:"versionCount"`
	Warnings     []string      `json:"warnings,omitempty"`
}

// PreviewDelete computes the preview. Deep delete only removes files
// under whitelistDirs; anything else is kept and warned about.
func PreviewDelete(mode DeleteMode, versions []VersionFile, whitelistDirs []string) (DeletePreview, error) {
	if mode != DeleteNormal && mode != DeleteDeep {
		return DeletePreview{}, fmt.Errorf("unknown delete mode %q", mode)
	}
	p := DeletePreview{Mode: mode, VersionCount: len(versions), Files: []VersionFile{}, KeptFiles: []VersionFile{}}
	for _, v := range versions {
		if mode == DeleteDeep && underWhitelist(v.Path, whitelistDirs) {
			p.Files = append(p.Files, v)
			p.TotalBytes += v.Size
		} else {
			p.KeptFiles = append(p.KeptFiles, v)
			if mode == DeleteDeep {
				p.Warnings = append(p.Warnings, "outside whitelist, kept: "+v.Path)
			}
		}
	}
	if len(versions) > 1 {
		p.Warnings = append(p.Warnings, fmt.Sprintf("%d versions will be affected", len(versions)))
	}
	return p, nil
}

func underWhitelist(path string, dirs []string) bool {
	clean := filepath.Clean(path)
	for _, d := range dirs {
		d = filepath.Clean(d)
		if clean == d || strings.HasPrefix(clean, d+string(filepath.Separator)) {
			return true
		}
	}
	return false
}
