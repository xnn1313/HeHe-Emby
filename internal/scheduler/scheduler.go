// Package scheduler runs periodic maintenance tasks (scan, scrape, probe,
// backup, db optimize, cache cleanup) with run history.
package scheduler

import (
	"context"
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
)

// Task is one scheduled job.
type Task struct {
	ID              int64  `json:"id"`
	Name            string `json:"name"`
	Kind            string `json:"kind"`
	LibraryID       int64  `json:"library_id"`
	IntervalMinutes int64  `json:"interval_minutes"`
	Enabled         bool   `json:"enabled"`
	LastRunAt       int64  `json:"last_run_at"`
	NextRunAt       int64  `json:"next_run_at"`
	CreatedAt       int64  `json:"created_at"`
}

// Run is one execution record.
type Run struct {
	ID              int64  `json:"id"`
	TaskID          int64  `json:"task_id"`
	StartedAt       int64  `json:"started_at"`
	FinishedAt      int64  `json:"finished_at"`
	Status          string `json:"status"` // running | done | failed | cancelled
	Message         string `json:"message"`
	Progress        int    `json:"progress"` // 0-100
	CancelRequested bool   `json:"cancel_requested"`
}

// Handler executes one task kind; returns a human summary. ctx is
// cancelled by CancelRun; progress reports 0-100 (clamped, persisted).
type Handler func(ctx context.Context, kind string, libraryID int64, progress func(int)) (string, error)

// ErrAlreadyRunning is returned when a task already has a live run.
var ErrAlreadyRunning = errors.New("task already running")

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
	mu      sync.Mutex
	live    map[int64]*registryEntry // runID -> entry
	byTask  map[int64]int64          // taskID -> runID
}

// NewService builds a scheduler.
func NewService(h *store.Holder, handler Handler, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{holder: h, handler: handler, log: log, live: map[int64]*registryEntry{}, byTask: map[int64]int64{}}
}

func (s *Service) db() *store.DB { return s.holder.Get().DB }

// SeedDefaults creates the default tasks once (disabled).
func (s *Service) SeedDefaults() {
	var n int
	s.db().QueryRow(`SELECT COUNT(*) FROM scheduler_tasks`).Scan(&n)
	if n > 0 {
		return
	}
	now := time.Now().Unix()
	defaults := []Task{
		{Name: "定时扫库（全部）", Kind: KindScan, IntervalMinutes: 720, Enabled: false},
		{Name: "定时备份", Kind: KindBackup, IntervalMinutes: 1440, Enabled: false},
		{Name: "数据库优化", Kind: KindDBOptimize, IntervalMinutes: 10080, Enabled: false},
	}
	for _, t := range defaults {
		s.db().Insert(`INSERT INTO scheduler_tasks(name, kind, library_id, interval_minutes, enabled, next_run_at, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			t.Name, t.Kind, t.LibraryID, t.IntervalMinutes, boolInt(t.Enabled), now+t.IntervalMinutes*60, now)
	}
}

// ListTasks returns all tasks.
func (s *Service) ListTasks() ([]Task, error) {
	rows, err := s.db().Query(`SELECT id, name, kind, library_id, interval_minutes, enabled, last_run_at, next_run_at, created_at FROM scheduler_tasks ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Task{}
	for rows.Next() {
		var t Task
		var en int
		if err := rows.Scan(&t.ID, &t.Name, &t.Kind, &t.LibraryID, &t.IntervalMinutes, &en, &t.LastRunAt, &t.NextRunAt, &t.CreatedAt); err != nil {
			return nil, err
		}
		t.Enabled = en == 1
		out = append(out, t)
	}
	return out, rows.Err()
}

// CreateTask adds a task.
func (s *Service) CreateTask(t Task) (*Task, error) {
	if t.IntervalMinutes < 1 {
		return nil, fmt.Errorf("interval_minutes must be >= 1")
	}
	switch t.Kind {
	case KindScan, KindScrape, KindProbe, KindBackup, KindDBOptimize, KindCacheCleanup:
	default:
		return nil, fmt.Errorf("unknown task kind %q", t.Kind)
	}
	now := time.Now().Unix()
	id, err := s.db().Insert(`INSERT INTO scheduler_tasks(name, kind, library_id, interval_minutes, enabled, next_run_at, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		t.Name, t.Kind, t.LibraryID, t.IntervalMinutes, boolInt(t.Enabled), now+t.IntervalMinutes*60, now)
	if err != nil {
		return nil, err
	}
	t.ID = id
	t.CreatedAt = now
	t.NextRunAt = now + t.IntervalMinutes*60
	return &t, nil
}

// UpdateTask edits a task.
func (s *Service) UpdateTask(id int64, t Task) error {
	if t.IntervalMinutes < 1 {
		return fmt.Errorf("interval_minutes must be >= 1")
	}
	_, err := s.db().Exec(`UPDATE scheduler_tasks SET name = ?, kind = ?, library_id = ?, interval_minutes = ?, enabled = ? WHERE id = ?`,
		t.Name, t.Kind, t.LibraryID, t.IntervalMinutes, boolInt(t.Enabled), id)
	return err
}

// DeleteTask removes a task.
func (s *Service) DeleteTask(id int64) error {
	_, err := s.db().Exec(`DELETE FROM scheduler_tasks WHERE id = ?`, id)
	return err
}

// ListRuns returns recent runs for a task (or all when taskID=0).
func (s *Service) ListRuns(taskID int64, limit int) ([]Run, error) {
	return s.ListRunsFiltered(taskID, "", limit)
}

// ListRunsFiltered additionally filters by status (e.g. "running").
func (s *Service) ListRunsFiltered(taskID int64, status string, limit int) ([]Run, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	q := `SELECT id, task_id, started_at, finished_at, status, message, progress, cancel_requested FROM scheduler_runs`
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
		if err := rows.Scan(&r.ID, &r.TaskID, &r.StartedAt, &r.FinishedAt, &r.Status, &r.Message, &r.Progress, &cancelReq); err != nil {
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
	var t Task
	var en int
	err := s.db().QueryRow(`SELECT id, name, kind, library_id, interval_minutes, enabled FROM scheduler_tasks WHERE id = ?`, taskID).
		Scan(&t.ID, &t.Name, &t.Kind, &t.LibraryID, &t.IntervalMinutes, &en)
	if err != nil {
		return nil, fmt.Errorf("task not found")
	}
	return s.start(t)
}

// start registers and launches one run; shared by RunNow and tick.
func (s *Service) start(t Task) (*Run, error) {
	s.mu.Lock()
	if _, busy := s.byTask[t.ID]; busy {
		s.mu.Unlock()
		return nil, ErrAlreadyRunning
	}
	// Reserve the task slot before inserting so concurrent starts lose.
	s.byTask[t.ID] = -1
	s.mu.Unlock()

	started := time.Now().Unix()
	runID, err := s.db().Insert(`INSERT INTO scheduler_runs(task_id, started_at, status) VALUES (?, ?, 'running')`, t.ID, started)
	if err != nil {
		s.mu.Lock()
		delete(s.byTask, t.ID)
		s.mu.Unlock()
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	entry := &registryEntry{taskID: t.ID, cancel: cancel}
	s.mu.Lock()
	s.live[runID] = entry
	s.byTask[t.ID] = runID
	s.mu.Unlock()

	go s.execute(ctx, t, runID, entry, started)
	return &Run{ID: runID, TaskID: t.ID, StartedAt: started, Status: "running"}, nil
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
	finished := time.Now().Unix()
	finalProgress := int(entry.progress.Load())
	if status == "done" {
		finalProgress = 100
	}
	s.db().Exec(`UPDATE scheduler_runs SET finished_at = ?, status = ?, message = ?, progress = ? WHERE id = ?`,
		finished, status, msg, finalProgress, runID)
	s.db().Exec(`UPDATE scheduler_tasks SET last_run_at = ?, next_run_at = ? WHERE id = ?`, started, started+t.IntervalMinutes*60, t.ID)
	s.mu.Lock()
	delete(s.live, runID)
	delete(s.byTask, t.ID)
	s.mu.Unlock()
	s.log.Info("scheduled task finished", "task", t.Name, "kind", t.Kind, "status", status)
}

// Start runs the scheduling loop until ctx is done.
func (s *Service) Start(ctx context.Context) {
	s.SeedDefaults()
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

func (s *Service) tick() {
	// Batch 3 pauseJobs: scheduled runs do not start while paused
	// (manual RunNow is an explicit admin action and still works).
	if settings.Paused(s.holder, "pauseJobs") {
		return
	}
	tasks, err := s.ListTasks()
	if err != nil {
		return
	}
	now := time.Now().Unix()
	for _, t := range tasks {
		if t.Enabled && t.NextRunAt > 0 && t.NextRunAt <= now {
			if _, err := s.start(t); err != nil && !errors.Is(err, ErrAlreadyRunning) {
				s.log.Warn("scheduled task start failed", "task", t.Name, "err", err)
			}
		}
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
