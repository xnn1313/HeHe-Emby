package auth

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// --- user administration (M4) ---

func (s *Service) adminCount() int {
	var n int
	s.st().DB.QueryRow(`SELECT COUNT(*) FROM users WHERE is_admin = 1 AND disabled = 0`).Scan(&n)
	return n
}

// CreateUser adds a user (admin operation).
func (s *Service) CreateUser(name, password string, isAdmin bool) (*User, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(password) < 6 {
		return nil, fmt.Errorf("name required, password at least 6 chars")
	}
	hash, err := HashPassword(password)
	if err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	id, err := s.st().DB.Insert(`INSERT INTO users(name, password_hash, is_admin, created_at) VALUES (?, ?, ?, ?)`,
		name, hash, boolToInt(isAdmin), now)
	if err != nil {
		return nil, fmt.Errorf("create user: %w", err)
	}
	return s.GetUser(id)
}

// UserUpdate carries optional fields for UpdateUser.
type UserUpdate struct {
	Name          *string
	IsAdmin       *bool
	Disabled      *bool
	MaxConcurrent *int
	Password      *string
	// Library permissions (batch 3). EnabledFolderIDs nil = keep;
	// non-nil (incl. empty) replaces the list.
	EnableAllFolders         *bool
	EnabledFolderIDs         []int64
	EnableMediaPlayback      *bool
	EnableContentDownloading *bool
	EnableContentDeletion    *bool
	UploadLimitMbps          *int
	HidePlayedInLatest       *bool
	// Batch 4. Slice/map fields: nil = keep, non-nil replaces.
	IsHidden                   *bool
	UploadBurstMB              *int
	EnableAllDevices           *bool
	EnabledDevices             []string
	DeleteFolderIDs            []int64
	RemoteBitrateLimitBps      *int64
	EnableRemoteAccess         *bool
	EnableUserPreferenceAccess *bool
	EnableSubtitleDownloading  *bool
	EnableSubtitleManagement   *bool
	PolicyExtra                map[string]any
	Configuration              map[string]any
}

// UpdateUser edits a user; the last enabled admin cannot be demoted/disabled.
func (s *Service) UpdateUser(id int64, up UserUpdate) (*User, error) {
	cur, err := s.GetUser(id)
	if err != nil {
		return nil, err
	}
	if cur.IsAdmin && !cur.Disabled && s.adminCount() <= 1 {
		if (up.IsAdmin != nil && !*up.IsAdmin) || (up.Disabled != nil && *up.Disabled) {
			return nil, fmt.Errorf("cannot demote or disable the last admin")
		}
	}
	if up.Name != nil && strings.TrimSpace(*up.Name) != "" {
		if _, err := s.st().DB.Exec(`UPDATE users SET name = ? WHERE id = ?`, strings.TrimSpace(*up.Name), id); err != nil {
			return nil, err
		}
	}
	if up.IsAdmin != nil {
		s.st().DB.Exec(`UPDATE users SET is_admin = ? WHERE id = ?`, boolToInt(*up.IsAdmin), id)
	}
	if up.Disabled != nil {
		s.st().DB.Exec(`UPDATE users SET disabled = ? WHERE id = ?`, boolToInt(*up.Disabled), id)
		if *up.Disabled {
			s.RevokeUserSessions(id)
		}
	}
	if up.MaxConcurrent != nil {
		s.st().DB.Exec(`UPDATE users SET max_concurrent = ? WHERE id = ?`, *up.MaxConcurrent, id)
	}
	if up.EnableAllFolders != nil {
		s.st().DB.Exec(`UPDATE users SET enable_all_folders = ? WHERE id = ?`, boolToInt(*up.EnableAllFolders), id)
	}
	if up.EnabledFolderIDs != nil {
		if _, err := s.st().DB.Exec(`DELETE FROM user_libraries WHERE user_id = ?`, id); err != nil {
			return nil, err
		}
		for _, libID := range up.EnabledFolderIDs {
			if libID <= 0 {
				continue
			}
			// Ignore ids of libraries that no longer exist.
			s.st().DB.Exec(`INSERT INTO user_libraries(user_id, library_id)
				SELECT ?, id FROM libraries WHERE id = ? ON CONFLICT DO NOTHING`, id, libID)
		}
	}
	if up.EnableMediaPlayback != nil {
		s.st().DB.Exec(`UPDATE users SET enable_media_playback = ? WHERE id = ?`, boolToInt(*up.EnableMediaPlayback), id)
	}
	if up.EnableContentDownloading != nil {
		s.st().DB.Exec(`UPDATE users SET enable_content_downloading = ? WHERE id = ?`, boolToInt(*up.EnableContentDownloading), id)
	}
	if up.EnableContentDeletion != nil {
		s.st().DB.Exec(`UPDATE users SET enable_content_deletion = ? WHERE id = ?`, boolToInt(*up.EnableContentDeletion), id)
	}
	if up.UploadLimitMbps != nil {
		v := *up.UploadLimitMbps
		if v < -1 {
			v = -1 // three-state: -1 follow global, 0 unlimited, >0 cap
		}
		s.st().DB.Exec(`UPDATE users SET upload_limit_mbps = ? WHERE id = ?`, v, id)
	}
	if up.IsHidden != nil {
		s.st().DB.Exec(`UPDATE users SET is_hidden = ? WHERE id = ?`, boolToInt(*up.IsHidden), id)
	}
	if up.UploadBurstMB != nil {
		v := *up.UploadBurstMB
		if v < 0 {
			v = 0
		}
		s.st().DB.Exec(`UPDATE users SET upload_burst_mb = ? WHERE id = ?`, v, id)
	}
	if up.EnableAllDevices != nil || up.EnabledDevices != nil {
		all, devices := cur.EnableAllDevices, cur.EnabledDevices
		if up.EnableAllDevices != nil {
			all = *up.EnableAllDevices
		}
		if up.EnabledDevices != nil {
			devices = up.EnabledDevices
		}
		s.st().DB.Exec(`UPDATE users SET device_whitelist_json = ? WHERE id = ?`,
			marshalDeviceWhitelist(all, devices), id)
	}
	if up.DeleteFolderIDs != nil {
		ids := []int64{}
		for _, libID := range up.DeleteFolderIDs {
			if libID > 0 {
				ids = append(ids, libID)
			}
		}
		b, _ := json.Marshal(ids)
		s.st().DB.Exec(`UPDATE users SET delete_library_ids = ? WHERE id = ?`, string(b), id)
	}
	if up.RemoteBitrateLimitBps != nil {
		v := *up.RemoteBitrateLimitBps
		if v < 0 {
			v = 0
		}
		s.st().DB.Exec(`UPDATE users SET remote_bitrate_limit_bps = ? WHERE id = ?`, v, id)
	}
	if up.EnableRemoteAccess != nil {
		s.st().DB.Exec(`UPDATE users SET enable_remote_access = ? WHERE id = ?`, boolToInt(*up.EnableRemoteAccess), id)
	}
	if up.EnableUserPreferenceAccess != nil {
		s.st().DB.Exec(`UPDATE users SET enable_user_preference_access = ? WHERE id = ?`, boolToInt(*up.EnableUserPreferenceAccess), id)
	}
	if up.EnableSubtitleDownloading != nil {
		s.st().DB.Exec(`UPDATE users SET enable_subtitle_downloading = ? WHERE id = ?`, boolToInt(*up.EnableSubtitleDownloading), id)
	}
	if up.EnableSubtitleManagement != nil {
		s.st().DB.Exec(`UPDATE users SET enable_subtitle_management = ? WHERE id = ?`, boolToInt(*up.EnableSubtitleManagement), id)
	}
	if up.PolicyExtra != nil {
		b, _ := json.Marshal(up.PolicyExtra)
		s.st().DB.Exec(`UPDATE users SET policy_extra_json = ? WHERE id = ?`, string(b), id)
	}
	if up.Configuration != nil {
		b, _ := json.Marshal(up.Configuration)
		s.st().DB.Exec(`UPDATE users SET configuration_json = ? WHERE id = ?`, string(b), id)
	}
	if up.HidePlayedInLatest != nil {
		s.st().DB.Exec(`UPDATE users SET hide_played_in_latest = ? WHERE id = ?`, boolToInt(*up.HidePlayedInLatest), id)
	}
	if up.Password != nil && *up.Password != "" {
		if len(*up.Password) < 6 {
			return nil, fmt.Errorf("password at least 6 chars")
		}
		hash, err := HashPassword(*up.Password)
		if err != nil {
			return nil, err
		}
		s.st().DB.Exec(`UPDATE users SET password_hash = ? WHERE id = ?`, hash, id)
	}
	return s.GetUser(id)
}

// DeleteUser removes a user (not the last admin).
func (s *Service) DeleteUser(id int64) error {
	cur, err := s.GetUser(id)
	if err != nil {
		return err
	}
	if cur.IsAdmin && !cur.Disabled && s.adminCount() <= 1 {
		return fmt.Errorf("cannot delete the last admin")
	}
	_, err = s.st().DB.Exec(`DELETE FROM users WHERE id = ?`, id)
	return err
}

// BatchUpdateUsers applies admin/disabled flags to many users at once.
func (s *Service) BatchUpdateUsers(ids []int64, isAdmin, disabled *bool) (int, error) {
	n := 0
	for _, id := range ids {
		if _, err := s.UpdateUser(id, UserUpdate{IsAdmin: isAdmin, Disabled: disabled}); err == nil {
			n++
		}
	}
	return n, nil
}

// BatchUpdatePermissions applies library permissions to many users.
// Admins are skipped by default (Nova behavior: batch edit does not
// touch admins) unless includeAdmins is set.
func (s *Service) BatchUpdatePermissions(ids []int64, up UserUpdate, includeAdmins bool) (int, error) {
	n := 0
	for _, id := range ids {
		cur, err := s.GetUser(id)
		if err != nil {
			continue
		}
		if cur.IsAdmin && !includeAdmins {
			continue
		}
		permOnly := UserUpdate{
			EnableAllFolders: up.EnableAllFolders, EnabledFolderIDs: up.EnabledFolderIDs,
			EnableMediaPlayback:        up.EnableMediaPlayback,
			EnableContentDownloading:   up.EnableContentDownloading,
			EnableContentDeletion:      up.EnableContentDeletion,
			UploadLimitMbps:            up.UploadLimitMbps,
			HidePlayedInLatest:         up.HidePlayedInLatest,
			MaxConcurrent:              up.MaxConcurrent,
			IsHidden:                   up.IsHidden,
			UploadBurstMB:              up.UploadBurstMB,
			EnableAllDevices:           up.EnableAllDevices,
			EnabledDevices:             up.EnabledDevices,
			DeleteFolderIDs:            up.DeleteFolderIDs,
			RemoteBitrateLimitBps:      up.RemoteBitrateLimitBps,
			EnableRemoteAccess:         up.EnableRemoteAccess,
			EnableUserPreferenceAccess: up.EnableUserPreferenceAccess,
			EnableSubtitleDownloading:  up.EnableSubtitleDownloading,
			EnableSubtitleManagement:   up.EnableSubtitleManagement,
		}
		if _, err := s.UpdateUser(id, permOnly); err == nil {
			n++
		}
	}
	return n, nil
}

// BatchDeleteUsers deletes many users at once.
func (s *Service) BatchDeleteUsers(ids []int64) (int, error) {
	n := 0
	for _, id := range ids {
		if err := s.DeleteUser(id); err == nil {
			n++
		}
	}
	return n, nil
}

// ImportEntry is one user to import.
type ImportEntry struct {
	Name     string `json:"name"`
	Password string `json:"password"`
	IsAdmin  bool   `json:"is_admin"`
}

// ImportUsers creates users from a list, skipping existing names.
// With preview=true nothing is written.
func (s *Service) ImportUsers(entries []ImportEntry, preview bool) (created, skipped []string, err error) {
	for _, e := range entries {
		name := strings.TrimSpace(e.Name)
		if name == "" {
			continue
		}
		var exists int
		s.st().DB.QueryRow(`SELECT COUNT(*) FROM users WHERE name = ?`, name).Scan(&exists)
		if exists > 0 {
			skipped = append(skipped, name)
			continue
		}
		if !preview {
			if _, err := s.CreateUser(name, e.Password, e.IsAdmin); err != nil {
				skipped = append(skipped, name+" ("+err.Error()+")")
				continue
			}
		}
		created = append(created, name)
	}
	return created, skipped, nil
}

// --- sessions / devices ---

// SessionInfo is one login session (device).
type SessionInfo struct {
	TokenHash  string `json:"token_hash"`
	UserID     int64  `json:"user_id"`
	UserName   string `json:"user_name"`
	CreatedAt  int64  `json:"created_at"`
	ExpiresAt  int64  `json:"expires_at"`
	LastSeenAt int64  `json:"last_seen_at"`
	UserAgent  string `json:"user_agent"`
	IP         string `json:"ip"`
}

// ListSessions returns all live sessions.
func (s *Service) ListSessions() ([]SessionInfo, error) {
	rows, err := s.st().DB.Query(`SELECT s.token_hash, s.user_id, u.name, s.created_at, s.expires_at, s.last_seen_at, s.user_agent, s.ip
		FROM sessions s JOIN users u ON u.id = s.user_id WHERE s.expires_at > ? ORDER BY s.last_seen_at DESC`, time.Now().Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SessionInfo{}
	for rows.Next() {
		var si SessionInfo
		if err := rows.Scan(&si.TokenHash, &si.UserID, &si.UserName, &si.CreatedAt, &si.ExpiresAt, &si.LastSeenAt, &si.UserAgent, &si.IP); err != nil {
			return nil, err
		}
		out = append(out, si)
	}
	return out, rows.Err()
}

// RevokeSession kicks one session (device) offline.
func (s *Service) RevokeSession(tokenHash string) error {
	_, err := s.st().DB.Exec(`DELETE FROM sessions WHERE token_hash = ?`, tokenHash)
	return err
}

// RevokeUserSessions kicks all of a user's sessions offline.
func (s *Service) RevokeUserSessions(userID int64) error {
	_, err := s.st().DB.Exec(`DELETE FROM sessions WHERE user_id = ?`, userID)
	return err
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
