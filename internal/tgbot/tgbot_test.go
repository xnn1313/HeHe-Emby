package tgbot

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"nova-server/internal/notify"
	"nova-server/internal/store"
)

type fakeTG struct {
	mu      sync.Mutex
	updates []map[string]any
	sent    []string
}

func (f *fakeTG) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/botTESTTOKEN/getUpdates", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		out := []map[string]any{}
		offset := int64(0)
		fmt.Sscanf(r.URL.Query().Get("offset"), "%d", &offset)
		for _, u := range f.updates {
			if int64(u["update_id"].(float64)) >= offset {
				out = append(out, u)
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": out})
	})
	mux.HandleFunc("/botTESTTOKEN/sendMessage", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Text string `json:"text"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.sent = append(f.sent, body.Text)
		f.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{}})
	})
	return mux
}

func (f *fakeTG) push(updateID, userID, chatID int64, text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updates = append(f.updates, map[string]any{
		"update_id": float64(updateID),
		"message": map[string]any{
			"message_id": float64(updateID),
			"from":       map[string]any{"id": float64(userID)},
			"chat":       map[string]any{"id": float64(chatID)},
			"text":       text,
		},
	})
}

func (f *fakeTG) sentTexts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.sent...)
}

func TestBotCommands(t *testing.T) {
	fake := &fakeTG{}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	t.Setenv("NOVA_TG_API_BASE", srv.URL)

	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	holder := store.NewHolder(st)
	n := notify.NewService(holder, nil)
	n.SetTelegram(notify.Telegram{BotToken: "TESTTOKEN", ChatID: "100", Enabled: true, BotEnabled: true, Whitelist: []string{"42"}})

	scanned := int64(-1)
	bot := New(holder, n, Deps{
		Status:    func() string { return "STATUS-OK" },
		Playing:   func() string { return "PLAYING-OK" },
		Libraries: func() string { return "LIBS-OK" },
		Tasks:     func() string { return "TASKS-OK" },
		Search:    func(q string) string { return "SEARCH:" + q },
		Users:     func() string { return "USERS-OK" },
		Scan:      func(id int64) (string, error) { scanned = id; return "added 1", nil },
		Backup:    func() (string, error) { return "b.zip", nil },
		Restart:   func() {},
	}, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go bot.Start(ctx)

	// Whitelisted user asks /status.
	fake.push(1, 42, 42, "/status")
	// Non-whitelisted stranger asks /status — must be ignored.
	fake.push(2, 999, 999, "/status")
	// Whitelisted /scan needs confirm.
	fake.push(3, 42, 42, "/scan 5")

	deadline := time.Now().Add(5 * time.Second)
	var texts []string
	for time.Now().Before(deadline) {
		texts = fake.sentTexts()
		if len(texts) >= 2 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if len(texts) != 2 {
		t.Fatalf("sent = %v", texts)
	}
	if texts[0] != "STATUS-OK" {
		t.Fatalf("first reply = %q", texts[0])
	}
	if !strings.Contains(texts[1], "/confirm ") {
		t.Fatalf("scan reply should ask confirm: %q", texts[1])
	}
	code := strings.TrimSpace(strings.Split(texts[1], "/confirm ")[1])
	code = strings.Fields(code)[0]
	fake.push(4, 42, 42, "/confirm "+code)
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		texts = fake.sentTexts()
		if len(texts) >= 3 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if len(texts) < 3 || !strings.Contains(texts[2], "扫库完成") {
		t.Fatalf("confirm reply = %v", texts)
	}
	if scanned != 5 {
		t.Fatalf("scanned library = %d", scanned)
	}
	// Bad confirm code.
	fake.push(5, 42, 42, "/confirm deadbeef")
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		texts = fake.sentTexts()
		if len(texts) >= 4 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if len(texts) < 4 || !strings.Contains(texts[3], "无效") {
		t.Fatalf("bad code reply = %v", texts)
	}
}
