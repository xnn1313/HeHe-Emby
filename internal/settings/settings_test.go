package settings

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"hehe-emby/internal/store"
)

func testHolder(t *testing.T) *store.Holder {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return store.NewHolder(st)
}

func patch(s string) map[string]json.RawMessage {
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		panic(err)
	}
	return m
}

func TestDefaultsAndLegacyKeys(t *testing.T) {
	h := testHolder(t)
	if got := Str(h, "language"); got != "zh-CN" {
		t.Fatalf("language default = %q", got)
	}
	if got := Int(h, "scrapeConcurrency"); got != 4 {
		t.Fatalf("scrapeConcurrency default = %d", got)
	}
	// Legacy storage keys are honored (upgrade loses nothing).
	h.Get().SetSetting("scrape_workers", "9")
	h.Get().SetSetting("tmdb_language", "en-US")
	h.Get().SetSetting("douban_enabled", "0")
	if got := Int(h, "scrapeConcurrency"); got != 9 {
		t.Fatalf("legacy scrape_workers = %d, want 9", got)
	}
	if got := Str(h, "language"); got != "en-US" {
		t.Fatalf("legacy tmdb_language = %q", got)
	}
	if Bool(h, "doubanEnabled") {
		t.Fatal("legacy douban_enabled=0 must read false")
	}
	// Writing through the schema lands on the legacy key.
	if err := Update(h, patch(`{"scrapeConcurrency": 12}`)); err != nil {
		t.Fatal(err)
	}
	if v, _ := h.Get().GetSetting("scrape_workers"); v != "12" {
		t.Fatalf("scrape_workers storage = %q, want 12", v)
	}
}

func TestUpdateValidationRejectsWhole(t *testing.T) {
	h := testHolder(t)
	err := Update(h, patch(`{"scrapeConcurrency": 8, "maxCast": 999}`))
	fe, ok := err.(*FieldError)
	if !ok || fe.Field != "maxCast" {
		t.Fatalf("err = %v, want FieldError maxCast", err)
	}
	if got := Int(h, "scrapeConcurrency"); got != 4 {
		t.Fatalf("rejected update partially applied: scrapeConcurrency=%d", got)
	}
	for _, bad := range []string{
		`{"nope": 1}`,
		`{"imageMode": "sideways"}`,
		`{"language": "not a lang!"}`,
		`{"country": "CHN"}`,
		`{"tmdbApiUrl": "ftp://x"}`,
		`{"scrapePaused": "yes"}`,
		`{"titleLanguages": ["zh-CN", "bad lang"]}`,
		`{"markerIntroMinSec": 400}`,         // >= markerIntroMaxSec default 300
		`{"syncMediaInfo": true}`,            // export still none
		`{"screenshotPercent": 5}`,           // below range 10-90
		`{"theintrodbMinConfidence": 1.5}`,   // above range
		`{"strmProbeBreakerCooldownMin": 0}`, // below range
	} {
		if err := Update(h, patch(bad)); err == nil {
			t.Fatalf("update %s accepted, want rejection", bad)
		}
	}
	// Cross-field satisfied together passes.
	if err := Update(h, patch(`{"mediaInfoExport": "config", "syncMediaInfo": true}`)); err != nil {
		t.Fatalf("valid cross-field update rejected: %v", err)
	}
	if err := Update(h, patch(`{"markerIntroMinSec": 400, "markerIntroMaxSec": 900}`)); err != nil {
		t.Fatalf("valid marker range rejected: %v", err)
	}
}

func TestSecretMaskAndKeep(t *testing.T) {
	h := testHolder(t)
	if err := Update(h, patch(`{"tmdbApiKey": "abcdef123456"}`)); err != nil {
		t.Fatal(err)
	}
	if got := Str(h, "tmdbApiKey"); got != "abcdef123456" {
		t.Fatalf("stored secret = %q", got)
	}
	for _, fv := range View(h) {
		if fv.Key == "tmdbApiKey" {
			if fv.Value != "••••3456" || !fv.Set {
				t.Fatalf("view = %+v, want masked tail4 + set", fv)
			}
		}
	}
	// Empty submit keeps; masked round-trip keeps.
	if err := Update(h, patch(`{"tmdbApiKey": ""}`)); err != nil {
		t.Fatal(err)
	}
	if err := Update(h, patch(`{"tmdbApiKey": "••••3456"}`)); err != nil {
		t.Fatal(err)
	}
	if got := Str(h, "tmdbApiKey"); got != "abcdef123456" {
		t.Fatalf("secret overwritten by empty/masked submit: %q", got)
	}
	if MaskSecret("abc") != "••••" || MaskSecret("") != "" {
		t.Fatal("short secret masking wrong")
	}
}

func TestRestartPending(t *testing.T) {
	h := testHolder(t)
	SnapshotBoot(h)
	if err := Update(h, patch(`{"hwAccel": "vaapi"}`)); err != nil {
		t.Fatal(err)
	}
	for _, fv := range View(h) {
		if fv.Key == "hwAccel" && !fv.PendingRestart {
			t.Fatal("hwAccel change must flag pendingRestart")
		}
		if fv.Key == "scrapeConcurrency" && fv.PendingRestart {
			t.Fatal("instant field must not flag pendingRestart")
		}
	}
}

func TestUsageCountsByDay(t *testing.T) {
	h := testHolder(t)
	RecordUsage(h, "tmdb")
	RecordUsage(h, "tmdb")
	RecordUsage(h, "douban")
	if got := UsageToday(h, "tmdb"); got != 2 {
		t.Fatalf("tmdb today = %d, want 2", got)
	}
	// Yesterday is a separate row (cross-day reset).
	yesterday := DayKey(time.Now().AddDate(0, 0, -1))
	h.Get().DB.Exec(`INSERT INTO usage_counts(provider, day, count) VALUES ('tmdb', ?, 99)`, yesterday)
	if got := UsageToday(h, "tmdb"); got != 2 {
		t.Fatalf("tmdb today after yesterday row = %d, want 2", got)
	}
	rows := UsageRecent(h, 7)
	if len(rows) != 3 {
		t.Fatalf("usage rows = %+v, want 3", rows)
	}
	if rows[0].Day != DayKey(time.Now()) {
		t.Fatalf("newest day first, got %+v", rows)
	}
}

func TestRegistryShape(t *testing.T) {
	if len(Registry) < 100 {
		t.Fatalf("registry has %d fields, want >=100", len(Registry))
	}
	seen := map[string]bool{}
	grey := 0
	for _, f := range Registry {
		if seen[f.Key] {
			t.Fatalf("duplicate key %s", f.Key)
		}
		seen[f.Key] = true
		if f.Label == "" || f.Group == "" {
			t.Fatalf("field %s missing label/group", f.Key)
		}
		if !f.Effective {
			grey++
			if f.Reason == "" || !strings.HasPrefix(f.Reason, "未生效") {
				t.Fatalf("grey field %s must carry 未生效 reason", f.Key)
			}
		}
	}
	if grey == 0 {
		t.Fatal("expected some grey (not-yet-wired) fields")
	}
	for _, k := range []string{"scrapePaused", "pauseProbe", "pauseMarkers", "pauseJobs", "pauseToolRefresh"} {
		if !seen[k] {
			t.Fatalf("pause switch %s missing", k)
		}
	}
}
