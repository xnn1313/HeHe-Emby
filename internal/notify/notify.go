// Package notify sends event notifications via webhooks (Emby-style) and
// Telegram.
//
// Batch 5: dispatch is driven by the activity event registry. Each
// channel (webhook / telegram) has a per-event switch whose default
// comes from activity.Definition.Notify, overridable in the
// notify_switches table. Webhook targets live in the webhooks table
// (migration 0020); the legacy notify_webhooks setting is imported into
// it once. HandleActivity is the entry point wired to
// activity.Service.OnEvent; Notify/Test remain for legacy call sites.
package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"hehe-emby/internal/activity"
	"hehe-emby/internal/store"
)

// Legacy event names (pre-registry call sites and stored webhook
// subscriptions). Matching maps them onto registry types; see
// legacyEventTargets.
const (
	EventLibraryNew    = "library.new"
	EventPlaybackStart = activity.TypePlaybackStart
	EventPlaybackStop  = activity.TypePlaybackStop
	EventScrapeDone    = "scrape.done"
	EventBackupDone    = "backup.done"
	EventTest          = "system.test"
)

// legacyEventTargets maps a legacy subscription/call-site event name to
// the registry types it covers. system.test maps to nothing: it only
// fires from Test().
var legacyEventTargets = map[string][]string{
	EventLibraryNew:       {activity.TypeItemAdded, activity.TypeLibraryScanCompleted},
	EventScrapeDone:       {activity.TypeLibraryScanCompleted},
	EventBackupDone:       {activity.TypeBackupCreated},
	EventTest:             {},
	"auth.failed":         {activity.TypeAuthLoginFailed},
	"user.disabled":       {activity.TypeUserUpdated},
	"user.policy_changed": {activity.TypeUserUpdated},
}

// legacyCallType maps a legacy Notify() event to the single registry
// type used for switch checks and payloads.
var legacyCallType = map[string]string{
	EventLibraryNew: activity.TypeItemAdded,
	EventScrapeDone: activity.TypeLibraryScanCompleted,
	EventBackupDone: activity.TypeBackupCreated,
}

// Settings keys.
const (
	SettingWebhooks         = "notify_webhooks" // legacy JSON [{url, events[]}]
	SettingWebhooksMigrated = "notify_webhooks_migrated"
	SettingTelegram         = "notify_telegram" // JSON Telegram
	SettingAutoScrape       = "auto_scrape_enabled"
	SettingBackupKeep       = "backup_keep"
	SettingBackupMeta       = "backup_include_metadata"
	SettingRateMode         = "ratelimit_mode" // reject | log
	SettingTrustProxy       = "trust_proxy"
	SettingMemoryLimit      = "memory_limit_mb"
	DefaultBackupKeep       = 5
)

// Switch channels.
const (
	ChannelWebhook  = "webhook"
	ChannelTelegram = "telegram"
)

// Webhook is the legacy webhook target shape (notify_webhooks setting).
// New code uses WebhookRecord.
type Webhook struct {
	URL    string   `json:"url"`
	Events []string `json:"events"` // empty = all
}

// Telegram config. Enabled is exactly what the user set — never
// auto-enabled by config reads or migrations.
type Telegram struct {
	BotToken       string   `json:"bot_token"`
	ChatID         string   `json:"chat_id"`
	ChatIDs        []string `json:"chat_ids,omitempty"` // superset of ChatID
	Enabled        bool     `json:"enabled"`
	Categories     []string `json:"categories"`                // legacy event prefixes; seeds switches once
	QuietStart     string   `json:"quiet_start"`               // "23:00"
	QuietEnd       string   `json:"quiet_end"`                 // "08:00"
	Timezone       string   `json:"timezone,omitempty"`        // IANA name for quiet hours; empty = local
	SummaryMinutes int      `json:"summary_minutes,omitempty"` // >0: merge same-type within window
	Proxy          string   `json:"proxy,omitempty"`           // http/https proxy URL
	BotEnabled     bool     `json:"bot_enabled"`               // admin commands via long polling
	Whitelist      []string `json:"whitelist"`                 // allowed TG user/chat ids (strings)
}

// ChatIDList returns every configured chat id (ChatID merged into
// ChatIDs, deduped, order preserved).
func (tg Telegram) ChatIDList() []string {
	seen := map[string]bool{}
	var out []string
	for _, id := range append([]string{tg.ChatID}, tg.ChatIDs...) {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// MaskToken renders the bot token for display: only the last 4 chars.
func (tg Telegram) MaskToken() string { return MaskToken(tg.BotToken) }

// MaskToken renders a token for display: "****" + last 4 chars, or ""
// when unset.
func MaskToken(token string) string {
	if token == "" {
		return ""
	}
	if len(token) <= 4 {
		return "****"
	}
	return "****" + token[len(token)-4:]
}

// Service sends notifications.
type Service struct {
	holder *store.Holder
	http   *http.Client
	log    *slog.Logger

	// OnEvent, when set, receives every notification event (plugin
	// dispatch). Called synchronously from HandleActivity/Notify —
	// keep it fast or dispatch async inside.
	OnEvent func(event string, data map[string]any)

	// GroupWindow is the merge window for group_by_series webhooks.
	GroupWindow time.Duration
	// RetryBase is the first webhook retry delay (doubled each retry).
	RetryBase time.Duration
	// CheckInterval is how often Start flushes quiet-hour queues and
	// due telegram summaries.
	CheckInterval time.Duration

	now          func() time.Time
	telegramBase string // overridable in tests

	migrateMu sync.Mutex

	groupMu sync.Mutex
	groups  map[string]*groupBuffer

	tgMu       sync.Mutex
	quietQueue []queuedMessage
	summaries  map[string]*summaryBuffer

	wg      sync.WaitGroup // in-flight async webhook sends
	started atomic.Bool
}

// NewService builds a notify service.
func NewService(h *store.Holder, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{
		holder:        h,
		http:          &http.Client{Timeout: 10 * time.Second},
		log:           log,
		GroupWindow:   10 * time.Second,
		RetryBase:     2 * time.Second,
		CheckInterval: 10 * time.Second,
		now:           time.Now,
		telegramBase:  "https://api.telegram.org",
		groups:        map[string]*groupBuffer{},
		summaries:     map[string]*summaryBuffer{},
	}
}

func (s *Service) groupWindow() time.Duration {
	if s.GroupWindow <= 0 {
		return 10 * time.Second
	}
	return s.GroupWindow
}

func (s *Service) retryBase() time.Duration {
	if s.RetryBase < 0 {
		return 0
	}
	if s.RetryBase == 0 {
		return 2 * time.Second
	}
	return s.RetryBase
}

func (s *Service) checkInterval() time.Duration {
	if s.CheckInterval <= 0 {
		return 10 * time.Second
	}
	return s.CheckInterval
}

// Start runs the periodic flusher: quiet-hour telegram messages are
// summarized and sent once the quiet window ends, and due summary
// windows are delivered. Call once; returns when ctx is done.
func (s *Service) Start(ctx context.Context) {
	if !s.started.CompareAndSwap(false, true) {
		<-ctx.Done()
		return
	}
	defer s.started.Store(false)
	ticker := time.NewTicker(s.checkInterval())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.flushTelegramQueues()
		}
	}
}

// --- legacy settings accessors (kept for the current web layer) ---

// Webhooks returns webhooks from the legacy setting.
func (s *Service) Webhooks() []Webhook {
	raw, _ := s.holder.Get().GetSetting(SettingWebhooks)
	var out []Webhook
	json.Unmarshal([]byte(raw), &out)
	return out
}

// SetWebhooks stores webhook config in the legacy setting. Once the
// webhooks table exists and the one-time import has run, this no longer
// affects dispatch — use CreateWebhook/UpdateWebhook.
func (s *Service) SetWebhooks(hooks []Webhook) error {
	data, _ := json.Marshal(hooks)
	return s.holder.Get().SetSetting(SettingWebhooks, string(data))
}

// TelegramConfig returns the telegram config with ChatID/ChatIDs
// normalized against each other. Enabled is returned as stored.
func (s *Service) TelegramConfig() Telegram {
	raw, _ := s.holder.Get().GetSetting(SettingTelegram)
	var tg Telegram
	json.Unmarshal([]byte(raw), &tg)
	if ids := tg.ChatIDList(); len(ids) > 0 {
		tg.ChatIDs = ids
		if tg.ChatID == "" {
			tg.ChatID = ids[0]
		}
	}
	return tg
}

// SetTelegram stores telegram config.
func (s *Service) SetTelegram(tg Telegram) error {
	if ids := tg.ChatIDList(); len(ids) > 0 {
		tg.ChatIDs = ids
		if tg.ChatID == "" {
			tg.ChatID = ids[0]
		}
	}
	data, _ := json.Marshal(tg)
	return s.holder.Get().SetSetting(SettingTelegram, string(data))
}

// --- per-channel switches ---

// Switches returns the effective on/off state of every registered
// event for a channel: registry defaults overlaid with notify_switches
// rows. For telegram, a legacy categories config seeds the table once
// (see seedTelegramSwitches). Unknown channels get the defaults.
func (s *Service) Switches(channel string) map[string]bool {
	out := map[string]bool{}
	for _, def := range activity.Registry() {
		out[def.Key] = def.Notify
	}
	if channel == ChannelTelegram {
		s.seedTelegramSwitches()
	}
	rows, err := s.holder.Get().DB.Query(
		`SELECT event, enabled FROM notify_switches WHERE channel = ?`, channel)
	if err != nil {
		// Table not migrated yet (pre-0020): defaults only.
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var event string
		var enabled any
		if err := rows.Scan(&event, &enabled); err != nil {
			continue
		}
		if _, ok := out[event]; ok {
			out[event] = scanBool(enabled)
		}
	}
	return out
}

// SetSwitch overrides one event's switch for a channel. The event must
// be registered and the channel webhook|telegram.
func (s *Service) SetSwitch(channel, event string, enabled bool) error {
	if channel != ChannelWebhook && channel != ChannelTelegram {
		return fmt.Errorf("notify: unknown channel %q", channel)
	}
	if _, ok := activity.Lookup(event); !ok {
		return fmt.Errorf("notify: unregistered event %q", event)
	}
	_, err := s.holder.Get().DB.Exec(
		`INSERT INTO notify_switches(channel, event, enabled) VALUES (?, ?, ?)
		 ON CONFLICT(channel, event) DO UPDATE SET enabled = excluded.enabled`,
		channel, event, boolInt(enabled))
	return err
}

// seedTelegramSwitches converts a legacy telegram categories list into
// notify_switches rows the first time telegram switches are read: if
// the table has no telegram rows and categories is non-empty, every
// registered event gets a row (on when a category prefix — or a legacy
// event name mapping — covers it). Empty categories meant "all" in the
// legacy scheme; that now falls back to registry defaults, so nothing
// is seeded.
func (s *Service) seedTelegramSwitches() {
	s.migrateMu.Lock()
	defer s.migrateMu.Unlock()
	db := s.holder.Get().DB
	var n int64
	if err := db.QueryRow(`SELECT COUNT(*) FROM notify_switches WHERE channel = ?`,
		ChannelTelegram).Scan(&n); err != nil || n > 0 {
		return
	}
	tg := s.TelegramConfig()
	if len(tg.Categories) == 0 {
		return
	}
	for _, def := range activity.Registry() {
		on := false
		for _, cat := range tg.Categories {
			if categoryMatches(cat, def.Key) {
				on = true
				break
			}
		}
		if _, err := db.Exec(
			`INSERT INTO notify_switches(channel, event, enabled) VALUES (?, ?, ?)
			 ON CONFLICT(channel, event) DO NOTHING`,
			ChannelTelegram, def.Key, boolInt(on)); err != nil {
			s.log.Warn("notify: seed telegram switch failed", "event", def.Key, "err", err)
			return
		}
	}
}

// categoryMatches reports whether a legacy telegram category (event
// prefix or legacy event name) covers a registry type.
func categoryMatches(category, eventType string) bool {
	category = strings.TrimSpace(category)
	if category == "" {
		return false
	}
	if targets, ok := legacyEventTargets[category]; ok {
		return contains(targets, eventType)
	}
	if category == "scrape" {
		return strings.HasPrefix(eventType, "metadata.")
	}
	return eventType == category || strings.HasPrefix(eventType, category+".")
}

// --- dispatch ---

// dispatchOptions tunes one HandleActivity pass.
type dispatchOptions struct {
	bypassSwitches bool   // legacy unknown events / manual test
	manual         bool   // ignore webhook events filter + telegram enabled/quiet
	title          string // override derived title
	description    string // override derived description
}

// HandleActivity dispatches one activity event per channel switches:
// enabled webhooks whose event filter matches (empty filter = every
// switch-on event), and telegram when enabled and its switch is on.
// Webhook sends are asynchronous (group_by_series targets buffer and
// merge); telegram quiet-hour/summary handling may defer delivery to
// the Start loop. Safe to call from the activity writer goroutine.
func (s *Service) HandleActivity(ev activity.Event) {
	s.handle(ev, dispatchOptions{})
}

func (s *Service) handle(ev activity.Event, opts dispatchOptions) {
	title, description := opts.title, opts.description
	if title == "" {
		title, description = describeEvent(ev)
	}
	if s.OnEvent != nil {
		s.OnEvent(ev.Type, map[string]any{
			"title": title, "description": description,
			"severity": ev.Severity, "actor": ev.Actor, "target": ev.Target,
			"payload": ev.Payload, "activity_id": ev.ID,
		})
	}

	// Webhooks.
	webhookOn := opts.bypassSwitches || opts.manual || s.Switches(ChannelWebhook)[ev.Type]
	if webhookOn {
		for _, rec := range s.webhooksForDispatch() {
			if !rec.Enabled && !opts.manual {
				continue
			}
			if !opts.manual && !webhookEventMatches(rec.Events, ev.Type) {
				continue
			}
			if rec.GroupBySeries && !opts.manual {
				s.bufferGrouped(rec, ev, title, description)
				continue
			}
			payload := activityPayload(ev, title, description)
			if opts.manual {
				if err := s.sendWebhookPayload(rec, payload); err != nil {
					s.log.Warn("webhook test send failed", "name", rec.Name, "host", maskURL(rec.URL), "err", err)
				}
				continue
			}
			s.wg.Add(1)
			go func(rec WebhookRecord) {
				defer s.wg.Done()
				if err := s.sendWebhookPayload(rec, payload); err != nil {
					s.log.Warn("webhook send failed", "name", rec.Name, "host", maskURL(rec.URL), "err", err)
				}
			}(rec)
		}
	}

	// Telegram.
	tg := s.TelegramConfig()
	if tg.BotToken == "" || len(tg.ChatIDList()) == 0 {
		return
	}
	if opts.manual {
		if err := s.sendTelegramText(tg, title+"\n"+description); err != nil {
			s.log.Warn("telegram test send failed", "err", err)
		}
		return
	}
	if !tg.Enabled {
		return
	}
	if !opts.bypassSwitches && !s.Switches(ChannelTelegram)[ev.Type] {
		return
	}
	s.queueTelegram(tg, ev.Type, title, description)
}

// Notify dispatches a legacy event to all matching targets (async).
// Legacy names map onto registry types for switch checks and webhook
// matching; unregistered custom events bypass switches (legacy
// behavior) but still honor webhook event filters.
func (s *Service) Notify(event, title, description string) {
	go s.notifySync(event, title, description)
}

func (s *Service) notifySync(event, title, description string) {
	if event == EventTest {
		s.Test()
		return
	}
	typ := event
	bypass := false
	if mapped, ok := legacyCallType[event]; ok {
		typ = mapped
	} else if _, ok := activity.Lookup(event); !ok {
		bypass = true
	}
	def, _ := activity.Lookup(typ)
	ev := activity.Event{
		Type: typ, Severity: def.Severity,
		Payload:   json.RawMessage("{}"),
		CreatedAt: s.now().Unix(),
	}
	if ev.Severity == "" {
		ev.Severity = activity.SeverityInfo
	}
	s.handle(ev, dispatchOptions{
		bypassSwitches: bypass, title: title, description: description,
	})
}

// Test sends a test notification synchronously to every webhook
// (enabled or not, filters ignored) and to telegram when a token/chat
// is configured (enabled/quiet/switches ignored — it is a manual
// channel check).
func (s *Service) Test() {
	ev := activity.Event{
		Type: EventTest, Severity: activity.SeverityInfo,
		Payload: json.RawMessage("{}"), CreatedAt: s.now().Unix(),
	}
	s.handle(ev, dispatchOptions{manual: true,
		title: "HeHe-Emby 测试通知", description: "通知通道正常"})
}

// describeEvent derives a human title/description from an activity
// event: registry name as title; payload name/title, actor and target
// as description parts.
func describeEvent(ev activity.Event) (string, string) {
	title := ev.Type
	if def, ok := activity.Lookup(ev.Type); ok {
		title = def.Name
	}
	var payload map[string]any
	json.Unmarshal(ev.Payload, &payload)
	var parts []string
	for _, key := range []string{"series_name", "name", "title"} {
		if v, ok := payload[key].(string); ok && v != "" {
			parts = append(parts, v)
			break
		}
	}
	if ev.Actor != "" {
		parts = append(parts, ev.Actor)
	}
	if ev.Target != "" && ev.Target != ev.Actor {
		parts = append(parts, ev.Target)
	}
	if v, ok := payload["error"].(string); ok && v != "" {
		parts = append(parts, v)
	}
	return title, strings.Join(parts, " · ")
}

// activityPayload is the Emby-style webhook body: Event/Title/
// Description/Date plus the activity fields.
func activityPayload(ev activity.Event, title, description string) map[string]any {
	var payload any
	if len(ev.Payload) > 0 {
		json.Unmarshal(ev.Payload, &payload)
	}
	if payload == nil {
		payload = map[string]any{}
	}
	date := time.Unix(ev.CreatedAt, 0).UTC()
	if ev.CreatedAt == 0 {
		date = time.Now().UTC()
	}
	return map[string]any{
		"Event":       ev.Type,
		"Title":       title,
		"Description": description,
		"Date":        date.Format(time.RFC3339),
		"type":        ev.Type,
		"severity":    ev.Severity,
		"actor":       ev.Actor,
		"target":      ev.Target,
		"payload":     payload,
		"activity_id": ev.ID,
		"created_at":  ev.CreatedAt,
	}
}

// webhookEventMatches reports whether a webhook's event filter covers
// a registry type. Empty filter matches everything (the channel switch
// already gated). Legacy names in the filter match via
// legacyEventTargets.
func webhookEventMatches(events []string, eventType string) bool {
	if len(events) == 0 {
		return true
	}
	for _, e := range events {
		if e == eventType {
			return true
		}
		if targets, ok := legacyEventTargets[e]; ok && contains(targets, eventType) {
			return true
		}
	}
	return false
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// scanBool tolerates INTEGER 0/1, BOOLEAN, and text encodings.
func scanBool(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case int64:
		return t != 0
	case int:
		return t != 0
	case float64:
		return t != 0
	case []byte:
		return scanBool(string(t))
	case string:
		return t == "1" || strings.EqualFold(t, "true") || strings.EqualFold(t, "t")
	}
	return false
}

// scanInt64 tolerates integer/text/time encodings.
func scanInt64(v any) int64 {
	switch t := v.(type) {
	case int64:
		return t
	case int:
		return int64(t)
	case float64:
		return int64(t)
	case []byte:
		return scanInt64(string(t))
	case string:
		var n int64
		fmt.Sscan(t, &n)
		return n
	case time.Time:
		return t.Unix()
	}
	return 0
}

// clientForProxy builds an HTTP client honoring an http/https proxy
// URL. socks5 is not supported (no x/net dependency) and errors, so
// the failure is recorded instead of silently sending direct.
func (s *Service) clientForProxy(proxy string) (*http.Client, error) {
	proxy = strings.TrimSpace(proxy)
	if proxy == "" {
		return s.http, nil
	}
	u, err := url.Parse(proxy)
	if err != nil {
		return nil, fmt.Errorf("notify: invalid proxy URL: %w", err)
	}
	switch u.Scheme {
	case "http", "https":
		transport := &http.Transport{Proxy: http.ProxyURL(u)}
		return &http.Client{Timeout: 10 * time.Second, Transport: transport}, nil
	case "socks5", "socks5h":
		return nil, fmt.Errorf("notify: socks5 proxy not supported (use http/https)")
	default:
		return nil, fmt.Errorf("notify: unsupported proxy scheme %q", u.Scheme)
	}
}

// MaskURL hides credentials/query in a URL for logs.
func MaskURL(raw string) string { return maskURL(raw) }

func maskURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "(invalid url)"
	}
	return u.Scheme + "://" + u.Host
}
