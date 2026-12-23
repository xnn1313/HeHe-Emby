package notify

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
)

// queuedMessage is one telegram notification held back by quiet hours
// or a summary window.
type queuedMessage struct {
	eventType   string
	title       string
	description string
	at          time.Time
}

type summaryBuffer struct {
	messages []queuedMessage
	deadline time.Time
}

// queueTelegram routes one message through quiet hours and the summary
// window. Outside both, it sends immediately (async).
func (s *Service) queueTelegram(tg Telegram, eventType, title, description string) {
	msg := queuedMessage{eventType: eventType, title: title, description: description, at: s.now()}
	if inQuietHours(tg, s.now()) {
		s.tgMu.Lock()
		s.quietQueue = append(s.quietQueue, msg)
		s.tgMu.Unlock()
		return
	}
	if tg.SummaryMinutes > 0 {
		s.tgMu.Lock()
		buf, ok := s.summaries[eventType]
		if !ok {
			buf = &summaryBuffer{deadline: s.now().Add(time.Duration(tg.SummaryMinutes) * time.Minute)}
			s.summaries[eventType] = buf
		}
		buf.messages = append(buf.messages, msg)
		s.tgMu.Unlock()
		return
	}
	go func() {
		if err := s.sendTelegramText(tg, title+"\n"+description); err != nil {
			s.log.Warn("telegram send failed", "err", err)
		}
	}()
}

// flushTelegramQueues is the Start loop body: once quiet hours end,
// the held messages go out as one summary; summary buffers whose
// window elapsed go out merged per event type. Messages that became
// due during quiet hours stay held until the window ends.
func (s *Service) flushTelegramQueues() {
	tg := s.TelegramConfig()
	if tg.BotToken == "" || len(tg.ChatIDList()) == 0 {
		return
	}
	if inQuietHours(tg, s.now()) {
		return
	}
	now := s.now()
	s.tgMu.Lock()
	quiet := s.quietQueue
	s.quietQueue = nil
	var due [][]queuedMessage
	for eventType, buf := range s.summaries {
		if !now.Before(buf.deadline) {
			due = append(due, buf.messages)
			delete(s.summaries, eventType)
		}
	}
	s.tgMu.Unlock()

	if len(quiet) > 0 {
		text := summarizeMessages(fmt.Sprintf("免打扰期间 %d 条通知", len(quiet)), quiet)
		if err := s.sendTelegramText(tg, text); err != nil {
			s.log.Warn("telegram quiet summary failed", "err", err)
		}
	}
	// Deterministic order for multiple due summaries.
	sort.Slice(due, func(i, j int) bool {
		return due[i][0].eventType < due[j][0].eventType
	})
	for _, messages := range due {
		text := summarizeMessages(
			fmt.Sprintf("%s（%d 条）", messages[0].title, len(messages)), messages)
		if err := s.sendTelegramText(tg, text); err != nil {
			s.log.Warn("telegram summary failed", "err", err)
		}
	}
}

// summarizeMessages renders a merged message: header plus up to 10
// sample lines.
func summarizeMessages(header string, messages []queuedMessage) string {
	var b strings.Builder
	b.WriteString(header)
	shown := len(messages)
	if shown > 10 {
		shown = 10
	}
	for _, m := range messages[:shown] {
		b.WriteString("\n· ")
		b.WriteString(m.title)
		if m.description != "" {
			b.WriteString(" — ")
			b.WriteString(m.description)
		}
	}
	if len(messages) > shown {
		fmt.Fprintf(&b, "\n…等共 %d 条", len(messages))
	}
	return b.String()
}

// SendTelegramSync sends text to every configured chat synchronously,
// ignoring enabled/quiet/switches (manual test path). Returns the
// first error after trying all chats.
func (s *Service) SendTelegramSync(text string) error {
	tg := s.TelegramConfig()
	if tg.BotToken == "" {
		return fmt.Errorf("notify: telegram bot token not configured")
	}
	if len(tg.ChatIDList()) == 0 {
		return fmt.Errorf("notify: telegram chat id not configured")
	}
	return s.sendTelegramText(tg, text)
}

func (s *Service) sendTelegramText(tg Telegram, text string) error {
	client, err := s.clientForProxy(tg.Proxy)
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf("%s/bot%s/sendMessage", strings.TrimRight(s.telegramBase, "/"), tg.BotToken)
	var firstErr error
	for _, chatID := range tg.ChatIDList() {
		body, _ := json.Marshal(map[string]string{"chat_id": chatID, "text": text})
		resp, err := client.Post(endpoint, "application/json", bytes.NewReader(body))
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if resp.StatusCode != 200 && firstErr == nil {
			firstErr = fmt.Errorf("notify: telegram returned %d", resp.StatusCode)
		}
	}
	return firstErr
}

// inQuietHours reports whether now (converted into the configured
// timezone; local when unset/invalid) falls in [quiet_start,
// quiet_end), wrapping midnight when start > end.
func inQuietHours(tg Telegram, now time.Time) bool {
	if tg.QuietStart == "" || tg.QuietEnd == "" {
		return false
	}
	loc := time.Local
	if tg.Timezone != "" {
		if l, err := time.LoadLocation(tg.Timezone); err == nil {
			loc = l
		}
	}
	cur := now.In(loc).Format("15:04")
	if tg.QuietStart <= tg.QuietEnd {
		return cur >= tg.QuietStart && cur < tg.QuietEnd
	}
	return cur >= tg.QuietStart || cur < tg.QuietEnd
}
