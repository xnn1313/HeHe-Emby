package web

// Batch 5 console + notification endpoints: event catalog, notify
// switches, multi-webhook CRUD, telegram test, memory metrics,
// update check, now playing.

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"hehe-emby/internal/activity"
	"hehe-emby/internal/library"
	"hehe-emby/internal/notify"
)

// eventTypes returns the registry plus per-channel switch states; the
// notify page renders its matrix from this.
func (s *server) eventTypes(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"event_types": activity.Registry(),
		"switches": map[string]any{
			notify.ChannelWebhook:  s.deps.Notify.Switches(notify.ChannelWebhook),
			notify.ChannelTelegram: s.deps.Notify.Switches(notify.ChannelTelegram),
		},
	})
}

// setNotifySwitches applies {channel, event, enabled} or a batch
// {switches:[...]}.
func (s *server) setNotifySwitches(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Channel  string `json:"channel"`
		Event    string `json:"event"`
		Enabled  *bool  `json:"enabled"`
		Switches []struct {
			Channel string `json:"channel"`
			Event   string `json:"event"`
			Enabled bool   `json:"enabled"`
		} `json:"switches"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	type sw struct {
		ch, ev string
		on     bool
	}
	var list []sw
	if req.Channel != "" && req.Event != "" && req.Enabled != nil {
		list = append(list, sw{req.Channel, req.Event, *req.Enabled})
	}
	for _, x := range req.Switches {
		list = append(list, sw{x.Channel, x.Event, x.Enabled})
	}
	if len(list) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "no switches"})
		return
	}
	for _, x := range list {
		if err := s.deps.Notify.SetSwitch(x.ch, x.ev, x.on); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "saved"})
}

// --- webhooks CRUD ---

func (s *server) listWebhooks(w http.ResponseWriter, r *http.Request) {
	hooks, err := s.deps.Notify.ListWebhooks()
	if err != nil {
		writeErr(w, err)
		return
	}
	if hooks == nil {
		hooks = []notify.WebhookRecord{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"webhooks": hooks})
}

func (s *server) createWebhook(w http.ResponseWriter, r *http.Request) {
	var rec notify.WebhookRecord
	if err := json.NewDecoder(r.Body).Decode(&rec); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	created, err := s.deps.Notify.CreateWebhook(rec)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"webhook": created})
}

func (s *server) updateWebhook(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	var rec notify.WebhookRecord
	if err := json.NewDecoder(r.Body).Decode(&rec); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	rec.ID = id
	if err := s.deps.Notify.UpdateWebhook(rec); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "updated"})
}

func (s *server) deleteWebhook(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	if err := s.deps.Notify.DeleteWebhook(id); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// testWebhook sends one test payload synchronously (admin click only)
// and reports the real outcome; statistics are recorded by notify.
func (s *server) testWebhook(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	hooks, err := s.deps.Notify.ListWebhooks()
	if err != nil {
		writeErr(w, err)
		return
	}
	for _, h := range hooks {
		if h.ID == id {
			if err := s.deps.Notify.SendWebhookSync(h, "system.test", "HeHeEmby 测试通知", "webhook 测试发送"); err != nil {
				writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, map[string]string{"status": "sent"})
			return
		}
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "webhook not found"})
}

// testTelegram sends one test message synchronously. Manual admin
// click only — nothing auto-enables or auto-sends telegram.
func (s *server) testTelegram(w http.ResponseWriter, r *http.Request) {
	if err := s.deps.Notify.SendTelegramSync("HeHeEmby 测试通知：Telegram 通道正常"); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "sent"})
}

// --- metrics ---

// metrics returns memory samples for the console curve (per-minute
// RSS/heap, 7 days retained by the sampler in main).
func (s *server) metrics(w http.ResponseWriter, r *http.Request) {
	hours, _ := strconv.Atoi(r.URL.Query().Get("hours"))
	if hours <= 0 || hours > 24*7 {
		hours = 24
	}
	since := time.Now().Add(-time.Duration(hours) * time.Hour).Unix()
	rows, err := s.deps.Store.Get().DB.Query(
		`SELECT ts, rss_mb, heap_mb, goroutines FROM metrics_samples WHERE ts >= ? ORDER BY ts`, since)
	if err != nil {
		writeErr(w, err)
		return
	}
	defer rows.Close()
	type sample struct {
		TS         int64   `json:"ts"`
		RSSMB      float64 `json:"rss_mb"`
		HeapMB     float64 `json:"heap_mb"`
		Goroutines int64   `json:"goroutines"`
	}
	out := []sample{}
	for rows.Next() {
		var sm sample
		if err := rows.Scan(&sm.TS, &sm.RSSMB, &sm.HeapMB, &sm.Goroutines); err == nil {
			out = append(out, sm)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"samples": out, "hours": hours})
}

// latestMetrics is the newest sample (diagnostics), nil when none.
func (s *server) latestMetrics() map[string]any {
	if s.deps.Store == nil {
		return nil
	}
	var ts, goroutines int64
	var rss, heap float64
	err := s.deps.Store.Get().DB.QueryRow(
		`SELECT ts, rss_mb, heap_mb, goroutines FROM metrics_samples ORDER BY ts DESC LIMIT 1`).
		Scan(&ts, &rss, &heap, &goroutines)
	if err != nil {
		return nil
	}
	return map[string]any{"ts": ts, "rss_mb": rss, "heap_mb": heap, "goroutines": goroutines}
}

// --- update check ---

type updateCache struct {
	checkedAt time.Time
	latest    *string
	url       string
}

// updateCheck compares the running version with the latest GitHub
// release tag, cached 6h. Fetch failure yields latest=null (unknown),
// never a fake "up to date".
func (s *server) updateCheck(w http.ResponseWriter, r *http.Request) {
	s.updateMu.Lock()
	cached := s.update
	s.updateMu.Unlock()
	if time.Since(cached.checkedAt) < 6*time.Hour && !cached.checkedAt.IsZero() {
		s.writeUpdate(w, cached)
		return
	}
	latest, url := s.fetchLatestRelease()
	now := time.Now()
	s.updateMu.Lock()
	s.update = updateCache{checkedAt: now, latest: latest, url: url}
	cached = s.update
	s.updateMu.Unlock()
	if latest != nil && versionNewer(*latest, s.deps.Version) {
		s.emit(activity.TypeSystemUpdateAvailable, "", "system", *latest,
			map[string]any{"version": *latest, "current_version": s.deps.Version})
	}
	s.writeUpdate(w, cached)
}

func (s *server) writeUpdate(w http.ResponseWriter, c updateCache) {
	out := map[string]any{
		"current":    s.deps.Version,
		"latest":     c.latest,
		"url":        c.url,
		"checked_at": c.checkedAt.Unix(),
		"available":  c.latest != nil && versionNewer(*c.latest, s.deps.Version),
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *server) fetchLatestRelease() (*string, string) {
	url := s.updateURL
	if url == "" {
		url = "https://api.github.com/repos/xnn1313/HeHe-Emby/releases/latest"
	}
	client := &http.Client{Timeout: 8 * time.Second}
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, ""
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "hehe-emby/"+s.deps.Version)
	resp, err := client.Do(req)
	if err != nil {
		return nil, ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, ""
	}
	var body struct {
		TagName string `json:"tag_name"`
		HTMLURL string `json:"html_url"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil || body.TagName == "" {
		return nil, ""
	}
	tag := strings.TrimPrefix(body.TagName, "v")
	return &tag, body.HTMLURL
}

// versionNewer reports whether a > b for dotted numeric versions.
func versionNewer(a, b string) bool {
	pa := strings.Split(strings.TrimPrefix(a, "v"), ".")
	pb := strings.Split(strings.TrimPrefix(b, "v"), ".")
	for i := 0; i < len(pa) || i < len(pb); i++ {
		var na, nb int
		if i < len(pa) {
			na, _ = strconv.Atoi(pa[i])
		}
		if i < len(pb) {
			nb, _ = strconv.Atoi(pb[i])
		}
		if na != nb {
			return na > nb
		}
	}
	return false
}

// --- now playing ---

// nowPlaying lists live playback sessions with bitrate/container/
// progress/paused/times; missing detail is enriched from the item's
// media files when available.
func (s *server) nowPlaying(w http.ResponseWriter, r *http.Request) {
	entries := s.deps.PlayState.All()
	out := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		bitrate, container, runtime := e.BitrateBps, e.Container, e.RuntimeTicks
		if (bitrate == 0 || container == "" || runtime == 0) && s.deps.Library != nil {
			if detail, err := s.deps.Library.GetItem(e.ItemID, e.UserID); err == nil {
				for _, f := range detail.Files {
					if container == "" {
						container = containerOf(f.Path)
					}
					if bitrate == 0 {
						bitrate = f.Bitrate
					}
					if runtime == 0 {
						runtime = library.RuntimeTicks(f)
					}
					if container != "" && bitrate != 0 && runtime != 0 {
						break
					}
				}
			}
		}
		out = append(out, map[string]any{
			"user_id": e.UserID, "user_name": e.UserName,
			"item_id": e.ItemID, "item_name": e.ItemName,
			"session_id": e.SessionID, "client": e.Client, "device": e.Device,
			"bitrate_bps": bitrate, "container": container,
			"position_ticks": e.PositionTicks, "runtime_ticks": runtime,
			"paused": e.Paused, "started_at": e.StartedAt, "last_seen": e.LastSeen,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"playing": out})
}

func containerOf(path string) string {
	if i := strings.LastIndex(path, "."); i >= 0 && i < len(path)-1 {
		return strings.ToLower(path[i+1:])
	}
	return ""
}
