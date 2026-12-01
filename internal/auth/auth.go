package auth

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"nova-server/internal/store"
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
}

// Service implements setup/login/session/api-key operations.
type Service struct {
	store          *store.Holder
	setupCodePath  string
	sessionTTL     time.Duration
	setupCodeCache string
}

// NewService creates the auth service.
func NewService(h *store.Holder, setupCodePath string, sessionTTL time.Duration) *Service {
	return &Service{store: h, setupCodePath: setupCodePath, sessionTTL: sessionTTL}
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
	user := &User{ID: id, Name: username, IsAdmin: true, CreatedAt: now}
	token, err := s.createSession(user.ID, ip, userAgent)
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
	var u User
	var hash string
	var isAdmin, disabled int
	err := s.st().DB.QueryRow(`SELECT id, name, password_hash, is_admin, disabled, max_concurrent, created_at FROM users WHERE name = ?`,
		strings.TrimSpace(username)).Scan(&u.ID, &u.Name, &hash, &isAdmin, &disabled, &u.MaxConcurrent, &u.CreatedAt)
	if err == sql.ErrNoRows {
		s.recordFailure(ip, username)
		return "", nil, ErrBadCredentials
	}
	if err != nil {
		return "", nil, err
	}
	u.IsAdmin = isAdmin == 1
	u.Disabled = disabled == 1
	if u.Disabled || !VerifyPassword(password, hash) {
		s.recordFailure(ip, username)
		return "", nil, ErrBadCredentials
	}
	token, err := s.createSession(u.ID, ip, userAgent)
	return token, &u, err
}

func (s *Service) recordFailure(ip, username string) {
	s.st().DB.Exec(`INSERT INTO login_failures(ip, username, failed_at) VALUES (?, ?, ?)`,
		ip, username, time.Now().Unix())
}

// RecentFailures counts login failures from an IP within the window.
func (s *Service) RecentFailures(ip string, window time.Duration) (int, error) {
	var n int
	since := time.Now().Add(-window).Unix()
	err := s.st().DB.QueryRow(`SELECT COUNT(*) FROM login_failures WHERE ip = ? AND failed_at >= ?`, ip, since).Scan(&n)
	return n, err
}

func (s *Service) createSession(userID int64, ip, userAgent string) (string, error) {
	token, err := RandomToken(32)
	if err != nil {
		return "", err
	}
	now := time.Now()
	_, err = s.st().DB.Exec(`INSERT INTO sessions(token_hash, user_id, created_at, expires_at, last_seen_at, user_agent, ip)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		hashToken(token), userID, now.Unix(), now.Add(s.sessionTTL).Unix(), now.Unix(), userAgent, ip)
	if err != nil {
		return "", err
	}
	return token, nil
}

// AuthenticateSession resolves a session token to its user.
func (s *Service) AuthenticateSession(token string) (*User, error) {
	var u User
	var isAdmin, disabled int
	var expires int64
	err := s.st().DB.QueryRow(`SELECT u.id, u.name, u.is_admin, u.disabled, u.max_concurrent, u.created_at, s.expires_at
		FROM sessions s JOIN users u ON u.id = s.user_id WHERE s.token_hash = ?`,
		hashToken(token)).Scan(&u.ID, &u.Name, &isAdmin, &disabled, &u.MaxConcurrent, &u.CreatedAt, &expires)
	if err != nil {
		return nil, err
	}
	if time.Now().Unix() > expires || disabled == 1 {
		return nil, ErrBadCredentials
	}
	u.IsAdmin = isAdmin == 1
	u.Disabled = disabled == 1
	s.st().DB.Exec(`UPDATE sessions SET last_seen_at = ? WHERE token_hash = ?`, time.Now().Unix(), hashToken(token))
	return &u, nil
}

// ListUsers returns all users (without password hashes).
func (s *Service) ListUsers() ([]User, error) {
	rows, err := s.st().DB.Query(`SELECT id, name, is_admin, disabled, max_concurrent, created_at FROM users ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		var u User
		var isAdmin, disabled int
		if err := rows.Scan(&u.ID, &u.Name, &isAdmin, &disabled, &u.MaxConcurrent, &u.CreatedAt); err != nil {
			return nil, err
		}
		u.IsAdmin = isAdmin == 1
		u.Disabled = disabled == 1
		out = append(out, u)
	}
	return out, rows.Err()
}

// GetUser returns one user by id.
func (s *Service) GetUser(id int64) (*User, error) {
	var u User
	var isAdmin, disabled int
	err := s.st().DB.QueryRow(`SELECT id, name, is_admin, disabled, max_concurrent, created_at FROM users WHERE id = ?`, id).
		Scan(&u.ID, &u.Name, &isAdmin, &disabled, &u.MaxConcurrent, &u.CreatedAt)
	if err != nil {
		return nil, err
	}
	u.IsAdmin = isAdmin == 1
	u.Disabled = disabled == 1
	return &u, nil
}

// Logout deletes a session.
func (s *Service) Logout(token string) error {
	_, err := s.st().DB.Exec(`DELETE FROM sessions WHERE token_hash = ?`, hashToken(token))
	return err
}

// APIKey is the public view of an API key (secret shown only at creation).
type APIKey struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Prefix     string `json:"prefix"`
	CreatedAt  int64  `json:"created_at"`
	LastUsedAt int64  `json:"last_used_at"`
}

// CreateAPIKey creates an admin-level API key and returns the secret once.
func (s *Service) CreateAPIKey(name string, createdBy int64) (string, *APIKey, error) {
	secret, err := RandomToken(32)
	if err != nil {
		return "", nil, err
	}
	full := "nova_" + secret
	prefix := full[:12]
	now := time.Now().Unix()
	id, err := s.st().DB.Insert(`INSERT INTO api_keys(name, key_hash, key_prefix, created_by, created_at) VALUES (?, ?, ?, ?, ?)`,
		name, hashToken(full), prefix, createdBy, now)
	if err != nil {
		return "", nil, err
	}
	return full, &APIKey{ID: id, Name: name, Prefix: prefix, CreatedAt: now}, nil
}

// ListAPIKeys returns all API keys without secrets.
func (s *Service) ListAPIKeys() ([]APIKey, error) {
	rows, err := s.st().DB.Query(`SELECT id, name, key_prefix, created_at, last_used_at FROM api_keys ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []APIKey{}
	for rows.Next() {
		var k APIKey
		if err := rows.Scan(&k.ID, &k.Name, &k.Prefix, &k.CreatedAt, &k.LastUsedAt); err != nil {
			return nil, err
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

// AuthenticateAPIKey checks a presented API key.
func (s *Service) AuthenticateAPIKey(full string) bool {
	var id int64
	err := s.st().DB.QueryRow(`SELECT id FROM api_keys WHERE key_hash = ?`, hashToken(full)).Scan(&id)
	if err != nil {
		return false
	}
	s.st().DB.Exec(`UPDATE api_keys SET last_used_at = ? WHERE id = ?`, time.Now().Unix(), id)
	return true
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
