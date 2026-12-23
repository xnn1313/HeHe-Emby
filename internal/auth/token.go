package auth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// hexToken returns a 32-char lowercase hex token (16 bytes entropy),
// matching the Emby/Nova AccessToken and API-key shape.
func hexToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// tokenKey loads (creating on first use) the AES-256 key that encrypts
// session tokens at rest so a same-device re-login can reuse its token
// without storing it in plaintext. The key lives next to the setup code
// (the config dir, 0600); losing it only breaks token reuse, existing
// sessions keep working via their hashes.
func (s *Service) tokenKey() ([]byte, error) {
	dir := filepath.Dir(s.setupCodePath)
	if dir == "" || dir == "." {
		dir = "."
	}
	path := filepath.Join(dir, "token.key")
	if data, err := os.ReadFile(path); err == nil {
		key, err := hex.DecodeString(strings.TrimSpace(string(data)))
		if err == nil && len(key) == 32 {
			return key, nil
		}
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	// O_EXCL so two processes don't clobber each other's key.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if data, rerr := os.ReadFile(path); rerr == nil {
			if k, derr := hex.DecodeString(strings.TrimSpace(string(data))); derr == nil && len(k) == 32 {
				return k, nil
			}
		}
		return nil, err
	}
	defer f.Close()
	if _, err := f.WriteString(hex.EncodeToString(key) + "\n"); err != nil {
		return nil, err
	}
	return key, nil
}

func (s *Service) encryptToken(token string) string {
	key, err := s.tokenKey()
	if err != nil {
		return ""
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return ""
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return ""
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return ""
	}
	sealed := gcm.Seal(nonce, nonce, []byte(token), nil)
	return base64.RawStdEncoding.EncodeToString(sealed)
}

func (s *Service) decryptToken(enc string) (string, error) {
	if enc == "" {
		return "", fmt.Errorf("no encrypted token")
	}
	key, err := s.tokenKey()
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	raw, err := base64.RawStdEncoding.DecodeString(enc)
	if err != nil {
		return "", err
	}
	if len(raw) < gcm.NonceSize() {
		return "", fmt.Errorf("token ciphertext too short")
	}
	plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], nil)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}
