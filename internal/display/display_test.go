package display

import (
	"strings"
	"testing"
)

func sp(v string) *string { return &v }
func ip(v int) *int       { return &v }

func TestEffectiveLayers(t *testing.T) {
	site := Settings{Theme: sp("dark"), Accent: sp("teal")}
	user := Settings{Accent: sp("red"), EpisodeCount: ip(50)}
	eff, src := Effective(site, user)
	if *eff.Theme != "dark" || src["theme"] != "site" {
		t.Fatalf("theme = %v src %v", *eff.Theme, src["theme"])
	}
	if *eff.Accent != "red" || src["accent"] != "user" {
		t.Fatalf("accent = %v src %v", *eff.Accent, src["accent"])
	}
	if *eff.EpisodeCount != 50 || src["episodeCount"] != "user" {
		t.Fatalf("episodeCount = %v", *eff.EpisodeCount)
	}
	if *eff.Language != "zh-CN" || src["language"] != "builtin" {
		t.Fatalf("language = %v src %v", *eff.Language, src["language"])
	}
	// Clearing the user layer falls back to site/builtin.
	eff2, _ := Effective(site, Settings{})
	if *eff2.Accent != "teal" {
		t.Fatalf("after clear accent = %v", *eff2.Accent)
	}
}

func TestValidate(t *testing.T) {
	if err := (Settings{Theme: sp("neon")}).Validate(); err == nil {
		t.Fatal("bad theme accepted")
	}
	if err := (Settings{Accent: sp("magenta")}).Validate(); err == nil {
		t.Fatal("bad accent accepted")
	}
	if err := (Settings{EpisodeCount: ip(0)}).Validate(); err == nil {
		t.Fatal("episodeCount 0 accepted")
	}
	if err := (Settings{Theme: sp("dark"), BadgeCap: ip(0)}).Validate(); err != nil {
		t.Fatalf("valid settings rejected: %v", err)
	}
	if err := (Browse{ServerDomains: []string{"example.com"}}).Validate(); err == nil {
		t.Fatal("domain without scheme accepted")
	}
	if err := (Browse{HomeCountMode: sp2("bogus")}).Validate(); err == nil {
		t.Fatal("bad homeCountMode accepted")
	}
}

func sp2(v string) string { return v }

func TestOrderLibraries(t *testing.T) {
	got := OrderLibraries([]string{"a", "b", "c", "d"}, []string{"c", "a"})
	want := []string{"c", "a", "b", "d"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("order = %v want %v", got, want)
	}
}

func TestSanitizeCSS(t *testing.T) {
	in := `@import url("https://evil.example/x.css");
body { background: url(javascript:alert(1)); color: red; }
</style><script>alert(1)</script>
.x { width: expression(alert(1)); behavior: url(x.htc); }`
	out := SanitizeCSS(in)
	for _, bad := range []string{"@import", "javascript:", "</style", "expression(", "behavior"} {
		if strings.Contains(strings.ToLower(out), bad) {
			t.Fatalf("sanitized CSS still contains %q:\n%s", bad, out)
		}
	}
	if !strings.Contains(out, "color: red") {
		t.Fatalf("legit declaration dropped:\n%s", out)
	}
}
