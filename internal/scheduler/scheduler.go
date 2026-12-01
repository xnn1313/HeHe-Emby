// Package scheduler runs periodic maintenance tasks (scan, scrape, probe,
// backup, db optimize, cache cleanup) with run history.
package scheduler

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"nova-server/internal/store"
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
	ID         int64  `json:"id"`
	TaskID     int64  `json:"task_id"`
	StartedAt  int64  `json:"started_at"`
	FinishedAt int64  `json:"finished_at"`
	Status     string `json:"status"` // running | done | failed
	Message    string `json:"message"`
}

// Handler executes one task kind; returns a human summary.
type Handler func(kind string, libraryID int64) (string, error)

// Service is the scheduler.
type Service struct {
	holder  *store.Holder
	handler Handler
	log     *slog.Logger
}

// NewService builds a scheduler.
func NewService(h *store.Holder, handler Handler, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{holder: h, handler: handler, log: log}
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
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	q := `SELECT id, task_id, started_at, finished_at, status, message FROM scheduler_runs`
	args := []any{}
	if taskID > 0 {
		q += ` WHERE task_id = ?`
		args = append(args, taskID)
	}
	q += ` ORDER BY started_at DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db().Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Run{}
	for rows.Next() {
		var r Run
		if err := rows.Scan(&r.ID, &r.TaskID, &r.StartedAt, &r.FinishedAt, &r.Status, &r.Message); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RunNow executes a task immediately and records the run.
func (s *Service) RunNow(taskID int64) (*Run, error) {
	var t Task
	var en int
	err := s.db().QueryRow(`SELECT id, name, kind, library_id, interval_minutes, enabled FROM scheduler_tasks WHERE id = ?`, taskID).
		Scan(&t.ID, &t.Name, &t.Kind, &t.LibraryID, &t.IntervalMinutes, &en)
	if err != nil {
		return nil, fmt.Errorf("task not found")
	}
	return s.run(t), nil
}

func (s *Service) run(t Task) *Run {
	started := time.Now().Unix()
	runID, _ := s.db().Insert(`INSERT INTO scheduler_runs(task_id, started_at, status) VALUES (?, ?, 'running')`, t.ID, started)
	msg, err := s.handler(t.Kind, t.LibraryID)
	status := "done"
	if err != nil {
		status = "failed"
		msg = err.Error()
	}
	finished := time.Now().Unix()
	s.db().Exec(`UPDATE scheduler_runs SET finished_at = ?, status = ?, message = ? WHERE id = ?`, finished, status, msg, runID)
	s.db().Exec(`UPDATE scheduler_tasks SET last_run_at = ?, next_run_at = ? WHERE id = ?`, started, started+t.IntervalMinutes*60, t.ID)
	s.log.Info("scheduled task finished", "task", t.Name, "kind", t.Kind, "status", status)
	return &Run{ID: runID, TaskID: t.ID, StartedAt: started, FinishedAt: finished, Status: status, Message: msg}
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
	tasks, err := s.ListTasks()
	if err != nil {
		return
	}
	now := time.Now().Unix()
	for _, t := range tasks {
		if t.Enabled && t.NextRunAt > 0 && t.NextRunAt <= now {
			s.run(t)
		}
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
