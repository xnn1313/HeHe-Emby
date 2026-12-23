package auth

import (
	"path/filepath"
	"testing"
	"time"

	"hehe-emby/internal/store"
)

// TestBatch4aLastSeenThrottle: session last_seen_at and API key
// last_used_at are written at most once per LastSeenWriteInterval,
// not on every authenticated request.
func TestBatch4aLastSeenThrottle(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := NewService(store.NewHolder(st), filepath.Join(dir, "setup_code.txt"), time.Hour)
	now := time.Unix(1_700_000_000, 0)
	svc.now = func() time.Time { return now }
	code, _ := svc.EnsureSetupCode()
	token, admin, err := svc.CompleteSetup(code, "admin", "secret1", "127.0.0.1", "test")
	if err != nil {
		t.Fatal(err)
	}
	// createSession uses wall-clock expiry; push it out so the fake
	// clock (2023) stays inside the session lifetime.
	st.DB.Exec(`UPDATE sessions SET expires_at = ?`, now.Add(24*time.Hour).Unix())

	lastSeen := func() int64 {
		var v int64
		if err := st.DB.QueryRow(`SELECT last_seen_at FROM sessions WHERE token_hash = ?`, hashToken(token)).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	// Login already wrote last_seen; immediate requests must not
	// rewrite it. Plant a sentinel and authenticate repeatedly.
	st.DB.Exec(`UPDATE sessions SET last_seen_at = 111 WHERE token_hash = ?`, hashToken(token))
	for i := 0; i < 5; i++ {
		if _, err := svc.AuthenticateSession(token); err != nil {
			t.Fatal(err)
		}
	}
	if got := lastSeen(); got != 111 {
		t.Fatalf("last_seen_at = %d after throttled requests, want sentinel 111 (write per request?)", got)
	}
	// After the interval, the next request writes again.
	now = now.Add(LastSeenWriteInterval + time.Second)
	if _, err := svc.AuthenticateSession(token); err != nil {
		t.Fatal(err)
	}
	if got := lastSeen(); got != now.Unix() {
		t.Fatalf("last_seen_at = %d, want %d after interval", got, now.Unix())
	}
	// And throttles again immediately after.
	st.DB.Exec(`UPDATE sessions SET last_seen_at = 222 WHERE token_hash = ?`, hashToken(token))
	if _, err := svc.AuthenticateSession(token); err != nil {
		t.Fatal(err)
	}
	if got := lastSeen(); got != 222 {
		t.Fatalf("last_seen_at = %d, want sentinel 222 (second window not throttled)", got)
	}

	// API keys throttle the same way.
	secret, key, err := svc.CreateAPIKey("k", admin.ID, APIKeyScopeReadonly)
	if err != nil {
		t.Fatal(err)
	}
	if id, scope, ok := svc.AuthenticateAPIKeyWithID(secret); !ok || id != key.ID || scope != APIKeyScopeReadonly {
		t.Fatalf("AuthenticateAPIKeyWithID = %d %q %v", id, scope, ok)
	}
	st.DB.Exec(`UPDATE api_keys SET last_used_at = 333 WHERE id = ?`, key.ID)
	if _, ok := svc.AuthenticateAPIKey(secret); !ok {
		t.Fatal("api key auth failed")
	}
	var used int64
	st.DB.QueryRow(`SELECT last_used_at FROM api_keys WHERE id = ?`, key.ID).Scan(&used)
	if used != 333 {
		t.Fatalf("last_used_at = %d, want sentinel 333 (write per request?)", used)
	}
	now = now.Add(LastSeenWriteInterval + time.Second)
	if _, ok := svc.AuthenticateAPIKey(secret); !ok {
		t.Fatal("api key auth failed after interval")
	}
	st.DB.QueryRow(`SELECT last_used_at FROM api_keys WHERE id = ?`, key.ID).Scan(&used)
	if used != now.Unix() {
		t.Fatalf("last_used_at = %d, want %d after interval", used, now.Unix())
	}
}
