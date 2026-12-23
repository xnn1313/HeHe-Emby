package unhandled

import "testing"

func TestNormalize(t *testing.T) {
	cases := map[string]string{
		"GET /emby/Items/12345/Ancestors":        "GET /emby/Items/{id}/Ancestors",
		"GET /emby/Users/2/Items/lib-3":          "GET /emby/Users/{id}/Items/{id}",
		"POST /emby/Items/abcdef0123456789/Play": "POST /emby/Items/{id}/Play",
		"GET /emby/Search/Hints":                 "GET /emby/Search/Hints",
	}
	for in, want := range cases {
		if got := Normalize(in); got != want {
			t.Errorf("Normalize(%q) = %q, want %q", in, got, want)
		}
	}
	tr := New()
	tr.Record("GET /emby/Items/1/Ancestors")
	tr.Record("GET /emby/Items/2/Ancestors")
	stats := tr.List()
	if len(stats) != 1 || stats[0].Count != 2 {
		t.Fatalf("stats = %+v", stats)
	}
}
