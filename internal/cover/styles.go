package cover

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/image/font/opentype"
)

const (
	SettingDefaultStyleID = "cover_default_style_id"
	SettingRender         = "cover_render_settings"
)

// StyleRecord is a row of cover_styles.
type StyleRecord struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	Params    Params `json:"params"`
	IsPreset  bool   `json:"is_preset"`
	CreatedAt int64  `json:"created_at"`
	UpdatedAt int64  `json:"updated_at"`
}

// Override is a row of cover_overrides (per-library).
type Override struct {
	LibraryID int64  `json:"library_id"`
	StyleID   int64  `json:"style_id"`
	Params    Params `json:"params"`
	UpdatedAt int64  `json:"updated_at"`
}

// FontRecord is a row of cover_fonts.
type FontRecord struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	URL       string `json:"url"`
	SHA256    string `json:"sha256"`
	Status    string `json:"status"` // pending|ready|error
	Error     string `json:"error,omitempty"`
	Size      int64  `json:"size"`
	CreatedAt int64  `json:"created_at"`
	UpdatedAt int64  `json:"updated_at"`
}

// RenderSettings are global rendering knobs (settings KV).
type RenderSettings struct {
	Concurrency   int    `json:"concurrency"`    // thread pool 1-8
	FontProxy     string `json:"font_proxy"`     // http proxy for font download
	FontMirror    string `json:"font_mirror"`    // mirror base URL prefix
	WebPEnabled   bool   `json:"webp_enabled"`   // off: webp format falls back to jpeg
	GoldenEnabled bool   `json:"golden_enabled"` // off: golden layout falls back to grid2
}

func DefaultRenderSettings() RenderSettings {
	return RenderSettings{Concurrency: 2, WebPEnabled: true, GoldenEnabled: true}
}

func (s *Service) RenderSettings() RenderSettings {
	out := DefaultRenderSettings()
	if raw, _ := s.holder.Get().GetSetting(SettingRender); raw != "" {
		_ = json.Unmarshal([]byte(raw), &out)
	}
	if out.Concurrency < 1 {
		out.Concurrency = 1
	}
	if out.Concurrency > 8 {
		out.Concurrency = 8
	}
	return out
}

func (s *Service) SaveRenderSettings(rs RenderSettings) error {
	if rs.Concurrency < 1 || rs.Concurrency > 8 {
		return fmt.Errorf("concurrency: out of range 1-8")
	}
	if rs.FontProxy != "" {
		if _, err := url.Parse(rs.FontProxy); err != nil {
			return fmt.Errorf("font_proxy: %v", err)
		}
	}
	b, _ := json.Marshal(rs)
	return s.holder.Get().SetSetting(SettingRender, string(b))
}

func parseParams(raw string) Params {
	var p Params
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &p)
	}
	return p
}

func (s *Service) ListStyles() ([]StyleRecord, error) {
	s.EnsurePresets()
	rows, err := s.holder.Get().DB.Query(`SELECT id,name,params_json,is_preset,created_at,updated_at FROM cover_styles ORDER BY is_preset DESC,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []StyleRecord{}
	for rows.Next() {
		var r StyleRecord
		var raw string
		var preset int
		if err := rows.Scan(&r.ID, &r.Name, &raw, &preset, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return nil, err
		}
		r.Params = parseParams(raw)
		r.IsPreset = preset == 1
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Service) GetStyle(id int64) (*StyleRecord, error) {
	var r StyleRecord
	var raw string
	var preset int
	err := s.holder.Get().DB.QueryRow(`SELECT id,name,params_json,is_preset,created_at,updated_at FROM cover_styles WHERE id=?`, id).
		Scan(&r.ID, &r.Name, &raw, &preset, &r.CreatedAt, &r.UpdatedAt)
	if err != nil {
		return nil, err
	}
	r.Params = parseParams(raw)
	r.IsPreset = preset == 1
	return &r, nil
}

func (s *Service) CreateStyle(name string, p Params) (*StyleRecord, error) {
	if strings.TrimSpace(name) == "" {
		return nil, fmt.Errorf("name required")
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	b, _ := json.Marshal(p)
	now := time.Now().Unix()
	id, err := s.holder.Get().DB.Insert(`INSERT INTO cover_styles(name,params_json,is_preset,created_at,updated_at) VALUES(?,?,0,?,?)`, name, string(b), now, now)
	if err != nil {
		return nil, err
	}
	return s.GetStyle(id)
}

func (s *Service) UpdateStyle(id int64, name string, p Params) (*StyleRecord, error) {
	cur, err := s.GetStyle(id)
	if err != nil {
		return nil, err
	}
	if cur.IsPreset {
		return nil, fmt.Errorf("preset style is read-only; duplicate it first")
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	if name == "" {
		name = cur.Name
	}
	b, _ := json.Marshal(p)
	_, err = s.holder.Get().DB.Exec(`UPDATE cover_styles SET name=?,params_json=?,updated_at=? WHERE id=?`, name, string(b), time.Now().Unix(), id)
	if err != nil {
		return nil, err
	}
	return s.GetStyle(id)
}

func (s *Service) DeleteStyle(id int64) error {
	cur, err := s.GetStyle(id)
	if err != nil {
		return err
	}
	if cur.IsPreset {
		return fmt.Errorf("preset style cannot be deleted")
	}
	if s.DefaultStyleID() == id {
		_ = s.SetDefaultStyleID(0)
	}
	_, err = s.holder.Get().DB.Exec(`DELETE FROM cover_styles WHERE id=?`, id)
	return err
}

func (s *Service) DefaultStyleID() int64 {
	raw, _ := s.holder.Get().GetSetting(SettingDefaultStyleID)
	id, _ := strconv.ParseInt(raw, 10, 64)
	return id
}

func (s *Service) SetDefaultStyleID(id int64) error {
	if id > 0 {
		if _, err := s.GetStyle(id); err != nil {
			return fmt.Errorf("style not found")
		}
	}
	return s.holder.Get().SetSetting(SettingDefaultStyleID, strconv.FormatInt(id, 10))
}

func (s *Service) GetOverride(libraryID int64) (*Override, error) {
	var o Override
	var raw string
	err := s.holder.Get().DB.QueryRow(`SELECT library_id,style_id,params_json,updated_at FROM cover_overrides WHERE library_id=?`, libraryID).
		Scan(&o.LibraryID, &o.StyleID, &raw, &o.UpdatedAt)
	if err != nil {
		return nil, err
	}
	o.Params = parseParams(raw)
	return &o, nil
}

func (s *Service) ListOverrides() ([]Override, error) {
	rows, err := s.holder.Get().DB.Query(`SELECT library_id,style_id,params_json,updated_at FROM cover_overrides ORDER BY library_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Override{}
	for rows.Next() {
		var o Override
		var raw string
		if err := rows.Scan(&o.LibraryID, &o.StyleID, &raw, &o.UpdatedAt); err != nil {
			return nil, err
		}
		o.Params = parseParams(raw)
		out = append(out, o)
	}
	return out, rows.Err()
}

func (s *Service) SetOverride(libraryID, styleID int64, p Params) (*Override, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	if styleID > 0 {
		if _, err := s.GetStyle(styleID); err != nil {
			return nil, fmt.Errorf("style not found")
		}
	}
	b, _ := json.Marshal(p)
	now := time.Now().Unix()
	// Portable upsert: delete + insert (single admin writer).
	if _, err := s.holder.Get().DB.Exec(`DELETE FROM cover_overrides WHERE library_id=?`, libraryID); err != nil {
		return nil, err
	}
	if _, err := s.holder.Get().DB.Exec(`INSERT INTO cover_overrides(library_id,style_id,params_json,updated_at) VALUES(?,?,?,?)`, libraryID, styleID, string(b), now); err != nil {
		return nil, err
	}
	return s.GetOverride(libraryID)
}

// ResetOverride deletes the override row (library follows global again).
func (s *Service) ResetOverride(libraryID int64) error {
	_, err := s.holder.Get().DB.Exec(`DELETE FROM cover_overrides WHERE library_id=?`, libraryID)
	return err
}

// EffectiveFor resolves builtin -> global default style -> override
// style -> override params. Source names which layer decided layout.
func (s *Service) EffectiveFor(libraryID int64) (Params, string) {
	eff := DefaultParams()
	source := "builtin"
	if id := s.DefaultStyleID(); id > 0 {
		if st, err := s.GetStyle(id); err == nil {
			eff = MergeParams(eff, st.Params)
			source = "global"
		}
	}
	if ov, err := s.GetOverride(libraryID); err == nil {
		if ov.StyleID > 0 {
			if st, err := s.GetStyle(ov.StyleID); err == nil {
				eff = MergeParams(eff, st.Params)
				source = "override-style"
			}
		}
		eff = MergeParams(eff, ov.Params)
		if source == "global" || source == "builtin" {
			source = "override"
		}
	}
	// Legacy per-library cover_style (batch2 dialog) still applies when
	// no override exists, so old choices are not silently lost.
	if _, err := s.GetOverride(libraryID); err != nil {
		if lib, err := s.lib.GetLibrary(libraryID); err == nil && lib.CoverStyle != "" {
			legacy := ParseStyle(lib.CoverStyle)
			// Only honor legacy when it differs from defaults the user set.
			var raw map[string]any
			if json.Unmarshal([]byte(lib.CoverStyle), &raw) == nil && len(raw) > 0 {
				if legacy.Layout != "" {
					eff.Layout = &legacy.Layout
				}
				eff.ShowText = &legacy.ShowText
				if legacy.Text != "" {
					eff.Text = &legacy.Text
				}
				if legacy.Animated {
					mode := "anim"
					eff.Mode = &mode
					eff.Animated = &legacy.Animated
				}
				source = "legacy"
			}
		}
	}
	if ls := s.GetLibSettings(libraryID); ls.Subtitle != "" && (eff.Subtitle == nil || *eff.Subtitle == "") {
		eff.Subtitle = &ls.Subtitle
	}
	rs := s.RenderSettings()
	if !rs.WebPEnabled && eff.Format != nil && *eff.Format == "webp" {
		j := "jpeg"
		eff.Format = &j
	}
	if !rs.GoldenEnabled && eff.Layout != nil && *eff.Layout == "golden" {
		g := "grid2"
		eff.Layout = &g
	}
	return eff, source
}

// presetParams builds the i-th preset (0-based): layout/overlay/
// align/vertical combos with a rotating Nova-style gradient palette
// so presets are visually distinct, not just parameter permutations.
func presetParams(idx int) (string, Params) {
	layouts := []string{"grid2", "grid3", "single", "golden"}
	overlays := []string{"gradient", "solid", "none"}
	aligns := []string{"center", "left", "right"}
	verticals := []string{"bottom", "top"}
	palettes := [][2]string{
		{"#101418", "#ffffff"}, {"#1a1033", "#ffd166"}, {"#06281e", "#a7f3d0"},
		{"#2b0a12", "#fecdd3"}, {"#0b1e3a", "#93c5fd"}, {"#241a05", "#fde68a"},
		{"#111827", "#f9a8d4"}, {"#052e2b", "#5eead4"}, {"#1f2937", "#e5e7eb"},
		{"#3b0764", "#ddd6fe"}, {"#431407", "#fdba74"}, {"#082f49", "#7dd3fc"},
	}
	layout := layouts[(idx/18)%len(layouts)]
	overlay := overlays[(idx/6)%len(overlays)]
	align := aligns[(idx/2)%len(aligns)]
	vertical := verticals[idx%len(verticals)]
	pal := palettes[idx%len(palettes)]
	bg, fg := pal[0], pal[1]
	alpha := 0.35 + float64(idx%4)*0.12
	posters := map[string]int{"grid2": 4, "grid3": 9, "single": 1, "golden": 7}[layout]
	mode := "static"
	if idx%9 == 8 {
		mode = "slideshow"
	}
	p := Params{Layout: &layout, Overlay: &overlay, Align: &align, Vertical: &vertical,
		Background: &bg, TextColor: &fg, OverlayAlpha: &alpha, Posters: &posters, Mode: &mode}
	name := fmt.Sprintf("预设 %02d · %s/%s", idx+1, layout, overlay)
	return name, p
}

// EnsurePresets seeds 63 preset styles once; existing thin presets
// (pre-0.26, no palette) are upgraded in place, ids preserved.
func (s *Service) EnsurePresets() {
	var n int
	if err := s.holder.Get().DB.QueryRow(`SELECT COUNT(*) FROM cover_styles WHERE is_preset=1`).Scan(&n); err != nil {
		return
	}
	now := time.Now().Unix()
	if n == 0 {
		for idx := 0; idx < 63; idx++ {
			name, p := presetParams(idx)
			b, _ := json.Marshal(p)
			_, _ = s.holder.Get().DB.Exec(`INSERT INTO cover_styles(name,params_json,is_preset,created_at,updated_at) VALUES(?,?,1,?,?)`, name, string(b), now, now)
		}
		return
	}
	rows, err := s.holder.Get().DB.Query(`SELECT id,params_json FROM cover_styles WHERE is_preset=1 ORDER BY id`)
	if err != nil {
		return
	}
	type row struct {
		id  int64
		raw string
	}
	var list []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.raw); err == nil {
			list = append(list, r)
		}
	}
	rows.Close()
	for idx, r := range list {
		if parseParams(r.raw).Background != nil {
			continue // already rich
		}
		name, p := presetParams(idx)
		b, _ := json.Marshal(p)
		_, _ = s.holder.Get().DB.Exec(`UPDATE cover_styles SET name=?,params_json=?,updated_at=? WHERE id=?`, name, string(b), now, r.id)
	}
}

// --- font library ---

func (s *Service) fontsDir() string { return filepath.Join(s.metadataDir, "..", "fonts") }

func (s *Service) ListFonts() ([]FontRecord, error) {
	rows, err := s.holder.Get().DB.Query(`SELECT id,name,url,sha256,status,error,size,created_at,updated_at FROM cover_fonts ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []FontRecord{}
	for rows.Next() {
		var f FontRecord
		if err := rows.Scan(&f.ID, &f.Name, &f.URL, &f.SHA256, &f.Status, &f.Error, &f.Size, &f.CreatedAt, &f.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *Service) GetFont(id int64) (*FontRecord, error) {
	var f FontRecord
	err := s.holder.Get().DB.QueryRow(`SELECT id,name,url,sha256,status,error,size,created_at,updated_at FROM cover_fonts WHERE id=?`, id).
		Scan(&f.ID, &f.Name, &f.URL, &f.SHA256, &f.Status, &f.Error, &f.Size, &f.CreatedAt, &f.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &f, nil
}

func (s *Service) fontPath(f *FontRecord) string {
	return filepath.Join(s.fontsDir(), fmt.Sprintf("font-%d.ttf", f.ID))
}

// AddFont registers and downloads a font; failure records status=error
// and rendering falls back to the default font (never hard-fails).
func (s *Service) AddFont(name, rawURL, sha string) (*FontRecord, error) {
	if strings.TrimSpace(name) == "" || strings.TrimSpace(rawURL) == "" {
		return nil, fmt.Errorf("name and url required")
	}
	if u, err := url.Parse(rawURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("url must be http(s)")
	}
	now := time.Now().Unix()
	id, err := s.holder.Get().DB.Insert(`INSERT INTO cover_fonts(name,url,sha256,status,created_at,updated_at) VALUES(?,?,?,'pending',?,?)`, name, rawURL, strings.ToLower(sha), now, now)
	if err != nil {
		return nil, err
	}
	f, _ := s.GetFont(id)
	_ = s.DownloadFont(f)
	return s.GetFont(id)
}

func (s *Service) DownloadFont(f *FontRecord) error {
	fail := func(err error) error {
		_, _ = s.holder.Get().DB.Exec(`UPDATE cover_fonts SET status='error',error=?,updated_at=? WHERE id=?`, err.Error(), time.Now().Unix(), f.ID)
		return err
	}
	rs := s.RenderSettings()
	downloadURL := f.URL
	if rs.FontMirror != "" {
		// Mirror replaces scheme+host, keeps path.
		if u, err := url.Parse(f.URL); err == nil {
			downloadURL = strings.TrimRight(rs.FontMirror, "/") + u.Path
		}
	}
	transport := &http.Transport{}
	if rs.FontProxy != "" {
		if pu, err := url.Parse(rs.FontProxy); err == nil {
			transport.Proxy = http.ProxyURL(pu)
		}
	}
	client := &http.Client{Timeout: 60 * time.Second, Transport: transport}
	resp, err := client.Get(downloadURL)
	if err != nil {
		return fail(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fail(fmt.Errorf("font download: http %d", resp.StatusCode))
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return fail(err)
	}
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	if f.SHA256 != "" && !strings.EqualFold(f.SHA256, digest) {
		return fail(fmt.Errorf("sha256 mismatch: got %s", digest))
	}
	if _, err := opentype.Parse(data); err != nil {
		return fail(fmt.Errorf("invalid font file: %v", err))
	}
	if err := os.MkdirAll(s.fontsDir(), 0o755); err != nil {
		return fail(err)
	}
	if err := os.WriteFile(s.fontPath(f), data, 0o644); err != nil {
		return fail(err)
	}
	_, err = s.holder.Get().DB.Exec(`UPDATE cover_fonts SET status='ready',error='',size=?,sha256=?,updated_at=? WHERE id=?`,
		len(data), digest, time.Now().Unix(), f.ID)
	return err
}

func (s *Service) DeleteFont(id int64) error {
	f, err := s.GetFont(id)
	if err != nil {
		return err
	}
	os.Remove(s.fontPath(f))
	_, err = s.holder.Get().DB.Exec(`DELETE FROM cover_fonts WHERE id=?`, id)
	return err
}

// fontFacePath resolves params.FontFamily to a downloaded font file;
// "" means fall back to the legacy configured font / no text font.
func (s *Service) fontFacePath(family string) string {
	if family != "" {
		fonts, err := s.ListFonts()
		if err == nil {
			for i := range fonts {
				if fonts[i].Name == family && fonts[i].Status == "ready" {
					if _, err := os.Stat(s.fontPath(&fonts[i])); err == nil {
						return s.fontPath(&fonts[i])
					}
				}
			}
		}
		return "" // named font unavailable: fallback, no error
	}
	if fp, err := s.EnsureFont(); err == nil {
		return fp
	}
	return ""
}
