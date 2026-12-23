package scrape

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"hehe-emby/internal/library"
	"hehe-emby/internal/settings"
)

// --- STRM probe circuit breaker ---
//
// closed: probes flow; consecutive failures reaching the threshold
// open the breaker. open: probes are skipped until the cooldown
// passes. half-open: exactly one trial probe is admitted; success
// closes, failure re-opens for another cooldown. Threshold/cooldown
// are read from settings on every transition (instant apply).

type breakerState string

const (
	breakerClosed   breakerState = "closed"
	breakerOpen     breakerState = "open"
	breakerHalfOpen breakerState = "half-open"
)

type strmBreaker struct {
	mu         sync.Mutex
	state      breakerState
	consecFail int
	openUntil  time.Time
	trialTaken bool // half-open single-trial slot claimed
	now        func() time.Time
}

func newStrmBreaker(now func() time.Time) *strmBreaker {
	return &strmBreaker{state: breakerClosed, now: now}
}

// admit reports whether one STRM probe may run now. In half-open it
// admits a single trial; concurrent callers are turned away.
func (b *strmBreaker) admit() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case breakerClosed:
		return true
	case breakerOpen:
		if b.now().Before(b.openUntil) {
			return false
		}
		b.state = breakerHalfOpen
		b.trialTaken = true
		return true
	case breakerHalfOpen:
		if b.trialTaken {
			return false
		}
		b.trialTaken = true
		return true
	}
	return true
}

// record folds one probe outcome into the breaker. threshold and
// cooldown come from settings at call time.
func (b *strmBreaker) record(success bool, threshold int, cooldown time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if success {
		b.state = breakerClosed
		b.consecFail = 0
		b.trialTaken = false
		return
	}
	b.consecFail++
	if b.state == breakerHalfOpen || b.consecFail >= threshold {
		b.state = breakerOpen
		b.openUntil = b.now().Add(cooldown)
		b.trialTaken = false
	}
}

// BreakerStatus is the status-payload view of the STRM breaker.
type BreakerStatus struct {
	State               string `json:"state"`
	ConsecutiveFailures int    `json:"consecutive_failures"`
	Threshold           int    `json:"threshold"`
	CooldownUntil       *int64 `json:"cooldown_until"` // null when closed
	CooldownRemainingS  *int64 `json:"cooldown_remaining_s"`
}

func (s *Service) breakerStatus() BreakerStatus {
	b := s.breaker
	b.mu.Lock()
	defer b.mu.Unlock()
	st := b.state
	now := b.now()
	if st == breakerOpen && !now.Before(b.openUntil) {
		st = breakerHalfOpen // cooldown elapsed, awaiting trial
	}
	out := BreakerStatus{
		State:               string(st),
		ConsecutiveFailures: b.consecFail,
		Threshold:           settings.Int(s.holder, "strmProbeBreakerThreshold"),
	}
	if b.state == breakerOpen {
		until := b.openUntil.Unix()
		out.CooldownUntil = &until
		rem := int64(b.openUntil.Sub(now).Seconds())
		if rem < 0 {
			rem = 0
		}
		out.CooldownRemainingS = &rem
	}
	return out
}

// --- completion rate sliding window ---

// rateRing keeps completion timestamps for the last 10 minutes.
type rateRing struct {
	mu    sync.Mutex
	times []time.Time
	now   func() time.Time
}

func (r *rateRing) add() {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	r.times = append(r.times, now)
	r.prune(now)
}

func (r *rateRing) prune(now time.Time) {
	cut := now.Add(-10 * time.Minute)
	i := 0
	for i < len(r.times) && r.times[i].Before(cut) {
		i++
	}
	r.times = append([]time.Time{}, r.times[i:]...)
}

// perMinute returns completions in the last minute, or nil when the
// ring has never seen a completion (no data, not a fake 0).
func (r *rateRing) perMinute() *float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.times) == 0 {
		return nil
	}
	now := r.now()
	r.prune(now)
	cut := now.Add(-time.Minute)
	n := 0
	for _, t := range r.times {
		if !t.Before(cut) {
			n++
		}
	}
	v := float64(n)
	return &v
}

// --- admin status aggregation ---

// AdminStatus is the batch-3 scrape status payload. Queue fields
// keep the pre-batch-3 names at top level (QueueStatus embedded);
// missing/untracked data is null, never a fabricated 0.
type AdminStatus struct {
	QueueStatus
	Version string `json:"version"`
	Queues  struct {
		ScrapePending   int  `json:"scrape_pending"`
		ScrapeWaiting   int  `json:"scrape_waiting_backoff"`
		NeedsReview     int  `json:"needs_review"`
		Unmatched       int  `json:"unmatched"`
		EpisodeBackfill int  `json:"episode_backfill"`
		Matched         int  `json:"matched"`
		ProbePending    int  `json:"probe_pending"`
		StrmPending     int  `json:"strm_pending"`
		ProbeFailed     int  `json:"probe_failed"`
		MarkersItems    int  `json:"markers_items"`
		MarkersPending  *int `json:"markers_pending"` // not tracked as a queue
		ScrapeRunning   int  `json:"scrape_running"`
		ScrapeQueued    int  `json:"scrape_queued"`
		ProbeRunning    int  `json:"probe_running"`
	} `json:"queues"`
	Rates struct {
		ScrapePerMinute *float64 `json:"scrape_per_minute"`
		ProbePerMinute  *float64 `json:"probe_per_minute"`
	} `json:"rates"`
	Breaker BreakerStatus       `json:"strm_breaker"`
	Usage   []settings.UsageRow `json:"usage"`
	Paused  map[string]bool     `json:"paused"`
	Tools   struct {
		FFprobeAvailable bool `json:"ffprobe_available"`
		FFmpegAvailable  bool `json:"ffmpeg_available"`
	} `json:"tools"`
}

// AdminStatusFor builds the status payload for one library (0 = all).
func (s *Service) AdminStatusFor(libraryID int64, version string) (*AdminStatus, error) {
	queue, err := s.Status(libraryID)
	if err != nil {
		return nil, err
	}
	pc, err := s.lib.ProbeCountsFor(libraryID)
	if err != nil {
		return nil, err
	}
	out := &AdminStatus{QueueStatus: queue, Version: version}
	out.Queues.ScrapePending = queue.Pending
	out.Queues.ScrapeWaiting = queue.Waiting
	out.Queues.NeedsReview = queue.NeedsReview
	out.Queues.Unmatched = pc.Unmatched
	out.Queues.EpisodeBackfill = queue.EpisodeBackfill
	out.Queues.Matched = queue.Matched
	out.Queues.ProbePending = pc.LocalPending
	out.Queues.StrmPending = pc.StrmPending
	out.Queues.ProbeFailed = pc.ProbeFailed
	out.Queues.MarkersItems = pc.MarkersItems
	out.Queues.MarkersPending = nil
	out.Queues.ScrapeRunning = queue.Running
	out.Queues.ScrapeQueued = queue.Queued
	s.statsMu.Lock()
	out.Queues.ProbeRunning = s.probeRunning
	s.statsMu.Unlock()
	out.Rates.ScrapePerMinute = s.scrapeRate.perMinute()
	out.Rates.ProbePerMinute = s.probeRate.perMinute()
	out.Breaker = s.breakerStatus()
	out.Usage = settings.UsageRecent(s.holder, 7)
	out.Paused = settings.PauseState(s.holder)
	out.Tools.FFprobeAvailable = FFprobeAvailable()
	out.Tools.FFmpegAvailable = FFmpegAvailable()
	return out, nil
}

// --- mediainfo export + chapters markers (probe success side effects) ---

// exportMediainfo writes the sanitized mediainfo JSON to the
// configured export location. Only embedded streams: the stored
// payload is already sanitized by SetFileMediainfo.
func (s *Service) exportMediainfo(f library.ItemFile, raw string) {
	mode := settings.Str(s.holder, "mediaInfoExport")
	if mode == "none" || mode == "" {
		return
	}
	if !settings.Bool(s.holder, "syncMediaInfo") && !settings.Bool(s.holder, "syncMediaInfoExport") {
		return
	}
	clean, _ := library.SanitizeMediainfoJSON(raw)
	var dest string
	switch mode {
	case "media":
		// Never write into a readonly library's media directory.
		if detail, err := s.lib.GetItem(f.ItemID, 0); err == nil {
			if lib, err := s.lib.GetLibrary(detail.LibraryID); err == nil && lib.Mode != "normal" {
				return
			}
		}
		base := strings.TrimSuffix(f.Path, filepath.Ext(f.Path))
		dest = base + "-mediainfo.json"
	case "config":
		dir := filepath.Join(s.metadataDir, "mediainfo")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return
		}
		dest = filepath.Join(dir, strconv.FormatInt(f.ID, 10)+".json")
	default:
		return
	}
	if !settings.Bool(s.holder, "syncMediaInfoOverwrite") {
		if _, err := os.Stat(dest); err == nil {
			return
		}
	}
	if err := os.WriteFile(dest, []byte(clean), 0o644); err != nil {
		s.log.Warn("mediainfo export failed", "dest", dest, "err", err)
	}
}

// markersFromChapters derives intro/credits markers from chapter
// titles in the probed mediainfo when the setting is on.
func (s *Service) markersFromChapters(f library.ItemFile, raw string) {
	if !settings.Bool(s.holder, "markersFromChapters") {
		return
	}
	if !settings.Bool(s.holder, "markersEnabled") {
		return
	}
	chapters := library.Chapters(library.ItemFile{MediainfoJSON: raw})
	for _, ch := range chapters {
		title := strings.ToLower(strings.TrimSpace(ch.Name))
		var typ string
		switch {
		case strings.Contains(title, "intro") || strings.Contains(title, "opening") ||
			strings.Contains(title, "片头") || title == "op":
			typ = "intro"
		case strings.Contains(title, "credits") || strings.Contains(title, "ending") ||
			strings.Contains(title, "片尾") || title == "ed":
			typ = "credits"
		default:
			continue
		}
		if ch.EndTicks > ch.StartTicks {
			s.lib.SetMarker(f.ItemID, library.Marker{Type: typ, StartTicks: ch.StartTicks, EndTicks: ch.EndTicks})
		}
	}
}
