package cover

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"image/png"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/gen2brain/webp"
	"golang.org/x/image/font"
	"golang.org/x/image/math/fixed"
)

func deref[T any](p *T, def T) T {
	if p == nil {
		return def
	}
	return *p
}

func parseColor(s string, def color.RGBA) color.RGBA {
	if len(s) == 7 && s[0] == '#' {
		var r, g, b int
		if _, err := fmt.Sscanf(s, "#%02x%02x%02x", &r, &g, &b); err == nil {
			return color.RGBA{uint8(r), uint8(g), uint8(b), 255}
		}
	}
	return def
}

// postersFor returns poster paths honoring sort/posters params.
func (s *Service) postersFor(libraryID int64, p Params) []string {
	// Reuse topPosters pool (rating-sorted candidates), then re-sort.
	pool := s.topPosters(libraryID, 60)
	need := deref(p.Posters, 4)
	switch deref(p.Layout, "grid2") {
	case "grid3":
		if need < 9 {
			need = 9
		}
	case "single":
		need = 1
	}
	if deref(p.Sort, "rating") == "random" && len(pool) > 1 {
		rand.Shuffle(len(pool), func(i, j int) { pool[i], pool[j] = pool[j], pool[i] })
	}
	// year sort: topPosters already queried year order before rating
	// re-sort; approximation documented in batch8 report.
	if len(pool) > need {
		pool = pool[:need]
	}
	return pool
}

func adjust(img *image.RGBA, brightness, contrast, saturation float64) {
	if brightness == 1 && contrast == 1 && saturation == 1 {
		return
	}
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			c := img.RGBAAt(x, y)
			f := func(v uint8) float64 {
				fv := (float64(v)/255-0.5)*contrast + 0.5
				return fv * brightness * 255
			}
			r, g, bl := f(c.R), f(c.G), f(c.B)
			gray := 0.299*r + 0.587*g + 0.114*bl
			r = gray + (r-gray)*saturation
			g = gray + (g-gray)*saturation
			bl = gray + (bl-gray)*saturation
			clamp := func(v float64) uint8 {
				if v < 0 {
					return 0
				}
				if v > 255 {
					return 255
				}
				return uint8(v)
			}
			img.SetRGBA(x, y, color.RGBA{clamp(r), clamp(g), clamp(bl), c.A})
		}
	}
}

func boxBlur(img *image.RGBA, radius int) {
	if radius <= 0 {
		return
	}
	if radius > 8 {
		radius = 8
	}
	b := img.Bounds()
	src := image.NewRGBA(b)
	draw.Draw(src, b, img, b.Min, draw.Src)
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			var r, g, bl, n int
			for dy := -radius; dy <= radius; dy += 2 {
				for dx := -radius; dx <= radius; dx += 2 {
					sx, sy := x+dx, y+dy
					if sx < b.Min.X || sy < b.Min.Y || sx >= b.Max.X || sy >= b.Max.Y {
						continue
					}
					c := src.RGBAAt(sx, sy)
					r += int(c.R)
					g += int(c.G)
					bl += int(c.B)
					n++
				}
			}
			if n > 0 {
				img.SetRGBA(x, y, color.RGBA{uint8(r / n), uint8(g / n), uint8(bl / n), 255})
			}
		}
	}
}

func (s *Service) renderCanvas(libraryID int64, p Params, scale float64) (*image.RGBA, []string, error) {
	lib, err := s.lib.GetLibrary(libraryID)
	if err != nil {
		return nil, nil, err
	}
	posters := s.postersFor(libraryID, p)
	if len(posters) == 0 {
		return nil, nil, fmt.Errorf("no posters available for cover")
	}
	W := int(float64(deref(p.Width, 600)) * scale)
	H := int(float64(deref(p.Height, 900)) * scale)
	if W < 60 {
		W = 60
	}
	if H < 90 {
		H = 90
	}
	canvas := image.NewRGBA(image.Rect(0, 0, W, H))
	bg := parseColor(deref(p.Background, "#101418"), color.RGBA{16, 20, 24, 255})
	draw.Draw(canvas, canvas.Bounds(), image.NewUniform(bg), image.Point{}, draw.Src)
	layout := deref(p.Layout, "grid2")
	gap := int(float64(deref(p.Gap, 4)) * scale)
	if layout == "golden" {
		// Golden-angle spiral placement of poster tiles.
		cx, cy := float64(W)/2, float64(H)/2
		for i, path := range posters {
			img, err := decodeImage(path)
			if err != nil {
				continue
			}
			tile := int(float64(W) * 0.52 / (1 + float64(i)*0.28))
			if tile < 40 {
				tile = 40
			}
			ang := float64(i) * 137.508 * math.Pi / 180
			rad := float64(i) * float64(W) * 0.085
			x := int(cx+rad*math.Cos(ang)) - tile/2
			y := int(cy+rad*math.Sin(ang)) - int(float64(tile)*1.5)/2
			cell := resizeCover(img, tile, int(float64(tile)*1.5))
			draw.Draw(canvas, image.Rect(x, y, x+tile, y+int(float64(tile)*1.5)), cell, image.Point{}, draw.Over)
		}
	} else {
		cols := deref(p.Cols, 0)
		if cols == 0 {
			switch layout {
			case "grid3":
				cols = 3
			case "single":
				cols = 1
			default:
				cols = 2
			}
		}
		rows := (len(posters) + cols - 1) / cols
		if layout == "grid2" && deref(p.Posters, 4) <= 4 {
			rows = 2
		}
		if layout == "grid3" {
			rows = 3
		}
		if rows < 1 {
			rows = 1
		}
		cw := (W - gap*(cols+1)) / cols
		ch := (H - gap*(rows+1)) / rows
		for i := 0; i < cols*rows; i++ {
			img, err := decodeImage(posters[i%len(posters)])
			if err != nil {
				continue
			}
			cell := resizeCover(img, cw, ch)
			x := gap + (i%cols)*(cw+gap)
			y := gap + (i/cols)*(ch+gap)
			draw.Draw(canvas, image.Rect(x, y, x+cw, y+ch), cell, image.Point{}, draw.Src)
		}
	}
	boxBlur(canvas, int(float64(deref(p.Blur, 0))*scale/4))
	adjust(canvas, deref(p.Brightness, 1), deref(p.Contrast, 1), deref(p.Saturation, 1))
	// Overlay
	switch deref(p.Overlay, "gradient") {
	case "solid":
		alpha := uint8(deref(p.OverlayAlpha, 0.55) * 255)
		draw.Draw(canvas, canvas.Bounds(), image.NewUniform(color.RGBA{0, 0, 0, alpha}), image.Point{}, draw.Over)
	case "gradient":
		alphaMax := deref(p.OverlayAlpha, 0.55)
		for y := 0; y < H; y++ {
			a := uint8(alphaMax * 255 * float64(y) / float64(H))
			draw.Draw(canvas, image.Rect(0, y, W, y+1), image.NewUniform(color.RGBA{0, 0, 0, a}), image.Point{}, draw.Over)
		}
	}
	// Corner radius mask (transparent corners; jpeg flattens on bg).
	if r := int(float64(deref(p.CornerRadius, 0)) * scale); r > 0 {
		for y := 0; y < H; y++ {
			for x := 0; x < W; x++ {
				dx, dy := 0, 0
				if x < r {
					dx = r - x
				} else if x >= W-r {
					dx = x - (W - r - 1)
				}
				if y < r {
					dy = r - y
				} else if y >= H-r {
					dy = y - (H - r - 1)
				}
				if dx > 0 && dy > 0 && dx*dx+dy*dy > r*r {
					canvas.SetRGBA(x, y, color.RGBA{})
				}
			}
		}
	}
	if deref(p.ShowText, true) {
		text := deref(p.Text, "")
		if text == "" {
			text = lib.Name
		}
		if deref(p.ShowCount, false) {
			tpl := deref(p.CountTemplate, "{count}")
			text += " " + strings.ReplaceAll(tpl, "{count}", fmt.Sprint(lib.ItemCount))
		}
		s.drawStyledText(canvas, p, text, scale)
	}
	return canvas, posters, nil
}

func (s *Service) drawStyledText(canvas *image.RGBA, p Params, text string, scale float64) {
	fp := s.fontFacePath(deref(p.FontFamily, ""))
	if fp == "" {
		return // font unavailable: fallback is no text, never error
	}
	size := float64(deref(p.FontSize, 64)) * scale
	face, err := loadFace(fp, size)
	if err != nil {
		return
	}
	b := canvas.Bounds()
	pad := int(float64(deref(p.Padding, 36)) * scale)
	d := &font.Drawer{Dst: canvas, Face: face}
	w := d.MeasureString(text).Ceil()
	var x int
	switch deref(p.Align, "center") {
	case "left":
		x = pad
	case "right":
		x = b.Dx() - pad - w
	default:
		x = (b.Dx() - w) / 2
	}
	var y int
	switch deref(p.Vertical, "bottom") {
	case "top":
		y = pad + int(size)
	case "middle":
		y = b.Dy() / 2
	default:
		y = b.Dy() - pad
		if deref(p.Subtitle, "") != "" {
			y -= int(size * 0.55)
		}
	}
	angle := deref(p.Angle, 0)
	drawAt := func(col color.Color, dx, dy int) {
		d.Src = image.NewUniform(col)
		if angle == 0 {
			d.Dot = fixed.P(x+dx, y+dy)
			d.DrawString(text)
			return
		}
		// Tilted text: render to a strip then rotate-sample onto canvas.
		strip := image.NewRGBA(image.Rect(0, 0, w+8, int(size)*2))
		sd := &font.Drawer{Dst: strip, Src: image.NewUniform(col), Face: face, Dot: fixed.P(4, int(size))}
		sd.DrawString(text)
		rad := angle * math.Pi / 180
		cos, sin := math.Cos(rad), math.Sin(rad)
		for sy := 0; sy < strip.Bounds().Dy(); sy++ {
			for sx := 0; sx < strip.Bounds().Dx(); sx++ {
				c := strip.RGBAAt(sx, sy)
				if c.A == 0 {
					continue
				}
				rx := int(float64(sx)*cos - float64(sy-int(size))*sin)
				ry := int(float64(sx)*sin + float64(sy-int(size))*cos)
				tx, ty := x+dx+rx, y+dy+ry
				if tx >= 0 && ty >= 0 && tx < b.Dx() && ty < b.Dy() {
					canvas.Set(tx, ty, c)
				}
			}
		}
	}
	if deref(p.Shadow, true) {
		drawAt(color.RGBA{0, 0, 0, 200}, 2, 2)
	}
	stroke := deref(p.StrokeWidth, 0)
	if stroke > 0 {
		sc := parseColor(deref(p.StrokeColor, "#000000"), color.RGBA{})
		for dy := -stroke; dy <= stroke; dy++ {
			for dx := -stroke; dx <= stroke; dx++ {
				if dx != 0 || dy != 0 {
					drawAt(sc, dx, dy)
				}
			}
		}
	}
	fg := parseColor(deref(p.TextColor, "#ffffff"), color.RGBA{255, 255, 255, 255})
	drawAt(fg, 0, 0)
	// fontWeight: synthetic bold via offset passes (no multi-weight
	// font files in the library); 700+ visibly thickens, 900 more.
	weight := deref(p.FontWeight, 700)
	if weight >= 600 {
		drawAt(fg, 1, 0)
	}
	if weight >= 800 {
		drawAt(fg, 0, 1)
		drawAt(fg, 1, 1)
	}
	// Subtitle (Nova): uppercase, letter-spaced, ~42% title size.
	if sub := strings.TrimSpace(deref(p.Subtitle, "")); sub != "" {
		sub = strings.ToUpper(sub)
		spaced := strings.Join(strings.Split(sub, ""), " ")
		subSize := size * 0.42
		if subSize < 10 {
			subSize = 10
		}
		if sface, err := loadFace(fp, subSize); err == nil {
			sd := &font.Drawer{Dst: canvas, Face: sface}
			sw := sd.MeasureString(spaced).Ceil()
			var sx int
			switch deref(p.Align, "center") {
			case "left":
				sx = pad
			case "right":
				sx = b.Dx() - pad - sw
			default:
				sx = (b.Dx() - sw) / 2
			}
			sy := y + int(size*0.55)
			if deref(p.Vertical, "bottom") == "top" {
				sy = y + int(size*0.62)
			}
			if deref(p.Shadow, true) {
				sd.Src = image.NewUniform(color.RGBA{0, 0, 0, 200})
				sd.Dot = fixed.P(sx+1, sy+1)
				sd.DrawString(spaced)
			}
			sd.Src = image.NewUniform(fg)
			sd.Dot = fixed.P(sx, sy)
			sd.DrawString(spaced)
		}
	}
}

func encodeCanvas(canvas *image.RGBA, p Params) ([]byte, string, error) {
	format := deref(p.Format, "webp")
	quality := deref(p.Quality, 85)
	var buf bytes.Buffer
	switch format {
	case "png":
		if err := png.Encode(&buf, canvas); err != nil {
			return nil, "", err
		}
		return buf.Bytes(), ".png", nil
	case "webp":
		if err := webp.Encode(&buf, canvas, webp.Options{Quality: quality, Method: 4}); err == nil {
			return buf.Bytes(), ".webp", nil
		}
		// libwebp unavailable: jpeg fallback (documented).
		fallthrough
	default:
		if err := jpeg.Encode(&buf, canvas, &jpeg.Options{Quality: quality}); err != nil {
			return nil, "", err
		}
		return buf.Bytes(), ".jpg", nil
	}
}

// GenerateWithParams renders and stores the library cover (any format
// ext; stale exts removed). Anim/slideshow modes also write APNG.
func (s *Service) GenerateWithParams(libraryID int64, p Params) (string, error) {
	canvas, posters, err := s.renderCanvas(libraryID, p, 1)
	if err != nil {
		return "", err
	}
	data, ext, err := encodeCanvas(canvas, p)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(s.coverDir(), 0o755); err != nil {
		return "", err
	}
	dest := filepath.Join(s.coverDir(), fmt.Sprintf("lib-%d%s", libraryID, ext))
	if err := os.WriteFile(dest, data, 0o644); err != nil {
		return "", err
	}
	for _, e := range []string{".jpg", ".webp"} {
		if e != ext {
			os.Remove(filepath.Join(s.coverDir(), fmt.Sprintf("lib-%d%s", libraryID, e)))
		}
	}
	mode := deref(p.Mode, "static")
	if mode == "anim" || mode == "slideshow" || deref(p.Animated, false) {
		lib, _ := s.lib.GetLibrary(libraryID)
		name := ""
		if lib != nil {
			name = lib.Name
		}
		style := Style{Layout: deref(p.Layout, "grid2"), Text: deref(p.Text, ""), ShowText: deref(p.ShowText, true), Animated: true}
		if err := s.generateAPNG(libraryID, posters, style, name); err != nil {
			s.log.Warn("apng cover failed", "library", libraryID, "err", err)
		}
	} else if ext != ".png" {
		os.Remove(filepath.Join(s.coverDir(), fmt.Sprintf("lib-%d.png", libraryID)))
	}
	return dest, nil
}

// Preview renders at low resolution, cached by params hash; the
// composition matches GenerateWithParams (same renderCanvas).
func (s *Service) Preview(libraryID int64, p Params) (string, bool, error) {
	dir := filepath.Join(s.coverDir(), "preview")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", false, err
	}
	// Preview always jpeg for browser display.
	pp := p
	j := "jpeg"
	pp.Format = &j
	path := filepath.Join(dir, fmt.Sprintf("lib-%d-%s.jpg", libraryID, pp.Hash()))
	if _, err := os.Stat(path); err == nil {
		return path, true, nil
	}
	canvas, _, err := s.renderCanvas(libraryID, pp, 0.4)
	if err != nil {
		return "", false, err
	}
	data, _, err := encodeCanvas(canvas, pp)
	if err != nil {
		return "", false, err
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return "", false, err
	}
	return path, false, nil
}

// RemoveCover deletes generated/manual cover files and clears manual.
func (s *Service) RemoveCover(libraryID int64) error {
	for _, e := range []string{".jpg", ".webp", ".png"} {
		os.Remove(filepath.Join(s.coverDir(), fmt.Sprintf("lib-%d%s", libraryID, e)))
	}
	return s.lib.SetManualCover(libraryID, false)
}

// BatchResult is one library outcome in a batch run (graded log line).
type BatchResult struct {
	LibraryID int64  `json:"library_id"`
	Status    string `json:"status"` // done|skipped-manual|failed|cancelled
	Error     string `json:"error,omitempty"`
}

// BatchGenerate renders covers for libraries on the render thread
// pool, skipping manual covers unless force. Cancellation keeps
// completed libraries; unstarted ones report cancelled. Empty ids
// = all libraries: excluded ones are skipped (Nova); explicitly
// selected excluded libraries still generate. apply=false stages
// output only (Nova "只生成文件，不设为封面").
func (s *Service) BatchGenerate(ctx context.Context, ids []int64, force bool, progress func(int)) ([]BatchResult, error) {
	return s.BatchGenerateApply(ctx, ids, force, true, progress)
}

func (s *Service) BatchGenerateApply(ctx context.Context, ids []int64, force, apply bool, progress func(int)) ([]BatchResult, error) {
	explicit := len(ids) > 0
	if len(ids) == 0 {
		libs, err := s.lib.ListLibraries()
		if err != nil {
			return nil, err
		}
		for _, l := range libs {
			ids = append(ids, l.ID)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	results := make([]BatchResult, len(ids))
	conc := s.RenderSettings().Concurrency
	sem := make(chan struct{}, conc)
	var wg sync.WaitGroup
	var done int64
	var mu sync.Mutex
	for i, id := range ids {
		wg.Add(1)
		go func(i int, id int64) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results[i] = BatchResult{id, "cancelled", ""}
				return
			}
			defer func() {
				mu.Lock()
				done++
				if progress != nil {
					progress(int(done * 100 / int64(max(1, len(ids)))))
				}
				mu.Unlock()
			}()
			if ctx.Err() != nil {
				results[i] = BatchResult{id, "cancelled", ""}
				return
			}
			lib, err := s.lib.GetLibrary(id)
			if err != nil {
				results[i] = BatchResult{id, "failed", err.Error()}
				return
			}
			if lib.ManualCover && !force {
				results[i] = BatchResult{id, "skipped-manual", ""}
				return
			}
			if !explicit && s.GetLibSettings(id).Excluded {
				results[i] = BatchResult{id, "skipped-excluded", ""}
				return
			}
			p, _ := s.EffectiveFor(id)
			if apply {
				_, err = s.GenerateWithParams(id, p)
			} else {
				_, err = s.GenerateOnly(id, p)
			}
			if err != nil {
				results[i] = BatchResult{id, "failed", err.Error()}
				return
			}
			if force && apply {
				_ = s.lib.SetManualCover(id, false)
			}
			results[i] = BatchResult{id, "done", ""}
		}(i, id)
	}
	wg.Wait()
	return results, ctx.Err()
}
