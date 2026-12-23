// Package ratelimit provides per-category token buckets keyed by
// caller. Batch 4a keying model:
//
//   - Authenticated requests are keyed by user (or API key id) and
//     category, with generous Defaults sized for real clients: a
//     full-library sync paging Items, a poster wall, Range seeks and
//     subtitle fetches each draw on their own bucket, so none of
//     them can starve the others and users behind one NAT do not
//     share a quota.
//   - Unauthenticated requests (and login/setup, always) are keyed
//     by client IP against the stricter AnonDefaults, so credential
//     stuffing and anonymous scraping stay bounded.
//
// Thresholds (sustained rate / burst):
//
//	category   authenticated (per user)   anonymous (per IP)
//	login      — (IP only) 5/min, 5       5/min, 5
//	auth       — (IP only) 30/min, 10     30/min, 10
//	sync       30/s, 120                  10/s, 60
//	browse     20/s, 120                  10/s, 60
//	image      60/s, 300                  20/s, 120
//	playback   30/s, 60                   5/s, 30
//	subtitle   30/s, 60                   10/s, 30
//	api        20/s, 120                  10/s, 60
//	admin      10/s, 60                   5/s, 30
package ratelimit

import (
	"sync"
	"time"
)

// Category identifies a request class.
type Category string

const (
	Login    Category = "login"    // /api/login, /api/setup (IP only)
	Auth     Category = "auth"     // AuthenticateByName (IP only)
	Sync     Category = "sync"     // Items paging / library sync
	Browse   Category = "browse"   // detail, search, views, genres...
	Image    Category = "image"    // artwork / poster wall
	Playback Category = "playback" // stream Range requests, PlaybackInfo
	Subtitle Category = "subtitle" // subtitle stream fetches
	API      Category = "api"      // everything else
	Admin    Category = "admin"    // /api/admin/*
	Stream   Category = "stream"   // video stream bytes (Range)
)

// Limit is a token-bucket configuration.
type Limit struct {
	Rate  float64 // tokens per second
	Burst int
}

// Defaults are the authenticated per-user limits.
var Defaults = map[Category]Limit{
	Login:    {Rate: 5.0 / 60, Burst: 5},
	Auth:     {Rate: 30.0 / 60, Burst: 10},
	Sync:     {Rate: 30, Burst: 120},
	Browse:   {Rate: 20, Burst: 120},
	Image:    {Rate: 60, Burst: 300},
	Playback: {Rate: 30, Burst: 60},
	Subtitle: {Rate: 30, Burst: 60},
	API:      {Rate: 20, Burst: 120},
	Admin:    {Rate: 10, Burst: 60},
	Stream:   {Rate: 30, Burst: 120},
}

// AnonDefaults are the unauthenticated per-IP limits (login/auth are
// always in this class, token or not).
var AnonDefaults = map[Category]Limit{
	Login:    {Rate: 5.0 / 60, Burst: 5},
	Auth:     {Rate: 30.0 / 60, Burst: 10},
	Sync:     {Rate: 10, Burst: 60},
	Browse:   {Rate: 10, Burst: 60},
	Image:    {Rate: 20, Burst: 120},
	Playback: {Rate: 5, Burst: 30},
	Subtitle: {Rate: 10, Burst: 30},
	API:      {Rate: 10, Burst: 60},
	Admin:    {Rate: 5, Burst: 30},
	Stream:   {Rate: 5, Burst: 30},
}

type bucket struct {
	tokens float64
	last   time.Time
}

// Limiter is a concurrency-safe token-bucket limiter.
type Limiter struct {
	mu      sync.Mutex
	limits  map[Category]Limit
	anon    map[Category]Limit
	buckets map[string]*bucket
	now     func() time.Time
}

// New creates a limiter with the default limits.
func New() *Limiter {
	return &Limiter{
		limits:  Defaults,
		anon:    AnonDefaults,
		buckets: map[string]*bucket{},
		now:     time.Now,
	}
}

// Allow consumes one token for (category, key) at the authenticated
// per-user limit. Unknown categories pass.
func (l *Limiter) Allow(cat Category, key string) bool {
	ok, _ := l.AllowRetry(cat, key, false)
	return ok
}

// AllowAnon consumes one token at the unauthenticated per-IP limit.
func (l *Limiter) AllowAnon(cat Category, key string) bool {
	ok, _ := l.AllowRetry(cat, key, true)
	return ok
}

// AllowRetry consumes one token; when denied it also returns how
// long until one token refills (for Retry-After). Authenticated and
// anonymous buckets are separate even for the same key string.
func (l *Limiter) AllowRetry(cat Category, key string, anon bool) (bool, time.Duration) {
	limits := l.limits
	if anon {
		limits = l.anon
	}
	lim, ok := limits[cat]
	if !ok {
		return true, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	kind := "u"
	if anon {
		kind = "a"
	}
	id := string(cat) + "\x00" + kind + "\x00" + key
	now := l.now()
	b, ok := l.buckets[id]
	if !ok {
		// Opportunistic prune: idle buckets that have refilled to
		// full carry no state worth keeping. Bounds map growth
		// under IP churn without a background goroutine.
		if len(l.buckets) > 10000 {
			for k, ob := range l.buckets {
				if now.Sub(ob.last) > 10*time.Minute {
					delete(l.buckets, k)
				}
			}
		}
		b = &bucket{tokens: float64(lim.Burst), last: now}
		l.buckets[id] = b
	}
	elapsed := now.Sub(b.last).Seconds()
	b.tokens += elapsed * lim.Rate
	if b.tokens > float64(lim.Burst) {
		b.tokens = float64(lim.Burst)
	}
	b.last = now
	if b.tokens < 1 {
		if lim.Rate <= 0 {
			return false, time.Minute
		}
		return false, time.Duration((1 - b.tokens) / lim.Rate * float64(time.Second))
	}
	b.tokens--
	return true, 0
}
