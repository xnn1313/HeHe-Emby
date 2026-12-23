package auth

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"hehe-emby/internal/store"
)

// ErrSetupDone means an admin already exists; setup is closed.
var ErrSetupDone = errors.New("setup already completed")

// ErrBadCredentials is returned for wrong username/password or setup code.
var ErrBadCredentials = errors.New("bad credentials")

// User is the public view of an account.
type User struct {
	ID            int64  `json:"id"`
	Name          string `json:"name"`
	IsAdmin       bool   `json:"is_admin"`
	Disabled      bool   `json:"disabled"`
	MaxConcurrent int    `json:"max_concurrent"`
	CreatedAt     int64  `json:"created_at"`
	// Library permissions (batch 3). Admins bypass all of these.
	EnableAllFolders         bool    `json:"enable_all_folders"`
	EnabledFolderIDs         []int64 `json:"enabled_folder_ids"`
	EnableMediaPlayback      bool    `json:"enable_media_playback"`
	EnableContentDownloading bool    `json:"enable_content_downloading"`
	EnableContentDeletion    bool    `json:"enable_content_deletion"`
	UploadLimitMbps          int     `json:"upload_limit_mbps"` // -1 follow global, 0 unlimited, >0 Mbps cap
	HidePlayedInLatest       bool    `json:"hide_played_in_latest"`
	// Batch 4 Policy/Configuration fields.
	IsHidden                   bool           `json:"is_hidden"`
	HasAvatar                  bool           `json:"has_avatar"`
	AvatarTag                  string         `json:"avatar_tag"`
	AvatarPath                 string         `json:"-"`
	UploadBurstMB              int            `json:"upload_burst_mb"` // 0 = 1s-of-rate burst
	EnableAllDevices           bool           `json:"enable_all_devices"`
	EnabledDevices             []string       `json:"enabled_devices"`
	DeleteFolderIDs            []int64        `json:"delete_folder_ids"`
	RemoteBitrateLimitBps      int64          `json:"remote_bitrate_limit_bps"`
	EnableRemoteAccess         bool           `json:"enable_remote_access"`
	EnableUserPreferenceAccess bool           `json:"enable_user_preference_access"`
	EnableSubtitleDownloading  bool           `json:"enable_subtitle_downloading"`
	EnableSubtitleManagement   bool           `json:"enable_subtitle_management"`
	PolicyExtra                map[string]any `json:"policy_extra"`
	Configuration              map[string]any `json:"configuration"`
	LastLoginAt                int64          `json:"last_login_at"`
	LastActivityAt             int64          `json:"last_activity_at"`
	InvalidLoginAttemptCount   int            `json:"invalid_login_attempt_count"`
	// APIKeyScope is set only for synthetic API-key users: "admin" or
	// "readonly". Empty for real session users.
	APIKeyScope string `json:"-"`
}

// CanAccessLibrary reports whether the user may see a library.
// Admins (incl. admin API keys) see everything; readonly API keys keep
// historical all-library browse access.
func (u *User) CanAccessLibrary(libraryID int64) bool {
	if u == nil {
		return false
	}
	if u.IsAdmin || u.APIKeyScope != "" || u.EnableAllFolders {
		return true
	}
	for _, id := range u.EnabledFolderIDs {
		if id == libraryID {
			return true
		}
	}
	return false
}

// RestrictedLibraries returns (ids, restricted): restricted=false means
// all libraries are visible and ids is meaningless.
func (u *User) RestrictedLibraries() ([]int64, bool) {
	if u == nil || u.IsAdmin || u.APIKeyScope != "" || u.EnableAllFolders {
		return nil, false
	}
	return u.EnabledFolderIDs, true
}

// CanPlayback / CanDownload / CanDelete: admins bypass.
func (u *User) CanPlayback() bool {
	return u != nil && (u.IsAdmin || u.APIKeyScope != "" || u.EnableMediaPlayback)
}
func (u *User) CanDownload() bool {
	return u != nil && (u.IsAdmin || u.EnableContentDownloading)
}
func (u *User) CanDelete() bool {
	return u != nil && (u.IsAdmin || u.EnableContentDeletion)
}

// CanDeleteInLibrary: deletion folders restrict where deletion is
// allowed; an empty list means every (visible) library, preserving
// pre-batch-4 behavior.
func (u *User) CanDeleteInLibrary(libraryID int64) bool {
	if !u.CanDelete() {
		return false
	}
	if u.IsAdmin || len(u.DeleteFolderIDs) == 0 {
		return true
	}
	for _, id := range u.DeleteFolderIDs {
		if id == libraryID {
			return true
		}
	}
	return false
}

func (u *User) CanManageSubtitles() bool {
	return u != nil && (u.IsAdmin || u.EnableSubtitleManagement)
}
func (u *User) CanDownloadSubtitles() bool {
	return u != nil && (u.IsAdmin || u.EnableSubtitleDownloading)
}

// DeviceAllowed reports whether deviceID passes the whitelist.
// EnableAllDevices (default) allows everything; otherwise the exact
// DeviceId must be listed. Empty deviceID (web UI, no device
// identity) is exempt - the whitelist targets Emby clients.
func (u *User) DeviceAllowed(deviceID string) bool {
	if u == nil || u.EnableAllDevices || deviceID == "" {
		return true
	}
	for _, d := range u.EnabledDevices {
		if d == deviceID {
			return true
		}
	}
	return false
}

const userCols = `id, name, is_admin, disabled, max_concurrent, created_at,
	enable_all_folders, enable_media_playback, enable_content_downloading,
	enable_content_deletion, upload_limit_mbps, hide_played_in_latest,
	is_hidden, avatar_path, avatar_tag, upload_burst_mb, device_whitelist_json,
	delete_library_ids, remote_bitrate_limit_bps, enable_remote_access,
	enable_user_preference_access, enable_subtitle_downloading,
	enable_subtitle_management, policy_extra_json, configuration_json, last_login_at`

// userColsPrefixed renders userCols with a table prefix (joins).
func userColsPrefixed(prefix string) string {
	parts := strings.Split(userCols, ",")
	for i := range parts {
		parts[i] = prefix + strings.TrimSpace(parts[i])
	}
	return strings.Join(parts, ", ")
}

// scanUserRow scans userCols (optionally prefixed columns still scan
// positionally) into u.
func scanUserRow(row interface{ Scan(...any) error }, u *User) error {
	var isAdmin, disabled, allFolders, playback, download, deletion, hidePlayed int
	var isHidden, remoteAccess, prefAccess, subDL, subMgmt int
	var deviceJSON, deleteJSON, extraJSON, configJSON string
	if err := row.Scan(&u.ID, &u.Name, &isAdmin, &disabled, &u.MaxConcurrent, &u.CreatedAt,
		&allFolders, &playback, &download, &deletion, &u.UploadLimitMbps, &hidePlayed,
		&isHidden, &u.AvatarPath, &u.AvatarTag, &u.UploadBurstMB, &deviceJSON,
		&deleteJSON, &u.RemoteBitrateLimitBps, &remoteAccess, &prefAccess,
		&subDL, &subMgmt, &extraJSON, &configJSON, &u.LastLoginAt); err != nil {
		return err
	}
	u.IsAdmin = isAdmin == 1
	u.Disabled = disabled == 1
	u.EnableAllFolders = allFolders == 1
	u.EnableMediaPlayback = playback == 1
	u.EnableContentDownloading = download == 1
	u.EnableContentDeletion = deletion == 1
	u.HidePlayedInLatest = hidePlayed == 1
	u.IsHidden = isHidden == 1
	u.HasAvatar = u.AvatarPath != ""
	u.EnableRemoteAccess = remoteAccess == 1
	u.EnableUserPreferenceAccess = prefAccess == 1
	u.EnableSubtitleDownloading = subDL == 1
	u.EnableSubtitleManagement = subMgmt == 1
	u.EnableAllDevices, u.EnabledDevices = parseDeviceWhitelist(deviceJSON)
	u.DeleteFolderIDs = parseIDList(deleteJSON)
	u.PolicyExtra = parseJSONObject(extraJSON)
	u.Configuration = mergeConfiguration(parseJSONObject(configJSON), u.HidePlayedInLatest)
	if u.EnabledFolderIDs == nil {
		u.EnabledFolderIDs = []int64{}
	}
	return nil
}

// hashRow / expiresRow prepend one extra scanned column before
// userCols so scanUserRow stays the single positional scanner.
type hashRow struct {
	row  interface{ Scan(...any) error }
	hash *string
}

func (h hashRow) Scan(dest ...any) error {
	return h.row.Scan(append([]any{h.hash}, dest...)...)
}

type expiresRow struct {
	row     interface{ Scan(...any) error }
	expires *int64
}

func (e expiresRow) Scan(dest ...any) error {
	return e.row.Scan(append([]any{e.expires}, dest...)...)
}

// fillActivity stamps LastActivityAt (latest session) and
// InvalidLoginAttemptCount (failures since last successful login)
// for a batch of users in two grouped queries.
func (s *Service) fillActivity(users []User) {
	if len(users) == 0 {
		return
	}
	byID := map[int64]*User{}
	byName := map[string]*User{}
	for i := range users {
		byID[users[i].ID] = &users[i]
		byName[users[i].Name] = &users[i]
	}
	if rows, err := s.st().DB.Query(`SELECT user_id, MAX(last_seen_at) FROM sessions GROUP BY user_id`); err == nil {
		for rows.Next() {
			var id, ts int64
			if rows.Scan(&id, &ts) == nil {
				if u := byID[id]; u != nil {
					u.LastActivityAt = ts
				}
			}
		}
		rows.Close()
	}
	if rows, err := s.st().DB.Query(`SELECT username, COUNT(*) FROM login_failures
		WHERE failed_at > COALESCE((SELECT last_login_at FROM users WHERE users.name = login_failures.username), 0)
		GROUP BY username`); err == nil {
		for rows.Next() {
			var name string
			var n int
			if rows.Scan(&name, &n) == nil {
				if u := byName[name]; u != nil {
					u.InvalidLoginAttemptCount = n
				}
			}
		}
		rows.Close()
	}
}

// loadEnabledFolders fills EnabledFolderIDs from user_libraries.
func (s *Service) loadEnabledFolders(u *User) {
	u.EnabledFolderIDs = []int64{}
	if u.ID == 0 {
		return
	}
	rows, err := s.st().DB.Query(`SELECT library_id FROM user_libraries WHERE user_id = ? ORDER BY library_id`, u.ID)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			u.EnabledFolderIDs = append(u.EnabledFolderIDs, id)
		}
	}
}

// loadEnabledFoldersBatch fills EnabledFolderIDs for many users in
// one IN query (batch 4a; ListUsers used to query per user).
func (s *Service) loadEnabledFoldersBatch(users []User) {
	byID := map[int64]*User{}
	ids := []any{}
	ph := []string{}
	for i := range users {
		users[i].EnabledFolderIDs = []int64{}
		if users[i].ID == 0 {
			continue
		}
		byID[users[i].ID] = &users[i]
		ids = append(ids, users[i].ID)
		ph = append(ph, "?")
	}
	if len(ids) == 0 {
		return
	}
	rows, err := s.st().DB.Query(`SELECT user_id, library_id FROM user_libraries
		WHERE user_id IN (`+strings.Join(ph, ",")+`) ORDER BY user_id, library_id`, ids...)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var userID, libID int64
		if rows.Scan(&userID, &libID) == nil {
			if u := byID[userID]; u != nil {
				u.EnabledFolderIDs = append(u.EnabledFolderIDs, libID)
			}
		}
	}
}

// LastSeenWriteInterval bounds how often a session's last_seen_at
// (and an API key's last_used_at) is written: at most once per
// interval per session/key (batch 4a). Before this, every
// authenticated request issued an UPDATE, serializing browse/sync
// traffic on SQLite's single writer. The admin session list may
// therefore lag real activity by up to this interval.
const LastSeenWriteInterval = 5 * time.Minute

// Service implements setup/login/session/api-key operations.
type Service struct {
	store          *store.Holder
	setupCodePath  string
	sessionTTL     time.Duration
	setupCodeCache string
	now            func() time.Time
	// lastSeenWrites guards last-seen UPDATEs: key ("session:<hash>"
	// or "apikey:<id>") -> last write time in this process. A fresh
	// process writes once per session, then throttles.
	lastSeenMu     sync.Mutex
	lastSeenWrites map[string]time.Time
}

// NewService creates the auth service.
func NewService(h *store.Holder, setupCodePath string, sessionTTL time.Duration) *Service {
	return &Service{store: h, setupCodePath: setupCodePath, sessionTTL: sessionTTL,
		now: time.Now, lastSeenWrites: map[string]time.Time{}}
}

// shouldWriteLastSeen reports whether a last-seen UPDATE is due for
// key, recording the write when it is. Expired entries are pruned
// opportunistically so the map stays bounded by live sessions.
func (s *Service) shouldWriteLastSeen(key string) bool {
	now := s.now()
	s.lastSeenMu.Lock()
	defer s.lastSeenMu.Unlock()
	if s.lastSeenWrites == nil {
		s.lastSeenWrites = map[string]time.Time{}
	}
	if last, ok := s.lastSeenWrites[key]; ok && now.Sub(last) < LastSeenWriteInterval {
		return false
	}
	if len(s.lastSeenWrites) > 8192 {
		for k, last := range s.lastSeenWrites {
			if now.Sub(last) >= LastSeenWriteInterval {
				delete(s.lastSeenWrites, k)
			}
		}
	}
	s.lastSeenWrites[key] = now
	return true
}

// noteLastSeenWritten records a last-seen write done elsewhere
// (session creation/reuse) so the throttle window starts there.
func (s *Service) noteLastSeenWritten(key string) {
	s.lastSeenMu.Lock()
	defer s.lastSeenMu.Unlock()
	if s.lastSeenWrites == nil {
		s.lastSeenWrites = map[string]time.Time{}
	}
	s.lastSeenWrites[key] = s.now()
}

func (s *Service) forgetLastSeen(key string) {
	s.lastSeenMu.Lock()
	defer s.lastSeenMu.Unlock()
	delete(s.lastSeenWrites, key)
}

func (s *Service) st() *store.Store { return s.store.Get() }

// SetupRequired reports whether no user exists yet.
func (s *Service) SetupRequired() (bool, error) {
	n, err := s.st().UserCount()
	if err != nil {
		return false, err
	}
	return n == 0, nil
}

// EnsureSetupCode generates the 6-digit code when setup is pending and
// removes the file once setup is done. Returns the code ("" if not pending).
func (s *Service) EnsureSetupCode() (string, error) {
	required, err := s.SetupRequired()
	if err != nil {
		return "", err
	}
	if !required {
		os.Remove(s.setupCodePath)
		s.setupCodeCache = ""
		return "", nil
	}
	if s.setupCodeCache != "" {
		return s.setupCodeCache, nil
	}
	if data, err := os.ReadFile(s.setupCodePath); err == nil {
		code := strings.TrimSpace(string(data))
		if len(code) == 6 {
			s.setupCodeCache = code
			return code, nil
		}
	}
	code, err := randomDigits(6)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(s.setupCodePath, []byte(code+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("write setup code: %w", err)
	}
	s.setupCodeCache = code
	return code, nil
}

func randomDigits(n int) (string, error) {
	b := make([]byte, n)
	// crypto/rand via RandomToken's source would be overkill; use rejection sampling on bytes.
	buf, err := randomBytes(n * 2)
	if err != nil {
		return "", err
	}
	out := make([]byte, 0, n)
	for _, c := range buf {
		if c < 250 { // avoid modulo bias for digits
			out = append(out, '0'+c%10)
			if len(out) == n {
				break
			}
		}
	}
	_ = b
	return string(out), nil
}

// VerifySetupCode checks the one-time code without creating anything
// (the web layer may switch databases between verify and create).
func (s *Service) VerifySetupCode(code string) error {
	required, err := s.SetupRequired()
	if err != nil {
		return err
	}
	if !required {
		return ErrSetupDone
	}
	want, err := s.EnsureSetupCode()
	if err != nil {
		return err
	}
	if !constantEqual(normalizeCode(code), want) {
		return ErrBadCredentials
	}
	return nil
}

// normalizeCode converts full-width digits (common with Chinese IMEs) to
// ASCII and strips whitespace, so a correctly-typed code isn't rejected.
func normalizeCode(code string) string {
	var b strings.Builder
	for _, r := range code {
		switch {
		case r >= '０' && r <= '９':
			b.WriteRune('0' + (r - '０'))
		case r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '　' || r == '​':
			// skip whitespace incl. full-width and zero-width spaces
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// CreateFirstAdmin creates the first admin account (setup code already
// verified) and returns a fresh session token.
func (s *Service) CreateFirstAdmin(username, password, ip, userAgent string) (string, *User, error) {
	required, err := s.SetupRequired()
	if err != nil {
		return "", nil, err
	}
	if !required {
		return "", nil, ErrSetupDone
	}
	username = strings.TrimSpace(username)
	if username == "" || len(password) < 6 {
		return "", nil, fmt.Errorf("username required and password must be at least 6 characters")
	}
	hash, err := HashPassword(password)
	if err != nil {
		return "", nil, err
	}
	now := time.Now().Unix()
	id, err := s.st().DB.Insert(`INSERT INTO users(name, password_hash, is_admin, disabled, created_at) VALUES (?, ?, 1, 0, ?)`,
		username, hash, now)
	if err != nil {
		return "", nil, err
	}
	os.Remove(s.setupCodePath)
	s.setupCodeCache = ""
	user := &User{ID: id, Name: username, IsAdmin: true, CreatedAt: now, EnableAllFolders: true, EnabledFolderIDs: []int64{}, EnableMediaPlayback: true, EnableContentDownloading: true, EnableContentDeletion: true}
	token, err := s.createSession(user.ID, ip, userAgent, "")
	return token, user, err
}

// CompleteSetup verifies the code and creates the first admin in one step.
func (s *Service) CompleteSetup(code, username, password, ip, userAgent string) (string, *User, error) {
	if err := s.VerifySetupCode(code); err != nil {
		return "", nil, err
	}
	return s.CreateFirstAdmin(username, password, ip, userAgent)
}

// Login verifies credentials and returns a session token.
func (s *Service) Login(username, password, ip, userAgent string) (string, *User, error) {
	return s.LoginWithDevice(username, password, ip, userAgent, "")
}

// LoginWithDevice is Login with an Emby DeviceId: a re-login from the
// same user+device reuses the existing token (Nova 0.17.89 alignment)
// instead of minting a new session every time.
func (s *Service) LoginWithDevice(username, password, ip, userAgent, deviceID string) (string, *User, error) {
	var u User
	var hash string
	// password_hash first, then userCols positionally via scanUserRow
	// on a shim row.
	row := s.st().DB.QueryRow(`SELECT password_hash, `+userCols+` FROM users WHERE name = ?`,
		strings.TrimSpace(username))
	err := scanUserRow(hashRow{row, &hash}, &u)
	if err == sql.ErrNoRows {
		s.recordFailure(ip, username, userAgent, deviceID, "user_not_found")
		return "", nil, ErrBadCredentials
	}
	if err != nil {
		return "", nil, err
	}
	s.loadEnabledFolders(&u)
	// The reason is for the admin login-failure list only; the
	// caller still gets the same ErrBadCredentials either way.
	if u.Disabled {
		s.recordFailure(ip, username, userAgent, deviceID, "disabled")
		return "", nil, ErrBadCredentials
	}
	if !VerifyPassword(password, hash) {
		s.recordFailure(ip, username, userAgent, deviceID, "bad_password")
		return "", nil, ErrBadCredentials
	}
	u.LastLoginAt = time.Now().Unix()
	s.st().DB.Exec(`UPDATE users SET last_login_at = ? WHERE id = ?`, u.LastLoginAt, u.ID)
	token, err := s.createSession(u.ID, ip, userAgent, deviceID)
	return token, &u, err
}

// maxLoginFailureClientRunes caps the stored client (User-Agent)
// string; truncation is by rune so multi-byte agents stay valid
// UTF-8 for PostgreSQL.
const maxLoginFailureClientRunes = 256

func truncateClient(client string) string {
	if r := []rune(client); len(r) > maxLoginFailureClientRunes {
		return string(r[:maxLoginFailureClientRunes])
	}
	return client
}

// recordFailure logs one failed login. reason is one of
// user_not_found / bad_password / disabled; client is the raw
// User-Agent (truncated here), device the Emby DeviceId.
func (s *Service) recordFailure(ip, username, client, device, reason string) {
	s.st().DB.Exec(`INSERT INTO login_failures(ip, username, failed_at, client, device, reason) VALUES (?, ?, ?, ?, ?, ?)`,
		ip, username, time.Now().Unix(), truncateClient(client), device, reason)
}

// LoginFailure is one failed-login record.
type LoginFailure struct {
	IP       string `json:"ip"`
	Username string `json:"username"`
	FailedAt int64  `json:"failed_at"`
	Client   string `json:"client"`
	Device   string `json:"device"`
	Reason   string `json:"reason"`
}

// ListLoginFailures returns recent failed logins, newest first.
func (s *Service) ListLoginFailures(limit int) ([]LoginFailure, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.st().DB.Query(`SELECT ip, username, failed_at,
		COALESCE(client, ''), COALESCE(device, ''), COALESCE(reason, '')
		FROM login_failures ORDER BY failed_at DESC, id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []LoginFailure{}
	for rows.Next() {
		var f LoginFailure
		if err := rows.Scan(&f.IP, &f.Username, &f.FailedAt, &f.Client, &f.Device, &f.Reason); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// RecentFailures counts login failures from an IP within the window.
func (s *Service) RecentFailures(ip string, window time.Duration) (int, error) {
	var n int
	since := time.Now().Add(-window).Unix()
	err := s.st().DB.QueryRow(`SELECT COUNT(*) FROM login_failures WHERE ip = ? AND failed_at >= ?`, ip, since).Scan(&n)
	return n, err
}

func (s *Service) createSession(userID int64, ip, userAgent, deviceID string) (string, error) {
	now := time.Now()
	if deviceID != "" {
		// Same user+device: reuse the live token if we can decrypt it.
		var tokenHash, tokenEnc string
		err := s.st().DB.QueryRow(`SELECT token_hash, token_enc FROM sessions
			WHERE user_id = ? AND device_id = ? AND expires_at > ? AND token_enc <> ''
			ORDER BY last_seen_at DESC LIMIT 1`, userID, deviceID, now.Unix()).Scan(&tokenHash, &tokenEnc)
		if err == nil {
			if token, derr := s.decryptToken(tokenEnc); derr == nil && hashToken(token) == tokenHash {
				s.st().DB.Exec(`UPDATE sessions SET expires_at = ?, last_seen_at = ?, user_agent = ?, ip = ? WHERE token_hash = ?`,
					now.Add(s.effectiveTTL()).Unix(), now.Unix(), userAgent, ip, tokenHash)
				s.noteLastSeenWritten("session:" + tokenHash)
				return token, nil
			}
		}
	}
	token, err := hexToken()
	if err != nil {
		return "", err
	}
	_, err = s.st().DB.Exec(`INSERT INTO sessions(token_hash, user_id, created_at, expires_at, last_seen_at, user_agent, ip, device_id, token_enc)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		hashToken(token), userID, now.Unix(), now.Add(s.effectiveTTL()).Unix(), now.Unix(), userAgent, ip, deviceID, s.encryptToken(token))
	if err != nil {
		return "", err
	}
	s.noteLastSeenWritten("session:" + hashToken(token))
	s.enforceSessionCap(userID)
	return token, nil
}

// AuthenticateSession resolves a session token to its user.
func (s *Service) AuthenticateSession(token string) (*User, error) {
	var u User
	var expires int64
	row := s.st().DB.QueryRow(`SELECT s.expires_at, `+userColsPrefixed("u.")+`
		FROM sessions s JOIN users u ON u.id = s.user_id WHERE s.token_hash = ?`,
		hashToken(token))
	err := scanUserRow(expiresRow{row, &expires}, &u)
	if err != nil {
		return nil, err
	}
	if s.now().Unix() > expires || u.Disabled {
		return nil, ErrBadCredentials
	}
	s.loadEnabledFolders(&u)
	// Throttled last-seen write (batch 4a): at most once per
	// LastSeenWriteInterval per session, not once per request.
	if hash := hashToken(token); s.shouldWriteLastSeen("session:" + hash) {
		s.st().DB.Exec(`UPDATE sessions SET last_seen_at = ? WHERE token_hash = ?`, s.now().Unix(), hash)
	}
	return &u, nil
}

// ListUsers returns all users (without password hashes).
func (s *Service) ListUsers() ([]User, error) {
	rows, err := s.st().DB.Query(`SELECT ` + userCols + ` FROM users ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		var u User
		if err := scanUserRow(rows, &u); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	s.loadEnabledFoldersBatch(out)
	s.fillActivity(out)
	return out, nil
}

// GetUser returns one user by id.
func (s *Service) GetUser(id int64) (*User, error) {
	var u User
	if err := scanUserRow(s.st().DB.QueryRow(`SELECT `+userCols+` FROM users WHERE id = ?`, id), &u); err != nil {
		return nil, err
	}
	s.loadEnabledFolders(&u)
	one := []User{u}
	s.fillActivity(one)
	u = one[0]
	return &u, nil
}

// Logout deletes a session.
func (s *Service) Logout(token string) error {
	_, err := s.st().DB.Exec(`DELETE FROM sessions WHERE token_hash = ?`, hashToken(token))
	s.forgetLastSeen("session:" + hashToken(token))
	return err
}

// APIKey is the public view of an API key (secret shown only at creation).
type APIKey struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Prefix     string `json:"prefix"`
	Scope      string `json:"scope"` // admin | readonly
	CreatedAt  int64  `json:"created_at"`
	LastUsedAt int64  `json:"last_used_at"`
	CreatedBy  int64  `json:"created_by"`
	Creator    string `json:"creator,omitempty"`
}

// API key scopes.
const (
	APIKeyScopeAdmin    = "admin"
	APIKeyScopeReadonly = "readonly"
)

// CreateAPIKey creates an API key with the given scope ("admin" or
// "readonly"; empty means admin, preserving the historical API default)
// and returns the secret once.
func (s *Service) CreateAPIKey(name string, createdBy int64, scope string) (string, *APIKey, error) {
	if scope == "" {
		scope = APIKeyScopeAdmin
	}
	if scope != APIKeyScopeAdmin && scope != APIKeyScopeReadonly {
		return "", nil, fmt.Errorf("scope must be admin or readonly")
	}
	// 32-char lowercase hex, Emby/Nova API-key shape. Existing
	// hehe_-prefixed keys keep authenticating via their hash.
	full, err := hexToken()
	if err != nil {
		return "", nil, err
	}
	prefix := full[:8]
	now := time.Now().Unix()
	id, err := s.st().DB.Insert(`INSERT INTO api_keys(name, key_hash, key_prefix, scope, created_by, created_at, key_enc) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		name, hashToken(full), prefix, scope, createdBy, now, s.encryptToken(full))
	if err != nil {
		return "", nil, err
	}
	return full, &APIKey{ID: id, Name: name, Prefix: prefix, Scope: scope, CreatedAt: now, CreatedBy: createdBy}, nil
}

// ListAPIKeys returns all API keys without secrets.
func (s *Service) ListAPIKeys() ([]APIKey, error) {
	rows, err := s.st().DB.Query(`SELECT k.id, k.name, k.key_prefix, k.scope, k.created_at, k.last_used_at, COALESCE(k.created_by,0), COALESCE(u.name,'') FROM api_keys k LEFT JOIN users u ON u.id = k.created_by ORDER BY k.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []APIKey{}
	for rows.Next() {
		var k APIKey
		if err := rows.Scan(&k.ID, &k.Name, &k.Prefix, &k.Scope, &k.CreatedAt, &k.LastUsedAt, &k.CreatedBy, &k.Creator); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// APIKeyWithSecret is an API key plus its decrypted secret (admin
// GET /emby/Auth/Keys). Secret is empty for keys created before the
// encrypted copy existed.
type APIKeyWithSecret struct {
	APIKey
	Secret string
}

// ListAPIKeysWithSecret returns keys with decrypted secrets (admin only
// at the web layer).
func (s *Service) ListAPIKeysWithSecret() ([]APIKeyWithSecret, error) {
	rows, err := s.st().DB.Query(`SELECT id, name, key_prefix, scope, created_at, last_used_at, key_enc FROM api_keys ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []APIKeyWithSecret{}
	for rows.Next() {
		var k APIKeyWithSecret
		var enc string
		if err := rows.Scan(&k.ID, &k.Name, &k.Prefix, &k.Scope, &k.CreatedAt, &k.LastUsedAt, &enc); err != nil {
			return nil, err
		}
		if secret, err := s.decryptToken(enc); err == nil {
			k.Secret = secret
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// DeleteAPIKey removes a key by id.
func (s *Service) DeleteAPIKey(id int64) error {
	_, err := s.st().DB.Exec(`DELETE FROM api_keys WHERE id = ?`, id)
	return err
}

// AuthenticateAPIKey checks a presented API key and returns its scope.
func (s *Service) AuthenticateAPIKey(full string) (string, bool) {
	_, scope, ok := s.AuthenticateAPIKeyWithID(full)
	return scope, ok
}

// AuthenticateAPIKeyWithID is AuthenticateAPIKey plus the key id
// (rate limiting keys buckets per API key, batch 4a). The
// last_used_at write is throttled like session last_seen_at.
func (s *Service) AuthenticateAPIKeyWithID(full string) (int64, string, bool) {
	var id int64
	var scope string
	err := s.st().DB.QueryRow(`SELECT id, scope FROM api_keys WHERE key_hash = ?`, hashToken(full)).Scan(&id, &scope)
	if err != nil {
		return 0, "", false
	}
	if s.shouldWriteLastSeen("apikey:" + strconv.FormatInt(id, 10)) {
		s.st().DB.Exec(`UPDATE api_keys SET last_used_at = ? WHERE id = ?`, s.now().Unix(), id)
	}
	if scope != APIKeyScopeReadonly {
		scope = APIKeyScopeAdmin
	}
	return id, scope, true
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func constantEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	var diff byte
	for i := 0; i < len(a); i++ {
		diff |= a[i] ^ b[i]
	}
	return diff == 0
}
