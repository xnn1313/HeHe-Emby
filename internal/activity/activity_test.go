package activity

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"hehe-emby/internal/store"
)

func TestEmitListAndDrop(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := NewService(store.NewHolder(st), nil)
	ctx, cancel := context.WithCancel(context.Background())
	go svc.Start(ctx)
	defer cancel()

	if !svc.Emit(TypeAuthFailed, SeverityWarn, "alice", "1.2.3.4", map[string]any{"ip": "1.2.3.4"}) {
		t.Fatal("emit should queue")
	}
	svc.Emit(TypePlaybackStart, "", "bob", "item:1", nil)

	deadline := time.Now().Add(3 * time.Second)
	for {
		evs, total, err := svc.List("", "", 50, 0)
		if err == nil && total == 2 {
			if evs[0].Type != TypePlaybackStart || evs[1].Type != TypeAuthFailed {
				t.Fatalf("order = %s,%s", evs[0].Type, evs[1].Type)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("events not persisted: total=%d err=%v", total, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	evs, total, err := svc.List(TypeAuthFailed, "", 50, 0)
	if err != nil || total != 1 || len(evs) != 1 || evs[0].Actor != "alice" {
		t.Fatalf("filtered = %+v total=%d err=%v", evs, total, err)
	}

	// Full buffer drops instead of blocking (no writer running).
	idle := NewService(store.NewHolder(st), nil)
	idle.ch = make(chan Event, 1)
	idle.Emit(TypeAuthFailed, "", "a", "b", nil)
	if idle.Emit(TypeAuthFailed, "", "a", "b", nil) {
		t.Fatal("second emit on full buffer should drop")
	}
	if idle.Dropped() != 1 {
		t.Fatalf("dropped = %d, want 1", idle.Dropped())
	}
}
