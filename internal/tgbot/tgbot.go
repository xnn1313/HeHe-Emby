// Package tgbot implements Telegram admin commands via long polling:
// /status /playing /libraries /tasks /search /users /scan /backup
// /restart /help, with a whitelist and second-confirmation for
// destructive actions.
package tgbot

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"nova-server/internal/notify"
	"nova-server/internal/store"
)

// Deps are the command implementations wired by main.
type Deps struct {
	Status    func() string
	Playing   func() string
	Libraries func() string
	Tasks     func() string
	Search    func(query string) string
	Users     func() string
	Scan      func(libraryID int64) (string, error) // 0 = all
	Backup    func() (string, error)
	Restart   func()
}

// Bot is the Telegram command bot.
type Bot struct {
	holder *store.Holder
	notify *notify.Service
	deps   Deps
	http   *http.Client
	base   string // API base, overridable for tests
	log    *slog.Logger

	mu      sync.Mutex
	pending map[string]pendingAction // confirm code -> action
}

type pendingAction struct {
	kind      string // scan | backup | restart
	libraryID int64
	expires   time.Time
}

// New builds a bot. API base can be overridden with NOVA_TG_API_BASE.
func New(holder *store.Holder, n *notify.Service, deps Deps, log *slog.Logger) *Bot {
	if log == nil {
		log = slog.Default()
	}
	base := os.Getenv("NOVA_TG_API_BASE")
	if base == "" {
		base = "https://api.telegram.org"
	}
	return &Bot{
		holder: holder, notify: n, deps: deps,
		http: &http.Client{Timeout: 40 * time.Second},
		base: strings.TrimSuffix(base, "/"),
		log:  log, pending: map[string]pendingAction{},
	}
}

// Enabled reports whether the bot should run (settings).
func (b *Bot) Enabled() bool {
	tg := b.notify.TelegramConfig()
	return tg.BotEnabled && tg.BotToken != ""
}

// Start polls until ctx is done. Settings are re-read every cycle so
// toggling bot_enabled in the UI takes effect without a restart.
func (b *Bot) Start(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		if !b.Enabled() {
			select {
			case <-ctx.Done():
				return
			case <-time.After(10 * time.Second):
			}
			continue
		}
		b.pollOnce(ctx)
	}
}

func (b *Bot) pollOnce(ctx context.Context) {
	tg := b.notify.TelegramConfig()
	offset := b.offset()
	updates, err := b.getUpdates(ctx, tg.BotToken, offset)
	if err != nil {
		b.log.Warn("telegram getUpdates failed", "err", err)
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
		}
		return
	}
	for _, u := range updates {
		b.setOffset(u.UpdateID + 1)
		if u.Message != nil {
			b.handleMessage(tg, u.Message)
		}
	}
}

func (b *Bot) offset() int64 {
	v, _ := b.holder.Get().GetSetting("tg_update_offset")
	n, _ := strconv.ParseInt(v, 10, 64)
	return n
}

func (b *Bot) setOffset(n int64) {
	b.holder.Get().SetSetting("tg_update_offset", strconv.FormatInt(n, 10))
}

type update struct {
	UpdateID int64 `json:"update_id"`
	Message  *struct {
		MessageID int64 `json:"message_id"`
		From      struct {
			ID int64 `json:"id"`
		} `json:"from"`
		Chat struct {
			ID int64 `json:"id"`
		} `json:"chat"`
		Text string `json:"text"`
	} `json:"message"`
}

func (b *Bot) getUpdates(ctx context.Context, token string, offset int64) ([]update, error) {
	url := fmt.Sprintf("%s/bot%s/getUpdates?offset=%d&timeout=25", b.base, token, offset)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := b.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var body struct {
		OK     bool     `json:"ok"`
		Result []update `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, err
	}
	if !body.OK {
		return nil, fmt.Errorf("telegram api not ok (status %d)", resp.StatusCode)
	}
	return body.Result, nil
}

func (b *Bot) send(token string, chatID int64, text string) {
	payload, _ := json.Marshal(map[string]any{"chat_id": chatID, "text": text})
	resp, err := b.http.Post(fmt.Sprintf("%s/bot%s/sendMessage", b.base, token), "application/json", strings.NewReader(string(payload)))
	if err != nil {
		b.log.Warn("telegram send failed", "err", err)
		return
	}
	resp.Body.Close()
}

func (b *Bot) allowed(tg notify.Telegram, userID, chatID int64) bool {
	allow := map[string]bool{}
	if tg.ChatID != "" {
		allow[tg.ChatID] = true
	}
	for _, w := range tg.Whitelist {
		allow[strings.TrimSpace(w)] = true
	}
	return allow[strconv.FormatInt(userID, 10)] || allow[strconv.FormatInt(chatID, 10)]
}

const helpText = `命令：
/status 服务状态
/playing 正在播放
/libraries 媒体库
/tasks 计划任务
/search <关键词> 搜片
/users 用户
/scan [库ID] 扫库（需确认）
/backup 立即备份（需确认）
/restart 重启服务（需确认）
/help 帮助`

func (b *Bot) handleMessage(tg notify.Telegram, msg *struct {
	MessageID int64 `json:"message_id"`
	From      struct {
		ID int64 `json:"id"`
	} `json:"from"`
	Chat struct {
		ID int64 `json:"id"`
	} `json:"chat"`
	Text string `json:"text"`
}) {
	text := strings.TrimSpace(msg.Text)
	if !strings.HasPrefix(text, "/") {
		return
	}
	if !b.allowed(tg, msg.From.ID, msg.Chat.ID) {
		b.log.Warn("telegram command from non-whitelisted sender ignored", "user", msg.From.ID, "chat", msg.Chat.ID)
		return
	}
	fields := strings.Fields(text)
	cmd := strings.ToLower(fields[0])
	if i := strings.Index(cmd, "@"); i >= 0 {
		cmd = cmd[:i]
	}
	args := fields[1:]
	reply := ""
	switch cmd {
	case "/start", "/help":
		reply = helpText
	case "/status":
		reply = b.deps.Status()
	case "/playing":
		reply = b.deps.Playing()
	case "/libraries":
		reply = b.deps.Libraries()
	case "/tasks":
		reply = b.deps.Tasks()
	case "/users":
		reply = b.deps.Users()
	case "/search":
		if len(args) == 0 {
			reply = "用法：/search <关键词>"
		} else {
			reply = b.deps.Search(strings.Join(args, " "))
		}
	case "/scan":
		var libID int64
		if len(args) > 0 {
			libID, _ = strconv.ParseInt(args[0], 10, 64)
		}
		reply = b.askConfirm("scan", libID, fmt.Sprintf("确认扫库（库 %d，0=全部）？", libID))
	case "/backup":
		reply = b.askConfirm("backup", 0, "确认立即备份？")
	case "/restart":
		reply = b.askConfirm("restart", 0, "确认重启服务？")
	case "/confirm":
		if len(args) == 0 {
			reply = "用法：/confirm <确认码>"
		} else {
			reply = b.doConfirm(args[0])
		}
	default:
		reply = "未知命令。\n" + helpText
	}
	if reply != "" {
		b.send(tg.BotToken, msg.Chat.ID, reply)
	}
}

func (b *Bot) askConfirm(kind string, libraryID int64, prompt string) string {
	buf := make([]byte, 3)
	rand.Read(buf)
	code := hex.EncodeToString(buf)
	b.mu.Lock()
	b.pending[code] = pendingAction{kind: kind, libraryID: libraryID, expires: time.Now().Add(5 * time.Minute)}
	b.mu.Unlock()
	return prompt + "\n发送 /confirm " + code + " 执行（5 分钟内有效）"
}

func (b *Bot) doConfirm(code string) string {
	b.mu.Lock()
	act, ok := b.pending[code]
	if ok {
		delete(b.pending, code)
	}
	b.mu.Unlock()
	if !ok || time.Now().After(act.expires) {
		return "确认码无效或已过期"
	}
	switch act.kind {
	case "scan":
		msg, err := b.deps.Scan(act.libraryID)
		if err != nil {
			return "扫库失败：" + err.Error()
		}
		return "扫库完成：" + msg
	case "backup":
		msg, err := b.deps.Backup()
		if err != nil {
			return "备份失败：" + err.Error()
		}
		return "备份完成：" + msg
	case "restart":
		go func() {
			time.Sleep(500 * time.Millisecond)
			b.deps.Restart()
		}()
		return "正在重启…"
	}
	return "未知操作"
}
