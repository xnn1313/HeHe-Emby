package store

import (
	"database/sql"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// Batch 5a migration 0014: upgrading a database at 0013 must preserve
// people + item_people links, backfill provider_ids from tmdb_id, and
// drop the name UNIQUE constraint (homonyms with distinct external
// ids coexist).
func TestBatch5aMigration0014Upgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_txlock=immediate"
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	raw.SetMaxOpenConns(1)
	s := &Store{DB: &DB{DB: raw, dialect: SQLite}, dialect: SQLite}
	defer s.Close()

	// Apply migrations 0001..0013 exactly as migrate() would, then
	// seed pre-0014 people data.
	if _, err := s.DB.Exec(`CREATE TABLE schema_migrations (
		version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at BIGINT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	entries, err := fs.ReadDir(migrationsFS, "migrations/sqlite")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".sql") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for _, name := range names {
		var version int
		if _, err := fmt.Sscanf(name, "%04d_", &version); err != nil || version > 13 {
			continue
		}
		body, err := migrationsFS.ReadFile("migrations/sqlite/" + name)
		if err != nil {
			t.Fatal(err)
		}
		tx, err := s.DB.Begin()
		if err != nil {
			t.Fatal(err)
		}
		for _, stmt := range splitStatements(string(body)) {
			if _, err := tx.Exec(stmt); err != nil {
				tx.Rollback()
				t.Fatalf("apply %s: %v", name, err)
			}
		}
		if _, err := tx.Exec(`INSERT INTO schema_migrations(version, name, applied_at) VALUES (?, ?, ?)`,
			version, name, time.Now().Unix()); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	seed := []string{
		`INSERT INTO libraries(id, name, type) VALUES (1, 'Films', 'movie')`,
		`INSERT INTO items(id, library_id, type, name) VALUES (1, 1, 'movie', 'Film')`,
		`INSERT INTO people(id, name, tmdb_id, image_path, hidden) VALUES (1, 'Keanu Reeves', '6384', '/meta/people/6384.jpg', 0)`,
		`INSERT INTO people(id, name, tmdb_id) VALUES (2, 'No IDs', '')`,
		`INSERT INTO item_people(item_id, person_id, role, character_name, sort_order) VALUES (1, 1, 'Actor', 'Neo', 0)`,
		`INSERT INTO item_people(item_id, person_id, role, character_name, sort_order) VALUES (1, 2, 'Director', '', 1)`,
	}
	for _, q := range seed {
		if _, err := s.DB.Exec(q); err != nil {
			t.Fatalf("seed %q: %v", q, err)
		}
	}

	// Upgrade: only 0014 should run.
	if err := s.migrate("migrations/sqlite"); err != nil {
		t.Fatalf("migrate to 0014: %v", err)
	}
	var cnt int
	if err := s.DB.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&cnt); err != nil || cnt != 19 {
		t.Fatalf("schema_migrations = %d, %v; want 19", cnt, err)
	}

	var providerIDs, imdbID, imagePath string
	if err := s.DB.QueryRow(`SELECT provider_ids, imdb_id, image_path FROM people WHERE id = 1`).
		Scan(&providerIDs, &imdbID, &imagePath); err != nil {
		t.Fatal(err)
	}
	if providerIDs != `{"tmdb":"6384"}` || imdbID != "" || imagePath != "/meta/people/6384.jpg" {
		t.Fatalf("backfill = provider_ids %q imdb %q image %q", providerIDs, imdbID, imagePath)
	}
	if err := s.DB.QueryRow(`SELECT provider_ids FROM people WHERE id = 2`).Scan(&providerIDs); err != nil || providerIDs != "{}" {
		t.Fatalf("empty person provider_ids = %q, %v; want {}", providerIDs, err)
	}

	// Links survived the table rebuild and still satisfy FKs.
	var links int
	if err := s.DB.QueryRow(`SELECT COUNT(*) FROM item_people`).Scan(&links); err != nil || links != 2 {
		t.Fatalf("item_people = %d, %v; want 2", links, err)
	}
	rows, err := s.DB.Query(`PRAGMA foreign_key_check`)
	if err != nil {
		t.Fatal(err)
	}
	if rows.Next() {
		t.Fatal("foreign_key_check reported violations after 0014")
	}
	rows.Close()

	// Name is no longer unique: a homonym with a different TMDB id
	// inserts fine and gets a fresh id past the preserved maximum.
	id, err := s.DB.Insert(`INSERT INTO people(name, tmdb_id, imdb_id, provider_ids) VALUES (?, ?, ?, ?)`,
		"Keanu Reeves", "99999", "nm0000206", `{"imdb":"nm0000206","tmdb":"99999"}`)
	if err != nil {
		t.Fatalf("homonym insert: %v", err)
	}
	if id <= 2 {
		t.Fatalf("homonym id = %d, want > 2", id)
	}
}
