package activity

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"hehe-emby/internal/store"
)

func openTestService(t *testing.T) (*Service, *store.Store, context.CancelFunc) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	svc := NewService(store.NewHolder(st), nil)
	ctx, cancel := context.WithCancel(context.Background())
	go svc.Start(ctx)
	return svc, st, cancel
}

func waitTotal(t *testing.T, svc *Service, want int64) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		_, total, err := svc.List("", "", 1, 0)
		if err == nil && total == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("total = %d err=%v, want %d", total, err, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRegistryCatalog(t *testing.T) {
	reg := Registry()
	// The batch-5 spec enumerates 32 types (auth 3, user 4, library 6,
	// item 4, metadata 2, playback 2, plugin 4, backup 3, system 3,
	// ratelimit 1).
	if len(reg) != 32 {
		t.Fatalf("registry size = %d, want 32", len(reg))
	}
	seen := map[string]bool{}
	for _, def := range reg {
		if def.Key == "" || def.Name == "" || def.Severity == "" || len(def.PayloadFields) == 0 {
			t.Fatalf("incomplete definition: %+v", def)
		}
		if seen[def.Key] {
			t.Fatalf("duplicate key %s", def.Key)
		}
		seen[def.Key] = true
		got, ok := Lookup(def.Key)
		if !ok || got.Key != def.Key {
			t.Fatalf("Lookup(%s) = %+v, %v", def.Key, got, ok)
		}
	}
	if _, ok := Lookup("nope.nope"); ok {
		t.Fatal("Lookup of unknown key should miss")
	}
	// Legacy aliases point at canonical values.
	if TypeAuthFailed != "auth.login_failed" ||
		TypeUserDisabled != "user.updated" ||
		TypeUserPolicyChanged != "user.updated" ||
		TypeLibraryScanDone != "library.scan_completed" ||
		TypeUserCreated != "user.created" ||
		TypeUserDeleted != "user.deleted" ||
		TypePlaybackStart != "playback.start" {
		t.Fatal("legacy alias values changed unexpectedly")
	}
	// Registry returns a copy.
	reg[0].PayloadFields[0] = "mutated"
	if Registry()[0].PayloadFields[0] == "mutated" {
		t.Fatal("Registry must return copies")
	}
}

func TestEmitUnregisteredAndDefaultSeverity(t *testing.T) {
	svc, _, cancel := openTestService(t)
	defer cancel()

	if err := svc.EmitE("bogus.event", "", "a", "b", nil); err == nil {
		t.Fatal("EmitE unregistered should error")
	}
	if svc.Emit("bogus.event", "", "a", "b", nil) {
		t.Fatal("Emit unregistered should return false")
	}
	if svc.Dropped() != 0 {
		t.Fatalf("unregistered emit must not count as dropped, got %d", svc.Dropped())
	}

	var mu sync.Mutex
	var got []Event
	svc.OnEvent = func(ev Event) {
		mu.Lock()
		got = append(got, ev)
		mu.Unlock()
	}
	// Empty severity takes the registry default (warn for login_failed).
	if err := svc.EmitE(TypeAuthLoginFailed, "", "alice", "1.2.3.4", nil); err != nil {
		t.Fatal(err)
	}
	waitTotal(t, svc, 1)
	evs, _, err := svc.List(TypeAuthLoginFailed, "", 10, 0)
	if err != nil || len(evs) != 1 {
		t.Fatalf("list = %+v err=%v", evs, err)
	}
	if evs[0].Severity != SeverityWarn {
		t.Fatalf("severity = %s, want registry default warn", evs[0].Severity)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0].ID != evs[0].ID || got[0].Type != TypeAuthLoginFailed {
		t.Fatalf("OnEvent got %+v", got)
	}
}

func TestListCursorPagination(t *testing.T) {
	svc, _, cancel := openTestService(t)
	defer cancel()
	for i := 0; i < 5; i++ {
		if !svc.Emit(TypeItemAdded, "", "sys", "item", map[string]any{"n": i}) {
			t.Fatal("emit failed")
		}
	}
	svc.Emit(TypePlaybackStart, "", "bob", "item", nil)
	waitTotal(t, svc, 6)

	var ids []int64
	cursor := int64(0)
	for page := 0; ; page++ {
		evs, next, total, err := svc.ListCursor(TypeItemAdded, "", cursor, 2)
		if err != nil {
			t.Fatal(err)
		}
		if total != 5 {
			t.Fatalf("total = %d, want 5", total)
		}
		for _, ev := range evs {
			ids = append(ids, ev.ID)
		}
		if next == 0 {
			if page != 2 {
				t.Fatalf("pages = %d, want 3", page+1)
			}
			break
		}
		if next != evs[len(evs)-1].ID {
			t.Fatalf("nextCursor = %d, want last id %d", next, evs[len(evs)-1].ID)
		}
		cursor = next
		if page > 5 {
			t.Fatal("cursor loop not terminating")
		}
	}
	if len(ids) != 5 {
		t.Fatalf("collected %d ids, want 5", len(ids))
	}
	for i := 1; i < len(ids); i++ {
		if ids[i] >= ids[i-1] {
			t.Fatalf("ids not strictly descending: %v", ids)
		}
	}
}

func TestLegacyStoredTypeCompatibility(t *testing.T) {
	svc, st, cancel := openTestService(t)
	defer cancel()
	insert := func(typ string) {
		if _, err := st.DB.Exec(
			`INSERT INTO activity_events(type, severity, actor, target, payload_json, created_at)
			 VALUES (?, 'warn', 'a', 'b', '{}', ?)`, typ, time.Now().Unix()); err != nil {
			t.Fatal(err)
		}
	}
	insert("auth.failed")
	insert(TypeAuthLoginFailed)
	insert("user.disabled")
	insert("user.policy_changed")
	insert(TypeUserUpdated)
	insert(TypeUserCreated)

	evs, total, err := svc.List(TypeAuthLoginFailed, "", 10, 0)
	if err != nil || total != 2 || len(evs) != 2 {
		t.Fatalf("auth list total=%d len=%d err=%v", total, len(evs), err)
	}
	evs, next, total, err := svc.ListCursor(TypeUserUpdated, "", 0, 10)
	if err != nil || total != 3 || len(evs) != 3 || next != 0 {
		t.Fatalf("user cursor total=%d len=%d next=%d err=%v", total, len(evs), next, err)
	}
	// Querying by the legacy name resolves to the same set.
	if _, total, err = svc.List("auth.failed", "", 10, 0); err != nil || total != 2 {
		t.Fatalf("legacy-name query total=%d err=%v", total, err)
	}
}
