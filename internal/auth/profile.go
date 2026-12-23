package auth

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// ChangeOwnPassword changes the caller's password after verifying the current one.
func (s *Service) ChangeOwnPassword(userID int64, current, next string) error {
	if len(next) < 6 {
		return fmt.Errorf("password must be at least 6 characters")
	}
	var hash string
	err := s.st().DB.QueryRow(`SELECT password_hash FROM users WHERE id = ?`, userID).Scan(&hash)
	if err != nil {
		return err
	}
	if !VerifyPassword(current, hash) {
		return ErrBadCredentials
	}
	nh, err := HashPassword(next)
	if err != nil {
		return err
	}
	_, err = s.st().DB.Exec(`UPDATE users SET password_hash = ? WHERE id = ?`, nh, userID)
	return err
}

// GetPrefs returns the user's display/browse preferences as a JSON object.
func (s *Service) GetPrefs(userID int64) (map[string]any, error) {
	var raw string
	err := s.st().DB.QueryRow(`SELECT prefs FROM user_prefs WHERE user_id = ?`, userID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return map[string]any{}, nil
	}
	return out, nil
}

// SetPrefs merges keys into the user's preferences.
func (s *Service) SetPrefs(userID int64, patch map[string]any) (map[string]any, error) {
	cur, err := s.GetPrefs(userID)
	if err != nil {
		return nil, err
	}
	for k, v := range patch {
		if v == nil {
			delete(cur, k)
		} else {
			cur[k] = v
		}
	}
	b, err := json.Marshal(cur)
	if err != nil {
		return nil, err
	}
	_, err = s.st().DB.Exec(`INSERT INTO user_prefs(user_id, prefs) VALUES (?, ?)
		ON CONFLICT(user_id) DO UPDATE SET prefs = excluded.prefs`, userID, string(b))
	if err != nil {
		return nil, err
	}
	return cur, nil
}

// GetDisplayPrefs returns a user's Emby DisplayPreferences document for
// one preference id/client pair (empty map when never stored).
func (s *Service) GetDisplayPrefs(userID int64, prefID, client string) (map[string]any, error) {
	var raw string
	err := s.st().DB.QueryRow(`SELECT data FROM display_prefs WHERE user_id = ? AND pref_id = ? AND client = ?`,
		userID, prefID, client).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return map[string]any{}, nil
	}
	return out, nil
}

// SetDisplayPrefs stores (replacing) a DisplayPreferences document.
func (s *Service) SetDisplayPrefs(userID int64, prefID, client string, data map[string]any) error {
	b, err := json.Marshal(data)
	if err != nil {
		return err
	}
	_, err = s.st().DB.Exec(`INSERT INTO display_prefs(user_id, pref_id, client, data) VALUES (?, ?, ?, ?)
		ON CONFLICT(user_id, pref_id, client) DO UPDATE SET data = excluded.data`,
		userID, prefID, client, string(b))
	return err
}
