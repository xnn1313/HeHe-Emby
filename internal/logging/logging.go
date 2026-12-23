// Package logging provides per-module slog loggers plus an in-memory ring
// buffer so the admin UI can view recent logs. Secrets must never be logged.
package logging

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"
)

// Entry is one buffered log record for the admin log view.
type Entry struct {
	Time    time.Time `json:"time"`
	Level   string    `json:"level"`
	Module  string    `json:"module"`
	Message string    `json:"message"`
}

// Manager owns per-module levels and the ring buffer.
type Manager struct {
	mu       sync.Mutex
	levels   map[string]*slog.LevelVar
	global   *slog.LevelVar
	ring     []Entry
	ringSize int
	file     *rotatingWriter
}

// New builds a Manager with the given global level and per-module overrides.
func New(global string, modules map[string]string) *Manager {
	m := &Manager{
		levels:   map[string]*slog.LevelVar{},
		global:   &slog.LevelVar{},
		ringSize: 1000,
	}
	m.global.Set(ParseLevel(global))
	for name, lvl := range modules {
		lv := &slog.LevelVar{}
		lv.Set(ParseLevel(lvl))
		m.levels[name] = lv
	}
	return m
}

// NewWithFile additionally writes logs to a rotating file (10 MB x 3).
func NewWithFile(global string, modules map[string]string, filePath string) (*Manager, error) {
	m := New(global, modules)
	if filePath != "" {
		w, err := newRotatingWriter(filePath, 10<<20, 3)
		if err != nil {
			return nil, err
		}
		m.file = w
	}
	return m, nil
}

// LogFilePath returns the log file path, or "" when file logging is off.
func (m *Manager) LogFilePath() string {
	if m.file == nil {
		return ""
	}
	return m.file.path
}

// ParseLevel converts a level name to slog.Level; unknown means info.
func ParseLevel(s string) slog.Level {
	switch strings.ToLower(s) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// Logger returns a logger tagged with the module name.
func (m *Manager) Logger(module string) *slog.Logger {
	m.mu.Lock()
	lv, ok := m.levels[module]
	if !ok {
		lv = m.global
	}
	m.mu.Unlock()
	var out io.Writer = os.Stdout
	if m.file != nil {
		out = io.MultiWriter(os.Stdout, m.file)
	}
	h := &ringHandler{base: slog.NewTextHandler(out, &slog.HandlerOptions{Level: lv}), mgr: m, module: module}
	return slog.New(h).With("module", module)
}

// Recent returns buffered entries, newest last, optionally filtered.
func (m *Manager) Recent(module, level string, limit int) []Entry {
	m.mu.Lock()
	defer m.mu.Unlock()
	if limit <= 0 || limit > len(m.ring) {
		limit = len(m.ring)
	}
	out := make([]Entry, 0, limit)
	for i := len(m.ring) - 1; i >= 0 && len(out) < limit; i-- {
		e := m.ring[i]
		if module != "" && e.Module != module {
			continue
		}
		if level != "" && !strings.EqualFold(e.Level, level) {
			continue
		}
		out = append(out, e)
	}
	// reverse to chronological order
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

type ringHandler struct {
	base   slog.Handler
	mgr    *Manager
	module string
}

func (h *ringHandler) Enabled(ctx context.Context, l slog.Level) bool {
	// Batch 7: module overrides apply at runtime even to loggers
	// created before the override existed.
	h.mgr.mu.Lock()
	lv, ok := h.mgr.levels[h.module]
	h.mgr.mu.Unlock()
	if ok {
		return l >= lv.Level()
	}
	return l >= h.mgr.global.Level()
}

func (h *ringHandler) Handle(ctx context.Context, r slog.Record) error {
	h.mgr.mu.Lock()
	h.mgr.ring = append(h.mgr.ring, Entry{
		Time:    r.Time,
		Level:   r.Level.String(),
		Module:  h.module,
		Message: r.Message,
	})
	if len(h.mgr.ring) > h.mgr.ringSize {
		h.mgr.ring = h.mgr.ring[len(h.mgr.ring)-h.mgr.ringSize:]
	}
	h.mgr.mu.Unlock()
	return h.base.Handle(ctx, r)
}

func (h *ringHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &ringHandler{base: h.base.WithAttrs(attrs), mgr: h.mgr, module: h.module}
}

func (h *ringHandler) WithGroup(name string) slog.Handler {
	return &ringHandler{base: h.base.WithGroup(name), mgr: h.mgr, module: h.module}
}
