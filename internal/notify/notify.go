// Package notify sends event notifications via webhooks (Emby-style) and
// Telegram.
package notify

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"hehe-emby/internal/store"
)

// Event types.
const (
	EventLibraryNew    = "library.new"
	EventPlaybackStart = "playback.start"
	EventPlaybackStop  = "playback.stop"
	EventScrapeDone    = "scrape.done"
	EventBackupDone    = "backup.done"
	EventTest          = "system.test"
)

// Settings keys.
const (
	SettingWebhooks    = "notify_webhooks" // JSON [{url, events[]}]
	SettingTelegram    = "notify_telegram" // JSON {bot_token, chat_id, enabled, categories[], quiet_start, quiet_end}
	SettingAutoScrape  = "auto_scrape_enabled"
	SettingBackupKeep  = "backup_keep"
	SettingBackupMeta  = "backup_include_metadata"
	SettingRateMode    = "ratelimit_mode" // reject | log
	SettingTrustProxy  = "trust_proxy"
	SettingMemoryLimit = "memory_limit_mb"
	DefaultBackupKeep  = 5
)

// Webhook is one webhook target.
type Webhook struct {
	URL    string   `json:"url"`
	Events []string `json:"events"` // empty = all
}

// Telegram config.
type Telegram struct {
	BotToken   string   `json:"bot_token"`
	ChatID     string   `json:"chat_id"`
	Enabled    bool     `json:"enabled"`
	Categories []string `json:"categories"`  // event prefixes; empty = all
	QuietStart string   `json:"quiet_start"` // "23:00"
	QuietEnd   string   `json:"quiet_end"`   // "08:00"
	BotEnabled bool     `json:"bot_enabled"` // admin commands via long polling
	Whitelist  []string `json:"whitelist"`   // allowed TG user/chat ids (strings)
}

// Service sends notifications.
type Service struct {
	holder *store.Holder
	http   *http.Client
	log    *slog.Logger
	// OnEvent, when set, receives every notification event (plugin dispatch).
	OnEvent func(event string, data map[string]any)
}

// NewService builds a notify service.
func NewService(h *store.Holder, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{holder: h, http: &http.Client{Timeout: 10 * time.Second}, log: log}
}

// Webhooks returns configured webhooks.
func (s *Service) Webhooks() []Webhook {
	raw, _ := s.holder.Get().GetSetting(SettingWebhooks)
	var out []Webhook
	json.Unmarshal([]byte(raw), &out)
	return out
}

// SetWebhooks stores webhook config.
func (s *Service) SetWebhooks(hooks []Webhook) error {
	data, _ := json.Marshal(hooks)
	return s.holder.Get().SetSetting(SettingWebhooks, string(data))
}

// TelegramConfig returns the telegram config (token masked flag separate).
func (s *Service) TelegramConfig() Telegram {
	raw, _ := s.holder.Get().GetSetting(SettingTelegram)
	var tg Telegram
	json.Unmarshal([]byte(raw), &tg)
	return tg
}

// SetTelegram stores telegram config.
func (s *Service) SetTelegram(tg Telegram) error {
	data, _ := json.Marshal(tg)
	return s.holder.Get().SetSetting(SettingTelegram, string(data))
}

// Notify dispatches an event to all matching targets (async).
func (s *Service) Notify(event, title, description string) {
	go s.dispatch(event, title, description)
}

func (s *Service) dispatch(event, title, description string) {
	if s.OnEvent != nil {
		s.OnEvent(event, map[string]any{"title": title, "description": description})
	}
	payload := map[string]any{
		"Event":       event,
		"Title":       title,
		"Description": description,
		"Date":        time.Now().UTC().Format(time.RFC3339),
	}
	for _, hook := range s.Webhooks() {
		if len(hook.Events) > 0 && !contains(hook.Events, event) {
			continue
		}
		s.postWebhook(hook.URL, payload)
	}
	tg := s.TelegramConfig()
	if tg.Enabled && tg.BotToken != "" && tg.ChatID != "" && categoryOn(tg.Categories, event) && !inQuietHours(tg, time.Now()) {
		s.sendTelegram(tg, title+"\n"+description)
	}
}

func (s *Service) postWebhook(rawURL string, payload map[string]any) {
	body, _ := json.Marshal(payload)
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt*2) * time.Second)
		}
		resp, err := s.http.Post(rawURL, "application/json", bytes.NewReader(body))
		if err != nil {
			s.log.Warn("webhook failed", "host", maskURL(rawURL), "err", err)
			continue
		}
		resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return
		}
		s.log.Warn("webhook non-2xx", "host", maskURL(rawURL), "status", resp.StatusCode)
	}
}

func (s *Service) sendTelegram(tg Telegram, text string) {
	endpoint := fmt.Sprintf("https://api.telegram.org/bot%s/sendMessage", tg.BotToken)
	body, _ := json.Marshal(map[string]string{"chat_id": tg.ChatID, "text": text})
	resp, err := s.http.Post(endpoint, "application/json", bytes.NewReader(body))
	if err != nil {
		s.log.Warn("telegram failed", "err", err)
		return
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		s.log.Warn("telegram non-200", "status", resp.StatusCode)
	}
}

// Test sends a test notification synchronously-ish.
func (s *Service) Test() {
	s.dispatch(EventTest, "HeHe-Emby 测试通知", "通知通道正常")
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func categoryOn(categories []string, event string) bool {
	if len(categories) == 0 {
		return true
	}
	for _, c := range categories {
		if event == c || strings.HasPrefix(event, c+".") || strings.HasPrefix(event, c) {
			return true
		}
	}
	return false
}

func inQuietHours(tg Telegram, now time.Time) bool {
	if tg.QuietStart == "" || tg.QuietEnd == "" {
		return false
	}
	cur := now.Format("15:04")
	if tg.QuietStart <= tg.QuietEnd {
		return cur >= tg.QuietStart && cur < tg.QuietEnd
	}
	return cur >= tg.QuietStart || cur < tg.QuietEnd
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
