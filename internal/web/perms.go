package web

import (
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"hehe-emby/internal/auth"
	"hehe-emby/internal/library"
)

// --- Batch 3: per-user library permissions enforcement helpers ---

// visibleFor returns (visibleIDs, restricted) for a user.
func visibleFor(u *auth.User) ([]int64, bool) {
	if u == nil {
		return nil, true
	}
	return u.RestrictedLibraries()
}

// restrictQuery stamps library visibility onto a ListQuery.
func restrictQuery(lq *library.ListQuery, u *auth.User) {
	lq.VisibleLibraryIDs, lq.RestrictLibraries = visibleFor(u)
}

// canSeeLibrary / canSeeItem: non-visible items answer 404 everywhere
// (no existence leak).
func canSeeLibrary(u *auth.User, libraryID int64) bool {
	return u != nil && u.CanAccessLibrary(libraryID)
}

func (s *server) canSeeItem(u *auth.User, itemID int64) bool {
	if u == nil {
		return false
	}
	if _, restricted := visibleFor(u); !restricted {
		return true
	}
	libID, err := s.deps.Library.ItemLibraryID(itemID)
	return err == nil && u.CanAccessLibrary(libID)
}

// requireVisibleItem writes 404 and returns false when the item is in a
// library the user cannot see (or does not exist).
func (s *server) requireVisibleItem(w http.ResponseWriter, u *auth.User, itemID int64) bool {
	if s.canSeeItem(u, itemID) {
		return true
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "item not found"})
	return false
}

// dynamicQueryFor resolves a ParentId=lib-N that points at a dynamic
// library into a rules query (contents restricted to visible libs).
// Returns nil when libID is not a dynamic library.
func (s *server) dynamicQueryFor(libID, userID int64, u *auth.User) *library.ListQuery {
	lib, err := s.deps.Library.GetLibrary(libID)
	if err != nil {
		return nil
	}
	rules, ok := library.ParseDynamicRules(lib.DynamicRules)
	if !ok {
		return nil
	}
	lq := rules.ToQuery(userID, 100, 0)
	restrictQuery(&lq, u)
	return &lq
}

// stripSummaryPaths reduces summary item paths to base names.
func stripSummaryPaths(items []library.ItemSummary, u *auth.User, hidePath ...bool) {
	if u != nil && u.IsAdmin {
		return
	}
	for i := range items {
		if items[i].Path != "" {
			if len(hidePath) > 0 && hidePath[0] {
				items[i].Path = "" // batch6 global gate: fully hidden
			} else {
				items[i].Path = filepath.Base(items[i].Path)
			}
		}
	}
}

// hideDetailPaths strips real file paths from a web item detail for
// non-admin users. The strm target is governed by the library's
// hideStrmUrl option: hidden from non-admins only when it is on;
// admins always see it. Local paths are always reduced to base names
// for non-admins.
func hideDetailPaths(d *library.ItemDetail, u *auth.User, hideStrmURL bool, hidePath ...bool) {
	if u != nil && u.IsAdmin {
		return
	}
	full := len(hidePath) > 0 && hidePath[0]
	if d.Path != "" {
		if full {
			d.Path = ""
		} else {
			d.Path = filepath.Base(d.Path)
		}
	}
	for i := range d.Files {
		if full {
			d.Files[i].Path = ""
		} else {
			d.Files[i].Path = filepath.Base(d.Files[i].Path)
		}
		if hideStrmURL {
			d.Files[i].StrmTarget = ""
		}
	}
	for i := range d.Children {
		if d.Children[i].Path != "" {
			if full {
				d.Children[i].Path = ""
			} else {
				d.Children[i].Path = filepath.Base(d.Children[i].Path)
			}
		}
	}
}

// --- per-user upload rate limiting (stream responses) ---

// uploadLimiter is a shared token bucket per user so concurrent
// streams share the account's upload cap (Nova 0.17.83/89 shape:
// per-account Mbps, 0 = unlimited, admins exempt).
type uploadLimiter struct {
	mu     sync.Mutex
	bucket map[int64]*tokenBucket
}

type tokenBucket struct {
	tokens float64
	last   time.Time
}

var userUploadLimiter = &uploadLimiter{bucket: map[int64]*tokenBucket{}}

// wait blocks until n bytes may be sent at rateBps, reserving tokens
// (may go negative = debt, repaid by later waits). burstBytes caps
// the bucket (<=0 means one second of rate).
func (l *uploadLimiter) wait(userID int64, rateBps, burstBytes float64, n int) {
	if rateBps <= 0 || n <= 0 {
		return
	}
	if burstBytes <= 0 {
		burstBytes = rateBps
	}
	l.mu.Lock()
	b := l.bucket[userID]
	if b == nil {
		b = &tokenBucket{tokens: burstBytes, last: time.Now()}
		l.bucket[userID] = b
	}
	now := time.Now()
	b.tokens += now.Sub(b.last).Seconds() * rateBps
	if b.tokens > burstBytes {
		b.tokens = burstBytes
	}
	b.last = now
	b.tokens -= float64(n)
	debt := -b.tokens
	l.mu.Unlock()
	if debt > 0 {
		time.Sleep(time.Duration(debt / rateBps * float64(time.Second)))
	}
}

// throttledWriter rate-limits response body writes. It deliberately
// does not expose io.ReaderFrom, so ServeContent falls back to Write.
type throttledWriter struct {
	http.ResponseWriter
	userID     int64
	rateBps    float64
	burstBytes float64
	concurrent int // batch7: global concurrent-stream strategy
}

var activeStreams = struct {
	sync.Mutex
	seen map[*throttledWriter]time.Time
}{seen: map[*throttledWriter]time.Time{}}

// effectiveRate divides the cap when active streams exceed the
// configured concurrency (batch 7 strategy: share, don't reject).
func (t *throttledWriter) effectiveRate() float64 {
	if t.concurrent <= 0 {
		return t.rateBps
	}
	now := time.Now()
	activeStreams.Lock()
	activeStreams.seen[t] = now
	n := 0
	for w, at := range activeStreams.seen {
		if now.Sub(at) > 10*time.Second {
			delete(activeStreams.seen, w)
		} else {
			n++
		}
	}
	activeStreams.Unlock()
	if n > t.concurrent {
		return t.rateBps * float64(t.concurrent) / float64(n)
	}
	return t.rateBps
}

func (t *throttledWriter) Write(p []byte) (int, error) {
	// Chunk large writes so throttling is smooth and seeks stay snappy.
	total := 0
	for len(p) > 0 {
		chunk := p
		if len(chunk) > 64*1024 {
			chunk = chunk[:64*1024]
		}
		userUploadLimiter.wait(t.userID, t.effectiveRate(), t.burstBytes, len(chunk))
		n, err := t.ResponseWriter.Write(chunk)
		total += n
		if err != nil || n < len(chunk) {
			return total, err
		}
		p = p[n:]
	}
	return total, nil
}

// maybeThrottle wraps w when the user's effective upload cap is
// positive (admins exempt). Three-state per-user limit: -1 follows
// the global cap, 0 unlimited, >0 Mbps.
func (s *server) maybeThrottle(w http.ResponseWriter, u *auth.User) http.ResponseWriter {
	if u == nil {
		return w
	}
	st := s.deps.Store.Get()
	get := func(k string) string { v, _ := st.GetSetting(k); return v }
	if u.APIKeyScope != "" {
		// batch7: API-key traffic counts toward the global cap only
		// when configured.
		if get(settingUploadAPIKey) != "1" {
			return w
		}
		mbps := s.deps.Auth.GlobalUploadLimitMbps()
		if mbps <= 0 {
			return w
		}
		return &throttledWriter{ResponseWriter: w, userID: 0,
			rateBps:    float64(mbps) * 1e6 / 8,
			burstBytes: float64(atoiOr(get(settingUploadBurst), 0)) * 1e6,
			concurrent: atoiOr(get(settingUploadConcurrent), 0)}
	}
	if u.IsAdmin {
		return w
	}
	mbps := s.deps.Auth.EffectiveUploadMbps(u)
	if mbps <= 0 {
		return w
	}
	burst := float64(u.UploadBurstMB) * 1e6
	if burst <= 0 {
		burst = float64(atoiOr(get(settingUploadBurst), 0)) * 1e6
	}
	return &throttledWriter{ResponseWriter: w, userID: u.ID,
		rateBps: float64(mbps) * 1e6 / 8, burstBytes: burst,
		concurrent: atoiOr(get(settingUploadConcurrent), 0)}
}

// applyDTOOptions honors EnableImageTypes / EnableImages /
// EnableUserData / Fields=NovaMediaSummary and stamps per-user
// CanDelete/CanDownload/PlayAccess on item DTOs.
func applyDTOOptions(items []map[string]any, r *http.Request, u *auth.User) {
	q := r.URL.Query()
	enableImages := !strings.EqualFold(getParam(q, "EnableImages"), "false")
	enableUserData := !strings.EqualFold(getParam(q, "EnableUserData"), "false")
	var imageTypes map[string]bool
	if v := getParam(q, "EnableImageTypes"); v != "" {
		imageTypes = map[string]bool{}
		for _, t := range strings.Split(v, ",") {
			imageTypes[strings.TrimSpace(t)] = true
		}
	}
	fields := getParam(q, "Fields")
	wantSummary := strings.Contains(fields, "NovaMediaSummary")
	for _, dto := range items {
		dto["CanDelete"] = u.CanDelete()
		dto["CanDownload"] = u.CanDownload()
		if u.CanPlayback() {
			dto["PlayAccess"] = "Full"
		} else {
			dto["PlayAccess"] = "None"
		}
		if !enableUserData {
			delete(dto, "UserData")
		}
		if !enableImages {
			dto["ImageTags"] = map[string]string{}
			dto["BackdropImageTags"] = []string{}
		} else if imageTypes != nil {
			if tags, ok := dto["ImageTags"].(map[string]string); ok {
				for typ := range tags {
					if !imageTypes[typ] {
						delete(tags, typ)
					}
				}
			}
			if !imageTypes["Backdrop"] {
				dto["BackdropImageTags"] = []string{}
			}
		}
		if wantSummary {
			// Fields point-named increment (Nova private summary):
			// only returned when explicitly requested.
			dto["NovaMediaSummary"] = map[string]any{
				"CommunityRating": dto["CommunityRating"],
				"ProductionYear":  dto["ProductionYear"],
				"RunTimeTicks":    dto["RunTimeTicks"],
				"Container":       dto["Container"],
			}
		}
	}
}
