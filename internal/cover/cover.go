// Package cover generates library cover art: poster collages (JPEG) and
// animated APNG covers, with optional downloaded-font title text.
package cover

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif" // manual-cover upload decoding
	"image/jpeg"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"

	"hehe-emby/internal/library"
	"hehe-emby/internal/store"
)

const SettingFontURL = "cover_font_url"

// Style is the per-library cover style (stored as JSON in libraries.cover_style).
type Style struct {
	Layout   string `json:"layout"` // grid2 | grid3 | single
	Text     string `json:"text"`   // overlay text (default: library name)
	ShowText bool   `json:"show_text"`
	Animated bool   `json:"animated"` // also produce APNG
}

func ParseStyle(raw string) Style {
	st := Style{Layout: "grid2", ShowText: true}
	if raw != "" {
		json.Unmarshal([]byte(raw), &st)
	}
	if st.Layout == "" {
		st.Layout = "grid2"
	}
	return st
}

type Service struct {
	holder      *store.Holder
	lib         *library.Service
	metadataDir string
	log         *slog.Logger
}

func NewService(h *store.Holder, lib *library.Service, metadataDir string, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{holder: h, lib: lib, metadataDir: metadataDir, log: log}
}

func (s *Service) coverDir() string { return filepath.Join(s.metadataDir, "covers") }

// SaveManual stores an uploaded manual cover (JPEG/PNG/GIF bytes) as
// the library's cover, re-encoded to JPEG so CoverPath/GET serve it
// uniformly. Any animated APNG is removed so the manual cover wins.
// The caller flags libraries.manual_cover.
func (s *Service) SaveManual(libraryID int64, data []byte) (string, error) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return "", fmt.Errorf("unsupported cover image (jpeg/png/gif only): %v", err)
	}
	dir := s.coverDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		return "", err
	}
	dest := filepath.Join(dir, fmt.Sprintf("lib-%d.jpg", libraryID))
	if err := os.WriteFile(dest, buf.Bytes(), 0o644); err != nil {
		return "", err
	}
	os.Remove(filepath.Join(dir, fmt.Sprintf("lib-%d.png", libraryID)))
	return dest, nil
}

// CoverPath returns the generated cover file for a library ("" if none).
func (s *Service) CoverPath(libraryID int64, animated bool) string {
	ext := ".jpg"
	if animated {
		ext = ".png"
	}
	p := filepath.Join(s.coverDir(), fmt.Sprintf("lib-%d%s", libraryID, ext))
	if _, err := os.Stat(p); err != nil {
		return ""
	}
	return p
}

// EnsureFont downloads the configured font (if any) into config/fonts.
func (s *Service) EnsureFont() (string, error) {
	url, _ := s.holder.Get().GetSetting(SettingFontURL)
	if url == "" {
		return "", nil
	}
	dir := filepath.Join(s.metadataDir, "..", "fonts")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	dest := filepath.Join(dir, "cover.ttf")
	if _, err := os.Stat(dest); err == nil {
		return dest, nil
	}
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("font download: http %d", resp.StatusCode)
	}
	tmp := dest + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(f, io.LimitReader(resp.Body, 32<<20)); err != nil {
		f.Close()
		return "", err
	}
	f.Close()
	if err := os.Rename(tmp, dest); err != nil {
		return "", err
	}
	return dest, nil
}

func loadFace(path string, size float64) (font.Face, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	f, err := opentype.Parse(b)
	if err != nil {
		return nil, err
	}
	return opentype.NewFace(f, &opentype.FaceOptions{Size: size, DPI: 72, Hinting: font.HintingFull})
}

func drawText(img *image.RGBA, face font.Face, text string) {
	if face == nil || text == "" {
		return
	}
	b := img.Bounds()
	d := &font.Drawer{Dst: img, Src: image.NewUniform(color.White), Face: face}
	w := d.MeasureString(text).Ceil()
	x := (b.Dx() - w) / 2
	y := b.Dy() - 24
	// shadow
	d.Src = image.NewUniform(color.Black)
	d.Dot = fixed.P(x+2, y+2)
	d.DrawString(text)
	d.Src = image.NewUniform(color.White)
	d.Dot = fixed.P(x, y)
	d.DrawString(text)
}

// topPosters returns up to n poster image paths of a library's top items.
func (s *Service) topPosters(libraryID int64, n int) []string {
	items, _, err := s.lib.ListItems(library.ListQuery{LibraryID: libraryID, Sort: "year", Limit: 60})
	if err != nil {
		return nil
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Rating > items[j].Rating })
	out := []string{}
	for _, it := range items {
		if len(out) >= n {
			break
		}
		if p, err := s.lib.ImagePath(it.ID, "Primary"); err == nil && p != "" {
			out = append(out, p)
		}
	}
	return out
}

func decodeImage(path string) (image.Image, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	img, _, err := image.Decode(f)
	return img, err
}

func resizeCover(src image.Image, w, h int) *image.RGBA {
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	sb := src.Bounds()
	// center-crop to aspect
	scale := float64(w) / float64(sb.Dx())
	if float64(h)/float64(sb.Dy()) > scale {
		scale = float64(h) / float64(sb.Dy())
	}
	cw := int(float64(w) / scale)
	ch := int(float64(h) / scale)
	x0 := sb.Min.X + (sb.Dx()-cw)/2
	y0 := sb.Min.Y + (sb.Dy()-ch)/2
	crop := image.Rect(x0, y0, x0+cw, y0+ch)
	// nearest-neighbor scale (fast, good enough for covers)
	for y := 0; y < h; y++ {
		sy := crop.Min.Y + y*crop.Dy()/h
		for x := 0; x < w; x++ {
			sx := crop.Min.X + x*crop.Dx()/w
			dst.Set(x, y, src.At(sx, sy))
		}
	}
	return dst
}

// Generate builds the library cover (JPEG; APNG too when style.Animated).
func (s *Service) Generate(libraryID int64) (string, error) {
	lib, err := s.lib.GetLibrary(libraryID)
	if err != nil {
		return "", err
	}
	style := ParseStyle(lib.CoverStyle)
	need := 4
	switch style.Layout {
	case "grid3":
		need = 9
	case "single":
		need = 1
	}
	posters := s.topPosters(libraryID, need)
	if len(posters) == 0 {
		return "", fmt.Errorf("no posters available for cover")
	}
	const W, H = 780, 439
	canvas := image.NewRGBA(image.Rect(0, 0, W, H))
	draw.Draw(canvas, canvas.Bounds(), image.NewUniform(color.RGBA{20, 20, 22, 255}), image.Point{}, draw.Src)
	cols, rows := 2, 2
	if style.Layout == "grid3" {
		cols, rows = 3, 3
	} else if style.Layout == "single" {
		cols, rows = 1, 1
	}
	cw, ch := W/cols, H/rows
	for i := 0; i < cols*rows; i++ {
		img, err := decodeImage(posters[i%len(posters)])
		if err != nil {
			continue
		}
		cell := resizeCover(img, cw, ch)
		x, y := (i%cols)*cw, (i/cols)*ch
		draw.Draw(canvas, image.Rect(x, y, x+cw, y+ch), cell, image.Point{}, draw.Src)
	}
	if style.ShowText {
		text := style.Text
		if text == "" {
			text = lib.Name
		}
		if fp, err := s.EnsureFont(); err == nil && fp != "" {
			if face, err := loadFace(fp, 44); err == nil {
				drawText(canvas, face, text)
			}
		}
	}
	if err := os.MkdirAll(s.coverDir(), 0o755); err != nil {
		return "", err
	}
	jpgPath := filepath.Join(s.coverDir(), fmt.Sprintf("lib-%d.jpg", libraryID))
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, canvas, &jpeg.Options{Quality: 88}); err != nil {
		return "", err
	}
	if err := os.WriteFile(jpgPath, buf.Bytes(), 0o644); err != nil {
		return "", err
	}
	if style.Animated {
		if err := s.generateAPNG(libraryID, posters, style, lib.Name); err != nil {
			s.log.Warn("apng cover failed", "library", libraryID, "err", err)
		}
	}
	return jpgPath, nil
}

func (s *Service) generateAPNG(libraryID int64, posters []string, style Style, libName string) error {
	const W, H = 780, 439
	frames := []*image.RGBA{}
	var face font.Face
	if style.ShowText {
		if fp, err := s.EnsureFont(); err == nil && fp != "" {
			face, _ = loadFace(fp, 44)
		}
	}
	for _, p := range posters {
		img, err := decodeImage(p)
		if err != nil {
			continue
		}
		fr := resizeCover(img, W, H)
		if style.ShowText {
			text := style.Text
			if text == "" {
				text = libName
			}
			drawText(fr, face, text)
		}
		frames = append(frames, fr)
	}
	if len(frames) == 1 {
		// Single poster: add a zoomed variant so the APNG still animates.
		img, err := decodeImage(posters[0])
		if err == nil {
			sb := img.Bounds()
			mx, my := sb.Dx()/10, sb.Dy()/10
			zoom := image.NewRGBA(image.Rect(0, 0, sb.Dx()-2*mx, sb.Dy()-2*my))
			draw.Draw(zoom, zoom.Bounds(), img, image.Point{X: sb.Min.X + mx, Y: sb.Min.Y + my}, draw.Src)
			fr := resizeCover(zoom, W, H)
			if style.ShowText {
				text := style.Text
				if text == "" {
					text = libName
				}
				drawText(fr, face, text)
			}
			frames = append(frames, fr)
		}
	}
	if len(frames) < 2 {
		return fmt.Errorf("need at least 2 frames for apng")
	}
	data, err := encodeAPNG(frames, 100, 100) // 1s per frame
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(s.coverDir(), fmt.Sprintf("lib-%d.png", libraryID)), data, 0o644)
}

// encodeAPNG writes a minimal APNG: full-frame replacement, delay num/den seconds.
func encodeAPNG(frames []*image.RGBA, delayNum, delayDen uint16) ([]byte, error) {
	if len(frames) == 0 {
		return nil, fmt.Errorf("no frames")
	}
	w := frames[0].Bounds().Dx()
	h := frames[0].Bounds().Dy()
	var out bytes.Buffer
	out.Write([]byte{137, 80, 78, 71, 13, 10, 26, 10})
	writeChunk := func(typ string, data []byte) {
		var hdr [4]byte
		binary.BigEndian.PutUint32(hdr[:], uint32(len(data)))
		out.Write(hdr[:])
		out.WriteString(typ)
		out.Write(data)
		crc := crc32.NewIEEE()
		crc.Write([]byte(typ))
		crc.Write(data)
		binary.BigEndian.PutUint32(hdr[:], crc.Sum32())
		out.Write(hdr[:])
	}
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:], uint32(w))
	binary.BigEndian.PutUint32(ihdr[4:], uint32(h))
	ihdr[8] = 8 // bit depth
	ihdr[9] = 6 // RGBA
	writeChunk("IHDR", ihdr)
	actl := make([]byte, 8)
	binary.BigEndian.PutUint32(actl[0:], uint32(len(frames)))
	binary.BigEndian.PutUint32(actl[4:], 0) // loop forever
	writeChunk("acTL", actl)
	seq := uint32(0)
	for i, fr := range frames {
		fctl := make([]byte, 26)
		binary.BigEndian.PutUint32(fctl[0:], seq)
		seq++
		binary.BigEndian.PutUint32(fctl[4:], uint32(w))
		binary.BigEndian.PutUint32(fctl[8:], uint32(h))
		binary.BigEndian.PutUint16(fctl[20:], delayNum)
		binary.BigEndian.PutUint16(fctl[22:], delayDen)
		fctl[24] = 0 // dispose: none
		fctl[25] = 0 // blend: source
		writeChunk("fcTL", fctl)
		var pngBuf bytes.Buffer
		if err := png.Encode(&pngBuf, fr); err != nil {
			return nil, err
		}
		// extract IDAT payloads from the encoded PNG
		idat, err := extractIDAT(pngBuf.Bytes())
		if err != nil {
			return nil, err
		}
		if i == 0 {
			writeChunk("IDAT", idat)
		} else {
			fdat := make([]byte, 4, 4+len(idat))
			binary.BigEndian.PutUint32(fdat, seq)
			seq++
			fdat = append(fdat, idat...)
			writeChunk("fdAT", fdat)
		}
	}
	writeChunk("IEND", nil)
	return out.Bytes(), nil
}

func extractIDAT(pngData []byte) ([]byte, error) {
	if len(pngData) < 8 {
		return nil, fmt.Errorf("bad png")
	}
	var idat []byte
	pos := 8
	for pos+8 <= len(pngData) {
		length := int(binary.BigEndian.Uint32(pngData[pos:]))
		typ := string(pngData[pos+4 : pos+8])
		if pos+8+length+4 > len(pngData) {
			return nil, fmt.Errorf("truncated png")
		}
		if typ == "IDAT" {
			idat = append(idat, pngData[pos+8:pos+8+length]...)
		}
		pos += 8 + length + 4
	}
	if len(idat) == 0 {
		return nil, fmt.Errorf("no idat")
	}
	return idat, nil
}

var _ = strings.TrimSpace
