// Package plugins implements a signed plugin repository with isolated
// plugin processes speaking JSON lines over stdio.
package plugins

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"hehe-emby/internal/store"
)

const (
	SettingRepoURL    = "plugin_repo_url"
	SettingRepoPubkey = "plugin_repo_pubkey"
)

// Manifest is plugin.json inside a plugin zip.
type Manifest struct {
	Name        string   `json:"name"`
	Version     string   `json:"version"`
	Description string   `json:"description,omitempty"`
	Entry       string   `json:"entry"` // executable path inside the plugin dir
	Hooks       []string `json:"hooks"` // events it subscribes to
}

// RepoEntry is one entry of the signed repository index.
type RepoEntry struct {
	Name      string `json:"name"`
	Version   string `json:"version"`
	URL       string `json:"url"`
	SHA256    string `json:"sha256"`
	Signature string `json:"signature"` // base64 ed25519 over the zip bytes
}

type RepoIndex struct {
	Plugins []RepoEntry `json:"plugins"`
}

// Installed is a plugin row.
type Installed struct {
	ID            int64    `json:"id"`
	Name          string   `json:"name"`
	Version       string   `json:"version"`
	Enabled       bool     `json:"enabled"`
	Manifest      Manifest `json:"manifest"`
	InstalledAt   int64    `json:"installed_at"`
	Running       bool     `json:"running"`
	LastStartedAt int64    `json:"last_started_at"`
	RestartCount  int64    `json:"restart_count"`
	EventCount    int64    `json:"event_count"`
}

type proc struct {
	name   string
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	mu     sync.Mutex
	cancel context.CancelFunc
}

type Manager struct {
	holder  *store.Holder
	dir     string // config/plugins
	log     *slog.Logger
	mu      sync.Mutex
	procs   map[string]*proc
	stopped bool
	logsMu  sync.Mutex
	logs    map[string][]LogLine
}

func NewManager(h *store.Holder, configDir string, log *slog.Logger) *Manager {
	if log == nil {
		log = slog.Default()
	}
	return &Manager{holder: h, dir: filepath.Join(configDir, "plugins"), log: log, procs: map[string]*proc{}}
}

func (m *Manager) setting(key string) string {
	v, _ := m.holder.Get().GetSetting(key)
	return v
}

// RepoIndex fetches and returns the repository index (signatures verified per-plugin at install).
func (m *Manager) RepoIndex() (*RepoIndex, error) {
	url := m.setting(SettingRepoURL)
	if url == "" {
		return nil, fmt.Errorf("plugin repo url not configured")
	}
	client := &http.Client{Timeout: 20 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("repo index: http %d", resp.StatusCode)
	}
	var idx RepoIndex
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&idx); err != nil {
		return nil, err
	}
	return &idx, nil
}

func (m *Manager) verify(data []byte, entry RepoEntry) error {
	return verifyWithPubkey(data, entry, m.setting(SettingRepoPubkey))
}

// Install downloads, verifies and installs a plugin by name from the
// legacy single repo (settings). Batch-10 multi-repo installs go
// through InstallFromRepo.
func (m *Manager) Install(name string) (*Installed, error) {
	if err := ValidatePluginName(name); err != nil {
		return nil, err
	}
	idx, err := m.RepoIndex()
	if err != nil {
		return nil, err
	}
	var entry *RepoEntry
	for i := range idx.Plugins {
		if idx.Plugins[i].Name != name {
			continue
		}
		if entry == nil || compareVersions(idx.Plugins[i].Version, entry.Version) > 0 {
			entry = &idx.Plugins[i]
		}
	}
	if entry == nil {
		return nil, fmt.Errorf("%w: plugin %q in repo", ErrNotFound, name)
	}
	data, err := downloadPluginZip(entry.URL)
	if err != nil {
		return nil, err
	}
	if err := m.verify(data, *entry); err != nil {
		return nil, err
	}
	p, err := m.installZip(data, name, entry.Version)
	if err != nil {
		return nil, err
	}
	m.recordOp(name, "install", fmt.Sprintf("repo=default version=%s", p.Version))
	return p, nil
}

func (m *Manager) get(name string) (*Installed, error) {
	var p Installed
	var enabled int
	var manifest string
	err := m.holder.Get().DB.QueryRow(`SELECT id, name, version, enabled, manifest, installed_at,
		COALESCE(last_started_at, 0), COALESCE(restart_count, 0), COALESCE(event_count, 0)
		FROM plugins WHERE name = ?`, name).
		Scan(&p.ID, &p.Name, &p.Version, &enabled, &manifest, &p.InstalledAt,
			&p.LastStartedAt, &p.RestartCount, &p.EventCount)
	if err != nil {
		return nil, err
	}
	p.Enabled = enabled == 1
	json.Unmarshal([]byte(manifest), &p.Manifest)
	m.mu.Lock()
	_, p.Running = m.procs[p.Name]
	m.mu.Unlock()
	return &p, nil
}

// List returns installed plugins.
func (m *Manager) List() ([]Installed, error) {
	rows, err := m.holder.Get().DB.Query(`SELECT name FROM plugins ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := []string{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err == nil {
			names = append(names, n)
		}
	}
	out := []Installed{}
	for _, n := range names {
		if p, err := m.get(n); err == nil {
			out = append(out, *p)
		}
	}
	return out, nil
}

// SetEnabled enables/disables a plugin and starts/stops its process.
func (m *Manager) SetEnabled(name string, enabled bool) error {
	if err := ValidatePluginName(name); err != nil {
		return err
	}
	v := 0
	if enabled {
		v = 1
	}
	res, err := m.holder.Get().DB.Exec(`UPDATE plugins SET enabled = ? WHERE name = ?`, v, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: plugin %q", ErrNotFound, name)
	}
	if enabled {
		if err := m.start(name); err != nil {
			return err
		}
		m.recordOp(name, "enable", "")
		return nil
	}
	m.stop(name)
	m.recordOp(name, "disable", "")
	return nil
}

// Uninstall stops and removes a plugin.
func (m *Manager) Uninstall(name string) error {
	if err := ValidatePluginName(name); err != nil {
		return err
	}
	m.stop(name)
	res, err := m.holder.Get().DB.Exec(`DELETE FROM plugins WHERE name = ?`, name)
	if err != nil {
		return err
	}
	// name is whitelist-validated, so this join cannot escape m.dir.
	if err := os.RemoveAll(filepath.Join(m.dir, name)); err != nil {
		return err
	}
	m.logsMu.Lock()
	delete(m.logs, name)
	m.logsMu.Unlock()
	if n, _ := res.RowsAffected(); n > 0 {
		m.recordOp(name, "uninstall", "")
	}
	return nil
}

// StartEnabled starts all enabled plugins (call at boot).
func (m *Manager) StartEnabled() {
	list, err := m.List()
	if err != nil {
		return
	}
	for _, p := range list {
		if p.Enabled {
			if err := m.start(p.Name); err != nil {
				m.log.Warn("plugin start failed", "plugin", p.Name, "err", err)
			}
		}
	}
}

func (m *Manager) start(name string) error {
	if err := ValidatePluginName(name); err != nil {
		return err
	}
	p, err := m.get(name)
	if err != nil {
		return err
	}
	if p.Manifest.Entry == "" {
		return fmt.Errorf("plugin %s has no entry", name)
	}
	entryClean, err := safeZipPath(p.Manifest.Entry)
	if err != nil {
		return fmt.Errorf("plugin %s entry unsafe: %q", name, p.Manifest.Entry)
	}
	dir := filepath.Join(m.dir, name)
	entry := filepath.Join(dir, filepath.FromSlash(entryClean))
	if !strings.HasPrefix(entry, dir+string(filepath.Separator)) {
		return fmt.Errorf("plugin %s entry escapes plugin dir: %q", name, p.Manifest.Entry)
	}
	// Resolve symlinks too: an entry symlink must not point outside.
	if realDir, err := filepath.EvalSymlinks(dir); err == nil {
		realEntry, err := filepath.EvalSymlinks(entry)
		if err != nil {
			return fmt.Errorf("plugin %s entry not found: %w", name, err)
		}
		if !strings.HasPrefix(realEntry, realDir+string(filepath.Separator)) {
			return fmt.Errorf("plugin %s entry escapes plugin dir: %q", name, p.Manifest.Entry)
		}
		entry = realEntry
	}
	config := "{}"
	if raw, err := m.GetConfig(name); err == nil {
		config = string(raw)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.procs[name]; ok {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, entry)
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HEHE_PLUGIN_NAME=" + name,
		"HEHE_PLUGIN_DIR=" + dir,
		"HEHE_PLUGIN_CONFIG=" + config,
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return err
	}
	cmd.Stderr = &logWriter{log: m.log, plugin: name, mgr: m}
	if err := cmd.Start(); err != nil {
		cancel()
		m.appendLog(name, "system", "start failed: "+err.Error())
		return err
	}
	pr := &proc{name: name, cmd: cmd, stdin: stdin, cancel: cancel}
	m.procs[name] = pr
	// Runtime stats: last start always; every start after the first
	// ever counts as a restart (manual re-enable or crash recovery).
	restartInc := int64(0)
	if p.LastStartedAt > 0 {
		restartInc = 1
	}
	if _, err := m.holder.Get().DB.Exec(
		`UPDATE plugins SET last_started_at = ?, restart_count = restart_count + ? WHERE name = ?`,
		time.Now().Unix(), restartInc, name); err != nil {
		m.log.Warn("plugin stats update failed", "plugin", name, "err", err)
	}
	m.appendLog(name, "system", "started")
	go func() {
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			m.appendLog(name, "stdout", sc.Text())
			m.log.Info("plugin output", "plugin", name, "line", sc.Text())
		}
	}()
	go func() {
		cmd.Wait()
		m.mu.Lock()
		if cur, ok := m.procs[name]; ok && cur == pr {
			delete(m.procs, name)
		}
		stopped := m.stopped
		m.mu.Unlock()
		cancel()
		m.appendLog(name, "system", "exited")
		if !stopped {
			m.log.Warn("plugin exited, restarting in 5s", "plugin", name)
			time.Sleep(5 * time.Second)
			// only restart if still enabled
			if cur, err := m.get(name); err == nil && cur.Enabled {
				m.start(name)
			}
		}
	}()
	m.log.Info("plugin started", "plugin", name)
	return nil
}

func (m *Manager) stop(name string) {
	m.mu.Lock()
	pr, ok := m.procs[name]
	if ok {
		delete(m.procs, name)
	}
	m.mu.Unlock()
	if ok {
		pr.cancel()
		pr.stdin.Close()
	}
}

// StopAll stops every plugin process.
func (m *Manager) StopAll() {
	m.mu.Lock()
	m.stopped = true
	names := make([]string, 0, len(m.procs))
	for n := range m.procs {
		names = append(names, n)
	}
	m.mu.Unlock()
	for _, n := range names {
		m.stop(n)
	}
}

// Dispatch sends an event to all running plugins subscribed to it.
func (m *Manager) Dispatch(event string, data map[string]any) {
	list, err := m.List()
	if err != nil {
		return
	}
	msg, _ := json.Marshal(map[string]any{"type": "event", "event": event, "data": data})
	for _, p := range list {
		if !p.Enabled || !p.Running {
			continue
		}
		subscribed := len(p.Manifest.Hooks) == 0
		for _, h := range p.Manifest.Hooks {
			if h == event || h == "*" {
				subscribed = true
			}
		}
		if !subscribed {
			continue
		}
		m.mu.Lock()
		pr := m.procs[p.Name]
		m.mu.Unlock()
		if pr == nil {
			continue
		}
		pr.mu.Lock()
		_, werr := pr.stdin.Write(append(msg, '\n'))
		pr.mu.Unlock()
		if werr == nil {
			if _, err := m.holder.Get().DB.Exec(
				`UPDATE plugins SET event_count = event_count + 1 WHERE name = ?`, p.Name); err != nil {
				m.log.Warn("plugin event_count update failed", "plugin", p.Name, "err", err)
			}
		}
	}
}

type logWriter struct {
	log    *slog.Logger
	plugin string
	mgr    *Manager
}

func (w *logWriter) Write(p []byte) (int, error) {
	for _, line := range strings.Split(strings.TrimRight(string(p), "\n"), "\n") {
		if line != "" {
			if w.mgr != nil {
				w.mgr.appendLog(w.plugin, "stderr", line)
			}
			w.log.Warn("plugin stderr", "plugin", w.plugin, "line", line)
		}
	}
	return len(p), nil
}
