package scheduler

import (
	"path/filepath"
	"testing"

	"nova-server/internal/store"
)

func TestSchedulerRun(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	holder := store.NewHolder(st)
	ran := 0
	svc := NewService(holder, func(kind string, libraryID int64) (string, error) {
		ran++
		return "did " + kind, nil
	}, nil)
	svc.SeedDefaults()
	tasks, err := svc.ListTasks()
	if err != nil || len(tasks) != 3 {
		t.Fatalf("seeded tasks = %d, %v", len(tasks), err)
	}
	run, err := svc.RunNow(tasks[0].ID)
	if err != nil || run.Status != "done" || ran != 1 {
		t.Fatalf("run = %+v, %v", run, err)
	}
	runs, err := svc.ListRuns(tasks[0].ID, 10)
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs = %+v, %v", runs, err)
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
