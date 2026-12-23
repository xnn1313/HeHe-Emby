package display

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// EffectiveImageParams applies browse settings to an image request:
// resize disabled means serve original; webp disabled means never
// negotiate webp even if the client accepts it. An explicit format
// request still wins over Accept negotiation.
func EffectiveImageParams(b Browse, queryMaxWidth int, accept, format string) (int, string) {
	maxWidth := queryMaxWidth
	if !b.ImageResize {
		maxWidth = 0
	} else if maxWidth <= 0 && b.ImageMaxWidth > 0 {
		maxWidth = b.ImageMaxWidth
	} else if b.ImageMaxWidth > 0 && maxWidth > b.ImageMaxWidth {
		maxWidth = b.ImageMaxWidth
	}
	if format == "" && b.ImageWebP && strings.Contains(accept, "image/webp") {
		format = "webp"
	}
	if format == "webp" && !b.ImageWebP {
		format = "jpeg"
	}
	return maxWidth, format
}

// CacheStats summarizes a resized-image cache directory.
type CacheStats struct {
	Files      int   `json:"files"`
	TotalBytes int64 `json:"totalBytes"`
}

// ImageCacheStats walks dir (non-recursive entries are files).
func ImageCacheStats(dir string) (CacheStats, error) {
	var st CacheStats
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return st, nil
		}
		return st, err
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		st.Files++
		st.TotalBytes += info.Size()
	}
	return st, nil
}

// TrimImageCache deletes oldest files until the directory is at or
// below limitMB (<=0 means no limit). Returns bytes freed.
func TrimImageCache(dir string, limitMB int) (int64, error) {
	if limitMB <= 0 {
		return 0, nil
	}
	limit := int64(limitMB) << 20
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	type f struct {
		path string
		size int64
		mod  int64
	}
	var files []f
	var total int64
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, f{filepath.Join(dir, e.Name()), info.Size(), info.ModTime().UnixNano()})
		total += info.Size()
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod < files[j].mod })
	var freed int64
	for _, file := range files {
		if total <= limit {
			break
		}
		if err := os.Remove(file.path); err == nil {
			total -= file.size
			freed += file.size
		}
	}
	return freed, nil
}
