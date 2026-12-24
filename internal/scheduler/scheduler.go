// Package scheduler runs periodic maintenance tasks (scan, scrape, probe,
// backup, db optimize, cache cleanup) with run history.
//
// Batch 5: tasks may carry explicit triggers (interval / daily / weekly /
// startup, optionally bounded by a daily time window) plus per-kind
// options. A task with no triggers keeps the legacy semantics: it runs
// when next_run_at passes and next_run_at advances by interval_minutes.
package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"hehe-emby/internal/settings"
	"hehe-emby/internal/store"
)

// Task kinds.
const (
	KindScan         = "scan"
	KindScrape       = "scrape"
	KindProbe        = "probe"
	KindBackup       = "backup"
	KindDBOptimize   = "db_optimize"
	KindCacheCleanup = "cache_cleanup"
	KindCover        = "cover"
	KindChart        = "chart"
)

// Trigger kinds.
const (
	TriggerInterval = "interval"
	TriggerDaily    = "daily"
	TriggerWeekly   = "weekly"
	TriggerStartup  = "startup"
)

// Task origins. Builtin tasks are seeded by SeedDefaults and cannot be
// deleted (they can be edited/disabled).
const (
	OriginBuiltin = "builtin"
	OriginUser    = "user"
)

// Trigger is one firing rule of a task.
//
//   - interval: every IntervalMinutes, driven by next_run_at.
//   - daily: at TimeOfDay ("HH:MM", local time) every day.
//   - weekly: at TimeOfDay on Weekdays (1=Monday .. 7=Sunday).
//   - startup: once per process, on the first tick after Start.
//
// WindowStart/WindowEnd ("HH:MM", both or neither) bound daily/weekly
// triggers: outside the window the run is deferred, and once the window
// opens a missed occurrence is caught up once. A window with
// start > end wraps past midnight; start == end means the whole day.
type Trigger struct {
	Kind            string `json:"kind"`
	IntervalMinutes int64  `json:"interval_minutes,omitempty"`
	TimeOfDay       string `json:"time_of_day,omitempty"`
	Weekdays        []int  `json:"weekdays,omitempty"`
	WindowStart     string `json:"window_start,omitempty"`
	WindowEnd       string `json:"window_end,omitempty"`
}

// Task is one scheduled job. Triggers empty means legacy interval
// semantics (IntervalMinutes + NextRunAt). Options is a per-kind JSON
// object validated by ValidateOptions.
type Task struct {
	ID              int64           `json:"id"`
	Name            string          `json:"name"`
	Kind            string          `json:"kind"`
	LibraryID       int64           `json:"library_id"`
	IntervalMinutes int64           `json:"interval_minutes"`
	Enabled         bool            `json:"enabled"`
	LastRunAt       int64           `json:"last_run_at"`
	NextRunAt       int64           `json:"next_run_at"`
	CreatedAt       int64           `json:"created_at"`
	Triggers        []Trigger       `json:"triggers"`
	Options         json.RawMessage `json:"options"`
	Category        string          `json:"category"`
	Origin          string          `json:"origin"`
}

// Run is one execution record. TriggerKind records what fired the run:
// manual | interval | daily | weekly | startup | legacy.
type Run struct {
	ID              int64  `json:"id"`
	TaskID          int64  `json:"task_id"`
	StartedAt       int64  `json:"started_at"`
	FinishedAt      int64  `json:"finished_at"`
	Status          string `json:"status"` // running | done | failed | cancelled
	Message         string `json:"message"`
	Progress        int    `json:"progress"` // 0-100
	CancelRequested bool   `json:"cancel_requested"`
	TriggerKind     string `json:"trigger_kind"`
}

// Handler executes one task kind; returns a human summary. ctx is
// cancelled by CancelRun; progress reports 0-100 (clamped, persisted).
type Handler func(ctx context.Context, kind string, libraryID int64, progress func(int)) (string, error)

type optionsCtxKey struct{}

// OptionsFromContext returns the running task's options JSON.
func OptionsFromContext(ctx context.Context) json.RawMessage {
	if v, ok := ctx.Value(optionsCtxKey{}).(json.RawMessage); ok {
		return v
	}
	return nil
}

// ErrAlreadyRunning is returned when a task already has a live run.
var ErrAlreadyRunning = errors.New("task already running")

// ErrBuiltinTask is returned when deleting a builtin (seeded) task.
var ErrBuiltinTask = errors.New("builtin task cannot be deleted")

// registryEntry is one live run in the task registry (batch-0
// foundation shared by console/scrape/cover batch jobs).
type registryEntry struct {
	taskID   int64
	cancel   context.CancelFunc
	progress atomic.Int64
}

// Service is the scheduler.
type Service struct {
	holder  *store.Holder
	handler Handler
	log     *slog.Logger
	// now is the injectable clock (tests substitute a fake).
	now func() time.Time

	mu          sync.Mutex
	live        map[int64]*registryEntry // runID -> entry
	byTask      map[int64]int64          // taskID -> runID
	startedAt   time.Time                // process start (Start or first tick)
	startupDone map[int64]bool           // taskID -> startup trigger already fired this process
}

// NewService builds a scheduler.
func NewService(h *store.Holder, handler Handler, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{
		holder: h, handler: handler, log: log, now: time.Now,
		live: map[int64]*registryEntry{}, byTask: map[int64]int64{},
		startupDone: map[int64]bool{},
	}
}

func (s *Service) db() *store.DB { return s.holder.Get().DB }

// --- validation -----------------------------------------------------------

// parseHHMM parses a strict "HH:MM" time of day.
func parseHHMM(v string) (hour, minute int, ok bool) {
	if len(v) != 5 || v[2] != ':' {
		return 0, 0, false
	}
	d := func(c byte) (int, bool) {
		if c < '0' || c > '9' {
			return 0, false
		}
		return int(c - '0'), true
	}
	h1, ok1 := d(v[0])
	h2, ok2 := d(v[1])
	m1, ok3 := d(v[3])
	m2, ok4 := d(v[4])
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return 0, 0, false
	}
	hour, minute = h1*10+h2, m1*10+m2
	if hour > 23 || minute > 59 {
		return 0, 0, false
	}
	return hour, minute, true
}

// ValidateTriggers checks a trigger list. An empty list is valid (legacy
// interval semantics).
func ValidateTriggers(triggers []Trigger) error {
	for i, tr := range triggers {
		switch tr.Kind {
		case TriggerInterval:
			if tr.IntervalMinutes < 1 {
				return fmt.Errorf("triggers[%d]: interval_minutes must be >= 1", i)
			}
		case TriggerDaily:
			if _, _, ok := parseHHMM(tr.TimeOfDay); !ok {
				return fmt.Errorf("triggers[%d]: time_of_day must be HH:MM", i)
			}
		case TriggerWeekly:
			if len(tr.Weekdays) == 0 {
				return fmt.Errorf("triggers[%d]: weekdays must not be empty", i)
			}
			for _, wd := range tr.Weekdays {
				if wd < 1 || wd > 7 {
					return fmt.Errorf("triggers[%d]: weekday %d out of range 1-7", i, wd)
				}
			}
			if _, _, ok := parseHHMM(tr.TimeOfDay); !ok {
				return fmt.Errorf("triggers[%d]: time_of_day must be HH:MM", i)
			}
		case TriggerStartup:
			// no parameters
		default:
			return fmt.Errorf("triggers[%d]: unknown trigger kind %q", i, tr.Kind)
		}
		if (tr.WindowStart == "") != (tr.WindowEnd == "") {
			return fmt.Errorf("triggers[%d]: window_start and window_end must be set together", i)
		}
		if tr.WindowStart != "" {
			if _, _, ok := parseHHMM(tr.WindowStart); !ok {
				return fmt.Errorf("triggers[%d]: window_start must be HH:MM", i)
			}
			if _, _, ok := parseHHMM(tr.WindowEnd); !ok {
				return fmt.Errorf("triggers[%d]: window_end must be HH:MM", i)
			}
		}
	}
	return nil
}

// ValidateOptions checks the per-kind options object. Empty / null means
// no options. Unknown keys are rejected.
//
//   - scan/scrape/probe: {library_id >= 0, mode: ""|quick|full}
//   - backup: {keep >= 0, include_metadata bool}
//   - db_optimize/cache_cleanup: {} only
func ValidateOptions(kind string, options json.RawMessage) error {
	opts, err := decodeOptions(options)
	if err != nil {
		return err
	}
	intOpt := func(key string) error {
		raw, ok := opts[key]
		if !ok {
			return nil
		}
		var v int64
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("options.%s must be an integer", key)
		}
		if v < 0 {
			return fmt.Errorf("options.%s must be >= 0", key)
		}
		return nil
	}
	switch kind {
	case KindScan, KindScrape, KindProbe:
		for key := range opts {
			if key != "library_id" && key != "mode" {
				return fmt.Errorf("options: unknown key %q for kind %q", key, kind)
			}
		}
		if err := intOpt("library_id"); err != nil {
			return err
		}
		if raw, ok := opts["mode"]; ok {
			var mode string
			if err := json.Unmarshal(raw, &mode); err != nil {
				return fmt.Errorf("options.mode must be a string")
			}
			switch mode {
			case "", "quick", "full":
			default:
				return fmt.Errorf("options.mode must be \"\", \"quick\" or \"full\"")
			}
		}
	case KindBackup:
		for key := range opts {
			if key != "keep" && key != "include_metadata" {
				return fmt.Errorf("options: unknown key %q for kind %q", key, kind)
			}
		}
		if err := intOpt("keep"); err != nil {
			return err
		}
		if raw, ok := opts["include_metadata"]; ok {
			var v bool
			if err := json.Unmarshal(raw, &v); err != nil {
				return fmt.Errorf("options.include_metadata must be a boolean")
			}
		}
	case KindCover:
		for key := range opts {
			if key != "library_ids" && key != "force" && key != "apply" {
				return fmt.Errorf("options: unknown key %q for kind %q", key, kind)
			}
		}
		if raw, ok := opts["library_ids"]; ok {
			var ids []int64
			if err := json.Unmarshal(raw, &ids); err != nil {
				return fmt.Errorf("options.library_ids must be an integer array")
			}
		}
		if raw, ok := opts["force"]; ok {
			var v bool
			if err := json.Unmarshal(raw, &v); err != nil {
				return fmt.Errorf("options.force must be a boolean")
			}
		}
		if raw, ok := opts["apply"]; ok {
			var v bool
			if err := json.Unmarshal(raw, &v); err != nil {
				return fmt.Errorf("options.apply must be a boolean")
			}
		}
	case KindDBOptimize, KindCacheCleanup, KindChart:
		for key := range opts {
			return fmt.Errorf("options: unknown key %q for kind %q", key, kind)
		}
	default:
		return fmt.Errorf("unknown task kind %q", kind)
	}
	return nil
}

func decodeOptions(options json.RawMessage) (map[string]json.RawMessage, error) {
	if len(options) == 0 || string(options) == "null" {
		return map[string]json.RawMessage{}, nil
	}
	var opts map[string]json.RawMessage
	if err := json.Unmarshal(options, &opts); err != nil {
		return nil, fmt.Errorf("options must be a JSON object")
	}
	if opts == nil {
		opts = map[string]json.RawMessage{}
	}
	return opts, nil
}

// normalizeOptions returns "{}" for empty/null options.
func normalizeOptions(options json.RawMessage) json.RawMessage {
	if len(options) == 0 || string(options) == "null" {
		return json.RawMessage("{}")
	}
	return options
}

// --- next-run computation -------------------------------------------------

// ComputeNext returns the next scheduled run time (unix seconds) strictly
// after from, or 0 when no trigger produces one (empty list, or only
// startup triggers, which do not use next_run_at).
//
//   - interval: from + interval_minutes
//   - daily/weekly: the next future occurrence of time_of_day (in
//     from's location)
//   - startup: contributes nothing
//
// With multiple triggers the smallest positive value wins. lastRun is
// accepted for call-site symmetry; the interval rule is anchored at
// from, so it does not affect the result. Invalid triggers are skipped
// (callers validate with ValidateTriggers first).
func ComputeNext(triggers []Trigger, from time.Time, lastRun int64) int64 {
	var best int64
	consider := func(ts int64) {
		if ts > 0 && (best == 0 || ts < best) {
			best = ts
		}
	}
	for _, tr := range triggers {
		switch tr.Kind {
		case TriggerInterval:
			if tr.IntervalMinutes >= 1 {
				consider(from.Unix() + tr.IntervalMinutes*60)
			}
		case TriggerDaily:
			if next, ok := nextDaily(tr, from); ok {
				consider(next.Unix())
			}
		case TriggerWeekly:
			if next, ok := nextWeekly(tr, from); ok {
				consider(next.Unix())
			}
		case TriggerStartup:
			// not driven by next_run_at
		}
	}
	return best
}

// atTimeOfDay returns the moment on t's calendar day at tr.TimeOfDay.
func atTimeOfDay(tr Trigger, t time.Time) (time.Time, bool) {
	h, m, ok := parseHHMM(tr.TimeOfDay)
	if !ok {
		return time.Time{}, false
	}
	return time.Date(t.Year(), t.Month(), t.Day(), h, m, 0, 0, t.Location()), true
}

func nextDaily(tr Trigger, from time.Time) (time.Time, bool) {
	cand, ok := atTimeOfDay(tr, from)
	if !ok {
		return time.Time{}, false
	}
	if !cand.After(from) {
		cand = cand.AddDate(0, 0, 1)
	}
	return cand, true
}

// weekdayOf converts Go's Sunday=0 to the trigger convention Mon=1..Sun=7.
func weekdayOf(t time.Time) int {
	wd := int(t.Weekday())
	if wd == 0 {
		return 7
	}
	return wd
}

func nextWeekly(tr Trigger, from time.Time) (time.Time, bool) {
	for d := 0; d <= 7; d++ {
		day := from.AddDate(0, 0, d)
		if !containsWeekday(tr.Weekdays, weekdayOf(day)) {
			continue
		}
		cand, ok := atTimeOfDay(tr, day)
		if ok && cand.After(from) {
			return cand, true
		}
	}
	return time.Time{}, false
}

// prevOccurrence returns the most recent scheduled moment <= now for a
// daily/weekly trigger.
func prevOccurrence(tr Trigger, now time.Time) (time.Time, bool) {
	switch tr.Kind {
	case TriggerDaily:
		cand, ok := atTimeOfDay(tr, now)
		if !ok {
			return time.Time{}, false
		}
		if cand.After(now) {
			cand = cand.AddDate(0, 0, -1)
		}
		return cand, true
	case TriggerWeekly:
		for d := 0; d <= 7; d++ {
			day := now.AddDate(0, 0, -d)
			if !containsWeekday(tr.Weekdays, weekdayOf(day)) {
				continue
			}
			cand, ok := atTimeOfDay(tr, day)
			if ok && !cand.After(now) {
				return cand, true
			}
		}
	}
	return time.Time{}, false
}

func containsWeekday(days []int, wd int) bool {
	for _, d := range days {
		if d == wd {
			return true
		}
	}
	return false
}

// inWindow reports whether now is inside the trigger's daily window.
// No window means always; start > end wraps past midnight; start == end
// is the whole day. Start is inclusive, end exclusive.
func inWindow(tr Trigger, now time.Time) bool {
	if tr.WindowStart == "" || tr.WindowEnd == "" {
		return true
	}
	sh, sm, ok1 := parseHHMM(tr.WindowStart)
	eh, em, ok2 := parseHHMM(tr.WindowEnd)
	if !ok1 || !ok2 {
		return true
	}
	start, end := sh*3600+sm*60, eh*3600+em*60
	cur := now.Hour()*3600 + now.Minute()*60 + now.Second()
	if start == end {
		return true
	}
	if start < end {
		return cur >= start && cur < end
	}
	return cur >= start || cur < end
}

// --- task CRUD ------------------------------------------------------------

func categoryForKind(kind string) string {
	switch kind {
	case KindScan, KindScrape, KindProbe:
		return "scan"
	case KindBackup:
		return "backup"
	default:
		return "maintenance"
	}
}

func validKind(kind string) bool {
	switch kind {
	case KindScan, KindScrape, KindProbe, KindBackup, KindDBOptimize, KindCacheCleanup, KindCover, KindChart:
		return true
	}
	return false
}

// validateTask checks kind, triggers, options and the legacy interval.
func validateTask(t Task) error {
	if !validKind(t.Kind) {
		return fmt.Errorf("unknown task kind %q", t.Kind)
	}
	if err := ValidateTriggers(t.Triggers); err != nil {
		return err
	}
	if err := ValidateOptions(t.Kind, t.Options); err != nil {
		return err
	}
	if len(t.Triggers) == 0 && t.IntervalMinutes < 1 {
		return fmt.Errorf("interval_minutes must be >= 1")
	}
	return nil
}

func marshalTriggers(triggers []Trigger) string {
	if len(triggers) == 0 {
		return "[]"
	}
	b, err := json.Marshal(triggers)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func parseTriggers(raw string) []Trigger {
	out := []Trigger{}
	if raw == "" {
		return out
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil || out == nil {
		return []Trigger{}
	}
	return out
}

const taskColumns = `id, name, kind, library_id, interval_minutes, enabled, last_run_at, next_run_at, created_at, triggers_json, options_json, category, origin`

func scanTask(scan func(dest ...any) error) (Task, error) {
	var t Task
	var en int
	var triggersJSON, optionsJSON string
	err := scan(&t.ID, &t.Name, &t.Kind, &t.LibraryID, &t.IntervalMinutes, &en,
		&t.LastRunAt, &t.NextRunAt, &t.CreatedAt, &triggersJSON, &optionsJSON, &t.Category, &t.Origin)
	if err != nil {
		return t, err
	}
	t.Enabled = en == 1
	t.Triggers = parseTriggers(triggersJSON)
	t.Options = normalizeOptions(json.RawMessage(optionsJSON))
	if t.Origin == "" {
		t.Origin = OriginUser
	}
	return t, nil
}

// SeedDefaults creates the default tasks once (disabled, builtin).
func (s *Service) SeedDefaults() {
	var n int
	s.db().QueryRow(`SELECT COUNT(*) FROM scheduler_tasks`).Scan(&n)
	if n > 0 {
		return
	}
	now := s.now()
	defaults := []Task{
		{Name: "定时扫库（全部）", Kind: KindScan, IntervalMinutes: 720, Enabled: false},
		{Name: "定时备份", Kind: KindBackup, IntervalMinutes: 1440, Enabled: false},
		{Name: "数据库优化", Kind: KindDBOptimize, IntervalMinutes: 10080, Enabled: false},
		{Name: "榜单刷新", Kind: KindChart, IntervalMinutes: 360, Enabled: true},
	}
	for _, t := range defaults {
		t.Triggers = []Trigger{{Kind: TriggerInterval, IntervalMinutes: t.IntervalMinutes}}
		t.Options = json.RawMessage("{}")
		t.Category = categoryForKind(t.Kind)
		t.Origin = OriginBuiltin
		next := ComputeNext(t.Triggers, now, 0)
		s.db().Insert(`INSERT INTO scheduler_tasks(name, kind, library_id, interval_minutes, enabled, next_run_at, created_at, triggers_json, options_json, category, origin) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			t.Name, t.Kind, t.LibraryID, t.IntervalMinutes, boolInt(t.Enabled), next, now.Unix(),
			marshalTriggers(t.Triggers), string(t.Options), t.Category, t.Origin)
	}
}

// ListTasks returns all tasks.
func (s *Service) ListTasks() ([]Task, error) {
	rows, err := s.db().Query(`SELECT ` + taskColumns + ` FROM scheduler_tasks ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Task{}
	for rows.Next() {
		t, err := scanTask(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Service) getTask(id int64) (Task, error) {
	return scanTask(s.db().QueryRow(`SELECT `+taskColumns+` FROM scheduler_tasks WHERE id = ?`, id).Scan)
}

// CreateTask adds a task. Origin is always forced to user; an empty
// Category is derived from the kind.
func (s *Service) CreateTask(t Task) (*Task, error) {
	if err := validateTask(t); err != nil {
		return nil, err
	}
	now := s.now()
	t.Options = normalizeOptions(t.Options)
	if t.Triggers == nil {
		t.Triggers = []Trigger{}
	}
	if t.Category == "" {
		t.Category = categoryForKind(t.Kind)
	}
	t.Origin = OriginUser
	next := int64(0)
	if len(t.Triggers) > 0 {
		next = ComputeNext(t.Triggers, now, 0)
	} else {
		next = now.Unix() + t.IntervalMinutes*60
	}
	id, err := s.db().Insert(`INSERT INTO scheduler_tasks(name, kind, library_id, interval_minutes, enabled, next_run_at, created_at, triggers_json, options_json, category, origin) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.Name, t.Kind, t.LibraryID, t.IntervalMinutes, boolInt(t.Enabled), next, now.Unix(),
		marshalTriggers(t.Triggers), string(t.Options), t.Category, t.Origin)
	if err != nil {
		return nil, err
	}
	t.ID = id
	t.CreatedAt = now.Unix()
	t.NextRunAt = next
	return &t, nil
}

// UpdateTask edits a task and recomputes next_run_at from the new
// triggers/interval, so e.g. a daily time change takes effect at once.
// Origin is not editable.
func (s *Service) UpdateTask(id int64, t Task) error {
	if err := validateTask(t); err != nil {
		return err
	}
	if t.Category == "" {
		t.Category = categoryForKind(t.Kind)
	}
	now := s.now()
	next := int64(0)
	if len(t.Triggers) > 0 {
		next = ComputeNext(t.Triggers, now, t.LastRunAt)
	} else {
		next = now.Unix() + t.IntervalMinutes*60
	}
	_, err := s.db().Exec(`UPDATE scheduler_tasks SET name = ?, kind = ?, library_id = ?, interval_minutes = ?, enabled = ?, triggers_json = ?, options_json = ?, category = ?, next_run_at = ? WHERE id = ?`,
		t.Name, t.Kind, t.LibraryID, t.IntervalMinutes, boolInt(t.Enabled),
		marshalTriggers(t.Triggers), string(normalizeOptions(t.Options)), t.Category, next, id)
	return err
}

// DeleteTask removes a task. Builtin tasks return ErrBuiltinTask.
func (s *Service) DeleteTask(id int64) error {
	var origin string
	err := s.db().QueryRow(`SELECT origin FROM scheduler_tasks WHERE id = ?`, id).Scan(&origin)
	if err == nil && origin == OriginBuiltin {
		return ErrBuiltinTask
	}
	_, err = s.db().Exec(`DELETE FROM scheduler_tasks WHERE id = ?`, id)
	return err
}

// --- runs -----------------------------------------------------------------

// ListRuns returns recent runs for a task (or all when taskID=0).
func (s *Service) ListRuns(taskID int64, limit int) ([]Run, error) {
	return s.ListRunsFiltered(taskID, "", limit)
}

// ListRunsFiltered additionally filters by status (e.g. "running").
func (s *Service) ListRunsFiltered(taskID int64, status string, limit int) ([]Run, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	q := `SELECT id, task_id, started_at, finished_at, status, message, progress, cancel_requested, trigger_kind FROM scheduler_runs`
	args := []any{}
	conds := []string{}
	if taskID > 0 {
		conds = append(conds, `task_id = ?`)
		args = append(args, taskID)
	}
	if status != "" {
		conds = append(conds, `status = ?`)
		args = append(args, status)
	}
	if len(conds) > 0 {
		q += ` WHERE ` + conds[0]
		for _, c := range conds[1:] {
			q += ` AND ` + c
		}
	}
	q += ` ORDER BY started_at DESC, id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db().Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Run{}
	for rows.Next() {
		var r Run
		var cancelReq int
		if err := rows.Scan(&r.ID, &r.TaskID, &r.StartedAt, &r.FinishedAt, &r.Status, &r.Message, &r.Progress, &cancelReq, &r.TriggerKind); err != nil {
			return nil, err
		}
		r.CancelRequested = cancelReq == 1
		// Live progress wins over the persisted snapshot.
		s.mu.Lock()
		if e, ok := s.live[r.ID]; ok {
			r.Progress = int(e.progress.Load())
		}
		s.mu.Unlock()
		out = append(out, r)
	}
	return out, rows.Err()
}

// CancelRun requests cancellation of a live run. Returns false when
// the run is not live (already finished or unknown).
func (s *Service) CancelRun(runID int64) bool {
	s.mu.Lock()
	e, ok := s.live[runID]
	s.mu.Unlock()
	if !ok {
		return false
	}
	s.db().Exec(`UPDATE scheduler_runs SET cancel_requested = 1 WHERE id = ?`, runID)
	e.cancel()
	return true
}

// RunningCount reports live runs in the registry.
func (s *Service) RunningCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.live)
}

// RunNow starts a task immediately (async) and returns the running
// record. ErrAlreadyRunning when the same task already has a live run.
func (s *Service) RunNow(taskID int64) (*Run, error) {
	t, err := s.getTask(taskID)
	if err != nil {
		return nil, fmt.Errorf("task not found")
	}
	return s.start(t, "manual")
}

// start registers and launches one run; shared by RunNow and tick.
// triggerKind is recorded on the run (manual/interval/daily/weekly/
// startup/legacy).
func (s *Service) start(t Task, triggerKind string) (*Run, error) {
	s.mu.Lock()
	if _, busy := s.byTask[t.ID]; busy {
		s.mu.Unlock()
		return nil, ErrAlreadyRunning
	}
	// Reserve the task slot before inserting so concurrent starts lose.
	s.byTask[t.ID] = -1
	s.mu.Unlock()

	started := s.now().Unix()
	runID, err := s.db().Insert(`INSERT INTO scheduler_runs(task_id, started_at, status, trigger_kind) VALUES (?, ?, 'running', ?)`, t.ID, started, triggerKind)
	if err != nil {
		s.mu.Lock()
		delete(s.byTask, t.ID)
		s.mu.Unlock()
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), optionsCtxKey{}, t.Options))
	entry := &registryEntry{taskID: t.ID, cancel: cancel}
	s.mu.Lock()
	s.live[runID] = entry
	s.byTask[t.ID] = runID
	s.mu.Unlock()

	go s.execute(ctx, t, runID, entry, started)
	return &Run{ID: runID, TaskID: t.ID, StartedAt: started, Status: "running", TriggerKind: triggerKind}, nil
}

func (s *Service) execute(ctx context.Context, t Task, runID int64, entry *registryEntry, started int64) {
	progress := func(p int) {
		if p < 0 {
			p = 0
		}
		if p > 100 {
			p = 100
		}
		if entry.progress.Swap(int64(p)) != int64(p) {
			s.db().Exec(`UPDATE scheduler_runs SET progress = ? WHERE id = ?`, p, runID)
		}
	}
	msg, err := s.handler(ctx, t.Kind, t.LibraryID, progress)
	status := "done"
	if err != nil {
		if ctx.Err() != nil {
			status = "cancelled"
		} else {
			status = "failed"
		}
		msg = err.Error()
	} else if ctx.Err() != nil {
		status = "cancelled"
	}
	finished := s.now().Unix()
	finalProgress := int(entry.progress.Load())
	if status == "done" {
		finalProgress = 100
	}
	s.db().Exec(`UPDATE scheduler_runs SET finished_at = ?, status = ?, message = ?, progress = ? WHERE id = ?`,
		finished, status, msg, finalProgress, runID)
	// last_run_at anchors daily/weekly de-duplication across restarts;
	// next_run_at is recomputed from the run's start moment.
	next := int64(0)
	if len(t.Triggers) > 0 {
		next = ComputeNext(t.Triggers, time.Unix(started, 0).In(s.now().Location()), started)
	} else {
		next = started + t.IntervalMinutes*60
	}
	s.db().Exec(`UPDATE scheduler_tasks SET last_run_at = ?, next_run_at = ? WHERE id = ?`, started, next, t.ID)
	s.mu.Lock()
	delete(s.live, runID)
	delete(s.byTask, t.ID)
	s.mu.Unlock()
	s.log.Info("scheduled task finished", "task", t.Name, "kind", t.Kind, "status", status)
}

// Start runs the scheduling loop until ctx is done. It ticks once
// immediately so startup triggers fire promptly, then every 30s.
func (s *Service) Start(ctx context.Context) {
	s.mu.Lock()
	if s.startedAt.IsZero() {
		s.startedAt = s.now()
	}
	s.mu.Unlock()
	s.SeedDefaults()
	s.refreshNextRuns()
	s.tick()
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.tick()
		}
	}
}

// refreshNextRuns repairs next_run_at at process start: daily/weekly/
// startup-only tasks get ComputeNext(now) (their next moment is a pure
// function of the clock), and any trigger task missing a next_run_at
// gets one. Interval tasks keep their stored next_run_at so a restart
// does not push their schedule out.
func (s *Service) refreshNextRuns() {
	tasks, err := s.ListTasks()
	if err != nil {
		return
	}
	now := s.now()
	for _, t := range tasks {
		if len(t.Triggers) == 0 {
			continue
		}
		hasInterval := false
		for _, tr := range t.Triggers {
			if tr.Kind == TriggerInterval {
				hasInterval = true
			}
		}
		if hasInterval && t.NextRunAt > 0 {
			continue
		}
		next := ComputeNext(t.Triggers, now, t.LastRunAt)
		if next != t.NextRunAt {
			s.db().Exec(`UPDATE scheduler_tasks SET next_run_at = ? WHERE id = ?`, next, t.ID)
		}
	}
}

// dueTrigger decides whether a trigger task should fire at now, and
// which trigger kind to record. Startup wins over the rest so the
// first tick produces a single run that also satisfies any daily/
// weekly occurrence already due.
func (s *Service) dueTrigger(t Task, now time.Time) string {
	for _, tr := range t.Triggers {
		if tr.Kind != TriggerStartup {
			continue
		}
		s.mu.Lock()
		done := s.startupDone[t.ID]
		if !done {
			s.startupDone[t.ID] = true
		}
		s.mu.Unlock()
		if !done {
			return TriggerStartup
		}
	}
	for _, tr := range t.Triggers {
		switch tr.Kind {
		case TriggerInterval:
			if t.NextRunAt > 0 && t.NextRunAt <= now.Unix() {
				return TriggerInterval
			}
		case TriggerDaily, TriggerWeekly:
			prev, ok := prevOccurrence(tr, now)
			if ok && t.LastRunAt < prev.Unix() && inWindow(tr, now) {
				return tr.Kind
			}
		}
	}
	return ""
}

func (s *Service) tick() {
	// Batch 3 pauseJobs: scheduled runs do not start while paused
	// (manual RunNow is an explicit admin action and still works).
	if settings.Paused(s.holder, "pauseJobs") {
		return
	}
	s.mu.Lock()
	if s.startedAt.IsZero() {
		s.startedAt = s.now()
	}
	s.mu.Unlock()
	tasks, err := s.ListTasks()
	if err != nil {
		return
	}
	now := s.now()
	for _, t := range tasks {
		if !t.Enabled {
			continue
		}
		triggerKind := ""
		if len(t.Triggers) == 0 {
			// Legacy interval semantics.
			if t.NextRunAt > 0 && t.NextRunAt <= now.Unix() {
				triggerKind = "legacy"
			}
		} else {
			triggerKind = s.dueTrigger(t, now)
		}
		if triggerKind == "" {
			continue
		}
		if _, err := s.start(t, triggerKind); err != nil && !errors.Is(err, ErrAlreadyRunning) {
			s.log.Warn("scheduled task start failed", "task", t.Name, "err", err)
		}
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
