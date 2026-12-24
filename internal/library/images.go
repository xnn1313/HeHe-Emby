package library

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/gen2brain/webp"
	"golang.org/x/image/draw"
)

// ImagePath returns the on-disk path for an item's image of the given type,
// falling back to Thumb for Primary and to the metadata fallback dir.
func (s *Service) ImagePath(itemID int64, typ string) (string, error) {
	var p string
	err := s.db().QueryRow(`SELECT path FROM item_images WHERE item_id = ? AND type = ? ORDER BY sort_order, id LIMIT 1`, itemID, typ).Scan(&p)
	if err == nil && fileExists(p) {
		return p, nil
	}
	// Primary<->Thumb alias (episode stills); Thumb prefers the 16:9
	// Backdrop over the portrait Primary poster.
	fallbacks := map[string][]string{"Primary": {"Thumb"}, "Thumb": {"Backdrop", "Primary"}}
	for _, other := range fallbacks[typ] {
		if err := s.db().QueryRow(`SELECT path FROM item_images WHERE item_id = ? AND type = ? ORDER BY sort_order, id LIMIT 1`, itemID, other).Scan(&p); err == nil && fileExists(p) {
			return p, nil
		}
	}
	// Fallback: <MetadataDir>/<itemID>/<type>.jpg|png (readonly libraries).
	if s.MetadataDir != "" {
		for _, ext := range []string{".jpg", ".png", ".webp"} {
			cand := filepath.Join(s.MetadataDir, fmt.Sprint(itemID), typ+ext)
			if fileExists(cand) {
				return cand, nil
			}
		}
	}
	return "", fmt.Errorf("no %s image for item %d", typ, itemID)
}

// ResizedImage returns a cached file path for the image scaled to maxWidth
// (0 = original) in the requested format ("webp" or "jpeg"). WebP encoding
// uses libwebp via purego; if the library is unavailable it falls back to
// JPEG (the returned path's extension shows the actual format).
func (s *Service) ResizedImage(srcPath string, maxWidth int, format string) (string, error) {
	if maxWidth <= 0 && format != "webp" {
		return srcPath, nil
	}
	info, err := os.Stat(srcPath)
	if err != nil {
		return "", err
	}
	ext := ".jpg"
	if format == "webp" {
		ext = ".webp"
	}
	key := sha256.Sum256([]byte(fmt.Sprintf("%s|%d|%d|%s", srcPath, info.ModTime().Unix(), maxWidth, ext)))
	cachePath := filepath.Join(s.ImageCacheDir, hex.EncodeToString(key[:])+ext)
	if fileExists(cachePath) {
		return cachePath, nil
	}

	img, err := decodeImage(srcPath)
	if err != nil {
		return srcPath, nil // undecodable: serve original
	}
	// Transparent art (logos) must never be flattened to JPEG: the
	// alpha becomes a black box in clients. Encode PNG instead.
	if format != "webp" && hasAlpha(img) {
		format = "png"
		ext = ".png"
		key = sha256.Sum256([]byte(fmt.Sprintf("%s|%d|%d|%s", srcPath, info.ModTime().Unix(), maxWidth, ext)))
		cachePath = filepath.Join(s.ImageCacheDir, hex.EncodeToString(key[:])+ext)
		if fileExists(cachePath) {
			return cachePath, nil
		}
	}
	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if maxWidth <= 0 {
		maxWidth = w // webp conversion only, no downscale
	}
	if w <= maxWidth && format != "webp" && format != "png" {
		return srcPath, nil
	}
	if w <= maxWidth && format == "png" {
		return srcPath, nil // original already transparent; serve as-is
	}
	if w < maxWidth {
		maxWidth = w
	}
	nh := h * maxWidth / w
	if nh < 1 {
		nh = 1
	}
	scaled := image.NewRGBA(image.Rect(0, 0, maxWidth, nh))
	draw.CatmullRom.Scale(scaled, scaled.Bounds(), img, bounds, draw.Over, nil)

	if err := os.MkdirAll(s.ImageCacheDir, 0o755); err != nil {
		return srcPath, nil
	}
	if format == "webp" {
		var buf bytes.Buffer
		if err := webp.Encode(&buf, scaled, webp.Options{Quality: 85, Method: 4}); err == nil {
			if err := os.WriteFile(cachePath, buf.Bytes(), 0o644); err == nil {
				s.trimImageCache()
				return cachePath, nil
			}
		}
		// Fall through to JPEG (PNG when transparent) cache path.
		ext = ".jpg"
		if hasAlpha(img) {
			format = "png"
			ext = ".png"
		}
		key = sha256.Sum256([]byte(fmt.Sprintf("%s|%d|%d|%s", srcPath, info.ModTime().Unix(), maxWidth, ext)))
		cachePath = filepath.Join(s.ImageCacheDir, hex.EncodeToString(key[:])+ext)
		if fileExists(cachePath) {
			return cachePath, nil
		}
	}
	out, err := os.Create(cachePath)
	if err != nil {
		return srcPath, nil
	}
	defer out.Close()
	if format == "png" {
		if err := png.Encode(out, scaled); err != nil {
			return srcPath, nil
		}
	} else if err := jpeg.Encode(out, scaled, &jpeg.Options{Quality: 85}); err != nil {
		return srcPath, nil
	}
	s.trimImageCache()
	return cachePath, nil
}

func decodeImage(path string) (image.Image, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	img, _, err := image.Decode(f)
	if err == nil {
		return img, nil
	}
	// stdlib cannot decode WebP; retry with libwebp.
	if _, err := f.Seek(0, 0); err != nil {
		return nil, err
	}
	return webp.Decode(f)
}

// FetchRemoteImage downloads a remote image (person thumb / link-mode
// art) into the image cache and returns the local path. Clients in
// regions where image.tmdb.org is unreachable got placeholders from
// the old 302 redirect; serving bytes ourselves fixes that.
func (s *Service) FetchRemoteImage(url string) (string, error) {
	key := sha256.Sum256([]byte("remote-v1|" + url))
	ext := ".jpg"
	if strings.HasSuffix(strings.ToLower(url), ".png") {
		ext = ".png"
	}
	cachePath := filepath.Join(s.ImageCacheDir, "remote-"+hex.EncodeToString(key[:])+ext)
	if fileExists(cachePath) {
		return cachePath, nil
	}
	client := &http.Client{Timeout: 20 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("remote image %s: %s", url, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 20<<20))
	if err != nil || len(data) == 0 {
		return "", fmt.Errorf("remote image %s: empty", url)
	}
	if err := os.MkdirAll(s.ImageCacheDir, 0o755); err != nil {
		return "", err
	}
	tmp := cachePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, cachePath); err != nil {
		return "", err
	}
	s.trimImageCache()
	return cachePath, nil
}

// PruneImageCache trims the image cache to its cap (scheduler use).
func (s *Service) PruneImageCache() { s.trimImageCache() }

// trimImageCache deletes oldest cache files until total size is under the cap.
func (s *Service) trimImageCache() {
	maxMB := s.ImageCacheMaxMB
	if maxMB <= 0 {
		maxMB = 512
	}
	entries, err := os.ReadDir(s.ImageCacheDir)
	if err != nil {
		return
	}
	type cf struct {
		path  string
		size  int64
		mtime int64
	}
	var files []cf
	var total int64
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, cf{filepath.Join(s.ImageCacheDir, e.Name()), info.Size(), info.ModTime().Unix()})
		total += info.Size()
	}
	limit := int64(maxMB) << 20
	if total <= limit {
		return
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mtime < files[j].mtime })
	for _, f := range files {
		if total <= limit {
			break
		}
		if os.Remove(f.path) == nil {
			total -= f.size
		}
	}
}

// hasAlpha reports whether any pixel is not fully opaque (sampled).
func hasAlpha(img image.Image) bool {
	b := img.Bounds()
	stepX := max(1, b.Dx()/64)
	stepY := max(1, b.Dy()/64)
	for y := b.Min.Y; y < b.Max.Y; y += stepY {
		for x := b.Min.X; x < b.Max.X; x += stepX {
			if _, _, _, a := img.At(x, y).RGBA(); a < 0xffff {
				return true
			}
		}
	}
	return false
}
