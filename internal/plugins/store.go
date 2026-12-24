package plugins

// Batch 10 plugin store: multiple signed repositories, catalog
// aggregation, install/update from a chosen repo, admin zip upload,
// per-plugin config, operation log, runtime stats and the event
// subscription catalog. Schema: migration 0023 (plugin_repos,
// plugin_ops, plugins.config_json/last_started_at/restart_count/
// event_count).

import (
	"archive/zip"
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"hehe-emby/internal/activity"
)

var (
	// ErrNotFound wraps missing plugin/repo lookups (HTTP 404).
	ErrNotFound = errors.New("not found")
	// ErrValidation wraps bad caller input (HTTP 400).
	ErrValidation = errors.New("validation failed")
)

// maxPluginZipBytes caps a plugin zip (download or upload). A var so
// tests can shrink it.
var maxPluginZipBytes int64 = 64 << 20

// maxPluginUncompressedBytes caps total extracted size (zip-bomb guard).
var maxPluginUncompressedBytes int64 = 256 << 20

const (
	maxPluginFiles  = 4096
	maxConfigBytes  = 64 << 10
	maxLogLines     = 200
	defaultOpsLimit = 50
	maxOpsLimit     = 200
)

// pluginNameRe is the whitelist for plugin names: they become a
// directory name under config/plugins, so no separators, no leading
// dot/dash, no "..".
var pluginNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ValidatePluginName rejects names that could escape the plugin dir.
func ValidatePluginName(name string) error {
	if !pluginNameRe.MatchString(name) || strings.Contains(name, "..") {
		return fmt.Errorf("%w: invalid plugin name %q", ErrValidation, name)
	}
	return nil
}

// Repo is one configured plugin repository (plugin_repos row).
type Repo struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	URL       string `json:"url"`
	Pubkey    string `json:"pubkey"`
	Enabled   bool   `json:"enabled"`
	CreatedAt int64  `json:"created_at"`
}

// RepoInput carries optional fields for repo create/update.
type RepoInput struct {
	Name    *string `json:"name"`
	URL     *string `json:"url"`
	Pubkey  *string `json:"pubkey"`
	Enabled *bool   `json:"enabled"`
}

func validateRepoFields(name, rawURL, pubkey string) error {
	if strings.TrimSpace(name) == "" || len(name) > 128 {
		return fmt.Errorf("%w: repo name required (max 128 chars)", ErrValidation)
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("%w: repo url must be http(s)", ErrValidation)
	}
	if pubkey != "" {
		pub, err := base64.StdEncoding.DecodeString(pubkey)
		if err != nil || len(pub) != ed25519.PublicKeySize {
			return fmt.Errorf("%w: pubkey must be base64 ed25519 public key", ErrValidation)
		}
	}
	return nil
}

// ListRepos returns all configured repositories, oldest first.
func (m *Manager) ListRepos() ([]Repo, error) {
	rows, err := m.holder.Get().DB.Query(
		`SELECT id, name, url, pubkey, enabled, created_at FROM plugin_repos ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Repo{}
	for rows.Next() {
		var r Repo
		var enabled int
		if err := rows.Scan(&r.ID, &r.Name, &r.URL, &r.Pubkey, &enabled, &r.CreatedAt); err != nil {
			return nil, err
		}
		r.Enabled = enabled == 1
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetRepo returns one repository by id.
func (m *Manager) GetRepo(id int64) (*Repo, error) {
	var r Repo
	var enabled int
	err := m.holder.Get().DB.QueryRow(
		`SELECT id, name, url, pubkey, enabled, created_at FROM plugin_repos WHERE id = ?`, id).
		Scan(&r.ID, &r.Name, &r.URL, &r.Pubkey, &enabled, &r.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: plugin repo %d", ErrNotFound, id)
	}
	if err != nil {
		return nil, err
	}
	r.Enabled = enabled == 1
	return &r, nil
}

// CreateRepo adds a repository. Names must be unique (enforced here;
// the schema has no unique index).
func (m *Manager) CreateRepo(in RepoInput) (*Repo, error) {
	name, rawURL, pubkey, enabled := "", "", "", true
	if in.Name != nil {
		name = strings.TrimSpace(*in.Name)
	}
	if in.URL != nil {
		rawURL = strings.TrimSpace(*in.URL)
	}
	if in.Pubkey != nil {
		pubkey = strings.TrimSpace(*in.Pubkey)
	}
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	if err := validateRepoFields(name, rawURL, pubkey); err != nil {
		return nil, err
	}
	repos, err := m.ListRepos()
	if err != nil {
		return nil, err
	}
	for _, r := range repos {
		if strings.EqualFold(r.Name, name) {
			return nil, fmt.Errorf("%w: repo name %q already exists", ErrValidation, name)
		}
	}
	en := 0
	if enabled {
		en = 1
	}
	id, err := m.holder.Get().DB.Insert(
		`INSERT INTO plugin_repos(name, url, pubkey, enabled, created_at) VALUES (?, ?, ?, ?, ?)`,
		name, rawURL, pubkey, en, time.Now().Unix())
	if err != nil {
		return nil, err
	}
	return m.GetRepo(id)
}

// UpdateRepo applies the non-nil fields of in to repo id.
func (m *Manager) UpdateRepo(id int64, in RepoInput) (*Repo, error) {
	cur, err := m.GetRepo(id)
	if err != nil {
		return nil, err
	}
	if in.Name != nil {
		cur.Name = strings.TrimSpace(*in.Name)
	}
	if in.URL != nil {
		cur.URL = strings.TrimSpace(*in.URL)
	}
	if in.Pubkey != nil {
		cur.Pubkey = strings.TrimSpace(*in.Pubkey)
	}
	if in.Enabled != nil {
		cur.Enabled = *in.Enabled
	}
	if err := validateRepoFields(cur.Name, cur.URL, cur.Pubkey); err != nil {
		return nil, err
	}
	repos, err := m.ListRepos()
	if err != nil {
		return nil, err
	}
	for _, r := range repos {
		if r.ID != id && strings.EqualFold(r.Name, cur.Name) {
			return nil, fmt.Errorf("%w: repo name %q already exists", ErrValidation, cur.Name)
		}
	}
	en := 0
	if cur.Enabled {
		en = 1
	}
	if _, err := m.holder.Get().DB.Exec(
		`UPDATE plugin_repos SET name = ?, url = ?, pubkey = ?, enabled = ? WHERE id = ?`,
		cur.Name, cur.URL, cur.Pubkey, en, id); err != nil {
		return nil, err
	}
	return m.GetRepo(id)
}

// DeleteRepo removes a repository (installed plugins are untouched).
func (m *Manager) DeleteRepo(id int64) error {
	res, err := m.holder.Get().DB.Exec(`DELETE FROM plugin_repos WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: plugin repo %d", ErrNotFound, id)
	}
	return nil
}

// legacyRepo exposes the pre-batch10 single-repo settings as a
// pseudo-repo (id 0) so catalog/install keep working until the admin
// configures plugin_repos rows. Returns nil when unset.
func (m *Manager) legacyRepo() *Repo {
	u := m.setting(SettingRepoURL)
	if u == "" {
		return nil
	}
	return &Repo{ID: 0, Name: "default", URL: u, Pubkey: m.setting(SettingRepoPubkey), Enabled: true}
}

// activeRepos returns enabled repos, falling back to the legacy
// settings repo when no repo rows exist at all.
func (m *Manager) activeRepos() ([]Repo, error) {
	repos, err := m.ListRepos()
	if err != nil {
		return nil, err
	}
	if len(repos) == 0 {
		if legacy := m.legacyRepo(); legacy != nil {
			return []Repo{*legacy}, nil
		}
		return []Repo{}, nil
	}
	out := []Repo{}
	for _, r := range repos {
		if r.Enabled {
			out = append(out, r)
		}
	}
	return out, nil
}

func fetchRepoIndex(repo Repo) (*RepoIndex, error) {
	client := &http.Client{Timeout: 20 * time.Second}
	resp, err := client.Get(repo.URL)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("repo index: http %d", resp.StatusCode)
	}
	var idx RepoIndex
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&idx); err != nil {
		return nil, fmt.Errorf("repo index: %w", err)
	}
	return &idx, nil
}

// CatalogEntry is one available plugin version in one repo.
type CatalogEntry struct {
	RepoEntry
	RepoID           int64  `json:"repo_id"`
	RepoName         string `json:"repo_name"`
	Installed        bool   `json:"installed"`
	InstalledVersion string `json:"installed_version,omitempty"`
	UpdateAvailable  bool   `json:"update_available"`
}

// RepoError reports one repo that failed during catalog aggregation;
// other repos still contribute entries.
type RepoError struct {
	RepoID   int64  `json:"repo_id"`
	RepoName string `json:"repo_name"`
	Error    string `json:"error"`
}

// Catalog is the aggregated multi-repo plugin catalog.
type Catalog struct {
	Plugins []CatalogEntry `json:"plugins"`
	Errors  []RepoError    `json:"errors"`
}

// Catalog aggregates every enabled repo's index concurrently. A repo
// that fails lands in Errors and does not sink the rest.
func (m *Manager) Catalog() (*Catalog, error) {
	repos, err := m.activeRepos()
	if err != nil {
		return nil, err
	}
	type result struct {
		entries []CatalogEntry
		rerr    *RepoError
	}
	results := make([]result, len(repos))
	var wg sync.WaitGroup
	for i, repo := range repos {
		wg.Add(1)
		go func(i int, repo Repo) {
			defer wg.Done()
			idx, err := fetchRepoIndex(repo)
			if err != nil {
				results[i].rerr = &RepoError{RepoID: repo.ID, RepoName: repo.Name, Error: err.Error()}
				return
			}
			for _, e := range idx.Plugins {
				results[i].entries = append(results[i].entries, CatalogEntry{
					RepoEntry: e, RepoID: repo.ID, RepoName: repo.Name,
				})
			}
		}(i, repo)
	}
	wg.Wait()

	installed := map[string]string{}
	if list, err := m.List(); err == nil {
		for _, p := range list {
			installed[p.Name] = p.Version
		}
	}
	cat := &Catalog{Plugins: []CatalogEntry{}, Errors: []RepoError{}}
	for _, res := range results {
		if res.rerr != nil {
			cat.Errors = append(cat.Errors, *res.rerr)
		}
		for _, e := range res.entries {
			if v, ok := installed[e.Name]; ok {
				e.Installed = true
				e.InstalledVersion = v
				e.UpdateAvailable = compareVersions(e.Version, v) > 0
			}
			cat.Plugins = append(cat.Plugins, e)
		}
	}
	sort.SliceStable(cat.Plugins, func(i, j int) bool {
		if cat.Plugins[i].Name != cat.Plugins[j].Name {
			return cat.Plugins[i].Name < cat.Plugins[j].Name
		}
		return compareVersions(cat.Plugins[i].Version, cat.Plugins[j].Version) > 0
	})
	return cat, nil
}

// compareVersions compares dotted numeric versions ("v1.2.3",
// "1.2.3-beta"): -1, 0 or 1. A release outranks its prereleases.
func compareVersions(a, b string) int {
	pa, preA := splitVersion(a)
	pb, preB := splitVersion(b)
	for i := 0; i < len(pa) || i < len(pb); i++ {
		var x, y int64
		if i < len(pa) {
			x = pa[i]
		}
		if i < len(pb) {
			y = pb[i]
		}
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	switch {
	case preA == preB:
		return 0
	case preA == "":
		return 1
	case preB == "":
		return -1
	case preA < preB:
		return -1
	default:
		return 1
	}
}

func splitVersion(v string) ([]int64, string) {
	v = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(v), "v"))
	pre := ""
	if i := strings.IndexByte(v, '-'); i >= 0 {
		pre = v[i+1:]
		v = v[:i]
	}
	if i := strings.IndexByte(v, '+'); i >= 0 {
		v = v[:i]
	}
	parts := []int64{}
	for _, s := range strings.Split(v, ".") {
		n, _ := strconv.ParseInt(s, 10, 64)
		parts = append(parts, n)
	}
	return parts, pre
}

// verifyWithPubkey checks sha256 (when the entry carries one) and the
// ed25519 signature over the zip bytes against an explicit repo key.
func verifyWithPubkey(data []byte, entry RepoEntry, pubB64 string) error {
	sum := sha256.Sum256(data)
	if entry.SHA256 != "" && !strings.EqualFold(hex.EncodeToString(sum[:]), entry.SHA256) {
		return fmt.Errorf("sha256 mismatch")
	}
	if pubB64 == "" {
		return fmt.Errorf("plugin repo public key not configured")
	}
	pub, err := base64.StdEncoding.DecodeString(pubB64)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return fmt.Errorf("invalid repo public key")
	}
	sig, err := base64.StdEncoding.DecodeString(entry.Signature)
	if err != nil || len(sig) == 0 {
		return fmt.Errorf("invalid signature encoding")
	}
	if !ed25519.Verify(ed25519.PublicKey(pub), data, sig) {
		return fmt.Errorf("signature verification failed")
	}
	return nil
}

func downloadPluginZip(rawURL string) ([]byte, error) {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("%w: plugin download url must be http(s)", ErrValidation)
	}
	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Get(rawURL)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download: http %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxPluginZipBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxPluginZipBytes {
		return nil, fmt.Errorf("%w: plugin zip exceeds %d bytes", ErrValidation, maxPluginZipBytes)
	}
	return data, nil
}

// installFromEntry downloads, verifies and installs one catalog entry
// using its repo's public key.
func (m *Manager) installFromEntry(repo Repo, entry RepoEntry) (*Installed, error) {
	if err := ValidatePluginName(entry.Name); err != nil {
		return nil, err
	}
	data, err := downloadPluginZip(entry.URL)
	if err != nil {
		return nil, err
	}
	if err := verifyWithPubkey(data, entry, repo.Pubkey); err != nil {
		return nil, err
	}
	return m.installZip(data, entry.Name, entry.Version)
}

// InstallFromRepo installs name from repo repoID (highest version the
// repo offers). repoID 0 means the legacy settings repo.
func (m *Manager) InstallFromRepo(repoID int64, name string) (*Installed, error) {
	if err := ValidatePluginName(name); err != nil {
		return nil, err
	}
	var repo Repo
	if repoID == 0 {
		legacy := m.legacyRepo()
		if legacy == nil {
			return nil, fmt.Errorf("%w: plugin repo 0 (legacy settings unset)", ErrNotFound)
		}
		repo = *legacy
	} else {
		r, err := m.GetRepo(repoID)
		if err != nil {
			return nil, err
		}
		if !r.Enabled {
			return nil, fmt.Errorf("%w: plugin repo %q is disabled", ErrValidation, r.Name)
		}
		repo = *r
	}
	idx, err := fetchRepoIndex(repo)
	if err != nil {
		return nil, err
	}
	var best *RepoEntry
	for i := range idx.Plugins {
		e := &idx.Plugins[i]
		if e.Name != name {
			continue
		}
		if best == nil || compareVersions(e.Version, best.Version) > 0 {
			best = e
		}
	}
	if best == nil {
		return nil, fmt.Errorf("%w: plugin %q in repo %q", ErrNotFound, name, repo.Name)
	}
	p, err := m.installFromEntry(repo, *best)
	if err != nil {
		return nil, err
	}
	m.recordOp(name, "install", fmt.Sprintf("repo=%s version=%s", repo.Name, p.Version))
	return p, nil
}

// UpdateResult reports an Update outcome.
type UpdateResult struct {
	Plugin      *Installed `json:"plugin"`
	Updated     bool       `json:"updated"`
	FromVersion string     `json:"from_version"`
	ToVersion   string     `json:"to_version"`
	RepoName    string     `json:"repo_name,omitempty"`
}

// Update installs the highest version of name offered by any enabled
// repo. Already-current plugins return Updated=false untouched.
func (m *Manager) Update(name string) (*UpdateResult, error) {
	if err := ValidatePluginName(name); err != nil {
		return nil, err
	}
	cur, err := m.get(name)
	if err != nil {
		return nil, fmt.Errorf("%w: plugin %q", ErrNotFound, name)
	}
	cat, err := m.Catalog()
	if err != nil {
		return nil, err
	}
	var best *CatalogEntry
	for i := range cat.Plugins {
		e := &cat.Plugins[i]
		if e.Name != name {
			continue
		}
		if best == nil || compareVersions(e.Version, best.Version) > 0 {
			best = e
		}
	}
	if best == nil {
		return nil, fmt.Errorf("%w: plugin %q in any enabled repo", ErrNotFound, name)
	}
	res := &UpdateResult{Plugin: cur, FromVersion: cur.Version, ToVersion: best.Version, RepoName: best.RepoName}
	if compareVersions(best.Version, cur.Version) <= 0 {
		res.ToVersion = cur.Version
		return res, nil
	}
	var repo Repo
	if best.RepoID == 0 {
		legacy := m.legacyRepo()
		if legacy == nil {
			return nil, fmt.Errorf("%w: plugin repo 0 (legacy settings unset)", ErrNotFound)
		}
		repo = *legacy
	} else {
		r, err := m.GetRepo(best.RepoID)
		if err != nil {
			return nil, err
		}
		repo = *r
	}
	p, err := m.installFromEntry(repo, best.RepoEntry)
	if err != nil {
		return nil, err
	}
	res.Plugin = p
	res.Updated = true
	res.ToVersion = p.Version
	m.recordOp(name, "update", fmt.Sprintf("repo=%s %s -> %s", repo.Name, cur.Version, p.Version))
	return res, nil
}

// UploadResult reports an admin zip upload.
type UploadResult struct {
	Plugin   *Installed `json:"plugin"`
	SHA256   string     `json:"sha256"`
	Signed   bool       `json:"signed"`
	Unsigned bool       `json:"unsigned"`
}

// Upload installs a plugin zip supplied directly by an admin. The
// signature is optional: unsigned uploads are allowed but flagged.
// When a signature is supplied it must verify against pubkeyB64.
func (m *Manager) Upload(data []byte, signatureB64, pubkeyB64 string) (*UploadResult, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("%w: empty upload", ErrValidation)
	}
	if int64(len(data)) > maxPluginZipBytes {
		return nil, fmt.Errorf("%w: plugin zip exceeds %d bytes", ErrValidation, maxPluginZipBytes)
	}
	sum := sha256.Sum256(data)
	sumHex := hex.EncodeToString(sum[:])
	signatureB64 = strings.TrimSpace(signatureB64)
	pubkeyB64 = strings.TrimSpace(pubkeyB64)
	signed := false
	switch {
	case signatureB64 != "" && pubkeyB64 == "":
		return nil, fmt.Errorf("%w: pubkey required to verify signature", ErrValidation)
	case signatureB64 == "" && pubkeyB64 != "":
		return nil, fmt.Errorf("%w: signature required when pubkey is given", ErrValidation)
	case signatureB64 != "":
		pub, err := base64.StdEncoding.DecodeString(pubkeyB64)
		if err != nil || len(pub) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("%w: pubkey must be base64 ed25519 public key", ErrValidation)
		}
		sig, err := base64.StdEncoding.DecodeString(signatureB64)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid signature encoding", ErrValidation)
		}
		if !ed25519.Verify(ed25519.PublicKey(pub), data, sig) {
			return nil, fmt.Errorf("%w: signature verification failed", ErrValidation)
		}
		signed = true
	}
	p, err := m.installZip(data, "", "")
	if err != nil {
		return nil, err
	}
	m.recordOp(p.Name, "upload",
		fmt.Sprintf("version=%s sha256=%s signed=%v", p.Version, sumHex, signed))
	return &UploadResult{Plugin: p, SHA256: sumHex, Signed: signed, Unsigned: !signed}, nil
}

// safeZipPath validates one zip entry name and returns its cleaned
// slash path. Rejects absolute paths, drive-ish prefixes, backslash
// separators and any ".." segment.
func safeZipPath(name string) (string, error) {
	if name == "" || strings.Contains(name, "\\") || strings.HasPrefix(name, "/") {
		return "", fmt.Errorf("%w: unsafe zip path %q", ErrValidation, name)
	}
	clean := path.Clean(name)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || path.IsAbs(clean) {
		return "", fmt.Errorf("%w: unsafe zip path %q", ErrValidation, name)
	}
	return clean, nil
}

// installZip validates and installs a plugin zip. expectName, when
// set, is the repo-advertised name the manifest must match (or omit);
// fallbackVersion fills a manifest without a version (repo installs).
// Uploads pass both empty: manifest name/version/entry are required.
func (m *Manager) installZip(data []byte, expectName, fallbackVersion string) (*Installed, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("%w: not a zip file: %v", ErrValidation, err)
	}
	if len(zr.File) > maxPluginFiles {
		return nil, fmt.Errorf("%w: plugin zip has too many files (%d)", ErrValidation, len(zr.File))
	}
	files := map[string]*zip.File{}
	var total uint64
	for _, f := range zr.File {
		clean, err := safeZipPath(f.Name)
		if err != nil {
			return nil, err
		}
		mode := f.Mode()
		switch {
		case mode&os.ModeSymlink != 0:
			return nil, fmt.Errorf("%w: zip entry %q is a symlink", ErrValidation, f.Name)
		case f.FileInfo().IsDir():
			continue
		case !mode.IsRegular():
			return nil, fmt.Errorf("%w: zip entry %q is not a regular file", ErrValidation, f.Name)
		}
		if _, dup := files[clean]; dup {
			return nil, fmt.Errorf("%w: duplicate zip entry %q", ErrValidation, f.Name)
		}
		total += f.UncompressedSize64
		if total > uint64(maxPluginUncompressedBytes) {
			return nil, fmt.Errorf("%w: plugin zip uncompressed size exceeds %d bytes",
				ErrValidation, maxPluginUncompressedBytes)
		}
		files[clean] = f
	}

	manFile, ok := files["plugin.json"]
	if !ok {
		return nil, fmt.Errorf("%w: plugin.json missing at zip root", ErrValidation)
	}
	manBytes, err := readZipFile(manFile, 1<<20)
	if err != nil {
		return nil, err
	}
	var man Manifest
	if err := json.Unmarshal(manBytes, &man); err != nil {
		return nil, fmt.Errorf("%w: plugin.json invalid: %v", ErrValidation, err)
	}
	if man.Name == "" {
		man.Name = expectName
	}
	if err := ValidatePluginName(man.Name); err != nil {
		return nil, err
	}
	if expectName != "" && man.Name != expectName {
		return nil, fmt.Errorf("%w: manifest name %q does not match repo entry %q",
			ErrValidation, man.Name, expectName)
	}
	if man.Version == "" {
		man.Version = fallbackVersion
	}
	if man.Version == "" {
		return nil, fmt.Errorf("%w: plugin.json version required", ErrValidation)
	}
	if man.Entry == "" {
		return nil, fmt.Errorf("%w: plugin.json entry required", ErrValidation)
	}
	entryClean, err := safeZipPath(man.Entry)
	if err != nil {
		return nil, fmt.Errorf("%w: plugin.json entry unsafe: %q", ErrValidation, man.Entry)
	}
	if _, ok := files[entryClean]; !ok {
		return nil, fmt.Errorf("%w: plugin.json entry %q not in zip", ErrValidation, man.Entry)
	}
	man.Entry = entryClean
	// Persist the normalized manifest so name/version/entry fallbacks
	// are visible to start()/Detail.
	normalized, _ := json.Marshal(man)

	if err := os.MkdirAll(m.dir, 0o755); err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp(m.dir, ".tmp-"+man.Name+"-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	for clean, f := range files {
		target := filepath.Join(tmp, filepath.FromSlash(clean))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return nil, err
		}
		content, err := readZipFile(f, maxPluginUncompressedBytes)
		if err != nil {
			return nil, err
		}
		mode := f.Mode().Perm()
		if mode == 0 {
			mode = 0o644
		}
		// Never honor setuid/setgid/sticky from a zip; entry gets +x.
		mode &^= 0o7000
		if clean == entryClean {
			mode |= 0o100
		}
		if clean == "plugin.json" {
			content = normalized
		}
		if err := os.WriteFile(target, content, mode); err != nil {
			return nil, err
		}
	}

	// Swap into place: stop a running copy first, restart it after if
	// it was enabled (update-in-place).
	wasEnabled := false
	if cur, err := m.get(man.Name); err == nil {
		wasEnabled = cur.Enabled
	}
	m.stop(man.Name)
	dest := filepath.Join(m.dir, man.Name)
	old := ""
	if _, err := os.Stat(dest); err == nil {
		old = dest + ".old-" + randomSuffix()
		if err := os.Rename(dest, old); err != nil {
			return nil, err
		}
	}
	if err := os.Rename(tmp, dest); err != nil {
		if old != "" {
			os.Rename(old, dest) // roll back
		}
		return nil, err
	}
	if old != "" {
		os.RemoveAll(old)
	}

	now := time.Now().Unix()
	if _, err := m.holder.Get().DB.Exec(
		`INSERT INTO plugins(name, version, enabled, manifest, installed_at) VALUES (?, ?, 0, ?, ?)
		 ON CONFLICT(name) DO UPDATE SET version = excluded.version,
		   manifest = excluded.manifest, installed_at = excluded.installed_at`,
		man.Name, man.Version, string(normalized), now); err != nil {
		return nil, err
	}
	if wasEnabled {
		if err := m.start(man.Name); err != nil {
			m.log.Warn("plugin restart after install failed", "plugin", man.Name, "err", err)
			m.appendLog(man.Name, "system", "restart after install failed: "+err.Error())
		}
	}
	return m.get(man.Name)
}

func readZipFile(f *zip.File, limit int64) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%w: zip entry %q too large", ErrValidation, f.Name)
	}
	return data, nil
}

func randomSuffix() string {
	var b [6]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// Op is one plugin_ops row (install/update/enable/disable/uninstall/
// upload/config audit trail).
type Op struct {
	ID        int64  `json:"id"`
	Plugin    string `json:"plugin"`
	Action    string `json:"action"`
	Detail    string `json:"detail"`
	CreatedAt int64  `json:"created_at"`
}

// recordOp appends to the audit log; failures never break the action.
func (m *Manager) recordOp(plugin, action, detail string) {
	if _, err := m.holder.Get().DB.Exec(
		`INSERT INTO plugin_ops(plugin, action, detail, created_at) VALUES (?, ?, ?, ?)`,
		plugin, action, detail, time.Now().Unix()); err != nil {
		m.log.Warn("plugin op record failed", "plugin", plugin, "action", action, "err", err)
	}
}

// Ops returns recent operations, newest first. Empty name = all plugins.
func (m *Manager) Ops(name string, limit int) ([]Op, error) {
	if limit <= 0 {
		limit = defaultOpsLimit
	}
	if limit > maxOpsLimit {
		limit = maxOpsLimit
	}
	query := `SELECT id, plugin, action, detail, created_at FROM plugin_ops`
	args := []any{}
	if name != "" {
		query += ` WHERE plugin = ?`
		args = append(args, name)
	}
	query += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := m.holder.Get().DB.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Op{}
	for rows.Next() {
		var op Op
		if err := rows.Scan(&op.ID, &op.Plugin, &op.Action, &op.Detail, &op.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, op)
	}
	return out, rows.Err()
}

// LogLine is one line of a plugin's in-memory log ring.
type LogLine struct {
	At     int64  `json:"at"`
	Stream string `json:"stream"` // stdout | stderr | system
	Line   string `json:"line"`
}

// appendLog adds a line to the plugin's ring (last maxLogLines kept).
func (m *Manager) appendLog(name, stream, line string) {
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		return
	}
	if len(line) > 4096 {
		line = line[:4096] + "…"
	}
	m.logsMu.Lock()
	defer m.logsMu.Unlock()
	if m.logs == nil {
		m.logs = map[string][]LogLine{}
	}
	ring := append(m.logs[name], LogLine{At: time.Now().Unix(), Stream: stream, Line: line})
	if len(ring) > maxLogLines {
		ring = ring[len(ring)-maxLogLines:]
	}
	m.logs[name] = ring
}

// Logs returns the plugin's recent log lines, oldest first.
func (m *Manager) Logs(name string, limit int) []LogLine {
	m.logsMu.Lock()
	defer m.logsMu.Unlock()
	ring := m.logs[name]
	if limit > 0 && limit < len(ring) {
		ring = ring[len(ring)-limit:]
	}
	out := make([]LogLine, len(ring))
	copy(out, ring)
	return out
}

// Stats is a plugin's runtime counters.
type Stats struct {
	Running       bool  `json:"running"`
	LastStartedAt int64 `json:"last_started_at"`
	RestartCount  int64 `json:"restart_count"`
	EventCount    int64 `json:"event_count"`
}

// Detail bundles everything the plugin detail page needs.
type Detail struct {
	Plugin   Installed       `json:"plugin"`
	Manifest Manifest        `json:"manifest"`
	Config   json.RawMessage `json:"config"`
	// ConfigAppliesOnRestart: config is handed to the process at
	// start (HEHE_PLUGIN_CONFIG), so edits need a restart.
	ConfigAppliesOnRestart bool      `json:"config_applies_on_restart"`
	Stats                  Stats     `json:"stats"`
	Ops                    []Op      `json:"ops"`
	Logs                   []LogLine `json:"logs"`
}

// Detail returns manifest/config/stats/recent ops/log ring for name.
func (m *Manager) Detail(name string) (*Detail, error) {
	if err := ValidatePluginName(name); err != nil {
		return nil, err
	}
	p, err := m.get(name)
	if err != nil {
		return nil, fmt.Errorf("%w: plugin %q", ErrNotFound, name)
	}
	config, err := m.GetConfig(name)
	if err != nil {
		return nil, err
	}
	ops, err := m.Ops(name, defaultOpsLimit)
	if err != nil {
		return nil, err
	}
	return &Detail{
		Plugin:                 *p,
		Manifest:               p.Manifest,
		Config:                 config,
		ConfigAppliesOnRestart: true,
		Stats: Stats{
			Running:       p.Running,
			LastStartedAt: p.LastStartedAt,
			RestartCount:  p.RestartCount,
			EventCount:    p.EventCount,
		},
		Ops:  ops,
		Logs: m.Logs(name, maxLogLines),
	}, nil
}

// GetConfig returns the plugin's config JSON object ("{}" default).
func (m *Manager) GetConfig(name string) (json.RawMessage, error) {
	if err := ValidatePluginName(name); err != nil {
		return nil, err
	}
	var raw sql.NullString
	err := m.holder.Get().DB.QueryRow(
		`SELECT config_json FROM plugins WHERE name = ?`, name).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: plugin %q", ErrNotFound, name)
	}
	if err != nil {
		return nil, err
	}
	if !raw.Valid || strings.TrimSpace(raw.String) == "" || !json.Valid([]byte(raw.String)) {
		return json.RawMessage("{}"), nil
	}
	return json.RawMessage(raw.String), nil
}

// SetConfig validates and stores a JSON-object config. It reports
// whether a restart is needed for it to take effect (plugin running);
// config is passed to the process at start via HEHE_PLUGIN_CONFIG.
func (m *Manager) SetConfig(name string, raw []byte) (restartRequired bool, err error) {
	if err := ValidatePluginName(name); err != nil {
		return false, err
	}
	if len(raw) > maxConfigBytes {
		return false, fmt.Errorf("%w: config exceeds %d bytes", ErrValidation, maxConfigBytes)
	}
	var obj map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return false, fmt.Errorf("%w: config must be a JSON object", ErrValidation)
	}
	if dec.More() {
		return false, fmt.Errorf("%w: config must be a single JSON object", ErrValidation)
	}
	compact, _ := json.Marshal(obj)
	res, err := m.holder.Get().DB.Exec(
		`UPDATE plugins SET config_json = ? WHERE name = ?`, string(compact), name)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, fmt.Errorf("%w: plugin %q", ErrNotFound, name)
	}
	m.recordOp(name, "config", fmt.Sprintf("bytes=%d", len(compact)))
	m.mu.Lock()
	_, running := m.procs[name]
	m.mu.Unlock()
	return running, nil
}

// EventTypeInfo is one registered activity event type plus the
// plugins subscribed to it.
type EventTypeInfo struct {
	activity.Definition
	// Subscribers explicitly list this hook.
	Subscribers []string `json:"subscribers"`
	// WildcardSubscribers receive every event (hooks contains "*" or
	// is empty, matching Dispatch semantics).
	WildcardSubscribers []string `json:"wildcard_subscribers"`
}

// PluginHooks is one installed plugin's subscription list.
type PluginHooks struct {
	Plugin  string   `json:"plugin"`
	Hooks   []string `json:"hooks"`
	Enabled bool     `json:"enabled"`
	Running bool     `json:"running"`
}

// EventCatalogResult is the event subscription directory.
type EventCatalogResult struct {
	Events  []EventTypeInfo `json:"events"`
	Plugins []PluginHooks   `json:"plugins"`
}

// EventCatalog returns every registered activity event type with its
// plugin subscribers, plus each plugin's hooks.
func (m *Manager) EventCatalog() (*EventCatalogResult, error) {
	list, err := m.List()
	if err != nil {
		return nil, err
	}
	out := &EventCatalogResult{Events: []EventTypeInfo{}, Plugins: []PluginHooks{}}
	explicit := map[string][]string{}
	wildcard := []string{}
	for _, p := range list {
		hooks := p.Manifest.Hooks
		if hooks == nil {
			hooks = []string{}
		}
		out.Plugins = append(out.Plugins, PluginHooks{
			Plugin: p.Name, Hooks: hooks, Enabled: p.Enabled, Running: p.Running,
		})
		isWildcard := len(hooks) == 0
		for _, h := range hooks {
			if h == "*" {
				isWildcard = true
			} else {
				explicit[h] = append(explicit[h], p.Name)
			}
		}
		if isWildcard {
			wildcard = append(wildcard, p.Name)
		}
	}
	for _, def := range activity.Registry() {
		subs := explicit[def.Key]
		if subs == nil {
			subs = []string{}
		}
		wild := wildcard
		if wild == nil {
			wild = []string{}
		}
		out.Events = append(out.Events, EventTypeInfo{
			Definition: def, Subscribers: subs, WildcardSubscribers: wild,
		})
	}
	return out, nil
}
