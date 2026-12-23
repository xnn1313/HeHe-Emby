package logging

// Batch 7: module registry + runtime level overrides, buffer sizing,
// log file listing/rotation/deletion.

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Modules is the known module registry (loggers created via Logger
// with other names still work; they appear in Levels once seen).
var Modules = []string{
	"main", "web", "library", "scrape", "ratings", "cover",
	"fingerprint", "plugins", "notify", "backup", "scheduler",
	"activity", "auth", "pg", "tgbot", "playback",
}

// LevelInfo is one module's effective level.
type LevelInfo struct {
	Module   string `json:"module"`
	Level    string `json:"level"`
	Override bool   `json:"override"`
}

// GlobalLevel returns the global level name.
func (m *Manager) GlobalLevel() string {
	return strings.ToLower(m.global.Level().String())
}

// SetGlobalLevel changes the global level at runtime.
func (m *Manager) SetGlobalLevel(level string) {
	m.global.Set(ParseLevel(level))
}

// SetModuleLevel sets (or clears, level="") a per-module override.
// Loggers already created hold the LevelVar pointer, so changes apply
// immediately; clearing resets the var to the global level.
func (m *Manager) SetModuleLevel(module, level string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if level == "" {
		if lv, ok := m.levels[module]; ok {
			lv.Set(m.global.Level())
			delete(m.levels, module)
		}
		return
	}
	lv, ok := m.levels[module]
	if !ok {
		lv = &slog.LevelVar{}
		m.levels[module] = lv
	}
	lv.Set(ParseLevel(level))
}

// Levels lists registry modules plus any override-only modules.
func (m *Manager) Levels() []LevelInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	seen := map[string]bool{}
	var out []LevelInfo
	for _, name := range Modules {
		seen[name] = true
		info := LevelInfo{Module: name, Level: strings.ToLower(m.global.Level().String())}
		if lv, ok := m.levels[name]; ok {
			info.Level = strings.ToLower(lv.Level().String())
			info.Override = true
		}
		out = append(out, info)
	}
	for name, lv := range m.levels {
		if !seen[name] {
			out = append(out, LevelInfo{Module: name, Level: strings.ToLower(lv.Level().String()), Override: true})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Module < out[j].Module })
	return out
}

// BufferSize / SetBufferSize control the ring buffer capacity.
func (m *Manager) BufferSize() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ringSize
}

func (m *Manager) SetBufferSize(n int) {
	if n < 100 {
		n = 100
	}
	if n > 20000 {
		n = 20000
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ringSize = n
	if len(m.ring) > n {
		m.ring = m.ring[len(m.ring)-n:]
	}
}

// FileInfo is one log file on disk.
type FileInfo struct {
	Name     string `json:"name"`
	Size     int64  `json:"size"`
	Modified int64  `json:"modified"`
	Current  bool   `json:"current"`
}

// Files lists the current log file and its rotations.
func (m *Manager) Files() []FileInfo {
	if m.file == nil {
		return []FileInfo{}
	}
	dir := filepath.Dir(m.file.path)
	base := filepath.Base(m.file.path)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []FileInfo{}
	}
	out := []FileInfo{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), base) {
			continue
		}
		st, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, FileInfo{
			Name: e.Name(), Size: st.Size(), Modified: st.ModTime().Unix(),
			Current: e.Name() == base,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// FilePath validates a log file name and returns its path.
func (m *Manager) FilePath(name string) (string, error) {
	if m.file == nil {
		return "", fmt.Errorf("file logging off")
	}
	base := filepath.Base(m.file.path)
	if filepath.Base(name) != name || !strings.HasPrefix(name, base) {
		return "", fmt.Errorf("bad log file name")
	}
	p := filepath.Join(filepath.Dir(m.file.path), name)
	if _, err := os.Stat(p); err != nil {
		return "", fmt.Errorf("log file not found")
	}
	return p, nil
}

// DeleteFile removes a rotated log file (not the current one).
func (m *Manager) DeleteFile(name string) error {
	if name == filepath.Base(m.file.path) {
		return fmt.Errorf("cannot delete the current log file; rotate first")
	}
	p, err := m.FilePath(name)
	if err != nil {
		return err
	}
	return os.Remove(p)
}

// RotateNow forces rotation; lines being written are not lost because
// Write holds the writer mutex across the swap.
func (m *Manager) RotateNow() error {
	if m.file == nil {
		return fmt.Errorf("file logging off")
	}
	m.file.mu.Lock()
	defer m.file.mu.Unlock()
	return m.file.rotate()
}

// PruneFiles deletes rotations beyond keep count or older than days.
func (m *Manager) PruneFiles(keep, days int) int {
	files := m.Files()
	var rotated []FileInfo
	for _, f := range files {
		if !f.Current {
			rotated = append(rotated, f)
		}
	}
	sort.Slice(rotated, func(i, j int) bool { return rotated[i].Modified > rotated[j].Modified })
	cutoff := int64(0)
	if days > 0 {
		cutoff = time.Now().AddDate(0, 0, -days).Unix()
	}
	removed := 0
	for i, f := range rotated {
		if (keep > 0 && i >= keep) || (cutoff > 0 && f.Modified < cutoff) {
			if m.DeleteFile(f.Name) == nil {
				removed++
			}
		}
	}
	return removed
}

// FileConfig reports rotation parameters.
func (m *Manager) FileConfig() map[string]any {
	if m.file == nil {
		return map[string]any{"enabled": false}
	}
	return map[string]any{
		"enabled": true, "path": m.file.path,
		"max_bytes": m.file.maxBytes, "keep": m.file.keep,
	}
}
