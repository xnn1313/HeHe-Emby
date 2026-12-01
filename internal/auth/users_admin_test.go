package auth

import (
	"path/filepath"
	"testing"
	"time"

	"nova-server/internal/store"
)

func TestUserAdmin(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	holder := store.NewHolder(st)
	svc := NewService(holder, filepath.Join(dir, "setup_code.txt"), time.Hour)
	code, _ := svc.EnsureSetupCode()
	adminToken, admin, err := svc.CompleteSetup(code, "admin", "secret1", "127.0.0.1", "test")
	if err != nil {
		t.Fatal(err)
	}

	u2, err := svc.CreateUser("bob", "secret2", false)
	if err != nil {
		t.Fatal(err)
	}
	u3, err := svc.CreateUser("carol", "secret3", false)
	if err != nil {
		t.Fatal(err)
	}
	// Batch disable.
	tru := true
	n, _ := svc.BatchUpdateUsers([]int64{u2.ID, u3.ID}, nil, &tru)
	if n != 2 {
		t.Fatalf("batch affected = %d", n)
	}
	if _, _, err := svc.Login("bob", "secret2", "127.0.0.1", "test"); err == nil {
		t.Fatal("disabled user should not log in")
	}
	// Last admin protection.
	fals := false
	if _, err := svc.UpdateUser(admin.ID, UserUpdate{Disabled: &tru}); err == nil {
		t.Fatal("disabling last admin should fail")
	}
	if err := svc.DeleteUser(admin.ID); err == nil {
		t.Fatal("deleting last admin should fail")
	}
	// Import preview + apply.
	entries := []ImportEntry{{Name: "dave", Password: "secret4"}, {Name: "bob", Password: "secret9"}}
	created, skipped, _ := svc.ImportUsers(entries, true)
	if len(created) != 1 || len(skipped) != 1 {
		t.Fatalf("preview created=%v skipped=%v", created, skipped)
	}
	if _, err := svc.GetUser(999); err == nil {
		t.Fatal("preview should not create")
	}
	created, _, _ = svc.ImportUsers(entries, false)
	if len(created) != 1 {
		t.Fatalf("import created = %v", created)
	}
	// Sessions: admin session listed, revoke works.
	sessions, err := svc.ListSessions()
	if err != nil || len(sessions) != 1 {
		t.Fatalf("sessions = %+v, %v", sessions, err)
	}
	if _, err := svc.AuthenticateSession(adminToken); err != nil {
		t.Fatal(err)
	}
	svc.RevokeSession(sessions[0].TokenHash)
	if _, err := svc.AuthenticateSession(adminToken); err == nil {
		t.Fatal("revoked session should fail")
	}
	// Max concurrent persists.
	mc := 2
	if _, err := svc.UpdateUser(u2.ID, UserUpdate{Disabled: &fals, MaxConcurrent: &mc}); err != nil {
		t.Fatal(err)
	}
	got, _ := svc.GetUser(u2.ID)
	if got.MaxConcurrent != 2 || got.Disabled {
		t.Fatalf("user = %+v", got)
	}
}
