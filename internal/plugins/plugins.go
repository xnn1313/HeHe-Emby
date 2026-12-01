// Package plugins implements a signed plugin repository with isolated
// plugin processes speaking JSON lines over stdio.
package plugins

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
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
	ID          int64    `json:"id"`
	Name        string   `json:"name"`
	Version     string   `json:"version"`
	Enabled     bool     `json:"enabled"`
	Manifest    Manifest `json:"manifest"`
	InstalledAt int64    `json:"installed_at"`
	Running     bool     `json:"running"`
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
	sum := sha256.Sum256(data)
	if entry.SHA256 != "" && !strings.EqualFold(hex.EncodeToString(sum[:]), entry.SHA256) {
		return fmt.Errorf("sha256 mismatch")
	}
	pubB64 := m.setting(SettingRepoPubkey)
	if pubB64 == "" {
		return fmt.Errorf("plugin repo public key not configured")
	}
	pub, err := base64.StdEncoding.DecodeString(pubB64)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return fmt.Errorf("invalid repo public key")
	}
	sig, err := base64.StdEncoding.DecodeString(entry.Signature)
	if err != nil {
		return fmt.Errorf("invalid signature encoding")
	}
	if !ed25519.Verify(ed25519.PublicKey(pub), data, sig) {
		return fmt.Errorf("signature verification failed")
	}
	return nil
}

// Install downloads, verifies and installs a plugin by name from the repo.
func (m *Manager) Install(name string) (*Installed, error) {
	idx, err := m.RepoIndex()
	if err != nil {
		return nil, err
	}
	var entry *RepoEntry
	for i := range idx.Plugins {
		if idx.Plugins[i].Name == name {
			entry = &idx.Plugins[i]
			break
		}
	}
	if entry == nil {
		return nil, fmt.Errorf("plugin %q not in repo", name)
	}
	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Get(entry.URL)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download: http %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	if err := m.verify(data, *entry); err != nil {
		return nil, err
	}
	dest := filepath.Join(m.dir, name)
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return nil, err
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		clean := filepath.Clean(f.Name)
		if strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
			return nil, fmt.Errorf("unsafe zip path %q", f.Name)
		}
		target := filepath.Join(dest, clean)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return nil, err
		}
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		mode := f.Mode()
		if mode == 0 {
			mode = 0o644
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
		if err != nil {
			rc.Close()
			return nil, err
		}
		_, err = io.Copy(out, io.LimitReader(rc, 64<<20))
		rc.Close()
		out.Close()
		if err != nil {
			return nil, err
		}
	}
	manifestBytes, err := os.ReadFile(filepath.Join(dest, "plugin.json"))
	if err != nil {
		return nil, fmt.Errorf("plugin.json missing: %w", err)
	}
	var man Manifest
	if err := json.Unmarshal(manifestBytes, &man); err != nil {
		return nil, err
	}
	if man.Name == "" {
		man.Name = name
	}
	if man.Version == "" {
		man.Version = entry.Version
	}
	now := time.Now().Unix()
	_, err = m.holder.Get().DB.Exec(`INSERT INTO plugins(name, version, enabled, manifest, installed_at) VALUES (?, ?, 0, ?, ?)
		ON CONFLICT(name) DO UPDATE SET version = excluded.version, manifest = excluded.manifest, installed_at = excluded.installed_at`,
		man.Name, man.Version, string(manifestBytes), now)
	if err != nil {
		return nil, err
	}
	return m.get(man.Name)
}

func (m *Manager) get(name string) (*Installed, error) {
	var p Installed
	var enabled int
	var manifest string
	err := m.holder.Get().DB.QueryRow(`SELECT id, name, version, enabled, manifest, installed_at FROM plugins WHERE name = ?`, name).
		Scan(&p.ID, &p.Name, &p.Version, &enabled, &manifest, &p.InstalledAt)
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
	v := 0
	if enabled {
		v = 1
	}
	if _, err := m.holder.Get().DB.Exec(`UPDATE plugins SET enabled = ? WHERE name = ?`, v, name); err != nil {
		return err
	}
	if enabled {
		return m.start(name)
	}
	m.stop(name)
	return nil
}

// Uninstall stops and removes a plugin.
func (m *Manager) Uninstall(name string) error {
	m.stop(name)
	if _, err := m.holder.Get().DB.Exec(`DELETE FROM plugins WHERE name = ?`, name); err != nil {
		return err
	}
	return os.RemoveAll(filepath.Join(m.dir, name))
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
	p, err := m.get(name)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.procs[name]; ok {
		return nil
	}
	if p.Manifest.Entry == "" {
		return fmt.Errorf("plugin %s has no entry", name)
	}
	dir := filepath.Join(m.dir, name)
	entry := filepath.Join(dir, filepath.Clean(p.Manifest.Entry))
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, entry)
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HEHE_PLUGIN_NAME=" + name,
		"HEHE_PLUGIN_DIR=" + dir,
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
	cmd.Stderr = &logWriter{log: m.log, plugin: name}
	if err := cmd.Start(); err != nil {
		cancel()
		return err
	}
	pr := &proc{name: name, cmd: cmd, stdin: stdin, cancel: cancel}
	m.procs[name] = pr
	go func() {
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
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
		pr.stdin.Write(append(msg, '\n'))
		pr.mu.Unlock()
	}
}

type logWriter struct {
	log    *slog.Logger
	plugin string
}

func (w *logWriter) Write(p []byte) (int, error) {
	for _, line := range strings.Split(strings.TrimRight(string(p), "\n"), "\n") {
		if line != "" {
			w.log.Warn("plugin stderr", "plugin", w.plugin, "line", line)
		}
	}
	return len(p), nil
}
