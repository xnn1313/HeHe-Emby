package display

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestEffectiveImageParams(t *testing.T) {
	on := Browse{ImageResize: true, ImageMaxWidth: 800, ImageWebP: true}
	if w, f := EffectiveImageParams(on, 0, "image/webp", ""); w != 800 || f != "webp" {
		t.Fatalf("default cap/webp = %d %q", w, f)
	}
	if w, _ := EffectiveImageParams(on, 2000, "", ""); w != 800 {
		t.Fatalf("cap not applied: %d", w)
	}
	off := Browse{ImageResize: false, ImageWebP: false}
	if w, f := EffectiveImageParams(off, 400, "image/webp", "webp"); w != 0 || f != "jpeg" {
		t.Fatalf("disabled = %d %q", w, f)
	}
}

func TestTrimImageCache(t *testing.T) {
	dir := t.TempDir()
	for i, name := range []string{"a.jpg", "b.jpg", "c.jpg"} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, make([]byte, 600<<10), 0o644); err != nil {
			t.Fatal(err)
		}
		mt := time.Unix(int64(1000+i), 0)
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	st, err := ImageCacheStats(dir)
	if err != nil || st.Files != 3 {
		t.Fatalf("stats = %+v err %v", st, err)
	}
	freed, err := TrimImageCache(dir, 1) // 1MB limit, 1.8MB present
	if err != nil || freed == 0 {
		t.Fatalf("freed = %d err %v", freed, err)
	}
	st, _ = ImageCacheStats(dir)
	if st.TotalBytes > 1<<20 {
		t.Fatalf("still over limit: %d", st.TotalBytes)
	}
	if _, err := os.Stat(filepath.Join(dir, "a.jpg")); !os.IsNotExist(err) {
		t.Fatal("oldest file not removed first")
	}
}
