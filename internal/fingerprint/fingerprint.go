// Package fingerprint detects intro/credits segments by comparing audio
// fingerprints across episodes of a season (common prefix = intro,
// common suffix = credits). Uses ffmpeg to decode audio; no external deps.
package fingerprint

import (
	"encoding/binary"
	"fmt"
	"log/slog"
	"math"
	"os/exec"
	"strconv"
	"strings"

	"hehe-emby/internal/library"
	"hehe-emby/internal/settings"
	"hehe-emby/internal/store"
)

const (
	sampleRate   = 8000
	windowSecs   = 0.5
	windowSize   = sampleRate / 2 // samples per window
	minCommonWin = 10             // at least 5s of common audio
)

type Service struct {
	holder *store.Holder
	lib    *library.Service
	log    *slog.Logger
}

func NewService(h *store.Holder, lib *library.Service, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{holder: h, lib: lib, log: log}
}

func Available() bool {
	_, err := exec.LookPath("ffmpeg")
	return err == nil
}

// duration returns media duration in seconds via ffprobe.
func duration(path string) (float64, error) {
	out, err := exec.Command("ffprobe", "-v", "quiet", "-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1", path).Output()
	if err != nil {
		return 0, err
	}
	return strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
}

// fingerprint decodes [start, start+dur) audio and returns one hash per window.
func fingerprint(path string, start, dur float64) ([]uint32, error) {
	args := []string{"-v", "error", "-ss", strconv.FormatFloat(start, 'f', 2, 64),
		"-t", strconv.FormatFloat(dur, 'f', 2, 64), "-i", path,
		"-vn", "-ac", "1", "-ar", strconv.Itoa(sampleRate), "-f", "s16le", "-"}
	cmd := exec.Command("ffmpeg", args...)
	pcm, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("ffmpeg: %w", err)
	}
	n := len(pcm) / 2
	hashes := make([]uint32, 0, n/windowSize)
	bands := []float64{200, 400, 800, 1600, 2400, 3200}
	for w := 0; w+windowSize <= n; w += windowSize {
		var h uint32
		for bi, freq := range bands {
			mag := goertzel(pcm, w, windowSize, freq)
			q := uint32(math.Log1p(mag) * 4)
			if q > 15 {
				q = 15
			}
			h |= q << (bi * 4)
		}
		hashes = append(hashes, h)
	}
	return hashes, nil
}

func goertzel(pcm []byte, off, n int, freq float64) float64 {
	k := 2 * math.Pi * freq / sampleRate
	coeff := 2 * math.Cos(k)
	var s0, s1, s2 float64
	for i := 0; i < n; i++ {
		idx := (off + i) * 2
		v := float64(int16(binary.LittleEndian.Uint16(pcm[idx:])))
		s0 = v + coeff*s1 - s2
		s2, s1 = s1, s0
	}
	return math.Sqrt(s1*s1 + s2*s2 - coeff*s1*s2)
}

// longestCommon finds the longest common run between a and b.
// Returns (startInA, startInB, length) in windows.
func longestCommon(a, b []uint32) (int, int, int) {
	pos := map[uint32][]int{}
	for i, h := range b {
		pos[h] = append(pos[h], i)
	}
	bestA, bestB, bestLen := 0, 0, 0
	for i := 0; i < len(a); i++ {
		for _, j := range pos[a[i]] {
			l := 0
			for i+l < len(a) && j+l < len(b) && a[i+l] == b[j+l] {
				l++
			}
			if l > bestLen {
				bestA, bestB, bestLen = i, j, l
			}
		}
	}
	return bestA, bestB, bestLen
}

// DetectSeason analyzes episodes of a season and writes intro/credits markers.
// Returns the number of episodes that got markers.
func (s *Service) DetectSeason(seasonID int64) (int, error) {
	return s.detectSeason(seasonID, false)
}

// DetectSeasonManual is the explicit admin action: it bypasses the
// markerDetection queue gate (that gate controls automatic queueing)
// but still respects markersEnabled.
func (s *Service) DetectSeasonManual(seasonID int64) (int, error) {
	return s.detectSeason(seasonID, true)
}

func (s *Service) detectSeason(seasonID int64, manual bool) (int, error) {
	if !Available() {
		return 0, fmt.Errorf("ffmpeg not available")
	}
	season, err := s.lib.GetItem(seasonID, 0)
	if err != nil {
		return 0, err
	}
	// Batch-3 global gates: markersEnabled off stops all detection;
	// pauseMarkers stops automatic claiming (manual admin action
	// still runs, like the batch-2 markerDetection gate).
	if !settings.Bool(s.holder, "markersEnabled") {
		return 0, fmt.Errorf("markers disabled globally (markersEnabled)")
	}
	if !manual && settings.Paused(s.holder, "pauseMarkers") {
		return 0, fmt.Errorf("marker detection paused (pauseMarkers)")
	}
	// Batch-2 marker gates: detection only enters the queue when the
	// library enables markers and fingerprint detection.
	if lib, err := s.lib.GetLibrary(season.LibraryID); err == nil {
		if !lib.Options.MarkersEnabled || (!manual && !lib.Options.MarkerDetection) {
			return 0, fmt.Errorf("marker detection disabled for this library (options.markersEnabled/markerDetection)")
		}
	}
	detectCredits := settings.Bool(s.holder, "markerDetectCredits")
	detectStrm := settings.Bool(s.holder, "markerDetectStrm")
	introMin := float64(settings.Int(s.holder, "markerIntroMinSec"))
	introMax := float64(settings.Int(s.holder, "markerIntroMaxSec"))
	introScanPct := float64(settings.Int(s.holder, "markerIntroScanPercent")) / 100
	introScanMax := float64(settings.Int(s.holder, "markerIntroScanMaxSec"))
	creditsScanPct := float64(settings.Int(s.holder, "markerCreditsScanPercent")) / 100
	creditsScanMax := float64(settings.Int(s.holder, "markerCreditsScanMaxSec"))
	type epInfo struct {
		id        int64
		path      string
		dur       float64
		intro     []uint32
		credit    []uint32
		credStart float64
	}
	eps := []epInfo{}
	for _, ch := range season.Children {
		if ch.Type != "episode" {
			continue
		}
		detail, err := s.lib.GetItem(ch.ID, 0)
		if err != nil || len(detail.Files) == 0 {
			continue
		}
		path := detail.Files[0].Path
		if detail.Files[0].IsStrm {
			if !detectStrm || detail.Files[0].StrmTarget == "" {
				continue
			}
			path = detail.Files[0].StrmTarget
		}
		dur, err := duration(path)
		if err != nil || dur < 60 {
			continue
		}
		release := settings.FFmpegAcquire(s.holder)
		introWindow := math.Min(introScanMax, math.Min(dur*introScanPct, dur))
		introFP, err := fingerprint(path, 0, introWindow)
		if err != nil {
			release()
			s.log.Warn("fingerprint intro failed", "path", path, "err", err)
			continue
		}
		var credFP []uint32
		credWindow := math.Min(creditsScanMax, dur*creditsScanPct)
		credStart := math.Max(0, dur-credWindow)
		if detectCredits {
			credFP, err = fingerprint(path, credStart, dur-credStart)
			if err != nil {
				release()
				s.log.Warn("fingerprint credits failed", "path", path, "err", err)
				continue
			}
		}
		release()
		eps = append(eps, epInfo{id: ch.ID, path: path, dur: dur, intro: introFP, credit: credFP, credStart: credStart})
	}
	if len(eps) < 2 {
		return 0, fmt.Errorf("need at least 2 episodes with audio")
	}
	// Compare every episode against the first; intersect common segments.
	ref := eps[0]
	marked := 0
	for _, ep := range eps[1:] {
		changed := false
		// Intro: common run in the prefix fingerprints.
		if a, _, l := longestCommon(ref.intro, ep.intro); l >= minCommonWin {
			start := float64(a) * windowSecs
			end := float64(a+l) * windowSecs
			if end-start >= introMin && end-start <= introMax {
				s.lib.SetMarker(ep.id, library.Marker{Type: "intro", StartTicks: int64(start * 1e7), EndTicks: int64(end * 1e7)})
				changed = true
			}
		}
		if a, _, l := longestCommon(ref.credit, ep.credit); l >= minCommonWin {
			start := ep.credStart + float64(a)*windowSecs
			s.lib.SetMarker(ep.id, library.Marker{Type: "credits", StartTicks: int64(start * 1e7), EndTicks: int64(ep.dur * 1e7)})
			changed = true
		}
		if changed {
			marked++
		}
	}
	// Reference episode gets markers from the first comparison partner.
	if a, b, l := longestCommon(eps[1].intro, ref.intro); l >= minCommonWin {
		_ = a
		start := float64(b) * windowSecs
		end := float64(b+l) * windowSecs
		if end-start >= introMin && end-start <= introMax {
			s.lib.SetMarker(ref.id, library.Marker{Type: "intro", StartTicks: int64(start * 1e7), EndTicks: int64(end * 1e7)})
			marked++
		}
	}
	if a, b, l := longestCommon(eps[1].credit, ref.credit); l >= minCommonWin {
		_ = a
		start := ref.credStart + float64(b)*windowSecs
		s.lib.SetMarker(ref.id, library.Marker{Type: "credits", StartTicks: int64(start * 1e7), EndTicks: int64(ref.dur * 1e7)})
	}
	return marked, nil
}
