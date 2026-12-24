package library

import (
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNFOActorThumbParsed(t *testing.T) {
	n, err := parseNFOData([]byte(`<tvshow><title>x</title><actor><name>曹承佑</name><role>Hwang</role><tmdbid>126495</tmdbid><thumb>https://image.tmdb.org/t/p/original/a.jpg</thumb></actor><actor><name>Bad</name><thumb>file:///etc/passwd</thumb></actor></tvshow>`))
	if err != nil {
		t.Fatal(err)
	}
	if len(n.Actors) != 2 || n.Actors[0].Thumb != "https://image.tmdb.org/t/p/original/a.jpg" {
		t.Fatalf("actors=%+v", n.Actors)
	}
	if n.Actors[1].Thumb != "" {
		t.Fatalf("non-http thumb must drop: %+v", n.Actors[1])
	}
}

func TestResizedTransparentLogoStaysPNG(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "logo.png")
	img := image.NewRGBA(image.Rect(0, 0, 200, 80))
	for y := 0; y < 80; y++ {
		for x := 0; x < 200; x++ {
			if x < 100 {
				img.Set(x, y, color.RGBA{255, 255, 255, 255})
			} // else fully transparent
		}
	}
	f, _ := os.Create(src)
	png.Encode(f, img)
	f.Close()
	s := &Service{ImageCacheDir: filepath.Join(dir, "cache")}
	out, err := s.ResizedImage(src, 100, "jpeg")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(out, ".png") {
		t.Fatalf("transparent resize must be png, got %s", out)
	}
	got, err := decodeImage(out)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, a := got.At(90, 20).RGBA(); a > 0x1000 {
		t.Fatalf("alpha lost: a=%x", a)
	}
}
