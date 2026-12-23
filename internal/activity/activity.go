// Package activity is the unified event log (batch-0 foundation).
// Emit is non-blocking: events go through a buffered channel drained by
// a single writer goroutine; when the buffer is full the event is
// dropped and counted, never stalling the caller. Event type names
// follow the Nova style (auth.failed, library.scan_completed,
// user.created, playback.start, ...) so the later notification event
// catalog can be generated from the same registry.
package activity

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync/atomic"
	"time"

	"hehe-emby/internal/store"
)

// Well-known event types (registry; extend here, not ad hoc).
const (
	TypeAuthFailed        = "auth.failed"
	TypeLibraryScanDone   = "library.scan_completed"
	TypeUserCreated       = "user.created"
	TypeUserDisabled      = "user.disabled"
	TypeUserDeleted       = "user.deleted"
	TypeUserPolicyChanged = "user.policy_changed"
	TypePlaybackStart     = "playback.start"
)

// Severity levels.
const (
	SeverityInfo  = "info"
	SeverityWarn  = "warn"
	SeverityError = "error"
)

// Event is one activity record.
type Event struct {
	ID        int64           `json:"id"`
	Type      string          `json:"type"`
	Severity  string          `json:"severity"`
	Actor     string          `json:"actor"`
	Target    string          `json:"target"`
	Payload   json.RawMessage `json:"payload"`
	CreatedAt int64           `json:"created_at"`
}

// Service buffers and persists activity events.
type Service struct {
	holder  *store.Holder
	ch      chan Event
	dropped atomic.Int64
	log     *slog.Logger
}

// NewService builds the activity service (buffer 512).
func NewService(h *store.Holder, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{holder: h, ch: make(chan Event, 512), log: log}
}

// Emit queues one event without blocking. payload may be nil, a map,
// or any JSON-marshalable value. Returns false when dropped (buffer
// full); the drop is counted in Dropped.
func (s *Service) Emit(typ, severity, actor, target string, payload any) bool {
	if s == nil || typ == "" {
		return false
	}
	if severity == "" {
		severity = SeverityInfo
	}
	raw := json.RawMessage("{}")
	if payload != nil {
		if b, err := json.Marshal(payload); err == nil {
			raw = b
		}
	}
	ev := Event{Type: typ, Severity: severity, Actor: actor, Target: target,
		Payload: raw, CreatedAt: time.Now().Unix()}
	select {
	case s.ch <- ev:
		return true
	default:
		s.dropped.Add(1)
		return false
	}
}

// Dropped reports how many events were dropped on a full buffer.
func (s *Service) Dropped() int64 {
	if s == nil {
		return 0
	}
	return s.dropped.Load()
}

// Start drains the channel into the DB until ctx is done, then flushes
// whatever remains queued (best effort, bounded).
func (s *Service) Start(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			for {
				select {
				case ev := <-s.ch:
					s.insert(ev)
				default:
					return
				}
			}
		case ev := <-s.ch:
			s.insert(ev)
		}
	}
}

func (s *Service) insert(ev Event) {
	_, err := s.holder.Get().DB.Exec(
		`INSERT INTO activity_events(type, severity, actor, target, payload_json, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		ev.Type, ev.Severity, ev.Actor, ev.Target, string(ev.Payload), ev.CreatedAt)
	if err != nil {
		s.log.Warn("activity insert failed", "type", ev.Type, "err", err)
	}
}

// List returns events newest-first, filtered by type/severity when set.
func (s *Service) List(typ, severity string, limit, offset int) ([]Event, int64, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	where := ""
	args := []any{}
	if typ != "" {
		where += " WHERE type = ?"
		args = append(args, typ)
	}
	if severity != "" {
		if where == "" {
			where += " WHERE severity = ?"
		} else {
			where += " AND severity = ?"
		}
		args = append(args, severity)
	}
	db := s.holder.Get().DB
	var total int64
	if err := db.QueryRow(`SELECT COUNT(*) FROM activity_events`+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := db.Query(`SELECT id, type, severity, actor, target, payload_json, created_at
		FROM activity_events`+where+` ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?`,
		append(args, limit, offset)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []Event{}
	for rows.Next() {
		var ev Event
		var payload string
		if err := rows.Scan(&ev.ID, &ev.Type, &ev.Severity, &ev.Actor, &ev.Target, &payload, &ev.CreatedAt); err != nil {
			return nil, 0, err
		}
		if payload == "" {
			payload = "{}"
		}
		ev.Payload = json.RawMessage(payload)
		out = append(out, ev)
	}
	return out, total, rows.Err()
}
