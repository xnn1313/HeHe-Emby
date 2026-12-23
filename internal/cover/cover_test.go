package cover

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"

	"hehe-emby/internal/library"
	"hehe-emby/internal/store"
)

func TestCoverGenerate(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	holder := store.NewHolder(st)
	lib := library.NewService(holder)
	lib.MetadataDir = filepath.Join(dir, "metadata")

	md := filepath.Join(dir, "media")
	for _, name := range []string{"Film One (2020)", "Film Two (2021)"} {
		os.MkdirAll(filepath.Join(md, name), 0o755)
		os.WriteFile(filepath.Join(md, name, "movie.mkv"), []byte("x"), 0o644)
		// poster next to the movie (scanner picks up poster.jpg)
		img := image.NewRGBA(image.Rect(0, 0, 100, 150))
		for y := 0; y < 150; y++ {
			for x := 0; x < 100; x++ {
				img.Set(x, y, color.RGBA{uint8(x * 2), uint8(y), 128, 255})
			}
		}
		var buf bytes.Buffer
		jpeg.Encode(&buf, img, nil)
		os.WriteFile(filepath.Join(md, name, "poster.jpg"), buf.Bytes(), 0o644)
	}
	l, err := lib.CreateLibrary("Films", "movie", "normal", []string{md})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.ScanLibrary(l.ID); err != nil {
		t.Fatal(err)
	}
	lib.SetCoverStyle(l.ID, `{"layout":"grid2","show_text":false,"animated":true}`)
	svc := NewService(holder, lib, filepath.Join(dir, "metadata"), nil)
	path, err := svc.Generate(l.ID)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || len(data) < 1000 {
		t.Fatalf("cover = %d bytes, %v", len(data), err)
	}
	if !bytes.HasPrefix(data, []byte{0xFF, 0xD8}) && !bytes.HasPrefix(data, []byte("RIFF")) {
		t.Fatal("cover is neither JPEG nor WebP (batch8 default format)")
	}
	apng := svc.CoverPath(l.ID, true)
	if apng == "" {
		t.Fatal("apng not generated")
	}
	adata, _ := os.ReadFile(apng)
	if !bytes.Contains(adata, []byte("acTL")) || !bytes.Contains(adata, []byte("fdAT")) {
		t.Fatal("apng missing acTL/fdAT chunks")
	}
}
