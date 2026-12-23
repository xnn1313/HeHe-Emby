package ratelimit

// Batch 7: spec-facing 7 categories (api/browse/image/login/other/
// playback/stream) with per-category enable/limit/burst/mode, stats,
// recent-limited list and unlock. Internal fine categories map onto
// the 7; configured limits replace the built-in defaults for the
// mapped group (authenticated bucket; anon keeps stricter defaults
// unless the configured limit is lower).

import (
	"sort"
	"strings"
	"sync"
	"time"
)

// SpecCategories in display order.
var SpecCategories = []string{"api", "browse", "image", "login", "other", "playback", "stream"}

// SpecOf maps an internal category to its spec category.
func SpecOf(cat Category) string {
	switch cat {
	case Login, Auth:
		return "login"
	case Browse, Sync:
		return "browse"
	case Image:
		return "image"
	case Playback:
		return "playback"
	case Stream:
		return "stream"
	case API:
		return "api"
	default: // admin, subtitle
		return "other"
	}
}

// CatConfig is one spec category's settings. RatePerMin 0 = default.
type CatConfig struct {
	Enabled    bool   `json:"enabled"`
	RatePerMin int    `json:"rate_per_min"`
	Burst      int    `json:"burst"`
	Mode       string `json:"mode"` // reject | record
}

// Config is the whole batch-7 rate configuration.
type Config struct {
	Categories   map[string]CatConfig `json:"categories"`
	Whitelist    []string             `json:"whitelist"`     // IPs/CIDRs exempt
	ExemptAdmin  bool                 `json:"exempt_admin"`  // default true
	ExemptAPIKey bool                 `json:"exempt_apikey"` // default false
}

// DefaultConfig: all enabled, default rates, reject mode.
func DefaultConfig() Config {
	c := Config{Categories: map[string]CatConfig{}, Whitelist: []string{}, ExemptAdmin: true}
	for _, k := range SpecCategories {
		c.Categories[k] = CatConfig{Enabled: true, Mode: "reject"}
	}
	return c
}

// Normalize fills defaults and validates modes.
func (c *Config) Normalize() {
	if c.Categories == nil {
		c.Categories = map[string]CatConfig{}
	}
	for _, k := range SpecCategories {
		cc, ok := c.Categories[k]
		if !ok {
			cc = CatConfig{Enabled: true, Mode: "reject"}
		}
		if cc.Mode != "record" {
			cc.Mode = "reject"
		}
		if cc.RatePerMin < 0 {
			cc.RatePerMin = 0
		}
		if cc.Burst < 0 {
			cc.Burst = 0
		}
		c.Categories[k] = cc
	}
	if c.Whitelist == nil {
		c.Whitelist = []string{}
	}
}

// CatStats counts outcomes per spec category.
type CatStats struct {
	Allowed  int64 `json:"allowed"`
	Rejected int64 `json:"rejected"`
	Recorded int64 `json:"recorded"`
}

// LimitedEvent is one recent over-limit hit.
type LimitedEvent struct {
	At       int64  `json:"at"`
	Category string `json:"category"`
	Key      string `json:"key"`
	IP       string `json:"ip"`
	Path     string `json:"path"`
	Mode     string `json:"mode"`
}

type batch7State struct {
	mu     sync.Mutex
	cfg    Config
	stats  map[string]*CatStats
	recent []LimitedEvent
	ipHits map[string]int64
}

var b7 = &batch7State{cfg: DefaultConfig(), stats: map[string]*CatStats{}, ipHits: map[string]int64{}}

func (s *batch7State) stat(cat string) *CatStats {
	st, ok := s.stats[cat]
	if !ok {
		st = &CatStats{}
		s.stats[cat] = st
	}
	return st
}

// SetConfig installs the configuration (called on load + save).
func SetConfig(c Config) {
	c.Normalize()
	b7.mu.Lock()
	b7.cfg = c
	b7.mu.Unlock()
}

// GetConfig returns the current configuration.
func GetConfig() Config {
	b7.mu.Lock()
	defer b7.mu.Unlock()
	return b7.cfg
}

// Decision is the batch-7 overlay result for one request.
type Decision struct {
	SpecCat string
	Enabled bool
	Mode    string
	Limit   *Limit // nil = built-in default
}

// Decide resolves config for an internal category.
func Decide(cat Category) Decision {
	spec := SpecOf(cat)
	b7.mu.Lock()
	cc := b7.cfg.Categories[spec]
	b7.mu.Unlock()
	d := Decision{SpecCat: spec, Enabled: cc.Enabled, Mode: cc.Mode}
	if cc.RatePerMin > 0 {
		burst := cc.Burst
		if burst <= 0 {
			burst = cc.RatePerMin
		}
		d.Limit = &Limit{Rate: float64(cc.RatePerMin) / 60, Burst: burst}
	}
	return d
}

// AllowWithLimit is AllowRetry with an optional limit override.
func (l *Limiter) AllowWithLimit(cat Category, key string, anon bool, override *Limit) (bool, time.Duration) {
	if override == nil {
		return l.AllowRetry(cat, key, anon)
	}
	// Temporarily swap the limit for this category. The swap is
	// guarded by the limiter mutex inside allowLocked.
	return l.allowOverride(cat, key, anon, *override)
}

func (l *Limiter) allowOverride(cat Category, key string, anon bool, lim Limit) (bool, time.Duration) {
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

// RecordAllowed / RecordLimited update stats + recent list.
func RecordAllowed(specCat string) {
	b7.mu.Lock()
	b7.stat(specCat).Allowed++
	b7.mu.Unlock()
}

func RecordLimited(specCat, key, ip, path, mode string) {
	b7.mu.Lock()
	defer b7.mu.Unlock()
	st := b7.stat(specCat)
	if mode == "record" {
		st.Recorded++
	} else {
		st.Rejected++
	}
	if ip != "" {
		b7.ipHits[ip]++
	}
	b7.recent = append([]LimitedEvent{{
		At: time.Now().Unix(), Category: specCat, Key: key, IP: ip, Path: path, Mode: mode,
	}}, b7.recent...)
	if len(b7.recent) > 100 {
		b7.recent = b7.recent[:100]
	}
}

// StatsSnapshot returns per-category stats, recent events, IP hits.
func StatsSnapshot() (map[string]CatStats, []LimitedEvent, map[string]int64) {
	b7.mu.Lock()
	defer b7.mu.Unlock()
	stats := map[string]CatStats{}
	for _, k := range SpecCategories {
		if st, ok := b7.stats[k]; ok {
			stats[k] = *st
		} else {
			stats[k] = CatStats{}
		}
	}
	recent := append([]LimitedEvent{}, b7.recent...)
	ips := map[string]int64{}
	for k, v := range b7.ipHits {
		ips[k] = v
	}
	return stats, recent, ips
}

// Unlock clears buckets whose key contains substr (user id / IP /
// apikey id) and returns how many were cleared.
func (l *Limiter) Unlock(substr string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for id := range l.buckets {
		if substr == "" || strings.Contains(id, substr) {
			delete(l.buckets, id)
			n++
		}
	}
	return n
}

// BucketKeys lists current bucket keys (for the status page).
func (l *Limiter) BucketKeys(limit int) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, 0, len(l.buckets))
	for id := range l.buckets {
		out = append(out, strings.ReplaceAll(id, "\x00", "|"))
	}
	sort.Strings(out)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}
