package cover

import "testing"

func TestEffectiveParamsLayers(t *testing.T) {
	red := "#ff0000"
	global := Params{TextColor: &red}
	golden := "golden"
	lib := Params{Layout: &golden}
	eff := EffectiveParams(global, lib)
	if *eff.Layout != "golden" || *eff.TextColor != "#ff0000" || *eff.Width != 600 || *eff.Format != "webp" {
		t.Fatalf("eff = %+v", eff)
	}
	if eff.Hash() == EffectiveParams(global, Params{}).Hash() {
		t.Fatal("hash must differ when layout differs")
	}
	if eff.Hash() != EffectiveParams(global, lib).Hash() {
		t.Fatal("hash must be deterministic")
	}
}

func TestParamsValidate(t *testing.T) {
	bad := "neon"
	if err := (Params{TextColor: &bad}).Validate(); err == nil {
		t.Fatal("bad color accepted")
	}
	big := 5000
	if err := (Params{Width: &big}).Validate(); err == nil {
		t.Fatal("out of range width accepted")
	}
	if err := DefaultParams().Validate(); err != nil {
		t.Fatalf("defaults invalid: %v", err)
	}
}
