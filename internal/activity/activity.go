// Package activity is the unified event log (batch-0 foundation, batch-5
// registry). Emit is non-blocking: events go through a buffered channel
// drained by a single writer goroutine; when the buffer is full the event
// is dropped and counted, never stalling the caller.
//
// Every event type must be registered in the catalog below (Registry).
// Emit of an unregistered type is refused (logged, not queued); EmitE
// surfaces that as an error. The notify package derives its per-channel
// switches and defaults from the same registry.
package activity

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"hehe-emby/internal/store"
)

// Registered event types (batch 5 catalog). Extend the registry, not ad hoc.
const (
	TypeAuthLoginSuccess = "auth.login_success"
	TypeAuthLoginFailed  = "auth.login_failed"
	TypeAuthLogout       = "auth.logout"

	TypeUserCreated         = "user.created"
	TypeUserUpdated         = "user.updated"
	TypeUserDeleted         = "user.deleted"
	TypeUserPasswordChanged = "user.password_changed"

	TypeLibraryCreated       = "library.created"
	TypeLibraryUpdated       = "library.updated"
	TypeLibraryDeleted       = "library.deleted"
	TypeLibraryScanStarted   = "library.scan_started"
	TypeLibraryScanCompleted = "library.scan_completed"
	TypeLibraryScanFailed    = "library.scan_failed"

	TypeItemAdded      = "item.added"
	TypeItemUpdated    = "item.updated"
	TypeItemDeleted    = "item.deleted"
	TypeItemIdentified = "item.identified"

	TypeMetadataScrapeFailed = "metadata.scrape_failed"
	TypeMetadataUnmatched    = "metadata.unmatched"

	TypePlaybackStart = "playback.start"
	TypePlaybackStop  = "playback.stop"

	TypePluginInstalled   = "plugin.installed"
	TypePluginUpdated     = "plugin.updated"
	TypePluginUninstalled = "plugin.uninstalled"
	TypePluginError       = "plugin.error"

	TypeBackupCreated  = "backup.created"
	TypeBackupRestored = "backup.restored"
	TypeBackupFailed   = "backup.failed"

	TypeSystemStarted         = "system.started"
	TypeSystemRestart         = "system.restart"
	TypeSystemUpdateAvailable = "system.update_available"

	TypeRateLimitBlocked = "ratelimit.blocked"
	TypeRatelimitBlocked = TypeRateLimitBlocked
)

// Legacy aliases kept for existing call sites. TypeAuthFailed now writes
// the canonical auth.login_failed; disable/policy changes fold into
// user.updated (distinguish via payload). Historical rows stored under
// the old names (auth.failed, user.disabled, user.policy_changed) are
// matched by List/ListCursor when querying the canonical type.
const (
	TypeAuthFailed        = TypeAuthLoginFailed
	TypeUserDisabled      = TypeUserUpdated
	TypeUserPolicyChanged = TypeUserUpdated
	TypeLibraryScanDone   = TypeLibraryScanCompleted
)

// Severity levels.
const (
	SeverityInfo  = "info"
	SeverityWarn  = "warn"
	SeverityError = "error"
)

// Definition is one registered event type: display name, default
// severity, whether notifications default on, and the payload fields
// producers are expected to fill (documentation/UI hint, not enforced).
type Definition struct {
	Key           string   `json:"key"`
	Name          string   `json:"name"`
	Severity      string   `json:"severity"`
	Notify        bool     `json:"notify"`
	PayloadFields []string `json:"payload_fields"`
}

var registry = []Definition{
	{TypeAuthLoginSuccess, "登录成功", SeverityInfo, false, []string{"user_id", "ip", "client"}},
	{TypeAuthLoginFailed, "登录失败", SeverityWarn, true, []string{"username", "ip", "client", "reason"}},
	{TypeAuthLogout, "退出登录", SeverityInfo, false, []string{"user_id", "ip", "client"}},

	{TypeUserCreated, "用户创建", SeverityInfo, true, []string{"user_id", "is_admin"}},
	{TypeUserUpdated, "用户更新", SeverityInfo, false, []string{"user_id", "changes"}},
	{TypeUserDeleted, "用户删除", SeverityWarn, true, []string{"user_id"}},
	{TypeUserPasswordChanged, "用户改密", SeverityWarn, true, []string{"user_id"}},

	{TypeLibraryCreated, "媒体库创建", SeverityInfo, true, []string{"library_id", "name"}},
	{TypeLibraryUpdated, "媒体库更新", SeverityInfo, false, []string{"library_id", "name", "changes"}},
	{TypeLibraryDeleted, "媒体库删除", SeverityWarn, true, []string{"library_id", "name"}},
	{TypeLibraryScanStarted, "媒体库扫描开始", SeverityInfo, false, []string{"library_id", "name"}},
	{TypeLibraryScanCompleted, "媒体库扫描完成", SeverityInfo, true, []string{"library_id", "name", "added", "updated", "removed"}},
	{TypeLibraryScanFailed, "媒体库扫描失败", SeverityError, true, []string{"library_id", "name", "error"}},

	{TypeItemAdded, "条目新增", SeverityInfo, true, []string{"item_id", "name", "series_name", "library_id", "path"}},
	{TypeItemUpdated, "条目更新", SeverityInfo, false, []string{"item_id", "name", "series_name", "library_id"}},
	{TypeItemDeleted, "条目删除", SeverityWarn, false, []string{"item_id", "name", "series_name", "library_id", "path"}},
	{TypeItemIdentified, "条目识别", SeverityInfo, false, []string{"item_id", "name", "provider", "provider_id"}},

	{TypeMetadataScrapeFailed, "刮削失败", SeverityWarn, true, []string{"item_id", "name", "provider", "error"}},
	{TypeMetadataUnmatched, "刮削未匹配", SeverityWarn, false, []string{"item_id", "name", "path"}},

	{TypePlaybackStart, "开始播放", SeverityInfo, true, []string{"user_id", "item_id", "name", "client"}},
	{TypePlaybackStop, "播放结束", SeverityInfo, false, []string{"user_id", "item_id", "name", "position_ticks"}},

	{TypePluginInstalled, "插件安装", SeverityInfo, true, []string{"plugin_id", "name", "version"}},
	{TypePluginUpdated, "插件更新", SeverityInfo, true, []string{"plugin_id", "name", "version"}},
	{TypePluginUninstalled, "插件卸载", SeverityInfo, true, []string{"plugin_id", "name"}},
	{TypePluginError, "插件错误", SeverityError, true, []string{"plugin_id", "name", "error"}},

	{TypeBackupCreated, "备份完成", SeverityInfo, true, []string{"name", "size"}},
	{TypeBackupRestored, "备份恢复", SeverityWarn, true, []string{"name"}},
	{TypeBackupFailed, "备份失败", SeverityError, true, []string{"name", "error"}},

	{TypeSystemStarted, "系统启动", SeverityInfo, true, []string{"version"}},
	{TypeSystemRestart, "系统重启", SeverityWarn, true, []string{"version", "reason"}},
	{TypeSystemUpdateAvailable, "系统有新版本", SeverityInfo, true, []string{"version", "current_version"}},

	{TypeRateLimitBlocked, "限流拦截", SeverityWarn, true, []string{"ip", "path", "limit"}},
}

var registryByKey = func() map[string]Definition {
	m := make(map[string]Definition, len(registry))
	for _, d := range registry {
		m[d.Key] = d
	}
	return m
}()

// Registry returns a copy of the full event catalog, in catalog order.
func Registry() []Definition {
	out := make([]Definition, len(registry))
	for i, d := range registry {
		d.PayloadFields = append([]string(nil), d.PayloadFields...)
		out[i] = d
	}
	return out
}

// Lookup returns the definition for a registered event type.
func Lookup(key string) (Definition, bool) {
	d, ok := registryByKey[key]
	if ok {
		d.PayloadFields = append([]string(nil), d.PayloadFields...)
	}
	return d, ok
}

// legacyStoredTypes maps a canonical type to the pre-registry names its
// historical rows may be stored under.
var legacyStoredTypes = map[string][]string{
	TypeAuthLoginFailed: {"auth.failed"},
	TypeUserUpdated:     {"user.disabled", "user.policy_changed"},
}

// typeMatchSet expands a query type to every stored name it should
// match: the canonical type plus its legacy names. Querying by a legacy
// name resolves to the same set.
func typeMatchSet(typ string) []string {
	if legacy, ok := legacyStoredTypes[typ]; ok {
		return append([]string{typ}, legacy...)
	}
	for canonical, legacy := range legacyStoredTypes {
		for _, l := range legacy {
			if l == typ {
				return append([]string{canonical}, legacy...)
			}
		}
	}
	return []string{typ}
}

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

	// OnEvent, when set, is called from the writer goroutine after an
	// event row is inserted (ev.ID populated). It must not block for
	// long — the notify service dispatches asynchronously from here.
	OnEvent func(Event)
}

// NewService builds the activity service (buffer 512).
func NewService(h *store.Holder, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{holder: h, ch: make(chan Event, 512), log: log}
}

// Emit queues one event without blocking. payload may be nil, a map, or
// any JSON-marshalable value. An empty severity takes the registry
// default for the type. Returns false when the type is unregistered
// (logged as an error, never queued) or the buffer is full (counted in
// Dropped).
func (s *Service) Emit(typ, severity, actor, target string, payload any) bool {
	return s.EmitE(typ, severity, actor, target, payload) == nil
}

// EmitE is Emit with the refusal reason returned: unregistered type or
// a full buffer.
func (s *Service) EmitE(typ, severity, actor, target string, payload any) error {
	if s == nil {
		return fmt.Errorf("activity: nil service")
	}
	def, ok := registryByKey[typ]
	if !ok {
		s.log.Error("activity emit unregistered type refused", "type", typ)
		return fmt.Errorf("activity: unregistered event type %q", typ)
	}
	if severity == "" {
		severity = def.Severity
	}
	raw := json.RawMessage("{}")
	if payload != nil {
		if b, err := json.Marshal(payload); err == nil {
			raw = b
		} else {
			s.log.Warn("activity payload marshal failed", "type", typ, "err", err)
		}
	}
	ev := Event{Type: typ, Severity: severity, Actor: actor, Target: target,
		Payload: raw, CreatedAt: time.Now().Unix()}
	select {
	case s.ch <- ev:
		return nil
	default:
		s.dropped.Add(1)
		return fmt.Errorf("activity: buffer full, event dropped (type %s)", typ)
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
	id, err := s.holder.Get().DB.Insert(
		`INSERT INTO activity_events(type, severity, actor, target, payload_json, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		ev.Type, ev.Severity, ev.Actor, ev.Target, string(ev.Payload), ev.CreatedAt)
	if err != nil {
		s.log.Warn("activity insert failed", "type", ev.Type, "err", err)
		return
	}
	ev.ID = id
	if s.OnEvent != nil {
		func() {
			defer func() {
				if r := recover(); r != nil {
					s.log.Error("activity OnEvent panic", "type", ev.Type, "panic", r)
				}
			}()
			s.OnEvent(ev)
		}()
	}
}

// filterWhere builds the WHERE clause for type/severity filters. The
// type filter matches legacy stored names too (see typeMatchSet).
func filterWhere(typ, severity string) (string, []any) {
	var conds []string
	var args []any
	if typ != "" {
		set := typeMatchSet(typ)
		ph := make([]string, len(set))
		for i, t := range set {
			ph[i] = "?"
			args = append(args, t)
		}
		conds = append(conds, "type IN ("+strings.Join(ph, ", ")+")")
	}
	if severity != "" {
		conds = append(conds, "severity = ?")
		args = append(args, severity)
	}
	if len(conds) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

func scanEvents(rows interface {
	Next() bool
	Scan(...any) error
	Err() error
}) ([]Event, error) {
	out := []Event{}
	for rows.Next() {
		var ev Event
		var payload string
		if err := rows.Scan(&ev.ID, &ev.Type, &ev.Severity, &ev.Actor, &ev.Target, &payload, &ev.CreatedAt); err != nil {
			return nil, err
		}
		if payload == "" {
			payload = "{}"
		}
		ev.Payload = json.RawMessage(payload)
		out = append(out, ev)
	}
	return out, rows.Err()
}

const eventColumns = `id, type, severity, actor, target, payload_json, created_at`

// List returns events newest-first, filtered by type/severity when set.
// Querying a canonical type also matches its legacy stored names.
func (s *Service) List(typ, severity string, limit, offset int) ([]Event, int64, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	where, args := filterWhere(typ, severity)
	db := s.holder.Get().DB
	var total int64
	if err := db.QueryRow(`SELECT COUNT(*) FROM activity_events`+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := db.Query(`SELECT `+eventColumns+`
		FROM activity_events`+where+` ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?`,
		append(args, limit, offset)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out, err := scanEvents(rows)
	return out, total, err
}

// ListCursor pages events newest-first by id cursor: pass cursor=0 for
// the first page, then the returned nextCursor for each following page
// (rows with id < cursor). nextCursor is the last row's id, or 0 when
// the page was not full (no more rows). total counts all rows matching
// the type/severity filter, ignoring the cursor. Legacy stored names
// match their canonical type, as in List.
func (s *Service) ListCursor(typ, severity string, cursor int64, limit int) ([]Event, int64, int64, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	where, args := filterWhere(typ, severity)
	db := s.holder.Get().DB
	var total int64
	if err := db.QueryRow(`SELECT COUNT(*) FROM activity_events`+where, args...).Scan(&total); err != nil {
		return nil, 0, 0, err
	}
	if cursor > 0 {
		if where == "" {
			where = " WHERE id < ?"
		} else {
			where += " AND id < ?"
		}
		args = append(args, cursor)
	}
	rows, err := db.Query(`SELECT `+eventColumns+`
		FROM activity_events`+where+` ORDER BY id DESC LIMIT ?`,
		append(args, limit)...)
	if err != nil {
		return nil, 0, 0, err
	}
	defer rows.Close()
	out, err := scanEvents(rows)
	if err != nil {
		return nil, 0, 0, err
	}
	var next int64
	if len(out) == limit {
		next = out[len(out)-1].ID
	}
	return out, next, total, nil
}
