package cover

// Nova-style per-library cover settings (subtitle / excluded),
// generate-only output staging, and font sample preview.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/image/font"
	"golang.org/x/image/math/fixed"
)

// LibSettings is a row of cover_lib_settings.
type LibSettings struct {
	LibraryID int64  `json:"library_id"`
	Subtitle  string `json:"subtitle"`
	Excluded  bool   `json:"excluded"`
	UpdatedAt int64  `json:"updated_at"`
}

func (s *Service) GetLibSettings(libraryID int64) LibSettings {
	out := LibSettings{LibraryID: libraryID}
	var ex int
	_ = s.holder.Get().DB.QueryRow(`SELECT subtitle,excluded,updated_at FROM cover_lib_settings WHERE library_id=?`, libraryID).
		Scan(&out.Subtitle, &ex, &out.UpdatedAt)
	out.Excluded = ex == 1
	return out
}

func (s *Service) ListLibSettings() map[int64]LibSettings {
	out := map[int64]LibSettings{}
	rows, err := s.holder.Get().DB.Query(`SELECT library_id,subtitle,excluded,updated_at FROM cover_lib_settings`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var ls LibSettings
		var ex int
		if err := rows.Scan(&ls.LibraryID, &ls.Subtitle, &ex, &ls.UpdatedAt); err == nil {
			ls.Excluded = ex == 1
			out[ls.LibraryID] = ls
		}
	}
	return out
}

func (s *Service) SetLibSettings(libraryID int64, subtitle string, excluded bool) (LibSettings, error) {
	subtitle = strings.TrimSpace(subtitle)
	if len([]rune(subtitle)) > 64 {
		return LibSettings{}, fmt.Errorf("subtitle: too long (max 64)")
	}
	ex := 0
	if excluded {
		ex = 1
	}
	now := time.Now().Unix()
	if _, err := s.holder.Get().DB.Exec(`DELETE FROM cover_lib_settings WHERE library_id=?`, libraryID); err != nil {
		return LibSettings{}, err
	}
	if _, err := s.holder.Get().DB.Exec(`INSERT INTO cover_lib_settings(library_id,subtitle,excluded,updated_at) VALUES(?,?,?,?)`,
		libraryID, subtitle, ex, now); err != nil {
		return LibSettings{}, err
	}
	return s.GetLibSettings(libraryID), nil
}

// FileInfo describes a cover/output file for the Nova-style list
// (size warning >5MB, generated-at).
type FileInfo struct {
	Size    int64 `json:"size"`
	ModTime int64 `json:"mod_time"`
}

func statInfo(path string) FileInfo {
	if path == "" {
		return FileInfo{}
	}
	if st, err := os.Stat(path); err == nil {
		return FileInfo{Size: st.Size(), ModTime: st.ModTime().Unix()}
	}
	return FileInfo{}
}

func (s *Service) CoverInfo(libraryID int64) FileInfo {
	return statInfo(s.CoverPath(libraryID, false))
}

func (s *Service) outputDir() string { return filepath.Join(s.coverDir(), "output") }

// OutputPath returns the generate-only staged file ("" if none).
func (s *Service) OutputPath(libraryID int64) string {
	for _, ext := range []string{".jpg", ".webp", ".png"} {
		p := filepath.Join(s.outputDir(), fmt.Sprintf("lib-%d%s", libraryID, ext))
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

func (s *Service) OutputInfo(libraryID int64) FileInfo {
	return statInfo(s.OutputPath(libraryID))
}

// GenerateOnly renders full-size into the staging output without
// touching the applied cover (Nova "只生成").
func (s *Service) GenerateOnly(libraryID int64, p Params) (string, error) {
	canvas, _, err := s.renderCanvas(libraryID, p, 1)
	if err != nil {
		return "", err
	}
	data, ext, err := encodeCanvas(canvas, p)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(s.outputDir(), 0o755); err != nil {
		return "", err
	}
	dest := filepath.Join(s.outputDir(), fmt.Sprintf("lib-%d%s", libraryID, ext))
	if err := os.WriteFile(dest, data, 0o644); err != nil {
		return "", err
	}
	for _, e := range []string{".jpg", ".webp", ".png"} {
		if e != ext {
			os.Remove(filepath.Join(s.outputDir(), fmt.Sprintf("lib-%d%s", libraryID, e)))
		}
	}
	return dest, nil
}

// ApplyOutput promotes the staged output to the applied cover.
func (s *Service) ApplyOutput(libraryID int64) (string, error) {
	src := s.OutputPath(libraryID)
	if src == "" {
		return "", fmt.Errorf("no generated output to apply")
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(s.coverDir(), 0o755); err != nil {
		return "", err
	}
	ext := filepath.Ext(src)
	dest := filepath.Join(s.coverDir(), fmt.Sprintf("lib-%d%s", libraryID, ext))
	if err := os.WriteFile(dest, data, 0o644); err != nil {
		return "", err
	}
	for _, e := range []string{".jpg", ".webp", ".png"} {
		if e != ext {
			os.Remove(filepath.Join(s.coverDir(), fmt.Sprintf("lib-%d%s", libraryID, e)))
		}
	}
	return dest, nil
}

// FontPreviewPNG renders sample text with a downloaded font
// (Nova font library preview). Errors when font not ready.
func (s *Service) FontPreviewPNG(id int64, text string) ([]byte, error) {
	f, err := s.GetFont(id)
	if err != nil {
		return nil, fmt.Errorf("font not found")
	}
	if f.Status != "ready" {
		return nil, fmt.Errorf("font not downloaded yet")
	}
	if text == "" {
		text = "封面 Cover 123"
	}
	if r := []rune(text); len(r) > 12 {
		text = string(r[:12])
	}
	face, err := loadFace(s.fontPath(f), 44)
	if err != nil {
		return nil, err
	}
	img := image.NewRGBA(image.Rect(0, 0, 640, 120))
	draw.Draw(img, img.Bounds(), image.NewUniform(color.RGBA{16, 20, 24, 255}), image.Point{}, draw.Src)
	d := &font.Drawer{Dst: img, Src: image.NewUniform(color.White), Face: face}
	w := d.MeasureString(text).Ceil()
	d.Dot = fixed.P(max(8, (640-w)/2), 76)
	d.DrawString(text)
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// OverrideCount counts per-field override params (+1 for a whole
// override style) for the Nova "覆盖 N 项" badge.
func OverrideCount(o *Override) int {
	if o == nil {
		return 0
	}
	n := 0
	if o.StyleID > 0 {
		n++
	}
	b, _ := json.Marshal(o.Params)
	var m map[string]json.RawMessage
	_ = json.Unmarshal(b, &m)
	return n + len(m)
}
