package store

import (
	"path/filepath"
	"testing"
)

// Batch 7 acceptance: importing users category does not touch libraries.
func TestSelectiveImportUsersOnly(t *testing.T) {
	st, err := OpenSQLite(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st.DB.Exec(`INSERT INTO users(name,password_hash,is_admin,created_at) VALUES('a','x',1,1)`)
	st.DB.Exec(`INSERT INTO libraries(name,type,created_at) VALUES('Movies','movies',1)`)
	data, n, err := st.ExportTables([]string{"users", "user_libraries", "api_keys", "sessions"})
	if err != nil || n != 1 {
		t.Fatalf("export = %d %v", n, err)
	}
	// mutate both, then import users only
	st.DB.Exec(`UPDATE users SET name='changed'`)
	st.DB.Exec(`UPDATE libraries SET name='ChangedLib'`)
	if _, err := st.ImportTables(data); err != nil {
		t.Fatal(err)
	}
	var uname, lname string
	st.DB.QueryRow(`SELECT name FROM users`).Scan(&uname)
	st.DB.QueryRow(`SELECT name FROM libraries`).Scan(&lname)
	if uname != "a" {
		t.Fatalf("users not restored: %s", uname)
	}
	if lname != "ChangedLib" {
		t.Fatalf("libraries touched by users-only restore: %s", lname)
	}
}
