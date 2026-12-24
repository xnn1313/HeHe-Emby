package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hehe-emby/internal/store"
)

// ensureBatch5Columns adds the migration-0020 columns when the test DB
// was built by an older migration set. Duplicate-column errors (0020
// already applied) are ignored.
func ensureBatch5Columns(st *store.Store) {
	for _, q := range []string{
		`ALTER TABLE scheduler_tasks ADD COLUMN triggers_json TEXT DEFAULT '[]'`,
		`ALTER TABLE scheduler_tasks ADD COLUMN options_json TEXT DEFAULT '{}'`,
		`ALTER TABLE scheduler_tasks ADD COLUMN category TEXT DEFAULT ''`,
		`ALTER TABLE scheduler_tasks ADD COLUMN origin TEXT DEFAULT 'user'`,
		`ALTER TABLE scheduler_runs ADD COLUMN trigger_kind TEXT DEFAULT ''`,
	} {
		st.DB.Exec(q)
	}
}

func openTestStore(t *testing.T) (*store.Store, *store.Holder) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ensureBatch5Columns(st)
	return st, store.NewHolder(st)
}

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
	defer c.mu.Unlock()
	c.t = t
}

// waitRuns polls until the task has exactly n runs and none is running.
func waitRuns(t *testing.T, svc *Service, taskID int64, n int) []Run {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		runs, err := svc.ListRuns(taskID, 50)
		if err == nil && len(runs) == n {
			done := true
			for _, r := range runs {
				if r.Status == "running" {
					done = false
				}
			}
			if done {
				return runs
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("runs for task %d = %+v, %v; want %d finished", taskID, runs, err, n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func okHandler(counter *atomic.Int64) Handler {
	return func(ctx context.Context, kind string, libraryID int64, progress func(int)) (string, error) {
		if counter != nil {
			counter.Add(1)
		}
		progress(50)
		return "did " + kind, nil
	}
}

func TestSchedulerRun(t *testing.T) {
	_, holder := openTestStore(t)
	ran := 0
	svc := NewService(holder, func(ctx context.Context, kind string, libraryID int64, progress func(int)) (string, error) {
		ran++
		progress(50)
		return "did " + kind, nil
	}, nil)
	svc.SeedDefaults()
	tasks, err := svc.ListTasks()
	if err != nil || len(tasks) != 4 {
		t.Fatalf("seeded tasks = %d, %v", len(tasks), err)
	}
	run, err := svc.RunNow(tasks[0].ID)
	if err != nil || run.Status != "running" {
		t.Fatalf("run = %+v, %v", run, err)
	}
	if run.TriggerKind != "manual" {
		t.Fatalf("run trigger_kind = %q, want manual", run.TriggerKind)
	}
	runs := waitRuns(t, svc, tasks[0].ID, 1)
	if ran != 1 || runs[0].Progress != 100 || runs[0].TriggerKind != "manual" {
		t.Fatalf("ran=%d runs=%+v", ran, runs)
	}
	t2, err := svc.CreateTask(Task{Name: "x", Kind: KindProbe, IntervalMinutes: 60, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.UpdateTask(t2.ID, Task{Name: "y", Kind: KindProbe, IntervalMinutes: 30, Enabled: false}); err != nil {
		t.Fatal(err)
	}
	if err := svc.DeleteTask(t2.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateTask(Task{Name: "bad", Kind: "nope", IntervalMinutes: 1}); err == nil {
		t.Fatal("bad kind should fail")
	}
}

func TestSchedulerCancelAndReentry(t *testing.T) {
	_, holder := openTestStore(t)
	started := make(chan struct{}, 1)
	svc := NewService(holder, func(ctx context.Context, kind string, libraryID int64, progress func(int)) (string, error) {
		progress(10)
		started <- struct{}{}
		<-ctx.Done()
		return "", ctx.Err()
	}, nil)
	task, err := svc.CreateTask(Task{Name: "long", Kind: KindScan, IntervalMinutes: 60, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	run, err := svc.RunNow(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	<-started
	if _, err := svc.RunNow(task.ID); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("reentry err = %v, want ErrAlreadyRunning", err)
	}
	running, err := svc.ListRunsFiltered(task.ID, "running", 10)
	if err != nil || len(running) != 1 || running[0].Progress != 10 {
		t.Fatalf("running = %+v, %v", running, err)
	}
	if !svc.CancelRun(run.ID) {
		t.Fatal("cancel should succeed for live run")
	}
	runs := waitRuns(t, svc, task.ID, 1)
	if runs[0].Status != "cancelled" || !runs[0].CancelRequested {
		t.Fatalf("runs after cancel = %+v", runs)
	}
	if svc.CancelRun(run.ID) {
		t.Fatal("cancel of finished run should be false")
	}
}

// --- batch 5: triggers -----------------------------------------------------

var testLoc = time.FixedZone("CST", 8*3600)

// at builds a local test time. 2026-12-21 is a Monday, 2026-12-25 a
// Friday, 2026-12-27 a Sunday, 2026-12-28 a Monday.
func at(day, hour, minute int) time.Time {
	return time.Date(2026, 12, day, hour, minute, 0, 0, testLoc)
}

func TestComputeNext(t *testing.T) {
	cases := []struct {
		name     string
		triggers []Trigger
		from     time.Time
		want     time.Time // zero means expect 0
	}{
		{"empty", nil, at(21, 1, 0), time.Time{}},
		{"startup only", []Trigger{{Kind: TriggerStartup}}, at(21, 1, 0), time.Time{}},
		{"interval", []Trigger{{Kind: TriggerInterval, IntervalMinutes: 90}}, at(21, 1, 0), at(21, 2, 30)},
		{"daily later today", []Trigger{{Kind: TriggerDaily, TimeOfDay: "03:00"}}, at(21, 1, 0), at(21, 3, 0)},
		{"daily earlier rolls to tomorrow", []Trigger{{Kind: TriggerDaily, TimeOfDay: "03:00"}}, at(21, 4, 0), at(22, 3, 0)},
		{"daily exactly now rolls to tomorrow", []Trigger{{Kind: TriggerDaily, TimeOfDay: "03:00"}}, at(21, 3, 0), at(22, 3, 0)},
		{"daily across midnight", []Trigger{{Kind: TriggerDaily, TimeOfDay: "00:30"}}, at(21, 23, 45), at(22, 0, 30)},
		{"weekly same day later", []Trigger{{Kind: TriggerWeekly, Weekdays: []int{1}, TimeOfDay: "03:00"}}, at(21, 1, 0), at(21, 3, 0)},
		{"weekly same day passed wraps a week", []Trigger{{Kind: TriggerWeekly, Weekdays: []int{1}, TimeOfDay: "03:00"}}, at(21, 4, 0), at(28, 3, 0)},
		{"weekly next matching day", []Trigger{{Kind: TriggerWeekly, Weekdays: []int{5}, TimeOfDay: "03:00"}}, at(21, 1, 0), at(25, 3, 0)},
		{"weekly sunday is 7", []Trigger{{Kind: TriggerWeekly, Weekdays: []int{7}, TimeOfDay: "03:00"}}, at(25, 1, 0), at(27, 3, 0)},
		{"weekly multiple days picks nearest", []Trigger{{Kind: TriggerWeekly, Weekdays: []int{1, 3, 5}, TimeOfDay: "03:00"}}, at(22, 1, 0), at(23, 3, 0)},
		{"multi trigger takes min", []Trigger{
			{Kind: TriggerDaily, TimeOfDay: "03:00"},
			{Kind: TriggerInterval, IntervalMinutes: 30},
			{Kind: TriggerStartup},
		}, at(21, 1, 0), at(21, 1, 30)},
		{"multi trigger daily wins", []Trigger{
			{Kind: TriggerDaily, TimeOfDay: "03:00"},
			{Kind: TriggerInterval, IntervalMinutes: 600},
		}, at(21, 1, 0), at(21, 3, 0)},
	}
	for _, c := range cases {
		got := ComputeNext(c.triggers, c.from, 0)
		var want int64
		if !c.want.IsZero() {
			want = c.want.Unix()
		}
		if got != want {
			t.Errorf("%s: ComputeNext = %d (%s), want %d (%s)", c.name,
				got, time.Unix(got, 0).In(testLoc), want, c.want)
		}
	}
}

func TestValidateTriggers(t *testing.T) {
	valid := [][]Trigger{
		nil,
		{{Kind: TriggerInterval, IntervalMinutes: 1}},
		{{Kind: TriggerDaily, TimeOfDay: "23:59"}},
		{{Kind: TriggerWeekly, Weekdays: []int{1, 7}, TimeOfDay: "00:00"}},
		{{Kind: TriggerStartup}},
		{{Kind: TriggerDaily, TimeOfDay: "03:00", WindowStart: "22:00", WindowEnd: "06:00"}},
	}
	for i, tr := range valid {
		if err := ValidateTriggers(tr); err != nil {
			t.Errorf("valid[%d] %v: %v", i, tr, err)
		}
	}
	invalid := [][]Trigger{
		{{Kind: TriggerInterval, IntervalMinutes: 0}},
		{{Kind: TriggerDaily, TimeOfDay: ""}},
		{{Kind: TriggerDaily, TimeOfDay: "24:00"}},
		{{Kind: TriggerDaily, TimeOfDay: "3:00"}},
		{{Kind: TriggerDaily, TimeOfDay: "03:60"}},
		{{Kind: TriggerWeekly, TimeOfDay: "03:00"}},
		{{Kind: TriggerWeekly, Weekdays: []int{0}, TimeOfDay: "03:00"}},
		{{Kind: TriggerWeekly, Weekdays: []int{8}, TimeOfDay: "03:00"}},
		{{Kind: TriggerWeekly, Weekdays: []int{1}, TimeOfDay: "bad"}},
		{{Kind: "cron"}},
		{{Kind: TriggerDaily, TimeOfDay: "03:00", WindowStart: "01:00"}},
		{{Kind: TriggerDaily, TimeOfDay: "03:00", WindowEnd: "05:00"}},
		{{Kind: TriggerDaily, TimeOfDay: "03:00", WindowStart: "25:00", WindowEnd: "05:00"}},
	}
	for i, tr := range invalid {
		if err := ValidateTriggers(tr); err == nil {
			t.Errorf("invalid[%d] %v: expected error", i, tr)
		}
	}
}

func TestValidateOptions(t *testing.T) {
	valid := []struct {
		kind string
		opts string
	}{
		{KindScan, ``},
		{KindScan, `null`},
		{KindScan, `{}`},
		{KindScan, `{"library_id":2,"mode":"quick"}`},
		{KindScrape, `{"mode":"full"}`},
		{KindProbe, `{"library_id":0,"mode":""}`},
		{KindBackup, `{"keep":7,"include_metadata":true}`},
		{KindBackup, `{}`},
		{KindDBOptimize, `{}`},
		{KindCacheCleanup, ``},
	}
	for _, c := range valid {
		if err := ValidateOptions(c.kind, json.RawMessage(c.opts)); err != nil {
			t.Errorf("ValidateOptions(%s, %s): %v", c.kind, c.opts, err)
		}
	}
	invalid := []struct {
		kind string
		opts string
	}{
		{KindScan, `{"keep":1}`},
		{KindScan, `{"library_id":-1}`},
		{KindScan, `{"library_id":1.5}`},
		{KindScan, `{"library_id":"2"}`},
		{KindScan, `{"mode":"deep"}`},
		{KindScan, `{"mode":1}`},
		{KindBackup, `{"keep":-1}`},
		{KindBackup, `{"include_metadata":"yes"}`},
		{KindBackup, `{"library_id":1}`},
		{KindDBOptimize, `{"keep":1}`},
		{KindCacheCleanup, `{"mode":"quick"}`},
		{KindScan, `[1,2]`},
		{KindScan, `{bad`},
		{"nope", `{}`},
	}
	for _, c := range invalid {
		if err := ValidateOptions(c.kind, json.RawMessage(c.opts)); err == nil {
			t.Errorf("ValidateOptions(%s, %s): expected error", c.kind, c.opts)
		}
	}
}

func TestSeedDefaultsBuiltin(t *testing.T) {
	_, holder := openTestStore(t)
	svc := NewService(holder, okHandler(nil), nil)
	svc.SeedDefaults()
	tasks, err := svc.ListTasks()
	if err != nil || len(tasks) != 4 {
		t.Fatalf("tasks = %d, %v", len(tasks), err)
	}
	wantCategory := map[string]string{KindScan: "scan", KindBackup: "backup", KindDBOptimize: "maintenance", KindChart: "maintenance"}
	for _, task := range tasks {
		if task.Origin != OriginBuiltin {
			t.Errorf("task %s origin = %q, want builtin", task.Name, task.Origin)
		}
		if task.Category != wantCategory[task.Kind] {
			t.Errorf("task %s category = %q, want %q", task.Name, task.Category, wantCategory[task.Kind])
		}
		if len(task.Triggers) != 1 || task.Triggers[0].Kind != TriggerInterval ||
			task.Triggers[0].IntervalMinutes != task.IntervalMinutes {
			t.Errorf("task %s triggers = %+v, want one interval trigger", task.Name, task.Triggers)
		}
		if err := svc.DeleteTask(task.ID); !errors.Is(err, ErrBuiltinTask) {
			t.Errorf("DeleteTask(builtin %s) err = %v, want ErrBuiltinTask", task.Name, err)
		}
	}
	// Builtin tasks can still be edited/disabled.
	if err := svc.UpdateTask(tasks[0].ID, Task{
		Name: tasks[0].Name, Kind: tasks[0].Kind, Enabled: true,
		Triggers: []Trigger{{Kind: TriggerDaily, TimeOfDay: "03:00"}},
	}); err != nil {
		t.Fatalf("UpdateTask(builtin): %v", err)
	}
}

func TestDailyDueNoRepeat(t *testing.T) {
	st, holder := openTestStore(t)
	clock := &fakeClock{t: at(21, 2, 0)} // Monday 02:00
	var ran atomic.Int64
	svc := NewService(holder, okHandler(&ran), nil)
	svc.now = clock.now

	task, err := svc.CreateTask(Task{
		Name: "daily scan", Kind: KindScan, Enabled: true,
		Triggers: []Trigger{{Kind: TriggerDaily, TimeOfDay: "03:00"}},
		Options:  json.RawMessage(`{"mode":"quick"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if task.NextRunAt != at(21, 3, 0).Unix() {
		t.Fatalf("next_run_at = %s, want today 03:00", time.Unix(task.NextRunAt, 0).In(testLoc))
	}
	if task.Origin != OriginUser || task.Category != "scan" {
		t.Fatalf("origin/category = %q/%q", task.Origin, task.Category)
	}
	// Pretend it already ran at yesterday's occurrence.
	st.DB.Exec(`UPDATE scheduler_tasks SET last_run_at = ? WHERE id = ?`, at(20, 3, 0).Unix(), task.ID)

	svc.tick() // 02:00, not yet due
	if ran.Load() != 0 {
		t.Fatalf("ran before due time")
	}
	clock.set(at(21, 3, 30))
	svc.tick()
	runs := waitRuns(t, svc, task.ID, 1)
	if runs[0].TriggerKind != TriggerDaily || runs[0].StartedAt != at(21, 3, 30).Unix() {
		t.Fatalf("run = %+v", runs[0])
	}
	// Same occurrence must not fire again, even after a "restart"
	// (new Service over the same DB): last_run_at guards it.
	svc.tick()
	svc2 := NewService(holder, okHandler(&ran), nil)
	svc2.now = clock.now
	svc2.tick()
	time.Sleep(50 * time.Millisecond)
	if ran.Load() != 1 {
		t.Fatalf("ran = %d, want exactly 1", ran.Load())
	}
	// next_run_at advanced to tomorrow 03:00.
	tasks, _ := svc.ListTasks()
	if tasks[0].NextRunAt != at(22, 3, 0).Unix() {
		t.Fatalf("next_run_at after run = %s, want tomorrow 03:00", time.Unix(tasks[0].NextRunAt, 0).In(testLoc))
	}
	if string(tasks[0].Options) != `{"mode":"quick"}` {
		t.Fatalf("options round-trip = %s", tasks[0].Options)
	}
	// Tomorrow it fires again.
	clock.set(at(22, 3, 5))
	svc.tick()
	waitRuns(t, svc, task.ID, 2)
}

func TestDailyWindowCatchUp(t *testing.T) {
	st, holder := openTestStore(t)
	clock := &fakeClock{t: at(21, 1, 0)}
	var ran atomic.Int64
	svc := NewService(holder, okHandler(&ran), nil)
	svc.now = clock.now

	task, err := svc.CreateTask(Task{
		Name: "windowed", Kind: KindBackup, Enabled: true,
		Triggers: []Trigger{{Kind: TriggerDaily, TimeOfDay: "00:30", WindowStart: "02:00", WindowEnd: "04:00"}},
		Options:  json.RawMessage(`{"keep":3}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	st.DB.Exec(`UPDATE scheduler_tasks SET last_run_at = ? WHERE id = ?`, at(20, 0, 30).Unix(), task.ID)

	// 01:00: occurrence (00:30) passed but window not open yet.
	svc.tick()
	time.Sleep(50 * time.Millisecond)
	if ran.Load() != 0 {
		t.Fatalf("ran outside window")
	}
	// 02:30: window open, catch up once.
	clock.set(at(21, 2, 30))
	svc.tick()
	runs := waitRuns(t, svc, task.ID, 1)
	if runs[0].TriggerKind != TriggerDaily {
		t.Fatalf("run = %+v", runs[0])
	}
	svc.tick()
	time.Sleep(50 * time.Millisecond)
	if ran.Load() != 1 {
		t.Fatalf("ran = %d, want exactly 1 catch-up", ran.Load())
	}
}

func TestInWindow(t *testing.T) {
	wrap := Trigger{Kind: TriggerDaily, TimeOfDay: "03:00", WindowStart: "22:00", WindowEnd: "06:00"}
	if !inWindow(wrap, at(21, 23, 0)) || !inWindow(wrap, at(21, 5, 59)) || inWindow(wrap, at(21, 12, 0)) {
		t.Fatal("cross-midnight window wrong")
	}
	plain := Trigger{Kind: TriggerDaily, TimeOfDay: "03:00", WindowStart: "02:00", WindowEnd: "04:00"}
	if !inWindow(plain, at(21, 2, 0)) || inWindow(plain, at(21, 4, 0)) || inWindow(plain, at(21, 1, 59)) {
		t.Fatal("plain window boundaries wrong (start inclusive, end exclusive)")
	}
	if !inWindow(Trigger{Kind: TriggerDaily, TimeOfDay: "03:00"}, at(21, 12, 0)) {
		t.Fatal("no window must always be in-window")
	}
}

func TestStartupOncePerProcess(t *testing.T) {
	_, holder := openTestStore(t)
	clock := &fakeClock{t: at(21, 9, 0)}
	var ran atomic.Int64
	svc := NewService(holder, okHandler(&ran), nil)
	svc.now = clock.now

	task, err := svc.CreateTask(Task{
		Name: "on startup", Kind: KindProbe, Enabled: true,
		Triggers: []Trigger{{Kind: TriggerStartup}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if task.NextRunAt != 0 {
		t.Fatalf("startup-only next_run_at = %d, want 0", task.NextRunAt)
	}
	svc.tick()
	runs := waitRuns(t, svc, task.ID, 1)
	if runs[0].TriggerKind != TriggerStartup {
		t.Fatalf("run = %+v", runs[0])
	}
	svc.tick()
	clock.set(at(21, 10, 0))
	svc.tick()
	time.Sleep(50 * time.Millisecond)
	if ran.Load() != 1 {
		t.Fatalf("ran = %d, want once per process", ran.Load())
	}
	// A new process (new Service) fires it once again.
	svc2 := NewService(holder, okHandler(&ran), nil)
	svc2.now = clock.now
	svc2.tick()
	waitRuns(t, svc2, task.ID, 2)
	svc2.tick()
	time.Sleep(50 * time.Millisecond)
	if ran.Load() != 2 {
		t.Fatalf("ran = %d, want 2 after restart", ran.Load())
	}
}

func TestLegacyIntervalCompat(t *testing.T) {
	st, holder := openTestStore(t)
	clock := &fakeClock{t: at(21, 9, 0)}
	var ran atomic.Int64
	svc := NewService(holder, okHandler(&ran), nil)
	svc.now = clock.now

	// A pre-batch-5 row: only the old columns written, new columns at
	// their defaults ('[]' / '{}' / '' / 'user').
	id, err := st.DB.Insert(`INSERT INTO scheduler_tasks(name, kind, library_id, interval_minutes, enabled, next_run_at, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"legacy", KindScan, 0, 60, 1, at(21, 9, 30).Unix(), at(21, 8, 0).Unix())
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := svc.ListTasks()
	if err != nil || len(tasks) != 1 {
		t.Fatalf("tasks = %+v, %v", tasks, err)
	}
	if len(tasks[0].Triggers) != 0 || tasks[0].Origin != OriginUser || string(tasks[0].Options) != "{}" {
		t.Fatalf("legacy task decoded as %+v options=%s", tasks[0], tasks[0].Options)
	}

	svc.tick() // 09:00 < next 09:30
	if ran.Load() != 0 {
		t.Fatal("legacy task ran early")
	}
	clock.set(at(21, 9, 31))
	svc.tick()
	runs := waitRuns(t, svc, id, 1)
	if runs[0].TriggerKind != "legacy" {
		t.Fatalf("run = %+v, want trigger_kind=legacy", runs[0])
	}
	tasks, _ = svc.ListTasks()
	wantNext := at(21, 9, 31).Unix() + 3600
	if tasks[0].NextRunAt != wantNext || tasks[0].LastRunAt != at(21, 9, 31).Unix() {
		t.Fatalf("after legacy run last=%d next=%d, want next=%d", tasks[0].LastRunAt, tasks[0].NextRunAt, wantNext)
	}
}

func TestIntervalTriggerTick(t *testing.T) {
	_, holder := openTestStore(t)
	clock := &fakeClock{t: at(21, 9, 0)}
	var ran atomic.Int64
	svc := NewService(holder, okHandler(&ran), nil)
	svc.now = clock.now

	task, err := svc.CreateTask(Task{
		Name: "every 30m", Kind: KindCacheCleanup, Enabled: true,
		Triggers: []Trigger{{Kind: TriggerInterval, IntervalMinutes: 30}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if task.NextRunAt != at(21, 9, 30).Unix() || task.Category != "maintenance" {
		t.Fatalf("task = %+v", task)
	}
	clock.set(at(21, 9, 29))
	svc.tick()
	if ran.Load() != 0 {
		t.Fatal("interval trigger ran early")
	}
	clock.set(at(21, 9, 30))
	svc.tick()
	runs := waitRuns(t, svc, task.ID, 1)
	if runs[0].TriggerKind != TriggerInterval {
		t.Fatalf("run = %+v", runs[0])
	}
	tasks, _ := svc.ListTasks()
	if tasks[0].NextRunAt != at(21, 10, 0).Unix() {
		t.Fatalf("next_run_at = %s, want 10:00", time.Unix(tasks[0].NextRunAt, 0).In(testLoc))
	}
}

func TestUpdateDailyRecomputesNext(t *testing.T) {
	_, holder := openTestStore(t)
	clock := &fakeClock{t: at(21, 1, 0)}
	svc := NewService(holder, okHandler(nil), nil)
	svc.now = clock.now

	task, err := svc.CreateTask(Task{
		Name: "daily", Kind: KindScan, Enabled: true,
		Triggers: []Trigger{{Kind: TriggerDaily, TimeOfDay: "03:00"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if task.NextRunAt != at(21, 3, 0).Unix() {
		t.Fatalf("next = %s, want today 03:00", time.Unix(task.NextRunAt, 0).In(testLoc))
	}
	// Move later today: takes effect immediately.
	if err := svc.UpdateTask(task.ID, Task{
		Name: "daily", Kind: KindScan, Enabled: true,
		Triggers: []Trigger{{Kind: TriggerDaily, TimeOfDay: "05:00"}},
	}); err != nil {
		t.Fatal(err)
	}
	tasks, _ := svc.ListTasks()
	if tasks[0].NextRunAt != at(21, 5, 0).Unix() {
		t.Fatalf("next after update = %s, want today 05:00", time.Unix(tasks[0].NextRunAt, 0).In(testLoc))
	}
	// Move to a time already past today: next is tomorrow.
	if err := svc.UpdateTask(task.ID, Task{
		Name: "daily", Kind: KindScan, Enabled: true,
		Triggers: []Trigger{{Kind: TriggerDaily, TimeOfDay: "00:30"}},
	}); err != nil {
		t.Fatal(err)
	}
	tasks, _ = svc.ListTasks()
	if tasks[0].NextRunAt != at(22, 0, 30).Unix() {
		t.Fatalf("next after update = %s, want tomorrow 00:30", time.Unix(tasks[0].NextRunAt, 0).In(testLoc))
	}
	// Invalid trigger/options rejected on create and update.
	if _, err := svc.CreateTask(Task{Name: "bad", Kind: KindScan, Enabled: true,
		Triggers: []Trigger{{Kind: TriggerWeekly, TimeOfDay: "03:00"}}}); err == nil {
		t.Fatal("weekly without weekdays should fail")
	}
	if _, err := svc.CreateTask(Task{Name: "bad", Kind: KindDBOptimize, Enabled: true,
		Triggers: []Trigger{{Kind: TriggerDaily, TimeOfDay: "03:00"}},
		Options:  json.RawMessage(`{"keep":1}`)}); err == nil {
		t.Fatal("db_optimize with options should fail")
	}
	if err := svc.UpdateTask(task.ID, Task{Name: "daily", Kind: KindScan, Enabled: true,
		Triggers: []Trigger{{Kind: TriggerDaily, TimeOfDay: "99:00"}}}); err == nil {
		t.Fatal("bad time_of_day should fail on update")
	}
}
