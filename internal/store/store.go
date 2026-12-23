// Package store is the data layer: SQLite or PostgreSQL behind one dialect
// shim, with numbered SQL migrations per dialect. All queries in the app are
// written with ? placeholders; the DB wrapper rebinds them for PostgreSQL.
package store

import (
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

//go:embed migrations/sqlite/*.sql migrations/pg/*.sql
var migrationsFS embed.FS

// Dialect abstracts the SQL differences between SQLite and PostgreSQL.
type Dialect struct {
	Name string // "sqlite" | "postgres"
}

var (
	SQLite   = Dialect{Name: "sqlite"}
	Postgres = Dialect{Name: "postgres"}
)

func (d Dialect) IsPostgres() bool { return d.Name == "postgres" }

// Rebind converts ? placeholders to $1..$n for PostgreSQL.
func (d Dialect) Rebind(query string) string {
	if !d.IsPostgres() {
		return query
	}
	var b strings.Builder
	n := 0
	for _, c := range query {
		if c == '?' {
			n++
			b.WriteString("$")
			b.WriteString(strconv.Itoa(n))
		} else {
			b.WriteRune(c)
		}
	}
	return b.String()
}

// LikeOp is the case-insensitive LIKE operator for the dialect.
func (d Dialect) LikeOp() string {
	if d.IsPostgres() {
		return "ILIKE"
	}
	return "LIKE"
}

// DB wraps *sql.DB with dialect-aware Exec/Query/QueryRow/Insert.
type DB struct {
	*sql.DB
	dialect Dialect
	// queries counts statements issued through the wrapper methods
	// below (direct db.DB.* calls bypass it). It exists so tests can
	// assert bounded query counts on list paths (N+1 regression guard)
	// and diagnostics can sample statement volume; one atomic add per
	// statement is negligible next to the statement itself.
	queries atomic.Int64
}

func (db *DB) Dialect() Dialect { return db.dialect }

// QueryCount returns statements issued through the wrapper so far.
func (db *DB) QueryCount() int64 { return db.queries.Load() }

// ResetQueryCount zeroes the wrapper statement counter.
func (db *DB) ResetQueryCount() { db.queries.Store(0) }

func (db *DB) Exec(query string, args ...any) (sql.Result, error) {
	db.queries.Add(1)
	return db.DB.Exec(db.dialect.Rebind(query), args...)
}

func (db *DB) Query(query string, args ...any) (*sql.Rows, error) {
	db.queries.Add(1)
	return db.DB.Query(db.dialect.Rebind(query), args...)
}

func (db *DB) QueryRow(query string, args ...any) *sql.Row {
	db.queries.Add(1)
	return db.DB.QueryRow(db.dialect.Rebind(query), args...)
}

// Tx is a transaction with the same dialect-aware surface as DB, so
// multi-statement units of work (a scan round) commit or roll back
// atomically on both SQLite and PostgreSQL. On SQLite the DSN sets
// _txlock=immediate, so Begin takes the write lock up front (queued by
// busy_timeout) instead of failing on a deferred read-to-write upgrade.
type Tx struct {
	tx      *sql.Tx
	dialect Dialect
	parent  *DB
}

// Begin starts a transaction. Callers must Commit or Rollback.
func (db *DB) Begin() (*Tx, error) {
	tx, err := db.DB.Begin()
	if err != nil {
		return nil, err
	}
	return &Tx{tx: tx, dialect: db.dialect, parent: db}, nil
}

func (t *Tx) Exec(query string, args ...any) (sql.Result, error) {
	t.parent.queries.Add(1)
	return t.tx.Exec(t.dialect.Rebind(query), args...)
}

func (t *Tx) Query(query string, args ...any) (*sql.Rows, error) {
	t.parent.queries.Add(1)
	return t.tx.Query(t.dialect.Rebind(query), args...)
}

func (t *Tx) QueryRow(query string, args ...any) *sql.Row {
	t.parent.queries.Add(1)
	return t.tx.QueryRow(t.dialect.Rebind(query), args...)
}

// Insert mirrors DB.Insert inside the transaction.
func (t *Tx) Insert(query string, args ...any) (int64, error) {
	t.parent.queries.Add(1)
	if t.dialect.IsPostgres() {
		var id int64
		err := t.tx.QueryRow(t.dialect.Rebind(query)+" RETURNING id", args...).Scan(&id)
		return id, err
	}
	res, err := t.tx.Exec(query, args...)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (t *Tx) Commit() error   { return t.tx.Commit() }
func (t *Tx) Rollback() error { return t.tx.Rollback() }

// Insert runs an INSERT and returns the new row id (RETURNING on PostgreSQL).
func (db *DB) Insert(query string, args ...any) (int64, error) {
	db.queries.Add(1)
	if db.dialect.IsPostgres() {
		var id int64
		err := db.DB.QueryRow(db.dialect.Rebind(query)+" RETURNING id", args...).Scan(&id)
		return id, err
	}
	res, err := db.DB.Exec(query, args...)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// Store wraps the database handle.
type Store struct {
	DB      *DB
	dialect Dialect
}

func (s *Store) Dialect() Dialect { return s.dialect }

// Open opens the SQLite database at path (kept for compatibility).
func Open(path string) (*Store, error) { return OpenSQLite(path) }

// OpenSQLite opens (creating if needed) the SQLite database and migrates it.
//
// Concurrency model (batch 4a): WAL journal mode lets readers run
// concurrently with the single writer, so the pool allows several
// connections instead of serializing every browse request behind a
// scan's writes. Writer-vs-writer contention is absorbed by
// busy_timeout (statements queue inside SQLite instead of failing
// with "database is locked"); all app writes are single autocommit
// statements, and the only explicit transaction (migrations, at
// open) takes the write lock up front via _txlock=immediate, so the
// deferred-upgrade SQLITE_BUSY_SNAPSHOT trap does not apply.
// synchronous(NORMAL) is the standard WAL pairing: durable across
// process crashes, only an OS crash/power loss can lose the last
// committed transactions. A separate read-only pool was rejected:
// every query in the app goes through this one handle, and splitting
// read/write routing across all call sites is far riskier than the
// bounded pool below. ":memory:" keeps a single connection, since
// each connection would otherwise see its own empty database.
func OpenSQLite(path string) (*Store, error) {
	dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)" +
		"&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)&_pragma=temp_store(MEMORY)" +
		"&_pragma=cache_size(-2000)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	if path == ":memory:" {
		db.SetMaxOpenConns(1)
	} else {
		// Bounded read concurrency under WAL (see above). 8 readers
		// cover poster-wall/sync bursts; more only adds writer queue.
		db.SetMaxOpenConns(8)
		db.SetMaxIdleConns(4)
	}
	s := &Store{DB: &DB{DB: db, dialect: SQLite}, dialect: SQLite}
	if err := s.migrate("migrations/sqlite"); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// OpenPostgres connects to PostgreSQL via DSN and migrates it.
func OpenPostgres(dsn string) (*Store, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("open postgres: %w", err)
	}
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(30 * time.Minute)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("connect postgres: %w", err)
	}
	s := &Store{DB: &DB{DB: db, dialect: Postgres}, dialect: Postgres}
	if err := s.migrate("migrations/pg"); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.DB.Close() }

func (s *Store) migrate(dir string) error {
	if _, err := s.DB.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY,
		name TEXT NOT NULL,
		applied_at BIGINT NOT NULL
	)`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}
	entries, err := fs.ReadDir(migrationsFS, dir)
	if err != nil {
		return err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".sql") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)

	applied := map[int]bool{}
	rows, err := s.DB.Query(`SELECT version FROM schema_migrations`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			rows.Close()
			return err
		}
		applied[v] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	for _, name := range names {
		var version int
		if _, err := fmt.Sscanf(name, "%04d_", &version); err != nil {
			return fmt.Errorf("migration %s: bad name", name)
		}
		if applied[version] {
			continue
		}
		body, err := migrationsFS.ReadFile(dir + "/" + name)
		if err != nil {
			return err
		}
		tx, err := s.DB.Begin()
		if err != nil {
			return err
		}
		// pgx does not accept multi-statement Exec; run statements one by one.
		for _, stmt := range splitStatements(string(body)) {
			if _, err := tx.Exec(stmt); err != nil {
				tx.Rollback()
				return fmt.Errorf("apply %s: %w", name, err)
			}
		}
		if _, err := tx.Exec(`INSERT INTO schema_migrations(version, name, applied_at) VALUES (?, ?, ?)`,
			version, name, time.Now().Unix()); err != nil {
			tx.Rollback()
			return fmt.Errorf("record %s: %w", name, err)
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func splitStatements(sqlText string) []string {
	var out []string
	for _, part := range strings.Split(sqlText, ";\n") {
		// Strip comment-only lines, keep the rest.
		var lines []string
		for _, line := range strings.Split(part, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "--") {
				continue
			}
			lines = append(lines, line)
		}
		stmt := strings.TrimSpace(strings.Join(lines, "\n"))
		if stmt != "" {
			out = append(out, stmt)
		}
	}
	return out
}

// GetSetting returns a settings value or "" if unset.
func (s *Store) GetSetting(key string) (string, error) {
	var v string
	err := s.DB.QueryRow(`SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return v, err
}

// SetSetting upserts a settings value.
func (s *Store) SetSetting(key, value string) error {
	_, err := s.DB.Exec(`INSERT INTO settings(key, value, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		key, value, time.Now().Unix())
	return err
}

// UserCount returns the number of user rows.
func (s *Store) UserCount() (int, error) {
	var n int
	err := s.DB.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n)
	return n, err
}

// Holder is a swappable Store reference (setup may switch the database).
type Holder struct {
	mu  sync.RWMutex
	cur *Store
}

func NewHolder(s *Store) *Holder { return &Holder{cur: s} }

func (h *Holder) Get() *Store {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.cur
}

// Swap replaces the current store and returns the old one (caller closes it).
func (h *Holder) Swap(s *Store) *Store {
	h.mu.Lock()
	defer h.mu.Unlock()
	old := h.cur
	h.cur = s
	return old
}
