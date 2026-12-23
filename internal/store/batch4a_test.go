package store

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// TestSQLiteWALReadConcurrency (batch 4a): WAL + busy_timeout pragmas
// are live, the pool allows concurrent readers, a reader is not
// blocked by an open write transaction, and concurrent writers queue
// on busy_timeout instead of failing with "database is locked".
func TestSQLiteWALReadConcurrency(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	var journal string
	if err := s.DB.QueryRow(`PRAGMA journal_mode`).Scan(&journal); err != nil || journal != "wal" {
		t.Fatalf("journal_mode = %q, %v; want wal", journal, err)
	}
	var busy int
	if err := s.DB.QueryRow(`PRAGMA busy_timeout`).Scan(&busy); err != nil || busy != 5000 {
		t.Fatalf("busy_timeout = %d, %v; want 5000", busy, err)
	}
	var syncMode int
	if err := s.DB.QueryRow(`PRAGMA synchronous`).Scan(&syncMode); err != nil || syncMode != 1 {
		t.Fatalf("synchronous = %d, %v; want 1 (NORMAL)", syncMode, err)
	}
	if got := s.DB.Stats().MaxOpenConnections; got != 8 {
		t.Fatalf("MaxOpenConnections = %d, want 8", got)
	}

	if err := s.SetSetting("k", "v1"); err != nil {
		t.Fatal(err)
	}
	// Hold a write transaction open; a concurrent reader must still
	// complete promptly under WAL (old single-connection pool would
	// serialize it behind the writer).
	tx, err := s.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`UPDATE settings SET value = 'v2' WHERE key = 'k'`); err != nil {
		t.Fatal(err)
	}
	readDone := make(chan string, 1)
	go func() {
		v, _ := s.GetSetting("k")
		readDone <- v
	}()
	select {
	case v := <-readDone:
		if v != "v1" {
			t.Fatalf("reader during write tx saw %q, want snapshot v1", v)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reader blocked behind open write transaction")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if v, _ := s.GetSetting("k"); v != "v2" {
		t.Fatalf("after commit k = %q, want v2", v)
	}

	// Concurrent writers: single autocommit statements must all land.
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				if err := s.SetSetting(fmt.Sprintf("w%d-%d", w, i), "x"); err != nil {
					errs <- err
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent write failed: %v", err)
	}
}

// TestQueryCounter: wrapper statements are counted, reset works.
func TestQueryCounter(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.DB.ResetQueryCount()
	if _, err := s.UserCount(); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSetting("a", "1"); err != nil {
		t.Fatal(err)
	}
	if got := s.DB.QueryCount(); got != 2 {
		t.Fatalf("QueryCount = %d, want 2", got)
	}
	s.DB.ResetQueryCount()
	if got := s.DB.QueryCount(); got != 0 {
		t.Fatalf("QueryCount after reset = %d, want 0", got)
	}
}
