package store

// Batch 7: per-category table export/import for selective backup.
// Dump format: {"tables":{name:{"columns":[...],"rows":[[...]]}}}

import (
	"encoding/json"
	"fmt"
	"strings"
)

type TableDump struct {
	Columns []string `json:"columns"`
	Rows    [][]any  `json:"rows"`
}

type CategoryDump struct {
	Tables map[string]*TableDump `json:"tables"`
}

var backupTableAllowed = map[string]bool{}

func init() {
	for _, t := range []string{
		"users", "user_libraries", "api_keys", "sessions",
		"libraries", "library_paths",
		"items", "item_files", "item_images", "item_tags", "item_markers", "scans", "scan_runs",
		"people", "item_people",
		"user_data", "person_user_data", "user_prefs", "display_prefs",
		"settings", "notify_switches", "webhooks", "cover_styles", "cover_overrides", "cover_fonts", "chart_cache", "cover_lib_settings",
		"plugins", "plugin_repos", "plugin_ops", "scheduler_tasks", "scheduler_runs",
		"activity_events", "login_failures", "metrics_samples", "usage_counts", "probe_failures",
	} {
		backupTableAllowed[t] = true
	}
}

// ExportTables dumps the named tables; missing tables are skipped.
func (s *Store) ExportTables(tables []string) ([]byte, int64, error) {
	dump := CategoryDump{Tables: map[string]*TableDump{}}
	var total int64
	for _, table := range tables {
		if !backupTableAllowed[table] {
			return nil, 0, fmt.Errorf("table %q not exportable", table)
		}
		rows, err := s.DB.Query(`SELECT * FROM ` + table)
		if err != nil {
			continue // table absent in this schema version
		}
		cols, err := rows.Columns()
		if err != nil {
			rows.Close()
			return nil, 0, err
		}
		td := &TableDump{Columns: cols, Rows: [][]any{}}
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				rows.Close()
				return nil, 0, err
			}
			for i, v := range vals {
				if b, ok := v.([]byte); ok {
					vals[i] = string(b)
				}
			}
			td.Rows = append(td.Rows, vals)
			total++
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, 0, err
		}
		dump.Tables[table] = td
	}
	data, err := json.Marshal(dump)
	return data, total, err
}

// ImportTables replaces the dumped tables' contents in one
// transaction; other tables are untouched. FK checks are deferred
// where the dialect supports it.
func (s *Store) ImportTables(data []byte) (int64, error) {
	var dump CategoryDump
	if err := json.Unmarshal(data, &dump); err != nil {
		return 0, err
	}
	for table := range dump.Tables {
		if !backupTableAllowed[table] {
			return 0, fmt.Errorf("table %q not importable", table)
		}
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if s.dialect.IsPostgres() {
		tx.Exec(`SET CONSTRAINTS ALL DEFERRED`)
	} else {
		tx.Exec(`PRAGMA defer_foreign_keys = ON`)
	}
	var total int64
	// Delete in reverse dependency-ish order, insert in dump order;
	// deferred FKs make order non-critical within the transaction.
	for table := range dump.Tables {
		if _, err := tx.Exec(`DELETE FROM ` + table); err != nil {
			return 0, fmt.Errorf("clear %s: %w", table, err)
		}
	}
	for table, td := range dump.Tables {
		if len(td.Rows) == 0 {
			continue
		}
		ph := make([]string, len(td.Columns))
		for i := range ph {
			ph[i] = "?"
		}
		q := fmt.Sprintf(`INSERT INTO %s (%s) VALUES (%s)`, table,
			strings.Join(td.Columns, ","), strings.Join(ph, ","))
		for _, row := range td.Rows {
			if _, err := tx.Exec(q, row...); err != nil {
				return 0, fmt.Errorf("insert %s: %w", table, err)
			}
			total++
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return total, nil
}
