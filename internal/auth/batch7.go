package auth

// Batch 7: session timeout / per-user session cap settings, stored in
// the settings table and applied at login/session creation.

import (
	"strconv"
	"time"
)

const (
	SettingSessionTTLDays   = "session_ttl_days"
	SettingSessionMaxPerUsr = "session_max_per_user"
)

// SessionTTLDays returns the configured TTL (setting wins over the
// constructor default).
func (s *Service) SessionTTLDays() int {
	if v, _ := s.st().GetSetting(SettingSessionTTLDays); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	d := int(s.sessionTTL / (24 * time.Hour))
	if d <= 0 {
		d = 30
	}
	return d
}

// SetSessionTTLDays stores the TTL for new/refreshed sessions.
func (s *Service) SetSessionTTLDays(days int) error {
	if days < 1 {
		days = 1
	}
	if days > 3650 {
		days = 3650
	}
	return s.st().SetSetting(SettingSessionTTLDays, strconv.Itoa(days))
}

func (s *Service) effectiveTTL() time.Duration {
	return time.Duration(s.SessionTTLDays()) * 24 * time.Hour
}

// SessionMaxPerUser returns the cap (0 = unlimited).
func (s *Service) SessionMaxPerUser() int {
	if v, _ := s.st().GetSetting(SettingSessionMaxPerUsr); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}
	return 0
}

// SetSessionMaxPerUser stores the cap; excess oldest sessions are
// revoked at next login.
func (s *Service) SetSessionMaxPerUser(n int) error {
	if n < 0 {
		n = 0
	}
	return s.st().SetSetting(SettingSessionMaxPerUsr, strconv.Itoa(n))
}

// enforceSessionCap revokes oldest sessions beyond the cap.
func (s *Service) enforceSessionCap(userID int64) {
	max := s.SessionMaxPerUser()
	if max <= 0 {
		return
	}
	rows, err := s.st().DB.Query(
		`SELECT token_hash FROM sessions WHERE user_id = ? AND expires_at > ? ORDER BY last_seen_at DESC, created_at DESC`,
		userID, time.Now().Unix())
	if err != nil {
		return
	}
	defer rows.Close()
	var hashes []string
	for rows.Next() {
		var h string
		if rows.Scan(&h) == nil {
			hashes = append(hashes, h)
		}
	}
	for i, h := range hashes {
		if i >= max {
			s.st().DB.Exec(`DELETE FROM sessions WHERE token_hash = ?`, h)
		}
	}
}
