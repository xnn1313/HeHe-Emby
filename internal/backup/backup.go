// Package backup creates and restores HeHe-Emby backups (zip archives
// with a manifest, config and a database snapshot).
package backup

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Manifest describes one backup archive.
type Manifest struct {
	Version         int              `json:"version"`
	CreatedAt       int64            `json:"created_at"`
	ServerVersion   string           `json:"server_version"`
	DBKind          string           `json:"db_kind"` // sqlite | postgres
	IncludeMetadata bool             `json:"include_metadata"`
	Trigger         string           `json:"trigger,omitempty"` // manual | scheduled
	Categories      []string         `json:"categories,omitempty"`
	RowCounts       map[string]int64 `json:"row_counts,omitempty"`
	Checksum        string           `json:"checksum,omitempty"` // sha256 of database.snapshot
}

// Info is one stored backup.
type Info struct {
	Name      string `json:"name"`
	Size      int64  `json:"size"`
	CreatedAt int64  `json:"created_at"`
}

// SnapshotFunc writes a database snapshot to tmpPath and returns its kind.
type SnapshotFunc func(tmpPath string) (kind string, err error)

// Service manages backups under <config>/backups.
type Service struct {
	configDir string
	snapshot  SnapshotFunc
	version   string
	log       *slog.Logger
}

// NewService builds a backup service.
func NewService(configDir, version string, snapshot SnapshotFunc, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{configDir: configDir, snapshot: snapshot, version: version, log: log}
}

func (s *Service) dir() string { return filepath.Join(s.configDir, "backups") }

// Create writes a new backup archive and prunes old ones beyond keep.
func (s *Service) Create(includeMetadata bool, keep int) (*Info, error) {
	if err := os.MkdirAll(s.dir(), 0o755); err != nil {
		return nil, err
	}
	tmpDB, err := os.CreateTemp("", "hehe-db-snapshot-*")
	if err != nil {
		return nil, err
	}
	tmpDBPath := tmpDB.Name()
	tmpDB.Close()
	os.Remove(tmpDBPath) // snapshot writers (VACUUM INTO) need a fresh path
	defer os.Remove(tmpDBPath)
	kind, err := s.snapshot(tmpDBPath)
	if err != nil {
		return nil, fmt.Errorf("database snapshot: %w", err)
	}
	name := "hehe-backup-" + time.Now().Format("20060102-150405") + ".zip"
	zipPath := filepath.Join(s.dir(), name)
	zf, err := os.Create(zipPath)
	if err != nil {
		return nil, err
	}
	zw := zip.NewWriter(zf)
	manifest := Manifest{Version: 1, CreatedAt: time.Now().Unix(), ServerVersion: s.version, DBKind: kind, IncludeMetadata: includeMetadata}
	mdata, _ := json.MarshalIndent(manifest, "", "  ")
	if err := addBytes(zw, "manifest.json", mdata); err != nil {
		zf.Close()
		return nil, err
	}
	if err := addFile(zw, "database.snapshot", tmpDBPath); err != nil {
		zf.Close()
		return nil, err
	}
	cfgPath := filepath.Join(s.configDir, "config.json")
	if _, err := os.Stat(cfgPath); err == nil {
		addFile(zw, "config.json", cfgPath)
	}
	if pw := filepath.Join(s.configDir, "pg_password.txt"); fileExists(pw) {
		addFile(zw, "pg_password.txt", pw)
	}
	if includeMetadata {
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
		return nil, err
	}
	zf.Close()
	st, _ := os.Stat(zipPath)
	s.prune(keep)
	s.log.Info("backup created", "name", name, "size", st.Size())
	return &Info{Name: name, Size: st.Size(), CreatedAt: manifest.CreatedAt}, nil
}

// List returns stored backups, newest first.
func (s *Service) List() ([]Info, error) {
	entries, err := os.ReadDir(s.dir())
	if err != nil {
		if os.IsNotExist(err) {
			return []Info{}, nil
		}
		return nil, err
	}
	out := []Info{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".zip") {
			continue
		}
		st, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, Info{Name: e.Name(), Size: st.Size(), CreatedAt: st.ModTime().Unix()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	return out, nil
}

// Path returns the full path of a backup by name (validated).
func (s *Service) Path(name string) (string, error) {
	if filepath.Base(name) != name || !strings.HasSuffix(name, ".zip") {
		return "", fmt.Errorf("bad backup name")
	}
	p := filepath.Join(s.dir(), name)
	if !fileExists(p) {
		return "", fmt.Errorf("backup not found")
	}
	return p, nil
}

// Delete removes a backup.
func (s *Service) Delete(name string) error {
	p, err := s.Path(name)
	if err != nil {
		return err
	}
	return os.Remove(p)
}

// SaveUpload stores an uploaded backup after validating its manifest.
func (s *Service) SaveUpload(name string, r io.Reader) (*Info, error) {
	if filepath.Base(name) != name || !strings.HasSuffix(name, ".zip") {
		return nil, fmt.Errorf("bad backup name")
	}
	if err := os.MkdirAll(s.dir(), 0o755); err != nil {
		return nil, err
	}
	p := filepath.Join(s.dir(), name)
	f, err := os.Create(p)
	if err != nil {
		return nil, err
	}
	if _, err := io.Copy(f, io.LimitReader(r, 2<<30)); err != nil {
		f.Close()
		os.Remove(p)
		return nil, err
	}
	f.Close()
	if _, err := ReadManifest(p); err != nil {
		os.Remove(p)
		return nil, fmt.Errorf("invalid backup: %w", err)
	}
	st, _ := os.Stat(p)
	return &Info{Name: name, Size: st.Size(), CreatedAt: st.ModTime().Unix()}, nil
}

// StageRestore validates a backup and marks it for restore on next start.
func (s *Service) StageRestore(name string) (*Manifest, error) {
	p, err := s.Path(name)
	if err != nil {
		return nil, err
	}
	m, err := ReadManifest(p)
	if err != nil {
		return nil, err
	}
	marker := filepath.Join(s.configDir, "restore-pending.json")
	data, _ := json.Marshal(map[string]string{"backup": p})
	if err := os.WriteFile(marker, data, 0o600); err != nil {
		return nil, err
	}
	return m, nil
}

// PendingRestore returns the staged backup path, if any.
func PendingRestore(configDir string) string {
	data, err := os.ReadFile(filepath.Join(configDir, "restore-pending.json"))
	if err != nil {
		return ""
	}
	var v map[string]string
	if json.Unmarshal(data, &v) != nil {
		return ""
	}
	return v["backup"]
}

// ReadManifest reads and validates a backup's manifest.
func ReadManifest(zipPath string) (*Manifest, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	for _, f := range zr.File {
		if f.Name == "manifest.json" {
			rc, err := f.Open()
			if err != nil {
				return nil, err
			}
			defer rc.Close()
			var m Manifest
			if err := json.NewDecoder(rc).Decode(&m); err != nil {
				return nil, err
			}
			if (m.Version != 1 && m.Version != 2) || (m.DBKind != "sqlite" && m.DBKind != "postgres") {
				return nil, fmt.Errorf("unsupported backup manifest")
			}
			return &m, nil
		}
	}
	return nil, fmt.Errorf("manifest.json missing")
}

// ExtractTo unpacks a backup into destDir (with zip-slip protection).
func ExtractTo(zipPath, destDir string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer zr.Close()
	for _, f := range zr.File {
		target := filepath.Join(destDir, filepath.FromSlash(f.Name))
		if !strings.HasPrefix(target, filepath.Clean(destDir)+string(filepath.Separator)) {
			return fmt.Errorf("unsafe path in backup: %s", f.Name)
		}
		if f.FileInfo().IsDir() {
			os.MkdirAll(target, 0o755)
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		out, err := os.Create(target)
		if err != nil {
			rc.Close()
			return err
		}
		_, err = io.Copy(out, rc)
		rc.Close()
		out.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) prune(keep int) {
	if keep <= 0 {
		keep = 5
	}
	list, err := s.List()
	if err != nil || len(list) <= keep {
		return
	}
	for _, b := range list[keep:] {
		os.Remove(filepath.Join(s.dir(), b.Name))
	}
}

func addBytes(zw *zip.Writer, name string, data []byte) error {
	w, err := zw.Create(name)
	if err != nil {
		return err
	}
	_, err = w.Write(data)
	return err
}

func addFile(zw *zip.Writer, name, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	w, err := zw.Create(name)
	if err != nil {
		return err
	}
	_, err = io.Copy(w, f)
	return err
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
