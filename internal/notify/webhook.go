package notify

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"hehe-emby/internal/activity"
)

// Webhook formats.
const (
	FormatJSON = "json"
	FormatForm = "form"
)

// WebhookRecord is one row of the webhooks table (migration 0020).
// Events/Headers are the parsed views of EventsJSON/HeadersJSON; on
// write, a non-empty parsed view wins over the raw JSON string.
type WebhookRecord struct {
	ID            int64             `json:"id"`
	Name          string            `json:"name"`
	URL           string            `json:"url"`
	Format        string            `json:"format"` // json | form
	Headers       map[string]string `json:"headers,omitempty"`
	HeadersJSON   string            `json:"headers_json"`
	Events        []string          `json:"events"` // empty = all switch-on events
	EventsJSON    string            `json:"events_json"`
	GroupBySeries bool              `json:"group_by_series"`
	Proxy         string            `json:"proxy"`
	Enabled       bool              `json:"enabled"`
	CreatedAt     int64             `json:"created_at"`
	LastStatus    int64             `json:"last_status"` // HTTP status of last attempt; 0 = network/proxy error
	LastSentAt    int64             `json:"last_sent_at"`
	SentCount     int64             `json:"sent_count"`
	FailCount     int64             `json:"fail_count"`
}

const webhookColumns = `id, name, url, format, headers_json, events_json,
	group_by_series, proxy, enabled, created_at, last_status, last_sent_at,
	sent_count, fail_count`

func scanWebhook(scan func(...any) error) (WebhookRecord, error) {
	var rec WebhookRecord
	var groupBy, enabled, createdAt, lastStatus, lastSentAt, sent, fail any
	var headersJSON, eventsJSON sql.NullString
	err := scan(&rec.ID, &rec.Name, &rec.URL, &rec.Format, &headersJSON, &eventsJSON,
		&groupBy, &rec.Proxy, &enabled, &createdAt, &lastStatus, &lastSentAt, &sent, &fail)
	if err != nil {
		return rec, err
	}
	rec.HeadersJSON = headersJSON.String
	rec.EventsJSON = eventsJSON.String
	rec.GroupBySeries = scanBool(groupBy)
	rec.Enabled = scanBool(enabled)
	rec.CreatedAt = scanInt64(createdAt)
	rec.LastStatus = scanInt64(lastStatus)
	rec.LastSentAt = scanInt64(lastSentAt)
	rec.SentCount = scanInt64(sent)
	rec.FailCount = scanInt64(fail)
	rec.Events = []string{}
	if rec.EventsJSON != "" {
		json.Unmarshal([]byte(rec.EventsJSON), &rec.Events)
		if rec.Events == nil {
			rec.Events = []string{}
		}
	}
	if rec.HeadersJSON != "" {
		json.Unmarshal([]byte(rec.HeadersJSON), &rec.Headers)
	}
	if rec.Format == "" {
		rec.Format = FormatJSON
	}
	return rec, nil
}

// normalizeWebhook validates and canonicalizes a record for storage.
func normalizeWebhook(rec *WebhookRecord) error {
	rec.Name = strings.TrimSpace(rec.Name)
	rec.URL = strings.TrimSpace(rec.URL)
	if rec.URL == "" {
		return fmt.Errorf("notify: webhook url is required")
	}
	u, err := url.Parse(rec.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("notify: webhook url must be http(s)://host/...")
	}
	if rec.Name == "" {
		rec.Name = "Webhook"
	}
	switch rec.Format {
	case "":
		rec.Format = FormatJSON
	case FormatJSON, FormatForm:
	default:
		return fmt.Errorf("notify: webhook format must be json or form")
	}
	if len(rec.Headers) > 0 {
		b, err := json.Marshal(rec.Headers)
		if err != nil {
			return err
		}
		rec.HeadersJSON = string(b)
	} else if strings.TrimSpace(rec.HeadersJSON) != "" {
		var m map[string]string
		if err := json.Unmarshal([]byte(rec.HeadersJSON), &m); err != nil {
			return fmt.Errorf("notify: headers_json must be a JSON object of strings")
		}
		rec.Headers = m
	} else {
		rec.HeadersJSON = "{}"
	}
	if rec.Events == nil && strings.TrimSpace(rec.EventsJSON) != "" {
		if err := json.Unmarshal([]byte(rec.EventsJSON), &rec.Events); err != nil {
			return fmt.Errorf("notify: events_json must be a JSON string array")
		}
	}
	if rec.Events == nil {
		rec.Events = []string{}
	}
	for _, e := range rec.Events {
		if _, ok := activity.Lookup(e); ok {
			continue
		}
		if _, ok := legacyEventTargets[e]; ok {
			continue
		}
		return fmt.Errorf("notify: unknown webhook event %q", e)
	}
	b, err := json.Marshal(rec.Events)
	if err != nil {
		return err
	}
	rec.EventsJSON = string(b)
	rec.Proxy = strings.TrimSpace(rec.Proxy)
	return nil
}

// ListWebhooks returns all webhook records, oldest first. The first
// call after migration 0020 imports the legacy notify_webhooks setting
// when the table is empty (see importLegacyWebhooks).
func (s *Service) ListWebhooks() ([]WebhookRecord, error) {
	s.importLegacyWebhooks()
	rows, err := s.holder.Get().DB.Query(
		`SELECT ` + webhookColumns + ` FROM webhooks ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WebhookRecord{}
	for rows.Next() {
		rec, err := scanWebhook(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// CreateWebhook validates and inserts a webhook record.
func (s *Service) CreateWebhook(rec WebhookRecord) (WebhookRecord, error) {
	if err := normalizeWebhook(&rec); err != nil {
		return rec, err
	}
	rec.CreatedAt = s.now().Unix()
	id, err := s.holder.Get().DB.Insert(
		`INSERT INTO webhooks(name, url, format, headers_json, events_json,
			group_by_series, proxy, enabled, created_at, last_status,
			last_sent_at, sent_count, fail_count)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, '', 0, 0, 0)`,
		rec.Name, rec.URL, rec.Format, rec.HeadersJSON, rec.EventsJSON,
		boolInt(rec.GroupBySeries), rec.Proxy, boolInt(rec.Enabled), rec.CreatedAt)
	if err != nil {
		return rec, err
	}
	rec.ID = id
	return rec, nil
}

// UpdateWebhook rewrites a webhook's config fields (stats and
// created_at are preserved).
func (s *Service) UpdateWebhook(rec WebhookRecord) error {
	if rec.ID <= 0 {
		return fmt.Errorf("notify: webhook id is required")
	}
	if err := normalizeWebhook(&rec); err != nil {
		return err
	}
	res, err := s.holder.Get().DB.Exec(
		`UPDATE webhooks SET name = ?, url = ?, format = ?, headers_json = ?,
			events_json = ?, group_by_series = ?, proxy = ?, enabled = ?
		 WHERE id = ?`,
		rec.Name, rec.URL, rec.Format, rec.HeadersJSON, rec.EventsJSON,
		boolInt(rec.GroupBySeries), rec.Proxy, boolInt(rec.Enabled), rec.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("notify: webhook %d not found", rec.ID)
	}
	return nil
}

// DeleteWebhook removes a webhook record.
func (s *Service) DeleteWebhook(id int64) error {
	res, err := s.holder.Get().DB.Exec(`DELETE FROM webhooks WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("notify: webhook %d not found", id)
	}
	return nil
}

// importLegacyWebhooks performs the one-time import of the legacy
// notify_webhooks setting into the webhooks table: only when the table
// is empty and the migrated marker is unset. Imported hooks are named
// "Webhook N", format json, enabled, events preserved verbatim (legacy
// names still match at dispatch). The setting is kept; the marker
// setting prevents re-import.
func (s *Service) importLegacyWebhooks() {
	s.migrateMu.Lock()
	defer s.migrateMu.Unlock()
	st := s.holder.Get()
	if v, _ := st.GetSetting(SettingWebhooksMigrated); v == "1" {
		return
	}
	var n int64
	if err := st.DB.QueryRow(`SELECT COUNT(*) FROM webhooks`).Scan(&n); err != nil {
		return // table not migrated yet
	}
	if n > 0 {
		st.SetSetting(SettingWebhooksMigrated, "1")
		return
	}
	legacy := s.Webhooks()
	if len(legacy) == 0 {
		return // leave unmarked: a later legacy write can still import
	}
	for i, hook := range legacy {
		events := hook.Events
		if events == nil {
			events = []string{}
		}
		eventsJSON, _ := json.Marshal(events)
		if _, err := st.DB.Insert(
			`INSERT INTO webhooks(name, url, format, headers_json, events_json,
				group_by_series, proxy, enabled, created_at, last_status,
				last_sent_at, sent_count, fail_count)
			 VALUES (?, ?, 'json', '{}', ?, 0, '', 1, ?, '', 0, 0, 0)`,
			fmt.Sprintf("Webhook %d", i+1), hook.URL, string(eventsJSON), s.now().Unix()); err != nil {
			s.log.Warn("notify: legacy webhook import failed", "index", i, "err", err)
			return
		}
	}
	st.SetSetting(SettingWebhooksMigrated, "1")
	s.log.Info("notify: imported legacy webhooks", "count", len(legacy))
}

// webhooksForDispatch returns table records, falling back to the legacy
// setting when the table does not exist yet (pre-0020).
func (s *Service) webhooksForDispatch() []WebhookRecord {
	recs, err := s.ListWebhooks()
	if err == nil {
		return recs
	}
	var out []WebhookRecord
	for i, hook := range s.Webhooks() {
		events := hook.Events
		if events == nil {
			events = []string{}
		}
		out = append(out, WebhookRecord{
			Name: fmt.Sprintf("Webhook %d", i+1), URL: hook.URL,
			Format: FormatJSON, Events: events, Enabled: true,
		})
	}
	return out
}

// SendWebhookSync sends one event to one webhook synchronously (with
// retries and stats), for test sends and single-target checks.
func (s *Service) SendWebhookSync(rec WebhookRecord, event, title, description string) error {
	ev := activity.Event{Type: event, Severity: activity.SeverityInfo,
		Payload: json.RawMessage("{}"), CreatedAt: s.now().Unix()}
	if def, ok := activity.Lookup(event); ok {
		ev.Severity = def.Severity
	}
	return s.sendWebhookPayload(rec, activityPayload(ev, title, description))
}

// sendWebhookPayload delivers payload in the record's format with
// custom headers and proxy. Up to 3 attempts: network errors and 5xx
// retry with exponential backoff from RetryBase; 4xx (and other
// non-2xx) fail immediately. Outcome stats are written back when the
// record has an id.
func (s *Service) sendWebhookPayload(rec WebhookRecord, payload map[string]any) error {
	err, status := s.deliverWebhook(rec, payload)
	s.recordWebhookStats(rec.ID, err == nil, status, err)
	return err
}

func (s *Service) deliverWebhook(rec WebhookRecord, payload map[string]any) (error, int) {
	client, err := s.clientForProxy(rec.Proxy)
	if err != nil {
		return err, 0
	}
	body, contentType, err := encodeWebhookBody(rec.Format, payload)
	if err != nil {
		return err, 0
	}
	headers := rec.Headers
	if len(headers) == 0 && rec.HeadersJSON != "" {
		json.Unmarshal([]byte(rec.HeadersJSON), &headers)
	}
	var lastErr error
	var lastStatus int
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(s.retryBase() << (attempt - 1))
		}
		req, err := http.NewRequest(http.MethodPost, rec.URL, bytes.NewReader(body))
		if err != nil {
			return fmt.Errorf("notify: webhook %s: %w", maskURL(rec.URL), err), 0
		}
		req.Header.Set("Content-Type", contentType)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		if err != nil {
			lastErr, lastStatus = err, 0
			continue
		}
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		lastStatus = resp.StatusCode
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil, lastStatus
		}
		lastErr = fmt.Errorf("notify: webhook %s returned %d", maskURL(rec.URL), resp.StatusCode)
		if resp.StatusCode < 500 {
			return lastErr, lastStatus
		}
	}
	return lastErr, lastStatus
}

func encodeWebhookBody(format string, payload map[string]any) ([]byte, string, error) {
	switch format {
	case "", FormatJSON:
		b, err := json.Marshal(payload)
		return b, "application/json", err
	case FormatForm:
		form := url.Values{}
		keys := make([]string, 0, len(payload))
		for k := range payload {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			form.Set(k, formValue(payload[k]))
		}
		return []byte(form.Encode()), "application/x-www-form-urlencoded", nil
	default:
		return nil, "", fmt.Errorf("notify: unknown webhook format %q", format)
	}
}

func formValue(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(t)
	case json.Number:
		return t.String()
	default:
		b, _ := json.Marshal(t)
		return string(b)
	}
}

// recordWebhookStats writes sent/fail counters, last status and last
// attempt time. Best effort: failures are logged, not returned.
func (s *Service) recordWebhookStats(id int64, ok bool, status int, sendErr error) {
	if id <= 0 {
		return
	}
	_ = sendErr // detail goes to the log; last_status stores the code (0 = no response)
	lastStatus := status
	sentInc, failInc := 0, 1
	if ok {
		sentInc, failInc = 1, 0
	}
	if _, err := s.holder.Get().DB.Exec(
		`UPDATE webhooks SET sent_count = sent_count + ?, fail_count = fail_count + ?,
			last_status = ?, last_sent_at = ? WHERE id = ?`,
		sentInc, failInc, lastStatus, s.now().Unix(), id); err != nil {
		s.log.Warn("notify: webhook stats update failed", "id", id, "err", err)
	}
}

// --- group_by_series buffering ---

type groupBuffer struct {
	rec    WebhookRecord
	series string
	events []activity.Event
	titles []string
	descs  []string
	timer  *time.Timer
}

// bufferGrouped holds an event for GroupWindow, merging same-series
// (payload series_name, else name, else target) same-type events for
// one webhook into a single counted send.
func (s *Service) bufferGrouped(rec WebhookRecord, ev activity.Event, title, description string) {
	series := seriesKey(ev)
	key := fmt.Sprintf("%d\x00%s\x00%s", rec.ID, ev.Type, series)
	s.groupMu.Lock()
	buf, ok := s.groups[key]
	if !ok {
		buf = &groupBuffer{rec: rec, series: series}
		s.groups[key] = buf
		buf.timer = time.AfterFunc(s.groupWindow(), func() { s.flushGroup(key) })
	}
	buf.events = append(buf.events, ev)
	buf.titles = append(buf.titles, title)
	buf.descs = append(buf.descs, description)
	s.groupMu.Unlock()
}

func seriesKey(ev activity.Event) string {
	var payload map[string]any
	json.Unmarshal(ev.Payload, &payload)
	for _, k := range []string{"series_name", "name"} {
		if v, ok := payload[k].(string); ok && v != "" {
			return v
		}
	}
	if ev.Target != "" {
		return ev.Target
	}
	return ev.Type
}

func (s *Service) flushGroup(key string) {
	s.groupMu.Lock()
	buf, ok := s.groups[key]
	if ok {
		delete(s.groups, key)
	}
	s.groupMu.Unlock()
	if !ok || len(buf.events) == 0 {
		return
	}
	first := buf.events[0]
	title := buf.titles[0]
	description := buf.descs[0]
	if len(buf.events) > 1 {
		description = fmt.Sprintf("%s 等 %d 条", buf.series, len(buf.events))
	}
	payload := activityPayload(first, title, description)
	payload["count"] = len(buf.events)
	payload["series_name"] = buf.series
	items := make([]map[string]any, 0, len(buf.events))
	for i, ev := range buf.events {
		items = append(items, map[string]any{
			"activity_id": ev.ID, "title": buf.titles[i],
			"description": buf.descs[i], "actor": ev.Actor, "target": ev.Target,
		})
	}
	payload["items"] = items
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		if err := s.sendWebhookPayload(buf.rec, payload); err != nil {
			s.log.Warn("webhook grouped send failed", "name", buf.rec.Name, "err", err)
		}
	}()
}

// FlushGroups immediately sends every buffered group_by_series batch
// and waits for in-flight webhook sends to finish. Intended for
// shutdown and tests.
func (s *Service) FlushGroups() {
	s.groupMu.Lock()
	keys := make([]string, 0, len(s.groups))
	for key, buf := range s.groups {
		if buf.timer != nil {
			buf.timer.Stop()
		}
		keys = append(keys, key)
	}
	s.groupMu.Unlock()
	for _, key := range keys {
		s.flushGroup(key)
	}
	s.wg.Wait()
}
