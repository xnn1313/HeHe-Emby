package auth

import (
	"path/filepath"
	"testing"
	"time"

	"hehe-emby/internal/store"
)

func TestProfileAndPrefs(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := NewService(store.NewHolder(st), filepath.Join(dir, "setup_code.txt"), time.Hour)
	code, _ := svc.EnsureSetupCode()
	_, user, err := svc.CompleteSetup(code, "admin", "secret1", "127.0.0.1", "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.ChangeOwnPassword(user.ID, "wrong", "secret2"); err == nil {
		t.Fatal("wrong current password accepted")
	}
	if err := svc.ChangeOwnPassword(user.ID, "secret1", "secret2"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.Login("admin", "secret2", "127.0.0.1", "test"); err != nil {
		t.Fatalf("login with new password: %v", err)
	}
	prefs, err := svc.SetPrefs(user.ID, map[string]any{"poster_scale": 1.25, "theme": "light"})
	if err != nil {
		t.Fatal(err)
	}
	if prefs["poster_scale"] != 1.25 {
		t.Fatalf("prefs = %v", prefs)
	}
	got, err := svc.GetPrefs(user.ID)
	if err != nil || got["theme"] != "light" {
		t.Fatalf("got prefs %v, %v", got, err)
	}
	if _, err := svc.SetPrefs(user.ID, map[string]any{"theme": nil}); err != nil {
		t.Fatal(err)
	}
	got, _ = svc.GetPrefs(user.ID)
	if _, ok := got["theme"]; ok {
		t.Fatal("theme should be deleted")
	}
}
