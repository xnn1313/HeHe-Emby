package cover

import (
	"context"
	"strings"
	"testing"
)

// 0.26 Nova-style: subtitle/excluded, generate-only output,
// preset palettes, override count.
func TestCover26LibSettingsOutputExcluded(t *testing.T) {
	svc, _, a, b := batch8Setup(t)
	if _, err := svc.SetLibSettings(a, "Movies", true); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SetLibSettings(a, strings.Repeat("x", 65), false); err == nil {
		t.Fatal("overlong subtitle accepted")
	}
	ls := svc.GetLibSettings(a)
	if ls.Subtitle != "Movies" || !ls.Excluded {
		t.Fatalf("lib settings = %+v", ls)
	}
	// Subtitle flows into effective params.
	eff, _ := svc.EffectiveFor(a)
	if eff.Subtitle == nil || *eff.Subtitle != "Movies" {
		t.Fatalf("effective subtitle = %v", eff.Subtitle)
	}
	// Batch all: excluded skipped, other done.
	results, err := svc.BatchGenerate(context.Background(), nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[int64]string{}
	for _, r := range results {
		byID[r.LibraryID] = r.Status
	}
	if byID[a] != "skipped-excluded" || byID[b] != "done" {
		t.Fatalf("batch all = %+v", results)
	}
	// Explicit selection generates excluded library anyway, staged only.
	results, err = svc.BatchGenerateApply(context.Background(), []int64{a}, false, false, nil)
	if err != nil || results[0].Status != "done" {
		t.Fatalf("explicit excluded = %+v %v", results, err)
	}
	if svc.OutputPath(a) == "" || svc.OutputInfo(a).Size == 0 {
		t.Fatal("generate-only output missing")
	}
	if svc.CoverPath(a, false) != "" {
		t.Fatal("generate-only must not apply cover")
	}
	if _, err := svc.ApplyOutput(a); err != nil {
		t.Fatal(err)
	}
	if svc.CoverPath(a, false) == "" || svc.CoverInfo(a).Size == 0 {
		t.Fatal("apply-output did not set cover")
	}
	// Presets carry palettes (visually distinct).
	styles, _ := svc.ListStyles()
	rich := 0
	for _, s := range styles {
		if s.IsPreset && s.Params.Background != nil && s.Params.TextColor != nil {
			rich++
		}
	}
	if rich != 63 {
		t.Fatalf("rich presets = %d, want 63", rich)
	}
	// Override count: style + per-field.
	red := "#ff0000"
	ov, err := svc.SetOverride(b, styles[0].ID, Params{TextColor: &red})
	if err != nil {
		t.Fatal(err)
	}
	if OverrideCount(ov) != 2 {
		t.Fatalf("override count = %d, want 2", OverrideCount(ov))
	}
	// Font preview errors cleanly for unknown font.
	if _, err := svc.FontPreviewPNG(9999, "x"); err == nil {
		t.Fatal("font preview unknown accepted")
	}
}
