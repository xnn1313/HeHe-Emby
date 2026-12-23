package scheduler

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"hehe-emby/internal/store"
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
	svc := NewService(holder, func(ctx context.Context, kind string, libraryID int64, progress func(int)) (string, error) {
		ran++
		progress(50)
		return "did " + kind, nil
	}, nil)
	svc.SeedDefaults()
	tasks, err := svc.ListTasks()
	if err != nil || len(tasks) != 3 {
		t.Fatalf("seeded tasks = %d, %v", len(tasks), err)
	}
	run, err := svc.RunNow(tasks[0].ID)
	if err != nil || run.Status != "running" {
		t.Fatalf("run = %+v, %v", run, err)
	}
	var runs []Run
	deadline := time.Now().Add(3 * time.Second)
	for {
		runs, err = svc.ListRuns(tasks[0].ID, 10)
		if err == nil && len(runs) == 1 && runs[0].Status == "done" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("runs = %+v, %v", runs, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if ran != 1 || runs[0].Progress != 100 {
		t.Fatalf("ran=%d progress=%d", ran, runs[0].Progress)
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
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	holder := store.NewHolder(st)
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
	deadline := time.Now().Add(3 * time.Second)
	for {
		runs, _ := svc.ListRuns(task.ID, 10)
		if len(runs) == 1 && runs[0].Status == "cancelled" && runs[0].CancelRequested {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("runs after cancel = %+v", runs)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if svc.CancelRun(run.ID) {
		t.Fatal("cancel of finished run should be false")
	}
}
