package backup

// Batch 7: selective backup categories, manifest v2, pending-restore
// staging with category choice, retention by count+days, last result.

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Category is one selectable backup slice.
type Category struct {
	Key    string   `json:"key"`
	Name   string   `json:"name"`
	Tables []string `json:"tables,omitempty"` // empty = file-based (metadata)
}

// Categories is the fixed 10-category checklist (spec batch 7).
var Categories = []Category{
	{Key: "users", Name: "用户与密钥", Tables: []string{"users", "user_libraries", "api_keys", "sessions"}},
	{Key: "libraries", Name: "媒体库", Tables: []string{"libraries", "library_paths"}},
	{Key: "items", Name: "条目", Tables: []string{"items", "item_files", "item_images", "item_tags", "item_markers", "scans", "scan_runs"}},
	{Key: "people", Name: "人物", Tables: []string{"people", "item_people"}},
	{Key: "userdata", Name: "观看数据", Tables: []string{"user_data", "person_user_data", "user_prefs", "display_prefs"}},
	{Key: "settings", Name: "系统设置", Tables: []string{"settings", "notify_switches", "webhooks", "cover_styles", "cover_overrides", "cover_fonts", "chart_cache", "cover_lib_settings"}},
	{Key: "plugins", Name: "插件", Tables: []string{"plugins", "plugin_repos", "plugin_ops"}},
	{Key: "tasks", Name: "计划任务", Tables: []string{"scheduler_tasks", "scheduler_runs"}},
	{Key: "activity", Name: "活动与日志数据", Tables: []string{"activity_events", "login_failures", "metrics_samples", "usage_counts", "probe_failures"}},
	{Key: "metadata", Name: "元数据文件"},
}

func CategoryByKey(key string) (Category, bool) {
	for _, c := range Categories {
		if c.Key == key {
			return c, true
		}
	}
	return Category{}, false
}

// AllCategoryKeys returns every key in checklist order.
func AllCategoryKeys() []string {
	out := make([]string, len(Categories))
	for i, c := range Categories {
		out[i] = c.Key
	}
	return out
}

// NormalizeCategories validates + dedupes; empty means all.
func NormalizeCategories(in []string) ([]string, error) {
	if len(in) == 0 {
		return AllCategoryKeys(), nil
	}
	seen := map[string]bool{}
	var out []string
	for _, k := range in {
		if _, ok := CategoryByKey(k); !ok {
			return nil, fmt.Errorf("unknown backup category %q", k)
		}
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out, nil
}

// TablesFor returns the DB tables covered by categories.
func TablesFor(cats []string) []string {
	var out []string
	for _, k := range cats {
		if c, ok := CategoryByKey(k); ok {
			out = append(out, c.Tables...)
		}
	}
	return out
}

// CreateOptions drives a selective backup.
type CreateOptions struct {
	Categories []string // empty = all
	Trigger    string   // manual | scheduled | upload-check
	Keep       int      // retention count, <=0 = default
	KeepDays   int      // retention days, 0 = no age prune
	// Tables holds per-category JSON table dumps (key = category).
	Tables    map[string][]byte
	RowCounts map[string]int64 // category -> rows
}

// CreateSelective writes a v2 archive: full DB snapshot (for whole
// restore) plus per-category table dumps (for selective restore).
func (s *Service) CreateSelective(opts CreateOptions) (*Info, error) {
	cats, err := NormalizeCategories(opts.Categories)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(s.dir(), 0o755); err != nil {
		return nil, err
	}
	tmpDB, err := os.CreateTemp("", "hehe-db-snapshot-*")
	if err != nil {
		return nil, err
	}
	tmpDBPath := tmpDB.Name()
	tmpDB.Close()
	os.Remove(tmpDBPath)
	defer os.Remove(tmpDBPath)
	kind, err := s.snapshot(tmpDBPath)
	if err != nil {
		return nil, fmt.Errorf("database snapshot: %w", err)
	}
	sum, err := fileSHA256(tmpDBPath)
	if err != nil {
		return nil, err
	}
	trigger := opts.Trigger
	if trigger == "" {
		trigger = "manual"
	}
	includeMeta := false
	for _, c := range cats {
		if c == "metadata" {
			includeMeta = true
		}
	}
	manifest := Manifest{
		Version: 2, CreatedAt: time.Now().Unix(), ServerVersion: s.version,
		DBKind: kind, IncludeMetadata: includeMeta, Trigger: trigger,
		Categories: cats, RowCounts: opts.RowCounts, Checksum: sum,
	}
	name := "hehe-backup-" + time.Now().Format("20060102-150405") + ".zip"
	zipPath := filepath.Join(s.dir(), name)
	// same-second collision guard
	for i := 1; fileExists(zipPath); i++ {
		name = fmt.Sprintf("hehe-backup-%s-%d.zip", time.Now().Format("20060102-150405"), i)
		zipPath = filepath.Join(s.dir(), name)
	}
	zf, err := os.Create(zipPath)
	if err != nil {
		return nil, err
	}
	zw := zip.NewWriter(zf)
	fail := func(err error) (*Info, error) {
		zw.Close()
		zf.Close()
		os.Remove(zipPath)
		return nil, err
	}
	mdata, _ := json.MarshalIndent(manifest, "", "  ")
	if err := addBytes(zw, "manifest.json", mdata); err != nil {
		return fail(err)
	}
	if err := addFile(zw, "database.snapshot", tmpDBPath); err != nil {
		return fail(err)
	}
	for _, cat := range cats {
		if data, ok := opts.Tables[cat]; ok && len(data) > 0 {
			if err := addBytes(zw, "tables/"+cat+".json", data); err != nil {
				return fail(err)
			}
		}
	}
	if cfgPath := filepath.Join(s.configDir, "config.json"); fileExists(cfgPath) {
		addFile(zw, "config.json", cfgPath)
	}
	if pw := filepath.Join(s.configDir, "pg_password.txt"); fileExists(pw) {
		addFile(zw, "pg_password.txt", pw)
	}
	if includeMeta {
		metaDir := filepath.Join(s.configDir, "metadata")
		filepath.WalkDir(metaDir, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			rel, _ := filepath.Rel(s.configDir, path)
			addFile(zw, filepath.ToSlash(rel), path)
			return nil
		})
	}
	if err := zw.Close(); err != nil {
		zf.Close()
		os.Remove(zipPath)
		return nil, err
	}
	zf.Close()
	st, _ := os.Stat(zipPath)
	s.pruneRetention(opts.Keep, opts.KeepDays)
	s.log.Info("backup created", "name", name, "size", st.Size(), "trigger", trigger)
	return &Info{Name: name, Size: st.Size(), CreatedAt: manifest.CreatedAt}, nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// pruneRetention keeps the newest `keep` and drops older than keepDays
// (never drops the newest one).
func (s *Service) pruneRetention(keep, keepDays int) {
	if keep <= 0 {
		keep = 5
	}
	list, err := s.List()
	if err != nil {
		return
	}
	cutoff := int64(0)
	if keepDays > 0 {
		cutoff = time.Now().AddDate(0, 0, -keepDays).Unix()
	}
	for i, b := range list {
		if i == 0 {
			continue
		}
		if i >= keep || (cutoff > 0 && b.CreatedAt < cutoff) {
			os.Remove(filepath.Join(s.dir(), b.Name))
		}
	}
}

// PendingInfo describes a staged restore.
type PendingInfo struct {
	Backup     string   `json:"backup"`
	Name       string   `json:"name,omitempty"`
	Categories []string `json:"categories,omitempty"` // empty = whole restore
	StagedAt   int64    `json:"staged_at,omitempty"`
	StagedBy   string   `json:"staged_by,omitempty"`
}

// StageRestoreCategories stages a restore; cats empty = whole archive,
// otherwise only those categories are applied on restart.
func (s *Service) StageRestoreCategories(name string, cats []string, by string) (*Manifest, error) {
	p, err := s.Path(name)
	if err != nil {
		return nil, err
	}
	m, err := ReadManifest(p)
	if err != nil {
		return nil, err
	}
	if len(cats) > 0 {
		norm, err := NormalizeCategories(cats)
		if err != nil {
			return nil, err
		}
		// selective restore needs table dumps in the archive
		rep, err := Verify(p)
		if err != nil {
			return nil, err
		}
		have := map[string]bool{}
		for _, e := range rep.Entries {
			if strings.HasPrefix(e.Name, "tables/") {
				have[strings.TrimSuffix(strings.TrimPrefix(e.Name, "tables/"), ".json")] = true
			}
		}
		for _, c := range norm {
			if c == "metadata" {
				continue
			}
			if !have[c] {
				return nil, fmt.Errorf("backup has no table dump for category %q (old-format backup: whole restore only)", c)
			}
		}
		cats = norm
	}
	info := PendingInfo{Backup: p, Name: name, Categories: cats, StagedAt: time.Now().Unix(), StagedBy: by}
	data, _ := json.Marshal(info)
	if err := os.WriteFile(filepath.Join(s.configDir, "restore-pending.json"), data, 0o600); err != nil {
		return nil, err
	}
	return m, nil
}

// PendingRestoreInfo reads the staged restore, nil when none.
func PendingRestoreInfo(configDir string) *PendingInfo {
	data, err := os.ReadFile(filepath.Join(configDir, "restore-pending.json"))
	if err != nil {
		return nil
	}
	var v PendingInfo
	if json.Unmarshal(data, &v) != nil || v.Backup == "" {
		return nil
	}
	if v.Name == "" {
		v.Name = filepath.Base(v.Backup)
	}
	return &v
}

// CancelPendingRestore removes the staged restore marker.
func (s *Service) CancelPendingRestore() bool {
	err := os.Remove(filepath.Join(s.configDir, "restore-pending.json"))
	return err == nil
}

// RestoreResult is the last applied-restore outcome.
type RestoreResult struct {
	Backup     string   `json:"backup"`
	Categories []string `json:"categories,omitempty"`
	OK         bool     `json:"ok"`
	Error      string   `json:"error,omitempty"`
	AppliedAt  int64    `json:"applied_at"`
	PrevKept   string   `json:"prev_kept,omitempty"`
}

// WriteRestoreResult records the outcome next to the config.
func WriteRestoreResult(configDir string, r RestoreResult) {
	if r.AppliedAt == 0 {
		r.AppliedAt = time.Now().Unix()
	}
	data, _ := json.Marshal(r)
	os.WriteFile(filepath.Join(configDir, "restore-result.json"), data, 0o600)
}

// ReadRestoreResult returns the last outcome, nil when none.
func ReadRestoreResult(configDir string) *RestoreResult {
	data, err := os.ReadFile(filepath.Join(configDir, "restore-result.json"))
	if err != nil {
		return nil
	}
	var r RestoreResult
	if json.Unmarshal(data, &r) != nil {
		return nil
	}
	return &r
}

// ReadTableDump extracts tables/<cat>.json from an archive.
func ReadTableDump(zipPath, cat string) ([]byte, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	want := "tables/" + cat + ".json"
	for _, f := range zr.File {
		if f.Name == want {
			rc, err := f.Open()
			if err != nil {
				return nil, err
			}
			defer rc.Close()
			return io.ReadAll(io.LimitReader(rc, 1<<30))
		}
	}
	return nil, fmt.Errorf("no table dump for %q", cat)
}
