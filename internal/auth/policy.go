package auth

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// --- Batch 4: Emby Policy / Configuration projection + write-back ---
//
// users is the single source of truth. PolicyMap projects a User to
// the Emby Policy document; ApplyPolicy writes a Policy document
// back. Field classes (xiaoba mapping, 2026-12-23):
//   - direct: backed by a users column / user_libraries.
//   - constant: no such feature here (channels, LiveTV, camera
//     upload, sharing, remote control, transcoding/remuxing - there
//     is no transcode pipeline and STRM relay is a byte proxy, not
//     a remux); projected as the safe default, write-back ignored.
//   - passthrough: parental-control shaped fields stored verbatim
//     in policy_extra_json so third-party clients round-trip them;
//     they do not gate anything and the UI must not fake a switch.
//   - unknown: any other key is preserved in policy_extra_json.
//   - read-only: InvalidLoginAttemptCount is a computed counter;
//     write-back is ignored.

func parseJSONObject(raw string) map[string]any {
	out := map[string]any{}
	if strings.TrimSpace(raw) == "" {
		return out
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil || out == nil {
		return map[string]any{}
	}
	return out
}

func parseIDList(raw string) []int64 {
	out := []int64{}
	var ids []int64
	if json.Unmarshal([]byte(raw), &ids) == nil {
		for _, id := range ids {
			if id > 0 {
				out = append(out, id)
			}
		}
	}
	return out
}

// deviceWhitelist is the stored shape of device_whitelist_json.
// "" (pre-batch-4 rows) means all devices allowed.
type deviceWhitelist struct {
	All     bool     `json:"all"`
	Devices []string `json:"devices"`
}

func parseDeviceWhitelist(raw string) (bool, []string) {
	if strings.TrimSpace(raw) == "" {
		return true, []string{}
	}
	var dw deviceWhitelist
	if err := json.Unmarshal([]byte(raw), &dw); err != nil {
		return true, []string{}
	}
	if dw.Devices == nil {
		dw.Devices = []string{}
	}
	return dw.All, dw.Devices
}

func marshalDeviceWhitelist(all bool, devices []string) string {
	if devices == nil {
		devices = []string{}
	}
	b, _ := json.Marshal(deviceWhitelist{All: all, Devices: devices})
	return string(b)
}

// configurationDefaults is the Emby Configuration 15-field default
// document. HidePlayedInLatest is overridden from its column.
func configurationDefaults() map[string]any {
	return map[string]any{
		"AudioLanguagePreference":    "",
		"SubtitleLanguagePreference": "",
		"SubtitleMode":               "Smart",
		"PlayDefaultAudioTrack":      true,
		"RememberAudioSelections":    true,
		"RememberSubtitleSelections": true,
		"EnableNextEpisodeAutoPlay":  true,
		"HidePlayedInLatest":         true,
		"DisplayCollectionsView":     false,
		"DisplayMissingEpisodes":     false,
		"GroupedFolders":             []any{},
		"OrderedViews":               []any{},
		"LatestItemsExcludes":        []any{},
		"MyMediaExcludes":            []any{},
		"EnableLocalPassword":        false,
	}
}

var configurationKeys = []string{
	"AudioLanguagePreference", "SubtitleLanguagePreference", "SubtitleMode",
	"PlayDefaultAudioTrack", "RememberAudioSelections", "RememberSubtitleSelections",
	"EnableNextEpisodeAutoPlay", "HidePlayedInLatest", "DisplayCollectionsView",
	"DisplayMissingEpisodes", "GroupedFolders", "OrderedViews",
	"LatestItemsExcludes", "MyMediaExcludes", "EnableLocalPassword",
}

var subtitleModes = map[string]bool{
	"Smart": true, "Default": true, "Always": true, "OnlyForced": true, "None": true,
}

// mergeConfiguration overlays stored values on defaults; nulls and
// wrong-typed arrays fall back to defaults so the projection never
// contains null. Unknown stored keys are preserved.
func mergeConfiguration(stored map[string]any, hidePlayed bool) map[string]any {
	out := configurationDefaults()
	for k, v := range stored {
		if v == nil {
			continue
		}
		out[k] = v
	}
	for _, k := range []string{"GroupedFolders", "OrderedViews", "LatestItemsExcludes", "MyMediaExcludes"} {
		if _, ok := out[k].([]any); !ok {
			out[k] = []any{}
		}
	}
	if mode, ok := out["SubtitleMode"].(string); !ok || !subtitleModes[mode] {
		out["SubtitleMode"] = "Smart"
	}
	out["HidePlayedInLatest"] = hidePlayed
	return out
}

// ConfigurationMap projects the user's Configuration document.
func ConfigurationMap(u *User) map[string]any {
	if u.Configuration != nil {
		return mergeConfiguration(u.Configuration, u.HidePlayedInLatest)
	}
	return mergeConfiguration(nil, u.HidePlayedInLatest)
}

func folderIDsToStrings(ids []int64) []string {
	out := []string{}
	for _, id := range ids {
		out = append(out, "lib-"+strconv.FormatInt(id, 10))
	}
	return out
}

// PolicyMap projects the full Emby Policy document (46 fields, no
// nulls, arrays always present).
func PolicyMap(u *User) map[string]any {
	extra := u.PolicyExtra
	if extra == nil {
		extra = map[string]any{}
	}
	passthrough := func(key string, def any) any {
		if v, ok := extra[key]; ok && v != nil {
			return v
		}
		return def
	}
	remoteBitrate := u.RemoteBitrateLimitBps
	devices := u.EnabledDevices
	if devices == nil {
		devices = []string{}
	}
	out := map[string]any{
		// direct
		"IsAdministrator":                  u.IsAdmin,
		"IsHidden":                         u.IsHidden,
		"IsDisabled":                       u.Disabled,
		"EnableRemoteAccess":               u.EnableRemoteAccess,
		"EnableAllFolders":                 u.IsAdmin || u.APIKeyScope != "" || u.EnableAllFolders,
		"EnabledFolders":                   folderIDsToStrings(u.EnabledFolderIDs),
		"EnableAllDevices":                 u.EnableAllDevices,
		"EnabledDevices":                   devices,
		"EnableMediaPlayback":              u.CanPlayback(),
		"EnableContentDownloading":         u.CanDownload(),
		"EnableContentDeletion":            u.CanDelete(),
		"EnableContentDeletionFromFolders": folderIDsToStrings(u.DeleteFolderIDs),
		"EnableSubtitleDownloading":        u.CanDownloadSubtitles(),
		"EnableSubtitleManagement":         u.CanManageSubtitles(),
		"EnableUserPreferenceAccess":       u.EnableUserPreferenceAccess,
		"SimultaneousStreamLimit":          u.MaxConcurrent,
		"MaxActiveSessions":                u.MaxConcurrent,
		"RemoteClientBitrateLimit":         remoteBitrate,
		// constant (feature does not exist here)
		"IsHiddenRemotely":               false,
		"IsHiddenFromUnusedDevices":      false,
		"EnableAllChannels":              false,
		"EnabledChannels":                []string{},
		"EnableAudioPlaybackTranscoding": false,
		"EnableVideoPlaybackTranscoding": false,
		"EnablePlaybackRemuxing":         false,
		"EnableSyncTranscoding":          false,
		"EnableMediaConversion":          false,
		"EnableLiveTvAccess":             false,
		"EnableLiveTvManagement":         false,
		"EnableCameraUpload":             false,
		// Sharing is dual-emitted under both spellings clients use
		// (EnableSharing / AllowSharingPersonalItems), always false.
		"EnableSharing":                   false,
		"AllowSharingPersonalItems":       false,
		"EnablePublicSharing":             false,
		"EnableRemoteControlOfOtherUsers": false,
		"EnableSharedDeviceControl":       false,
		"AuthenticationProviderId":        "",
		"EnableAllTags":                   true,
		// passthrough (stored, not enforced)
		"ExcludedSubFolders":         passthrough("ExcludedSubFolders", []any{}),
		"AccessSchedules":            passthrough("AccessSchedules", []any{}),
		"BlockUnratedItems":          passthrough("BlockUnratedItems", []any{}),
		"AllowedTags":                passthrough("AllowedTags", []any{}),
		"BlockedTags":                passthrough("BlockedTags", []any{}),
		"IsTagBlockingModeInclusive": passthrough("IsTagBlockingModeInclusive", false),
		"LoginAttemptsBeforeLockout": passthrough("LoginAttemptsBeforeLockout", 0),
		"MaxParentalRating":          passthrough("MaxParentalRating", 0),
		// read-only counter
		"InvalidLoginAttemptCount": u.InvalidLoginAttemptCount,
	}
	// Unknown keys preserved from earlier write-backs ride along.
	for k, v := range extra {
		if _, known := out[k]; !known && v != nil {
			out[k] = v
		}
	}
	return out
}

// policyConstantKeys are projected as constants; write-back of any
// of them is accepted and ignored (never stored in policy_extra).
// EnableSharing and AllowSharingPersonalItems are the same switch
// under two spellings: either may arrive alone, and on conflict
// AllowSharingPersonalItems would win - moot while both are the
// constant false.
var policyConstantKeys = map[string]bool{
	"IsHiddenRemotely": true, "IsHiddenFromUnusedDevices": true,
	"EnableAllChannels": true, "EnabledChannels": true,
	"EnableAudioPlaybackTranscoding": true, "EnableVideoPlaybackTranscoding": true,
	"EnablePlaybackRemuxing": true, "EnableSyncTranscoding": true,
	"EnableMediaConversion": true, "EnableLiveTvAccess": true,
	"EnableLiveTvManagement": true, "EnableCameraUpload": true,
	"EnableSharing": true, "AllowSharingPersonalItems": true,
	"EnablePublicSharing":             true,
	"EnableRemoteControlOfOtherUsers": true, "EnableSharedDeviceControl": true,
	"AuthenticationProviderId": true, "EnableAllTags": true,
}

var policyPassthroughKeys = map[string]bool{
	"ExcludedSubFolders": true, "AccessSchedules": true, "BlockUnratedItems": true,
	"AllowedTags": true, "BlockedTags": true, "IsTagBlockingModeInclusive": true,
	"LoginAttemptsBeforeLockout": true, "MaxParentalRating": true,
}

func asBool(v any) (bool, bool) {
	b, ok := v.(bool)
	return b, ok
}

func asInt(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int64:
		return n, true
	case int:
		return int64(n), true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	}
	return 0, false
}

// parseFolderRefs accepts ["lib-3", "3", 3] folder references.
func parseFolderRefs(v any) ([]int64, bool) {
	arr, ok := v.([]any)
	if !ok {
		return nil, false
	}
	out := []int64{}
	for _, e := range arr {
		switch t := e.(type) {
		case string:
			id, err := strconv.ParseInt(strings.TrimPrefix(t, "lib-"), 10, 64)
			if err == nil && id > 0 {
				out = append(out, id)
			}
		default:
			if id, ok := asInt(e); ok && id > 0 {
				out = append(out, id)
			}
		}
	}
	return out, true
}

func parseStringList(v any) ([]string, bool) {
	arr, ok := v.([]any)
	if !ok {
		return nil, false
	}
	out := []string{}
	for _, e := range arr {
		if s, ok := e.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out, true
}

// ApplyPolicy writes a Policy document back to the user. Constant
// and read-only keys are ignored (tampering neither errors nor
// sticks); passthrough and unknown keys are stored in
// policy_extra_json; absent keys keep their current values.
func (s *Service) ApplyPolicy(id int64, in map[string]any) (*User, error) {
	cur, err := s.GetUser(id)
	if err != nil {
		return nil, err
	}
	extra := map[string]any{}
	for k, v := range cur.PolicyExtra {
		extra[k] = v
	}
	// Constants added after rows may already carry them as unknown
	// keys in policy_extra: drop the stale copies so they never
	// resurface (projection already overrides them with false).
	delete(extra, "IsHiddenFromUnusedDevices")
	delete(extra, "EnableSharing")
	delete(extra, "AllowSharingPersonalItems")
	up := UserUpdate{}
	boolField := func(key string, dst **bool) {
		if v, ok := in[key]; ok {
			if b, ok := asBool(v); ok {
				*dst = &b
			}
		}
	}
	boolField("IsAdministrator", &up.IsAdmin)
	boolField("IsDisabled", &up.Disabled)
	boolField("IsHidden", &up.IsHidden)
	boolField("EnableRemoteAccess", &up.EnableRemoteAccess)
	boolField("EnableAllFolders", &up.EnableAllFolders)
	boolField("EnableMediaPlayback", &up.EnableMediaPlayback)
	boolField("EnableContentDownloading", &up.EnableContentDownloading)
	boolField("EnableContentDeletion", &up.EnableContentDeletion)
	boolField("EnableSubtitleDownloading", &up.EnableSubtitleDownloading)
	boolField("EnableSubtitleManagement", &up.EnableSubtitleManagement)
	boolField("EnableUserPreferenceAccess", &up.EnableUserPreferenceAccess)
	if v, ok := in["EnabledFolders"]; ok {
		if ids, ok := parseFolderRefs(v); ok {
			up.EnabledFolderIDs = ids
		}
	}
	if v, ok := in["EnableContentDeletionFromFolders"]; ok {
		if ids, ok := parseFolderRefs(v); ok {
			up.DeleteFolderIDs = ids
		}
	}
	// Devices: either key may arrive alone; merge with current.
	allDevices, devices := cur.EnableAllDevices, cur.EnabledDevices
	devicesTouched := false
	if v, ok := in["EnableAllDevices"]; ok {
		if b, ok := asBool(v); ok {
			allDevices, devicesTouched = b, true
		}
	}
	if v, ok := in["EnabledDevices"]; ok {
		if list, ok := parseStringList(v); ok {
			devices, devicesTouched = list, true
		}
	}
	if devicesTouched {
		up.EnableAllDevices = &allDevices
		up.EnabledDevices = devices
	}
	if v, ok := in["SimultaneousStreamLimit"]; ok {
		if n, ok := asInt(v); ok {
			mc := int(n)
			if mc < 0 {
				mc = 0
			}
			up.MaxConcurrent = &mc
		}
	} else if v, ok := in["MaxActiveSessions"]; ok {
		if n, ok := asInt(v); ok {
			mc := int(n)
			if mc < 0 {
				mc = 0
			}
			up.MaxConcurrent = &mc
		}
	}
	if v, ok := in["RemoteClientBitrateLimit"]; ok {
		if n, ok := asInt(v); ok {
			if n < 0 {
				n = 0
			}
			up.RemoteBitrateLimitBps = &n
		}
	}
	directKeys := map[string]bool{
		"IsAdministrator": true, "IsDisabled": true, "IsHidden": true,
		"EnableRemoteAccess": true, "EnableAllFolders": true, "EnabledFolders": true,
		"EnableAllDevices": true, "EnabledDevices": true, "EnableMediaPlayback": true,
		"EnableContentDownloading": true, "EnableContentDeletion": true,
		"EnableContentDeletionFromFolders": true, "EnableSubtitleDownloading": true,
		"EnableSubtitleManagement": true, "EnableUserPreferenceAccess": true,
		"SimultaneousStreamLimit": true, "MaxActiveSessions": true,
		"RemoteClientBitrateLimit": true, "InvalidLoginAttemptCount": true,
	}
	for k, v := range in {
		if directKeys[k] || policyConstantKeys[k] {
			continue
		}
		// Passthrough + unknown: preserve verbatim (null clears).
		if v == nil {
			delete(extra, k)
		} else {
			extra[k] = v
		}
	}
	up.PolicyExtra = extra
	return s.UpdateUser(id, up)
}

// ApplyConfiguration merges a Configuration document into the stored
// one (full-document write-back from clients; unknown keys kept,
// nulls dropped). HidePlayedInLatest also updates its column.
func (s *Service) ApplyConfiguration(id int64, in map[string]any) (*User, error) {
	cur, err := s.GetUser(id)
	if err != nil {
		return nil, err
	}
	merged := map[string]any{}
	for k, v := range cur.Configuration {
		merged[k] = v
	}
	for k, v := range in {
		if v == nil {
			delete(merged, k)
		} else {
			merged[k] = v
		}
	}
	up := UserUpdate{Configuration: merged}
	if v, ok := in["HidePlayedInLatest"]; ok {
		if b, ok := asBool(v); ok {
			up.HidePlayedInLatest = &b
		}
	}
	return s.UpdateUser(id, up)
}

// SetAvatar records (or clears, with empty path) the avatar file.
func (s *Service) SetAvatar(id int64, path, tag string) error {
	_, err := s.st().DB.Exec(`UPDATE users SET avatar_path = ?, avatar_tag = ? WHERE id = ?`, path, tag, id)
	return err
}

// GlobalUploadLimitMbps reads the global upload cap that per-user
// -1 follows (setting global_upload_limit_mbps, 0 = unlimited).
func (s *Service) GlobalUploadLimitMbps() int {
	v, _ := s.st().GetSetting("global_upload_limit_mbps")
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// SetGlobalUploadLimitMbps stores the global upload cap.
func (s *Service) SetGlobalUploadLimitMbps(mbps int) error {
	if mbps < 0 {
		return fmt.Errorf("global upload limit must be >= 0")
	}
	return s.st().SetSetting("global_upload_limit_mbps", strconv.Itoa(mbps))
}

// EffectiveUploadMbps resolves the three-state per-user limit:
// -1 follow global, 0 unlimited, >0 cap. Admins are exempt at the
// throttle layer, not here.
func (s *Service) EffectiveUploadMbps(u *User) int {
	if u == nil {
		return 0
	}
	if u.UploadLimitMbps < 0 {
		return s.GlobalUploadLimitMbps()
	}
	return u.UploadLimitMbps
}
