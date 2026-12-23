package ratelimit

import (
	"testing"
	"time"
)

// TestBatch4aCategoryAndUserIsolation: exhausting one category (or
// one user) never blocks another — sync paging, poster walls, Range
// playback and subtitles draw on separate per-user buckets.
func TestBatch4aCategoryAndUserIsolation(t *testing.T) {
	l := New()
	now := time.Unix(1000, 0)
	l.now = func() time.Time { return now }

	// Exhaust user 1's image bucket (burst 300).
	for i := 0; i < Defaults[Image].Burst; i++ {
		if !l.Allow(Image, "user:1") {
			t.Fatalf("image request %d should pass within burst", i)
		}
	}
	if ok, retry := l.AllowRetry(Image, "user:1", false); ok || retry <= 0 {
		t.Fatalf("image over burst: ok=%v retry=%v, want denied with retry", ok, retry)
	}
	// Other categories for the same user are untouched.
	for _, cat := range []Category{Sync, Browse, Playback, Subtitle, API} {
		if !l.Allow(cat, "user:1") {
			t.Fatalf("%s blocked by exhausted image bucket", cat)
		}
	}
	// Another user behind the same NAT has a full image bucket.
	if !l.Allow(Image, "user:2") {
		t.Fatal("user:2 image blocked by user:1 exhaustion")
	}
	// Exhaust sync; playback/subtitle still pass.
	for i := 0; i < Defaults[Sync].Burst; i++ {
		l.Allow(Sync, "user:1")
	}
	if l.Allow(Sync, "user:1") {
		t.Fatal("sync over burst should be blocked")
	}
	if !l.Allow(Playback, "user:1") || !l.Allow(Subtitle, "user:1") {
		t.Fatal("playback/subtitle blocked by exhausted sync bucket")
	}
}

// TestBatch4aAnonStricterThanAuthenticated: anonymous per-IP limits
// are the old strict values; the same key string authenticated gets
// the generous per-user bucket, and login stays strict either way.
func TestBatch4aAnonStricterThanAuthenticated(t *testing.T) {
	l := New()
	now := time.Unix(1000, 0)
	l.now = func() time.Time { return now }

	// Anonymous playback burst is 30; the 31st is denied.
	for i := 0; i < AnonDefaults[Playback].Burst; i++ {
		if !l.AllowAnon(Playback, "1.2.3.4") {
			t.Fatalf("anon playback %d should pass within burst", i)
		}
	}
	if l.AllowAnon(Playback, "1.2.3.4") {
		t.Fatal("anon playback over burst should be blocked")
	}
	// Authenticated bucket for the same string is separate + larger.
	for i := 0; i < Defaults[Playback].Burst; i++ {
		if !l.Allow(Playback, "1.2.3.4") {
			t.Fatalf("authenticated playback %d should pass within burst", i)
		}
	}
	// Login is strict in both classes (5/min, burst 5).
	for i := 0; i < 5; i++ {
		if !l.AllowAnon(Login, "9.9.9.9") {
			t.Fatalf("login %d should pass within burst", i)
		}
	}
	if l.AllowAnon(Login, "9.9.9.9") {
		t.Fatal("login over burst should be blocked")
	}
	// Sync/image/subtitle authenticated bursts exceed anonymous ones
	// (the whole point: clients are not harmed by IP limits).
	for _, cat := range []Category{Sync, Browse, Image, Playback, Subtitle} {
		if Defaults[cat].Burst <= AnonDefaults[cat].Burst || Defaults[cat].Rate <= AnonDefaults[cat].Rate {
			t.Fatalf("%s authenticated limit %+v not above anonymous %+v", cat, Defaults[cat], AnonDefaults[cat])
		}
	}
}
