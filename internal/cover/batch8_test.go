package cover

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"hehe-emby/internal/library"
	"hehe-emby/internal/store"
)

func batch8Setup(t *testing.T) (*Service, *library.Service, int64, int64) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	holder := store.NewHolder(st)
	lib := library.NewService(holder)
	lib.MetadataDir = filepath.Join(dir, "metadata")
	var ids []int64
	for _, name := range []string{"LibA", "LibB"} {
		md := filepath.Join(dir, name)
		os.MkdirAll(filepath.Join(md, "Film (2020)"), 0o755)
		os.WriteFile(filepath.Join(md, "Film (2020)", "movie.mkv"), []byte("x"), 0o644)
		img := image.NewRGBA(image.Rect(0, 0, 100, 150))
		for y := 0; y < 150; y++ {
			for x := 0; x < 100; x++ {
				img.Set(x, y, color.RGBA{200, 80, 40, 255})
			}
		}
		var buf bytes.Buffer
		jpeg.Encode(&buf, img, nil)
		os.WriteFile(filepath.Join(md, "Film (2020)", "poster.jpg"), buf.Bytes(), 0o644)
		l, err := lib.CreateLibrary(name, "movie", "normal", []string{md})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := lib.ScanLibrary(l.ID); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, l.ID)
	}
	return NewService(holder, lib, filepath.Join(dir, "metadata"), nil), lib, ids[0], ids[1]
}

func TestBatch8StylesOverridePresets(t *testing.T) {
	svc, _, a, b := batch8Setup(t)
	if len(Schema()) != 35 {
		t.Fatalf("schema fields = %d, want 35", len(Schema()))
	}
	styles, err := svc.ListStyles()
	if err != nil {
		t.Fatal(err)
	}
	presets := 0
	for _, s := range styles {
		if s.IsPreset {
			presets++
		}
	}
	if presets != 63 {
		t.Fatalf("presets = %d, want 63", presets)
	}
	red := "#ff0000"
	global, err := svc.CreateStyle("global", Params{TextColor: &red})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.SetDefaultStyleID(global.ID); err != nil {
		t.Fatal(err)
	}
	// Both follow global.
	for _, id := range []int64{a, b} {
		eff, src := svc.EffectiveFor(id)
		if *eff.TextColor != red || src != "global" {
			t.Fatalf("lib %d eff=%v src=%s", id, *eff.TextColor, src)
		}
	}
	// Override b with golden; changing global must not move b's layout.
	golden := "golden"
	if _, err := svc.SetOverride(b, 0, Params{Layout: &golden}); err != nil {
		t.Fatal(err)
	}
	blue := "#0000ff"
	if _, err := svc.UpdateStyle(global.ID, "global", Params{TextColor: &blue}); err != nil {
		t.Fatal(err)
	}
	effA, _ := svc.EffectiveFor(a)
	effB, _ := svc.EffectiveFor(b)
	if *effA.TextColor != blue {
		t.Fatal("global change did not follow to non-override library")
	}
	if *effB.Layout != "golden" {
		t.Fatal("override layout lost")
	}
	// Reset deletes override row -> follows global again.
	if err := svc.ResetOverride(b); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.GetOverride(b); err == nil {
		t.Fatal("override row still exists after reset")
	}
	effB, src := svc.EffectiveFor(b)
	if src != "global" || *effB.Layout == "golden" {
		t.Fatalf("after reset src=%s layout=%s", src, *effB.Layout)
	}
	// Preset read-only.
	if _, err := svc.UpdateStyle(styles[0].ID, "x", Params{}); err == nil {
		t.Fatal("preset update accepted")
	}
}

func TestBatch8PreviewBatchManualFontFallback(t *testing.T) {
	svc, lib, a, b := batch8Setup(t)
	p, _ := svc.EffectiveFor(a)
	path, cached, err := svc.Preview(a, p)
	if err != nil || cached {
		t.Fatalf("preview = %s cached=%v err=%v", path, cached, err)
	}
	if _, cached, err = svc.Preview(a, p); err != nil || !cached {
		t.Fatalf("preview cache miss second time cached=%v err=%v", cached, err)
	}
	// Manual cover skipped in batch, other generated.
	if _, err := svc.SaveManual(b, mustJPEG(t)); err != nil {
		t.Fatal(err)
	}
	_ = lib.SetManualCover(b, true)
	results, err := svc.BatchGenerate(context.Background(), []int64{a, b}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if results[0].Status != "done" || results[1].Status != "skipped-manual" {
		t.Fatalf("batch results = %+v", results)
	}
	// Cancelled context: unstarted report cancelled, no error panic.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	results, _ = svc.BatchGenerate(ctx, []int64{a}, false, nil)
	if results[0].Status != "cancelled" {
		t.Fatalf("cancelled batch = %+v", results)
	}
	// Font download failure records error, render still works (fallback).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("not a font"))
	}))
	defer srv.Close()
	f, err := svc.AddFont("badfont", srv.URL+"/x.ttf", "")
	if err != nil {
		t.Fatal(err)
	}
	if f.Status != "error" {
		t.Fatalf("font status = %s", f.Status)
	}
	fam := "badfont"
	p2 := MergeParams(p, Params{FontFamily: &fam})
	if _, err := svc.GenerateWithParams(a, p2); err != nil {
		t.Fatalf("render with bad font should fall back: %v", err)
	}
	// SHA mismatch rejected.
	f2, _ := svc.AddFont("badsha", srv.URL+"/x.ttf", "0000000000000000000000000000000000000000000000000000000000000000")
	if f2.Status != "error" {
		t.Fatal("sha mismatch not recorded as error")
	}
}

func mustJPEG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 60, 90))
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
