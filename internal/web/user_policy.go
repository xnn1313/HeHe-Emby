package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"hehe-emby/internal/activity"
	"hehe-emby/internal/auth"
)

// --- Batch 4: user Policy/Configuration endpoints, login gates,
// avatar. Projection/write-back live in internal/auth/policy.go. ---

// remoteClientIP resolves the real client IP for the remote-access
// gate. clientIP() honors X-Forwarded-For only when proxy trust is
// enabled; behind a same-host reverse proxy (OVH nginx -> 127.0.0.1)
// RemoteAddr is loopback for everyone, which would classify every
// remote login as LAN. So: when the immediate peer is loopback, the
// proxy on this host set X-Real-IP (nginx overwrites it with the
// real peer), and it is trusted; a directly exposed server never
// sees a loopback peer from the internet, so the header cannot be
// spoofed past this. X-Forwarded-For is only used under explicit
// proxy trust (its first hop is client-spoofable through
// $proxy_add_x_forwarded_for chains).
func (s *server) remoteClientIP(r *http.Request) string {
	peer := r.RemoteAddr
	if host, _, err := net.SplitHostPort(peer); err == nil {
		peer = host
	}
	if ip := net.ParseIP(peer); ip != nil && ip.IsLoopback() {
		if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
			return xri
		}
		if s.trustProxy {
			if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
				return strings.TrimSpace(strings.Split(xff, ",")[0])
			}
		}
		return peer
	}
	return s.clientIP(r)
}

// isLANIP reports whether ip is loopback/private/link-local.
func isLANIP(ipStr string) bool {
	ip := net.ParseIP(strings.TrimSpace(ipStr))
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast()
}

// loginGate enforces device whitelist + remote-access policy after
// credentials verified. On rejection it revokes the fresh session,
// emits an activity event and writes the response. Admins are
// exempt from the remote-access gate (lockout safety) but not from
// an explicit device whitelist they set on themselves... in
// practice admins keep EnableAllDevices; the whitelist check is
// uniform so the semantics stay predictable.
func (s *server) loginGate(w http.ResponseWriter, r *http.Request, token string, user *auth.User, deviceID string) bool {
	ip := s.remoteClientIP(r)
	if !user.DeviceAllowed(deviceID) {
		s.deps.Auth.Logout(token)
		s.emit(activity.TypeAuthFailed, activity.SeverityWarn, user.Name, ip,
			map[string]any{"ip": ip, "reason": "device_not_whitelisted", "device_id": deviceID, "client": embyAuthField(r, "Client")})
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "device not allowed for this user"})
		return false
	}
	if !user.IsAdmin && !user.EnableRemoteAccess && !isLANIP(ip) {
		s.deps.Auth.Logout(token)
		s.emit(activity.TypeAuthFailed, activity.SeverityWarn, user.Name, ip,
			map[string]any{"ip": ip, "reason": "remote_access_disabled", "client": embyAuthField(r, "Client")})
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "remote access is disabled for this user"})
		return false
	}
	return true
}

// --- Emby Policy / Configuration write endpoints ---

func (s *server) embyUpdatePolicy(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	var in map[string]any
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	u, err := s.deps.Auth.ApplyPolicy(id, in)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	s.emit(activity.TypeUserPolicyChanged, activity.SeverityInfo, actorName(r), u.Name, map[string]any{"user_id": u.ID})
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) embyUpdateConfiguration(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	caller := currentUser(r)
	if caller == nil || (caller.APIKeyScope == "" && !caller.IsAdmin && caller.ID != id) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "user not found"})
		return
	}
	// EnableUserPreferenceAccess=false: only admins may change the
	// user's configuration.
	if !caller.IsAdmin && caller.APIKeyScope == "" {
		if target, err := s.deps.Auth.GetUser(id); err == nil && !target.EnableUserPreferenceAccess {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "user preference access is disabled"})
			return
		}
	}
	var in map[string]any
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	if _, err := s.deps.Auth.ApplyConfiguration(id, in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// embyUpdateUser handles POST /emby/Users/{id} (full DTO write-back:
// Name + Policy + Configuration in one document).
func (s *server) embyUpdateUser(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	var in struct {
		Name          *string        `json:"Name"`
		Policy        map[string]any `json:"Policy"`
		Configuration map[string]any `json:"Configuration"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	if in.Name != nil && strings.TrimSpace(*in.Name) != "" {
		if _, err := s.deps.Auth.UpdateUser(id, auth.UserUpdate{Name: in.Name}); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	}
	if in.Policy != nil {
		if _, err := s.deps.Auth.ApplyPolicy(id, in.Policy); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	}
	if in.Configuration != nil {
		if _, err := s.deps.Auth.ApplyConfiguration(id, in.Configuration); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	}
	u, err := s.deps.Auth.GetUser(id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "user not found"})
		return
	}
	s.emit(activity.TypeUserPolicyChanged, activity.SeverityInfo, actorName(r), u.Name, map[string]any{"user_id": u.ID})
	writeJSON(w, http.StatusOK, embyUserDTO(u))
}

// --- avatar ---

func (s *server) avatarDir() string {
	if s.deps.ConfigDir != "" {
		return filepath.Join(s.deps.ConfigDir, "avatars")
	}
	return filepath.Join(os.TempDir(), "hehe-emby-avatars")
}

// cropSquareJPEG center-crops to a square, downscales to at most
// 512px (nearest neighbour; avatars are small) and JPEG-encodes.
func cropSquareJPEG(src image.Image) ([]byte, error) {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	side := w
	if h < side {
		side = h
	}
	x0 := b.Min.X + (w-side)/2
	y0 := b.Min.Y + (h-side)/2
	out := side
	if out > 512 {
		out = 512
	}
	dst := image.NewRGBA(image.Rect(0, 0, out, out))
	for y := 0; y < out; y++ {
		sy := y0 + y*side/out
		for x := 0; x < out; x++ {
			dst.Set(x, y, src.At(x0+x*side/out, sy))
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 88}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (s *server) canEditAvatar(r *http.Request, id int64) bool {
	caller := currentUser(r)
	return caller != nil && (caller.IsAdmin || caller.APIKeyScope != "" || caller.ID == id)
}

// uploadAvatar accepts a raw image body (Emby form) or multipart
// file field "file" (web UI).
func (s *server) uploadAvatar(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || !s.canEditAvatar(r, id) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "user not found"})
		return
	}
	if _, err := s.deps.Auth.GetUser(id); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "user not found"})
		return
	}
	var data []byte
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		if err := r.ParseMultipartForm(8 << 20); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad multipart"})
			return
		}
		f, _, err := r.FormFile("file")
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "file field required"})
			return
		}
		defer f.Close()
		data, err = io.ReadAll(io.LimitReader(f, 8<<20))
		if err != nil {
			writeErr(w, err)
			return
		}
	} else {
		data, err = io.ReadAll(io.LimitReader(r.Body, 8<<20))
		if err != nil {
			writeErr(w, err)
			return
		}
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported image (jpeg/png/gif)"})
		return
	}
	jpg, err := cropSquareJPEG(img)
	if err != nil {
		writeErr(w, err)
		return
	}
	dir := s.avatarDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		writeErr(w, err)
		return
	}
	name := strconv.FormatInt(id, 10) + ".jpg"
	if err := os.WriteFile(filepath.Join(dir, name), jpg, 0o644); err != nil {
		writeErr(w, err)
		return
	}
	sum := sha256.Sum256(jpg)
	tag := hex.EncodeToString(sum[:8])
	if err := s.deps.Auth.SetAvatar(id, name, tag); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"avatar_tag": tag, "has_avatar": true})
}

func (s *server) deleteAvatar(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || !s.canEditAvatar(r, id) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "user not found"})
		return
	}
	os.Remove(filepath.Join(s.avatarDir(), strconv.FormatInt(id, 10)+".jpg"))
	if err := s.deps.Auth.SetAvatar(id, "", ""); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// userAvatar serves the avatar (Emby: GET /Users/{id}/Images/Primary).
// Anonymous allowed so the login page can show it; hidden users'
// avatars are not served anonymously.
func (s *server) userAvatar(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	u, err := s.deps.Auth.GetUser(id)
	if err != nil || u.AvatarPath == "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no avatar"})
		return
	}
	if u.IsHidden && currentUser(r) == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no avatar"})
		return
	}
	data, err := os.ReadFile(filepath.Join(s.avatarDir(), filepath.Base(u.AvatarPath)))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no avatar"})
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	if u.AvatarTag != "" {
		w.Header().Set("ETag", `"`+u.AvatarTag+`"`)
		if r.Header.Get("If-None-Match") == `"`+u.AvatarTag+`"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	w.Write(data)
}

// --- global upload limit (per-user -1 follows this) ---

func (s *server) getGlobalUpload(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"global_upload_limit_mbps": s.deps.Auth.GlobalUploadLimitMbps()})
}

func (s *server) setGlobalUpload(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Mbps *int `json:"global_upload_limit_mbps"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Mbps == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "global_upload_limit_mbps required"})
		return
	}
	if err := s.deps.Auth.SetGlobalUploadLimitMbps(*req.Mbps); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"global_upload_limit_mbps": s.deps.Auth.GlobalUploadLimitMbps()})
}
