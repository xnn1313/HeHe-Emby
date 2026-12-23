package auth

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"hehe-emby/internal/store"
)

// Batch-4 Policy/Configuration round-trip: the 8 cases from the
// mapping table, table-driven where practical.

func policyTestService(t *testing.T) (*Service, *User) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	holder := store.NewHolder(st)
	svc := NewService(holder, filepath.Join(dir, "setup_code.txt"), time.Hour)
	code, _ := svc.EnsureSetupCode()
	if _, _, err := svc.CompleteSetup(code, "admin", "secret1", "127.0.0.1", "test"); err != nil {
		t.Fatal(err)
	}
	// Two libraries so EnabledFolders has real targets.
	for _, name := range []string{"movies", "tv"} {
		if _, err := st.DB.Exec(`INSERT INTO libraries(name, type) VALUES (?, 'movie')`, name); err != nil {
			t.Fatal(err)
		}
	}
	u, err := svc.CreateUser("bob", "secret2", false)
	if err != nil {
		t.Fatal(err)
	}
	return svc, u
}

// normalize round-trips a projection through JSON so []string vs
// []any and int vs float64 compare equal.
func normalize(t *testing.T, v map[string]any) map[string]any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestPolicyRoundTrip8Cases(t *testing.T) {
	svc, bob := policyTestService(t)

	full := map[string]any{
		"IsAdministrator": false, "IsHidden": true, "IsDisabled": false,
		"EnableRemoteAccess": false, "EnableAllFolders": false,
		"EnabledFolders": []any{"lib-1"}, "EnableAllDevices": false,
		"EnabledDevices": []any{"dev-a", "dev-b"}, "EnableMediaPlayback": true,
		"EnableContentDownloading": false, "EnableContentDeletion": true,
		"EnableContentDeletionFromFolders": []any{"lib-2"},
		"EnableSubtitleDownloading":        false, "EnableSubtitleManagement": true,
		"EnableUserPreferenceAccess": false, "SimultaneousStreamLimit": float64(3),
		"MaxActiveSessions": float64(3), "RemoteClientBitrateLimit": float64(8000000),
		"ExcludedSubFolders":         []any{"lib-1/sub"},
		"AccessSchedules":            []any{map[string]any{"DayOfWeek": "Monday", "StartHour": float64(8), "EndHour": float64(22)}},
		"BlockUnratedItems":          []any{"Movie"},
		"AllowedTags":                []any{"kids"},
		"BlockedTags":                []any{"horror"},
		"IsTagBlockingModeInclusive": true,
		"LoginAttemptsBeforeLockout": float64(5),
		"MaxParentalRating":          float64(13),
	}

	t.Run("1-full-fields-deep-equal", func(t *testing.T) {
		u, err := svc.ApplyPolicy(bob.ID, full)
		if err != nil {
			t.Fatal(err)
		}
		got := normalize(t, PolicyMap(u))
		for k, want := range full {
			if !reflect.DeepEqual(got[k], want) {
				t.Errorf("%s = %#v, want %#v", k, got[k], want)
			}
		}
		// Re-applying the projection is a fixed point.
		u2, err := svc.ApplyPolicy(bob.ID, got)
		if err != nil {
			t.Fatal(err)
		}
		if got2 := normalize(t, PolicyMap(u2)); !reflect.DeepEqual(got, got2) {
			t.Errorf("second round trip drifted:\n%#v\n%#v", got, got2)
		}
	})

	t.Run("2-constant-tamper-ignored", func(t *testing.T) {
		u, err := svc.ApplyPolicy(bob.ID, map[string]any{
			"EnableAllChannels": true, "EnabledChannels": []any{"ch1"},
			"EnableLiveTvAccess": true, "EnableAudioPlaybackTranscoding": true,
			"EnableVideoPlaybackTranscoding": true, "EnablePlaybackRemuxing": true,
			"EnableSyncTranscoding": true, "EnableMediaConversion": true,
			"EnableCameraUpload": true, "EnableSharing": true,
			"AllowSharingPersonalItems": true, "IsHiddenFromUnusedDevices": true,
			"IsHiddenRemotely": true, "AuthenticationProviderId": "evil",
		})
		if err != nil {
			t.Fatal(err)
		}
		p := PolicyMap(u)
		for _, k := range []string{"EnableAllChannels", "EnableLiveTvAccess",
			"EnableAudioPlaybackTranscoding", "EnableVideoPlaybackTranscoding",
			"EnablePlaybackRemuxing", "EnableSyncTranscoding", "EnableMediaConversion",
			"EnableCameraUpload", "EnableSharing", "AllowSharingPersonalItems",
			"IsHiddenFromUnusedDevices", "IsHiddenRemotely"} {
			if p[k] != false {
				t.Errorf("%s = %v, want false", k, p[k])
			}
		}
		// Sharing dual-spelling: either key alone, or both in
		// conflict, is accepted, stays false, and never lands in
		// policy_extra.
		for _, in := range []map[string]any{
			{"EnableSharing": true},
			{"AllowSharingPersonalItems": true},
			{"EnableSharing": true, "AllowSharingPersonalItems": false},
			{"EnableSharing": false, "AllowSharingPersonalItems": true},
		} {
			u, err := svc.ApplyPolicy(bob.ID, in)
			if err != nil {
				t.Fatal(err)
			}
			p := PolicyMap(u)
			if p["EnableSharing"] != false || p["AllowSharingPersonalItems"] != false {
				t.Errorf("sharing after %v = %v/%v, want false/false",
					in, p["EnableSharing"], p["AllowSharingPersonalItems"])
			}
			for _, k := range []string{"EnableSharing", "AllowSharingPersonalItems", "IsHiddenFromUnusedDevices"} {
				if _, ok := u.PolicyExtra[k]; ok {
					t.Errorf("%s leaked into policy_extra", k)
				}
			}
		}
		if p["AuthenticationProviderId"] != "" {
			t.Errorf("AuthenticationProviderId = %v", p["AuthenticationProviderId"])
		}
		if chans, _ := p["EnabledChannels"].([]string); len(chans) != 0 {
			t.Errorf("EnabledChannels = %v", chans)
		}
	})

	t.Run("3-passthrough-not-lost", func(t *testing.T) {
		// Partial write that omits passthrough keys keeps them.
		u, err := svc.ApplyPolicy(bob.ID, map[string]any{"IsHidden": false})
		if err != nil {
			t.Fatal(err)
		}
		p := normalize(t, PolicyMap(u))
		for _, k := range []string{"ExcludedSubFolders", "AccessSchedules", "BlockUnratedItems", "BlockedTags"} {
			if !reflect.DeepEqual(p[k], full[k]) {
				t.Errorf("%s lost: %#v", k, p[k])
			}
		}
	})

	t.Run("4-unknown-fields-preserved", func(t *testing.T) {
		u, err := svc.ApplyPolicy(bob.ID, map[string]any{
			"FutureClientField": map[string]any{"nested": []any{float64(1), "x"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		p := normalize(t, PolicyMap(u))
		want := map[string]any{"nested": []any{float64(1), "x"}}
		if !reflect.DeepEqual(p["FutureClientField"], want) {
			t.Errorf("FutureClientField = %#v", p["FutureClientField"])
		}
	})

	t.Run("5-empty-defaults-no-null", func(t *testing.T) {
		fresh, err := svc.CreateUser("carol", "secret3", false)
		if err != nil {
			t.Fatal(err)
		}
		for name, doc := range map[string]map[string]any{
			"Policy": PolicyMap(fresh), "Configuration": ConfigurationMap(fresh),
		} {
			for k, v := range doc {
				if v == nil {
					t.Errorf("%s.%s is null", name, k)
				}
			}
		}
		p := PolicyMap(fresh)
		// 44 fields through batch 4, + IsHiddenFromUnusedDevices
		// + AllowSharingPersonalItems (dual-emitted with
		// EnableSharing) = 46.
		if len(p) != 46 {
			t.Errorf("policy has %d fields, want 46", len(p))
		}
		for _, k := range []string{"IsHiddenFromUnusedDevices", "EnableSharing", "AllowSharingPersonalItems"} {
			if p[k] != false {
				t.Errorf("%s = %v, want false", k, p[k])
			}
		}
		for _, k := range []string{"EnabledFolders", "EnabledDevices", "EnabledChannels",
			"ExcludedSubFolders", "AccessSchedules", "BlockUnratedItems", "BlockedTags",
			"EnableContentDeletionFromFolders"} {
			b, _ := json.Marshal(p[k])
			if string(b) != "[]" {
				t.Errorf("%s = %s, want []", k, b)
			}
		}
		c := ConfigurationMap(fresh)
		if len(c) != 15 {
			t.Errorf("configuration has %d fields, want 15", len(c))
		}
		if c["SubtitleMode"] != "Smart" || c["EnableNextEpisodeAutoPlay"] != true {
			t.Errorf("configuration defaults wrong: %#v", c)
		}
		for _, k := range []string{"GroupedFolders", "OrderedViews", "LatestItemsExcludes", "MyMediaExcludes"} {
			b, _ := json.Marshal(c[k])
			if string(b) != "[]" {
				t.Errorf("%s = %s, want []", k, b)
			}
		}
	})

	t.Run("6-boundary-three-state", func(t *testing.T) {
		// Upload: -1 follow global / 0 unlimited / >0 cap.
		if err := svc.SetGlobalUploadLimitMbps(20); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct{ set, want int }{{-1, 20}, {0, 0}, {7, 7}} {
			v := tc.set
			u, err := svc.UpdateUser(bob.ID, UserUpdate{UploadLimitMbps: &v})
			if err != nil {
				t.Fatal(err)
			}
			if got := svc.EffectiveUploadMbps(u); got != tc.want {
				t.Errorf("upload %d -> effective %d, want %d", tc.set, got, tc.want)
			}
		}
		// SimultaneousStreamLimit 0 = unlimited; negative clamps to 0.
		u, err := svc.ApplyPolicy(bob.ID, map[string]any{"SimultaneousStreamLimit": float64(-2)})
		if err != nil {
			t.Fatal(err)
		}
		if u.MaxConcurrent != 0 {
			t.Errorf("MaxConcurrent = %d, want 0", u.MaxConcurrent)
		}
		// RemoteClientBitrateLimit 0 = unlimited.
		u, err = svc.ApplyPolicy(bob.ID, map[string]any{"RemoteClientBitrateLimit": float64(0)})
		if err != nil {
			t.Fatal(err)
		}
		if PolicyMap(u)["RemoteClientBitrateLimit"] != int64(0) {
			t.Errorf("RemoteClientBitrateLimit = %v", PolicyMap(u)["RemoteClientBitrateLimit"])
		}
	})

	t.Run("7-consistency-hidden-and-folders", func(t *testing.T) {
		u, err := svc.ApplyPolicy(bob.ID, map[string]any{
			"IsHidden": true, "EnableAllFolders": false, "EnabledFolders": []any{"lib-2"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if !u.IsHidden || PolicyMap(u)["IsHidden"] != true {
			t.Error("is_hidden not consistent between user and policy")
		}
		if u.CanAccessLibrary(1) || !u.CanAccessLibrary(2) {
			t.Errorf("folder access wrong: %+v", u.EnabledFolderIDs)
		}
		// Admin-page write (UserUpdate) reflects in Policy too.
		fals := false
		u, err = svc.UpdateUser(bob.ID, UserUpdate{IsHidden: &fals})
		if err != nil {
			t.Fatal(err)
		}
		if PolicyMap(u)["IsHidden"] != false {
			t.Error("admin write not reflected in policy")
		}
	})

	t.Run("8-readonly-counter-not-writable", func(t *testing.T) {
		svc.recordFailure("1.2.3.4", "bob", "test-client", "dev-x", "bad_password")
		svc.recordFailure("1.2.3.4", "bob", "test-client", "dev-x", "bad_password")
		u, err := svc.GetUser(bob.ID)
		if err != nil {
			t.Fatal(err)
		}
		if u.InvalidLoginAttemptCount != 2 {
			t.Fatalf("InvalidLoginAttemptCount = %d, want 2", u.InvalidLoginAttemptCount)
		}
		u, err = svc.ApplyPolicy(bob.ID, map[string]any{"InvalidLoginAttemptCount": float64(0)})
		if err != nil {
			t.Fatal(err)
		}
		if got := PolicyMap(u)["InvalidLoginAttemptCount"]; got != 2 {
			t.Errorf("counter after tamper = %v, want 2", got)
		}
	})

	t.Run("configuration-round-trip", func(t *testing.T) {
		in := map[string]any{
			"AudioLanguagePreference": "jpn", "SubtitleMode": "Always",
			"HidePlayedInLatest": false, "GroupedFolders": []any{"lib-1"},
			"FuturePref": "keep-me",
		}
		u, err := svc.ApplyConfiguration(bob.ID, in)
		if err != nil {
			t.Fatal(err)
		}
		c := normalize(t, ConfigurationMap(u))
		for k, want := range in {
			if !reflect.DeepEqual(c[k], want) {
				t.Errorf("%s = %#v, want %#v", k, c[k], want)
			}
		}
		if u.HidePlayedInLatest {
			t.Error("HidePlayedInLatest column not synced")
		}
		// Invalid SubtitleMode falls back to Smart, nulls dropped.
		u, err = svc.ApplyConfiguration(bob.ID, map[string]any{"SubtitleMode": "Bogus", "AudioLanguagePreference": nil})
		if err != nil {
			t.Fatal(err)
		}
		c = ConfigurationMap(u)
		if c["SubtitleMode"] != "Smart" || c["AudioLanguagePreference"] != "" {
			t.Errorf("fallback wrong: %#v", c)
		}
	})
}

// Batch 5: login failures carry client/device/reason, with the
// reason distinguishing unknown user / bad password / disabled.
func TestLoginFailureFields(t *testing.T) {
	svc, bob := policyTestService(t)

	longUA := strings.Repeat("客", 300)
	if _, _, err := svc.LoginWithDevice("ghost", "whatever1", "9.9.9.9", longUA, "dev-1"); err == nil {
		t.Fatal("unknown user login succeeded")
	}
	if _, _, err := svc.LoginWithDevice("bob", "wrongpass", "9.9.9.8", "Emby/4.8", "dev-2"); err == nil {
		t.Fatal("bad password login succeeded")
	}
	tru := true
	if _, err := svc.UpdateUser(bob.ID, UserUpdate{Disabled: &tru}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.LoginWithDevice("bob", "secret2", "9.9.9.7", "VidHub/2.0", "dev-3"); err == nil {
		t.Fatal("disabled user login succeeded")
	}

	failures, err := svc.ListLoginFailures(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(failures) != 3 {
		t.Fatalf("failures = %d, want 3: %+v", len(failures), failures)
	}
	// Newest first.
	want := []struct{ username, client, device, reason string }{
		{"bob", "VidHub/2.0", "dev-3", "disabled"},
		{"bob", "Emby/4.8", "dev-2", "bad_password"},
		{"ghost", "", "dev-1", "user_not_found"},
	}
	for i, w := range want {
		f := failures[i]
		if f.Username != w.username || f.Device != w.device || f.Reason != w.reason {
			t.Errorf("failures[%d] = %+v, want user=%s device=%s reason=%s",
				i, f, w.username, w.device, w.reason)
		}
		if w.client != "" && f.Client != w.client {
			t.Errorf("failures[%d].Client = %q, want %q", i, f.Client, w.client)
		}
	}
	if n := len([]rune(failures[2].Client)); n != maxLoginFailureClientRunes {
		t.Errorf("long client stored as %d runes, want truncated to %d", n, maxLoginFailureClientRunes)
	}
	b, _ := json.Marshal(failures[0])
	for _, k := range []string{`"client"`, `"device"`, `"reason"`} {
		if !strings.Contains(string(b), k) {
			t.Errorf("login failure JSON %s missing %s", b, k)
		}
	}
}
