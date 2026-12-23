package store

import (
	"database/sql"
	"os"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
)

func TestRebind(t *testing.T) {
	if got := Postgres.Rebind("SELECT * FROM t WHERE a = ? AND b = ?"); got != "SELECT * FROM t WHERE a = $1 AND b = $2" {
		t.Fatalf("Rebind = %q", got)
	}
	if got := SQLite.Rebind("SELECT ?"); got != "SELECT ?" {
		t.Fatalf("sqlite Rebind = %q", got)
	}
	if Postgres.LikeOp() != "ILIKE" || SQLite.LikeOp() != "LIKE" {
		t.Fatal("LikeOp wrong")
	}
}

// TestPostgresStore runs when HEHE_TEST_PG_DSN points at a scratch database.
func TestPostgresStore(t *testing.T) {
	dsn := os.Getenv("HEHE_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("HEHE_TEST_PG_DSN not set")
	}
	raw, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`DROP SCHEMA public CASCADE; CREATE SCHEMA public`); err != nil {
		t.Fatal(err)
	}
	raw.Close()

	s, err := OpenPostgres(dsn)
	if err != nil {
		t.Fatalf("OpenPostgres: %v", err)
	}
	defer s.Close()
	if n, err := s.UserCount(); err != nil || n != 0 {
		t.Fatalf("UserCount = %d, %v", n, err)
	}
	if err := s.SetSetting("k", "v1"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSetting("k", "v2"); err != nil {
		t.Fatal(err)
	}
	if v, err := s.GetSetting("k"); err != nil || v != "v2" {
		t.Fatalf("GetSetting = %q, %v", v, err)
	}
	id, err := s.DB.Insert(`INSERT INTO users(name, password_hash, is_admin, disabled, created_at) VALUES (?, ?, 1, 0, ?)`, "admin", "x", 1)
	if err != nil || id <= 0 {
		t.Fatalf("Insert user = %d, %v", id, err)
	}
	var cnt int
	if err := s.DB.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&cnt); err != nil || cnt != 17 {
		t.Fatalf("schema_migrations = %d, %v; want 17", cnt, err)
	}
}
