// Package ratelimit provides per-category token buckets keyed by caller
// (IP or user). M0 enforces the login and api categories; browse/image/
// playback categories exist with defaults for later milestones.
package ratelimit

import (
	"sync"
	"time"
)

// Category identifies a request class.
type Category string

const (
	Login    Category = "login"
	Auth     Category = "auth"
	API      Category = "api"
	Browse   Category = "browse"
	Image    Category = "image"
	Playback Category = "playback"
	Admin    Category = "admin"
)

// Limit is a token-bucket configuration.
type Limit struct {
	Rate  float64 // tokens per second
	Burst int
}

// Defaults per category.
var Defaults = map[Category]Limit{
	Login:    {Rate: 5.0 / 60, Burst: 5},
	Auth:     {Rate: 30.0 / 60, Burst: 10},
	API:      {Rate: 600.0 / 60, Burst: 60},
	Browse:   {Rate: 600.0 / 60, Burst: 60},
	Image:    {Rate: 1200.0 / 60, Burst: 120},
	Playback: {Rate: 300.0 / 60, Burst: 30},
	Admin:    {Rate: 300.0 / 60, Burst: 30},
}

type bucket struct {
	tokens float64
	last   time.Time
}

// Limiter is a concurrency-safe token-bucket limiter.
type Limiter struct {
	mu      sync.Mutex
	limits  map[Category]Limit
	buckets map[string]*bucket
	now     func() time.Time
}

// New creates a limiter with the default limits.
func New() *Limiter {
	return &Limiter{
		limits:  Defaults,
		buckets: map[string]*bucket{},
		now:     time.Now,
	}
}

// Allow consumes one token for (category, key). Unknown categories pass.
func (l *Limiter) Allow(cat Category, key string) bool {
	lim, ok := l.limits[cat]
	if !ok {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	id := string(cat) + "\x00" + key
	b, ok := l.buckets[id]
	now := l.now()
	if !ok {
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
		return false
	}
	b.tokens--
	return true
}
