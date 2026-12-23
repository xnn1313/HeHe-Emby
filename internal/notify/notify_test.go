package notify

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hehe-emby/internal/activity"
	"hehe-emby/internal/store"
)

func openTestService(t *testing.T) (*Service, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	svc := NewService(store.NewHolder(st), nil)
	svc.RetryBase = time.Millisecond
	svc.GroupWindow = 30 * time.Millisecond
	svc.CheckInterval = 10 * time.Millisecond
	return svc, st
}

type captureServer struct {
	*httptest.Server
	mu     sync.Mutex
	bodies []string
	ctypes []string
	heads  []http.Header
}

func newCapture(t *testing.T, status func(call int) int) *captureServer {
	t.Helper()
	c := &captureServer{}
	var calls atomic.Int64
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.bodies = append(c.bodies, string(body))
		c.ctypes = append(c.ctypes, r.Header.Get("Content-Type"))
		c.heads = append(c.heads, r.Header.Clone())
		c.mu.Unlock()
		code := 200
		if status != nil {
			code = status(int(calls.Add(1)))
		}
		w.WriteHeader(code)
	}))
	t.Cleanup(c.Server.Close)
	return c
}

func (c *captureServer) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.bodies)
}

func (c *captureServer) body(i int) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bodies[i]
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func itemAddedEvent(name, series string) activity.Event {
	payload, _ := json.Marshal(map[string]any{"name": name, "series_name": series})
	return activity.Event{Type: activity.TypeItemAdded, Severity: "info",
		Actor: "system", Target: name, Payload: payload, CreatedAt: time.Now().Unix()}
}

func TestWebhookRetryAndStats(t *testing.T) {
	svc, _ := openTestService(t)

	// 4xx: no retry, fail counted.
	bad := newCapture(t, func(int) int { return 404 })
	rec, err := svc.CreateWebhook(WebhookRecord{Name: "bad", URL: bad.URL, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.SendWebhookSync(rec, activity.TypeItemAdded, "t", "d"); err == nil {
		t.Fatal("404 should error")
	}
	if bad.count() != 1 {
		t.Fatalf("4xx requests = %d, want 1 (no retry)", bad.count())
	}

	// 5xx twice then success: retried, sent counted.
	flaky := newCapture(t, func(call int) int {
		if call < 3 {
			return 500
		}
		return 200
	})
	rec2, err := svc.CreateWebhook(WebhookRecord{Name: "flaky", URL: flaky.URL, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.SendWebhookSync(rec2, activity.TypeItemAdded, "t", "d"); err != nil {
		t.Fatal(err)
	}
	if flaky.count() != 3 {
		t.Fatalf("5xx requests = %d, want 3 attempts", flaky.count())
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(flaky.body(0)), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["Event"] != activity.TypeItemAdded || payload["Title"] != "t" ||
		payload["Description"] != "d" || payload["Date"] == "" || payload["type"] != activity.TypeItemAdded {
		t.Fatalf("payload = %v", payload)
	}

	recs, err := svc.ListWebhooks()
	if err != nil || len(recs) != 2 {
		t.Fatalf("list = %+v err=%v", recs, err)
	}
	if recs[0].FailCount != 1 || recs[0].SentCount != 0 || recs[0].LastStatus != 404 || recs[0].LastSentAt == 0 {
		t.Fatalf("bad stats = %+v", recs[0])
	}
	if recs[1].SentCount != 1 || recs[1].FailCount != 0 || recs[1].LastStatus != 200 {
		t.Fatalf("flaky stats = %+v", recs[1])
	}
}

func TestWebhookFormHeadersAndSocksProxy(t *testing.T) {
	svc, _ := openTestService(t)
	srv := newCapture(t, nil)
	rec, err := svc.CreateWebhook(WebhookRecord{
		Name: "form", URL: srv.URL, Format: FormatForm, Enabled: true,
		Headers: map[string]string{"X-Test": "yes"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.SendWebhookSync(rec, activity.TypeBackupCreated, "备份", "done"); err != nil {
		t.Fatal(err)
	}
	form, err := url.ParseQuery(srv.body(0))
	if err != nil || form.Get("Event") != activity.TypeBackupCreated || form.Get("Title") != "备份" {
		t.Fatalf("form body = %q err=%v", srv.body(0), err)
	}
	if !strings.HasPrefix(srv.ctypes[0], "application/x-www-form-urlencoded") {
		t.Fatalf("content-type = %s", srv.ctypes[0])
	}
	if srv.heads[0].Get("X-Test") != "yes" {
		t.Fatal("custom header missing")
	}

	// socks5 proxy: unsupported, error recorded in stats.
	rec.Proxy = "socks5://127.0.0.1:1080"
	if err := svc.SendWebhookSync(rec, activity.TypeBackupCreated, "t", "d"); err == nil ||
		!strings.Contains(err.Error(), "socks5") {
		t.Fatalf("socks5 err = %v", err)
	}
	recs, _ := svc.ListWebhooks()
	if recs[0].FailCount != 1 || recs[0].LastStatus != 0 {
		t.Fatalf("socks stats = %+v", recs[0])
	}
}

func TestSwitchOffBlocksWebhook(t *testing.T) {
	svc, _ := openTestService(t)
	srv := newCapture(t, nil)
	if _, err := svc.CreateWebhook(WebhookRecord{Name: "h", URL: srv.URL, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	// Registry default for item.added is on.
	if !svc.Switches(ChannelWebhook)[activity.TypeItemAdded] {
		t.Fatal("item.added switch should default on")
	}
	if err := svc.SetSwitch(ChannelWebhook, activity.TypeItemAdded, false); err != nil {
		t.Fatal(err)
	}
	svc.HandleActivity(itemAddedEvent("Ep1", "Show"))
	svc.FlushGroups()
	if srv.count() != 0 {
		t.Fatalf("switch off but sent %d", srv.count())
	}
	if err := svc.SetSwitch(ChannelWebhook, activity.TypeItemAdded, true); err != nil {
		t.Fatal(err)
	}
	svc.HandleActivity(itemAddedEvent("Ep1", "Show"))
	svc.FlushGroups()
	if srv.count() != 1 {
		t.Fatalf("switch on sent %d, want 1", srv.count())
	}
	// Validation.
	if err := svc.SetSwitch("sms", activity.TypeItemAdded, true); err == nil {
		t.Fatal("bad channel should error")
	}
	if err := svc.SetSwitch(ChannelWebhook, "bogus.event", true); err == nil {
		t.Fatal("unregistered event should error")
	}
}

func TestLegacyWebhookImportAndEventMapping(t *testing.T) {
	svc, st := openTestService(t)
	srv := newCapture(t, nil)
	legacy, _ := json.Marshal([]Webhook{{URL: srv.URL, Events: []string{EventLibraryNew}}})
	if err := st.SetSetting(SettingWebhooks, string(legacy)); err != nil {
		t.Fatal(err)
	}
	recs, err := svc.ListWebhooks()
	if err != nil || len(recs) != 1 {
		t.Fatalf("imported = %+v err=%v", recs, err)
	}
	if recs[0].Name != "Webhook 1" || recs[0].Format != FormatJSON || !recs[0].Enabled ||
		len(recs[0].Events) != 1 || recs[0].Events[0] != EventLibraryNew {
		t.Fatalf("imported record = %+v", recs[0])
	}
	if v, _ := st.GetSetting(SettingWebhooksMigrated); v != "1" {
		t.Fatal("migrated marker not set")
	}
	// No duplicate import on second read.
	if recs, _ = svc.ListWebhooks(); len(recs) != 1 {
		t.Fatalf("re-import duplicated: %d", len(recs))
	}
	// Legacy subscription library.new matches item.added.
	svc.HandleActivity(itemAddedEvent("Ep1", "Show"))
	svc.FlushGroups()
	if srv.count() != 1 {
		t.Fatalf("legacy-mapped send count = %d", srv.count())
	}
	// ...but not an unrelated type.
	svc.HandleActivity(activity.Event{Type: activity.TypeUserCreated, Severity: "info",
		Payload: json.RawMessage("{}"), CreatedAt: time.Now().Unix()})
	svc.FlushGroups()
	if srv.count() != 1 {
		t.Fatalf("unrelated event sent: %d", srv.count())
	}
}

func TestGroupBySeriesMerge(t *testing.T) {
	svc, _ := openTestService(t)
	srv := newCapture(t, nil)
	if _, err := svc.CreateWebhook(WebhookRecord{
		Name: "g", URL: srv.URL, Enabled: true, GroupBySeries: true,
	}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Ep1", "Ep2", "Ep3"} {
		svc.HandleActivity(itemAddedEvent(name, "Show"))
	}
	svc.HandleActivity(itemAddedEvent("Other1", "Other"))
	waitFor(t, "grouped sends", func() bool { return srv.count() == 2 })
	svc.FlushGroups()
	var counts []float64
	for i := 0; i < 2; i++ {
		var payload map[string]any
		if err := json.Unmarshal([]byte(srv.body(i)), &payload); err != nil {
			t.Fatal(err)
		}
		counts = append(counts, payload["count"].(float64))
	}
	if !((counts[0] == 3 && counts[1] == 1) || (counts[0] == 1 && counts[1] == 3)) {
		t.Fatalf("group counts = %v, want {3,1}", counts)
	}
}

func TestTelegramConfigCompatAndMask(t *testing.T) {
	svc, _ := openTestService(t)
	if err := svc.SetTelegram(Telegram{
		BotToken: "123456:abcdefwxyz", ChatIDs: []string{"111", "222"},
	}); err != nil {
		t.Fatal(err)
	}
	tg := svc.TelegramConfig()
	if tg.Enabled {
		t.Fatal("Enabled must stay as stored (false), never auto-enabled")
	}
	if tg.ChatID != "111" || len(tg.ChatIDList()) != 2 {
		t.Fatalf("chat ids = %+v", tg)
	}
	if tg.MaskToken() != "****wxyz" || MaskToken("") != "" || MaskToken("abc") != "****" {
		t.Fatalf("mask = %q", tg.MaskToken())
	}
	// Legacy single ChatID still reads back as a list.
	if err := svc.SetTelegram(Telegram{BotToken: "t", ChatID: "999", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	tg = svc.TelegramConfig()
	if len(tg.ChatIDs) != 1 || tg.ChatIDs[0] != "999" || !tg.Enabled {
		t.Fatalf("legacy chat id = %+v", tg)
	}
}

func TestTelegramCategoriesSeedSwitches(t *testing.T) {
	svc, _ := openTestService(t)
	if err := svc.SetTelegram(Telegram{
		BotToken: "t", ChatID: "1", Enabled: true,
		Categories: []string{"playback", EventBackupDone},
	}); err != nil {
		t.Fatal(err)
	}
	sw := svc.Switches(ChannelTelegram)
	if !sw[activity.TypePlaybackStart] || !sw[activity.TypePlaybackStop] ||
		!sw[activity.TypeBackupCreated] {
		t.Fatalf("seeded on-switches missing: %v", sw)
	}
	if sw[activity.TypeItemAdded] || sw[activity.TypeUserCreated] {
		t.Fatalf("uncovered events should seed off: %v", sw)
	}
	// User override after seeding sticks.
	if err := svc.SetSwitch(ChannelTelegram, activity.TypeItemAdded, true); err != nil {
		t.Fatal(err)
	}
	if !svc.Switches(ChannelTelegram)[activity.TypeItemAdded] {
		t.Fatal("override lost")
	}
}

// fakeClock is a mutex-guarded injectable clock.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) set(t time.Time) {
	c.mu.Lock()
	c.t = t
	c.mu.Unlock()
}

func telegramCapture(t *testing.T, svc *Service) *captureServer {
	t.Helper()
	srv := newCapture(t, nil)
	svc.telegramBase = srv.URL
	return srv
}

func TestTelegramQuietHoursSummary(t *testing.T) {
	svc, _ := openTestService(t)
	srv := telegramCapture(t, svc)
	clock := &fakeClock{t: time.Date(2026, 12, 23, 23, 30, 0, 0, time.UTC)}
	svc.now = clock.now
	if err := svc.SetTelegram(Telegram{
		BotToken: "tok", ChatID: "42", Enabled: true,
		QuietStart: "23:00", QuietEnd: "08:00", Timezone: "UTC",
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go svc.Start(ctx)

	svc.HandleActivity(itemAddedEvent("Ep1", "Show"))
	svc.HandleActivity(itemAddedEvent("Ep2", "Show"))
	time.Sleep(100 * time.Millisecond)
	if srv.count() != 0 {
		t.Fatalf("quiet hours sent %d messages", srv.count())
	}
	// Window ends: one summarized message.
	clock.set(time.Date(2026, 12, 24, 8, 1, 0, 0, time.UTC))
	waitFor(t, "quiet summary", func() bool { return srv.count() == 1 })
	var msg map[string]string
	if err := json.Unmarshal([]byte(srv.body(0)), &msg); err != nil {
		t.Fatal(err)
	}
	if msg["chat_id"] != "42" || !strings.Contains(msg["text"], "2 条") ||
		!strings.Contains(msg["text"], "Ep1") {
		t.Fatalf("summary message = %v", msg)
	}
}

func TestTelegramSummaryWindowMerge(t *testing.T) {
	svc, _ := openTestService(t)
	srv := telegramCapture(t, svc)
	clock := &fakeClock{t: time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)}
	svc.now = clock.now
	if err := svc.SetTelegram(Telegram{
		BotToken: "tok", ChatIDs: []string{"42", "43"}, Enabled: true,
		SummaryMinutes: 5,
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go svc.Start(ctx)

	for _, name := range []string{"Ep1", "Ep2", "Ep3"} {
		svc.HandleActivity(itemAddedEvent(name, "Show"))
	}
	time.Sleep(100 * time.Millisecond)
	if srv.count() != 0 {
		t.Fatalf("summary window sent early: %d", srv.count())
	}
	clock.set(clock.now().Add(6 * time.Minute))
	// One merged message per chat id.
	waitFor(t, "summary sends", func() bool { return srv.count() == 2 })
	var msg map[string]string
	if err := json.Unmarshal([]byte(srv.body(0)), &msg); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg["text"], "3 条") || !strings.Contains(msg["text"], "Ep2") {
		t.Fatalf("summary text = %q", msg["text"])
	}
}

func TestLegacyNotifyAndTest(t *testing.T) {
	svc, _ := openTestService(t)
	hookSrv := newCapture(t, nil)
	tgSrv := telegramCapture(t, svc)
	// Disabled webhook + disabled telegram: Test() is manual, hits both.
	if _, err := svc.CreateWebhook(WebhookRecord{
		Name: "h", URL: hookSrv.URL, Enabled: false,
		Events: []string{activity.TypeUserCreated},
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc.SetTelegram(Telegram{BotToken: "tok", ChatID: "42", Enabled: false}); err != nil {
		t.Fatal(err)
	}
	svc.Test()
	if hookSrv.count() != 1 || tgSrv.count() != 1 {
		t.Fatalf("test sends webhook=%d telegram=%d", hookSrv.count(), tgSrv.count())
	}
	var payload map[string]any
	json.Unmarshal([]byte(hookSrv.body(0)), &payload)
	if payload["Event"] != EventTest {
		t.Fatalf("test payload = %v", payload)
	}

	// Legacy Notify(backup.done) maps to backup.created for matching.
	if _, err := svc.CreateWebhook(WebhookRecord{
		Name: "b", URL: hookSrv.URL, Enabled: true,
		Events: []string{EventBackupDone},
	}); err != nil {
		t.Fatal(err)
	}
	svc.notifySync(EventBackupDone, "备份完成", "x")
	svc.FlushGroups()
	// First webhook is disabled + filter mismatch; second matches.
	if hookSrv.count() != 2 {
		t.Fatalf("legacy notify sends = %d, want 2 total", hookSrv.count())
	}
	json.Unmarshal([]byte(hookSrv.body(1)), &payload)
	if payload["Event"] != activity.TypeBackupCreated || payload["Title"] != "备份完成" {
		t.Fatalf("legacy payload = %v", payload)
	}
}
