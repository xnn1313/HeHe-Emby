package web

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"hehe-emby/internal/activity"
	"hehe-emby/internal/auth"
	"hehe-emby/internal/library"
	"hehe-emby/internal/playstate"

	"bytes"
	"crypto/sha256"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/transform"
	"unicode/utf8"
)

// --- Emby-compatible API (M2 playback surface) ---

const embyServerID = "heheemby"

// Person IDs share the Emby item-ID space in clients, but people and
// items are separate tables with overlapping autoincrement IDs (person
// 31 vs episode 31): clients fetching /Items/{personId}/Images/Primary
// got the episode thumb. Offset person IDs on the Emby surface.
const personIDOffset = 10000000

func personEmbyID(id int64) int64 { return id + personIDOffset }

// rawPersonID maps an Emby-surface ID back; ok=false for plain item IDs.
func rawPersonID(id int64) (int64, bool) {
	if id >= personIDOffset {
		return id - personIDOffset, true
	}
	return id, false
}

// personImageTag hashes the image path (remote URL or local mtime) with
// a version salt so fixing avatar serving invalidates client caches
// (the old constant "1" never did).
func personImageTag(p library.Person) string {
	key := "person-v2|" + p.ImagePath
	if info, err := os.Stat(p.ImagePath); err == nil {
		key += "|" + strconv.FormatInt(info.ModTime().UnixNano(), 10)
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:8])
}

func embyUserDTO(u *auth.User) map[string]any {
	dto := map[string]any{
		"Id":                    strconv.FormatInt(u.ID, 10),
		"Name":                  u.Name,
		"ServerId":              embyServerID,
		"HasPassword":           true,
		"HasConfiguredPassword": true,
		"Configuration":         auth.ConfigurationMap(u),
		"Policy":                auth.PolicyMap(u),
	}
	if u.HasAvatar && u.AvatarTag != "" {
		dto["PrimaryImageTag"] = u.AvatarTag
		dto["ImageTags"] = map[string]string{"Primary": u.AvatarTag}
	}
	if u.LastLoginAt > 0 {
		dto["LastLoginDate"] = embyTime(u.LastLoginAt)
	}
	if u.LastActivityAt > 0 {
		dto["LastActivityDate"] = embyTime(u.LastActivityAt)
	}
	return dto
}

func embyType(t string) string {
	switch t {
	case "movie":
		return "Movie"
	case "series":
		return "Series"
	case "season":
		return "Season"
	case "episode":
		return "Episode"
	}
	return t
}

func embyTime(unix int64) string {
	if unix <= 0 {
		return ""
	}
	return time.Unix(unix, 0).UTC().Format("2006-01-02T15:04:05.0000000Z")
}

func embyPremiereDate(d string) string {
	d = strings.TrimSpace(d)
	if d == "" {
		return ""
	}
	if len(d) == 10 { // YYYY-MM-DD
		return d + "T00:00:00.0000000Z"
	}
	return d
}

func embyUserDataDTO(ud *library.UserData) map[string]any {
	out := map[string]any{"PlaybackPositionTicks": int64(0), "Played": false, "IsFavorite": false, "PlayCount": 0}
	if ud != nil {
		out["PlaybackPositionTicks"] = ud.PositionTicks
		out["Played"] = ud.Played
		out["IsFavorite"] = ud.Favorite
		if ud.UpdatedAt > 0 && (ud.Played || ud.PositionTicks > 0) {
			out["LastPlayedDate"] = embyTime(ud.UpdatedAt)
		}
	}
	return out
}

func (s *server) embyItemDTO(it library.Item, hasPrimary bool, ud *library.UserData) map[string]any {
	dto := map[string]any{
		"Id":             strconv.FormatInt(it.ID, 10),
		"Name":           it.Name,
		"Type":           embyType(it.Type),
		"ServerId":       embyServerID,
		"MediaType":      "Video",
		"LocationType":   "FileSystem",
		"IsFolder":       it.Type == "series" || it.Type == "season",
		"ProductionYear": it.Year,
		"Overview":       it.Overview,
		"ImageTags":      map[string]string{},
	}
	if it.OriginalName != "" {
		dto["OriginalTitle"] = it.OriginalName
	}
	if it.SortName != "" {
		dto["SortName"] = it.SortName
	}
	if it.CreatedAt > 0 {
		dto["DateCreated"] = embyTime(it.CreatedAt)
	}
	if pd := embyPremiereDate(it.PremiereDate); pd != "" {
		dto["PremiereDate"] = pd
	}
	itemIDs := library.NormalizeProviderIDs(it.ProviderIDs)
	if itemIDs == nil {
		itemIDs = map[string]string{}
	}
	if it.TmdbID != "" {
		itemIDs["tmdb"] = it.TmdbID
	}
	if it.ImdbID != "" {
		itemIDs["imdb"] = strings.ToLower(it.ImdbID)
	}
	if it.DoubanID != "" {
		itemIDs["douban"] = it.DoubanID
	}
	if providerIds := embyProviderIdsMap(itemIDs); providerIds != nil {
		dto["ProviderIds"] = providerIds
	}
	if cr := s.deps.Library.CommunityRating(it); cr > 0 {
		dto["CommunityRating"] = cr
	}
	if it.LibraryID > 0 {
		dto["ParentId"] = "lib-" + strconv.FormatInt(it.LibraryID, 10)
	}
	if it.ParentID > 0 {
		dto["ParentId"] = strconv.FormatInt(it.ParentID, 10)
	}
	if it.SeriesID > 0 {
		dto["SeriesId"] = strconv.FormatInt(it.SeriesID, 10)
	}
	// S00 specials: zero is a real season/episode number, never dropped.
	switch it.Type {
	case "episode":
		dto["ParentIndexNumber"] = it.SeasonNumber
		dto["IndexNumber"] = it.EpisodeNumber
		if it.ParentID > 0 {
			dto["SeasonId"] = strconv.FormatInt(it.ParentID, 10)
		}
	case "season":
		dto["IndexNumber"] = it.SeasonNumber
	}
	if hasPrimary {
		dto["ImageTags"] = map[string]string{"Primary": "1"}
	}
	dto["UserData"] = embyUserDataDTO(ud)
	return dto
}

// embySummaryDTO is embyItemDTO plus the enriched summary fields:
// real image tags (Primary/Backdrop/Logo/Thumb/Banner), child counts,
// runtime and series/season names.
func (s *server) embySummaryDTO(sum library.ItemSummary) map[string]any {
	dto := s.embyItemDTO(sum.Item, false, sum.UserData)
	tags := map[string]string{}
	for typ, tag := range sum.ImageTags {
		tags[typ] = tag
	}
	dto["ImageTags"] = tags
	if tag := tags["Backdrop"]; tag != "" {
		dto["BackdropImageTags"] = []string{tag}
	} else {
		dto["BackdropImageTags"] = []string{}
	}
	if sum.ChildCount > 0 || sum.Type == "series" || sum.Type == "season" {
		dto["ChildCount"] = sum.ChildCount
	}
	if sum.RecursiveItemCount > 0 {
		dto["RecursiveItemCount"] = sum.RecursiveItemCount
	}
	if sum.RunTimeTicks > 0 {
		dto["RunTimeTicks"] = sum.RunTimeTicks
		if sum.UserData != nil && sum.UserData.PositionTicks > 0 {
			if ud, ok := dto["UserData"].(map[string]any); ok {
				ud["PlayedPercentage"] = float64(sum.UserData.PositionTicks) * 100 / float64(sum.RunTimeTicks)
			}
		}
	}
	if sum.SeriesName != "" {
		dto["SeriesName"] = sum.SeriesName
	}
	if sum.SeasonName != "" {
		dto["SeasonName"] = sum.SeasonName
	}
	genres := []string{}
	genreItems := []map[string]any{}
	for _, tg := range sum.GenreItems {
		genres = append(genres, tg.Name)
		genreItems = append(genreItems, map[string]any{"Name": tg.Name, "Id": strconv.FormatInt(tg.ID, 10)})
	}
	dto["Genres"] = genres
	dto["GenreItems"] = genreItems
	studios := []map[string]any{}
	for _, tg := range sum.StudioItems {
		studios = append(studios, map[string]any{"Name": tg.Name, "Id": strconv.FormatInt(tg.ID, 10)})
	}
	dto["Studios"] = studios
	// PrimaryImageAspectRatio: posters 2:3, episode stills 16:9.
	if sum.Type == "episode" {
		dto["PrimaryImageAspectRatio"] = 1.7777777777777777
	} else {
		dto["PrimaryImageAspectRatio"] = 0.6666666666666666
	}
	if sum.ParentImageTags != nil {
		if t := sum.ParentImageTags["Backdrop"]; t != "" {
			dto["ParentBackdropImageTags"] = []string{t}
			if sum.ParentID > 0 {
				dto["ParentBackdropItemId"] = strconv.FormatInt(sum.ParentID, 10)
			}
		}
		if t := sum.ParentImageTags["Thumb"]; t != "" {
			dto["ParentThumbImageTag"] = t
			if sum.ParentID > 0 {
				dto["ParentThumbItemId"] = strconv.FormatInt(sum.ParentID, 10)
			}
		}
	}
	if sum.SeriesImageTags != nil {
		if t := sum.SeriesImageTags["Primary"]; t != "" {
			dto["SeriesPrimaryImageTag"] = t
		}
		if t := sum.SeriesImageTags["Backdrop"]; t != "" && dto["ParentBackdropImageTags"] == nil {
			dto["ParentBackdropImageTags"] = []string{t}
			if sum.SeriesID > 0 {
				dto["ParentBackdropItemId"] = strconv.FormatInt(sum.SeriesID, 10)
			}
		}
		// Continue-watching cards fall back to the series thumb when an
		// episode has no still; seasons rarely carry their own Thumb,
		// so use the series Backdrop (16:9) as Parent/Series thumb.
		thumb := sum.SeriesImageTags["Thumb"]
		if thumb == "" {
			thumb = sum.SeriesImageTags["Backdrop"]
		}
		if thumb != "" {
			dto["SeriesThumbImageTag"] = thumb
			if dto["ParentThumbImageTag"] == nil {
				dto["ParentThumbImageTag"] = thumb
				if sum.SeriesID > 0 {
					dto["ParentThumbItemId"] = strconv.FormatInt(sum.SeriesID, 10)
				}
			}
		}
	}
	dto["MediaSourceCount"] = sum.Versions
	dto["PlayAccess"] = "Full"
	dto["CanDelete"] = false
	dto["CanDownload"] = true
	if sum.Path != "" {
		dto["Container"] = library.ContainerOf(sum.Path)
	}
	return dto
}

func (s *server) embyAuthenticateByName(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username string `json:"Username"`
		Pw       string `json:"Pw"`
		Password string `json:"Password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	pw := req.Pw
	if pw == "" {
		pw = req.Password
	}
	deviceID := embyAuthField(r, "DeviceId")
	token, user, err := s.deps.Auth.LoginWithDevice(req.Username, pw, s.clientIP(r), r.UserAgent(), deviceID)
	if err != nil {
		s.emit(activity.TypeAuthFailed, activity.SeverityWarn, req.Username, s.clientIP(r),
			map[string]any{"ip": s.clientIP(r), "client": embyAuthField(r, "Client")})
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid username or password"})
		return
	}
	if !s.loginGate(w, r, token, user, deviceID) {
		return
	}
	s.emit(activity.TypeAuthLoginSuccess, "", user.Name, s.clientIP(r),
		map[string]any{"user_id": user.ID, "ip": s.clientIP(r), "client": embyAuthField(r, "Client")})
	writeJSON(w, http.StatusOK, map[string]any{
		"User":        embyUserDTO(user),
		"AccessToken": token,
		"ServerId":    embyServerID,
		"SessionInfo": map[string]any{
			"Id":                 token[:min(16, len(token))],
			"UserId":             strconv.FormatInt(user.ID, 10),
			"UserName":           user.Name,
			"ServerId":           embyServerID,
			"DeviceId":           deviceID,
			"Client":             embyAuthField(r, "Client"),
			"DeviceName":         embyAuthField(r, "Device"),
			"ApplicationVersion": embyAuthField(r, "Version"),
		},
	})
}

// embyAuthField extracts a field from the MediaBrowser Authorization
// header (Client="...", Device="...", DeviceId="...", Version="...").
func embyAuthField(r *http.Request, field string) string {
	for _, h := range []string{r.Header.Get("Authorization"), r.Header.Get("X-Emby-Authorization")} {
		idx := strings.Index(h, field+"=")
		if idx < 0 {
			continue
		}
		part := h[idx+len(field)+1:]
		part = strings.TrimLeft(part, ` "`)
		if i := strings.IndexAny(part, `",`); i >= 0 {
			part = part[:i]
		}
		if part != "" {
			return part
		}
	}
	return ""
}

func (s *server) embySystemInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"LocalAddress":           "",
		"ServerName":             s.deps.ServerName,
		"Version":                s.deps.Version,
		"ProductName":            "HeHeEmby",
		"OperatingSystem":        "Linux",
		"Id":                     embyServerID,
		"StartupWizardCompleted": true,
	})
}

func (s *server) embyUsers(w http.ResponseWriter, r *http.Request) {
	users, err := s.deps.Auth.ListUsers()
	if err != nil {
		writeErr(w, err)
		return
	}
	out := []map[string]any{}
	for i := range users {
		out = append(out, embyUserDTO(&users[i]))
	}
	writeJSON(w, http.StatusOK, out)
}

// embyUsersQuery is the QueryResult-wrapped form (Users/Query ->
// Items + TotalRecordCount) MoviePilot reads for the user count.
func (s *server) embyUsersQuery(w http.ResponseWriter, r *http.Request) {
	users, err := s.deps.Auth.ListUsers()
	if err != nil {
		writeErr(w, err)
		return
	}
	out := []map[string]any{}
	for i := range users {
		out = append(out, embyUserDTO(&users[i]))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"Items":            out,
		"TotalRecordCount": len(out),
	})
}

func (s *server) embyUser(w http.ResponseWriter, r *http.Request) {
	if r.PathValue("id") == "Me" {
		u := currentUser(r)
		if u == nil {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "login required"})
			return
		}
		writeJSON(w, http.StatusOK, embyUserDTO(u))
		return
	}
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
	u, err := s.deps.Auth.GetUser(id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "user not found"})
		return
	}
	writeJSON(w, http.StatusOK, embyUserDTO(u))
}

func (s *server) embyViews(w http.ResponseWriter, r *http.Request) {
	libs, err := s.deps.Library.ListLibraries()
	if err != nil {
		writeErr(w, err)
		return
	}
	user := currentUser(r)
	visible, restricted := visibleFor(user)
	shown := []library.Library{}
	coverIDs := []int64{}
	for _, l := range libs {
		if !canSeeLibrary(user, l.ID) {
			continue
		}
		if rules, ok := library.ParseDynamicRules(l.DynamicRules); ok && restricted {
			if n, err := s.deps.Library.DynamicCountVisible(rules, visible, restricted); err == nil {
				l.ItemCount = n
			}
			if l.CoverItemID > 0 && !s.canSeeItem(user, l.CoverItemID) {
				l.CoverItemID = 0
			}
		}
		shown = append(shown, l)
		if l.CoverItemID > 0 {
			coverIDs = append(coverIDs, l.CoverItemID)
		}
	}
	// Cover artwork tags for all libraries in one query (batch 4a).
	coverTags := s.deps.Library.ImageTagsBatch(coverIDs)
	items := []map[string]any{}
	for _, l := range shown {
		item := map[string]any{
			"Id":                 "lib-" + strconv.FormatInt(l.ID, 10),
			"Name":               l.Name,
			"Type":               "CollectionFolder",
			"ServerId":           embyServerID,
			"IsFolder":           true,
			"ChildCount":         l.ItemCount,
			"RecursiveItemCount": l.ItemCount,
			"LocationType":       "FileSystem",
			"MediaType":          "Video",
			"PlayAccess":         "Full",
			"ImageTags":          map[string]string{},
			"UserData":           map[string]any{"PlaybackPositionTicks": int64(0), "Played": false, "IsFavorite": false, "PlayCount": 0},
		}
		if l.CoverItemID > 0 {
			tags := coverTags[l.CoverItemID]
			imgTags := map[string]string{}
			if t := tags["Primary"]; t != "" {
				imgTags["Primary"] = t
			}
			if t := tags["Backdrop"]; t != "" {
				item["BackdropImageTags"] = []string{t}
			}
			item["ImageTags"] = imgTags
		}
		// Real Emby omits CollectionType for mixed-content libraries;
		// clients (e.g. VidHub) filter out unknown values like "mixed".
		switch l.Type {
		case "movie":
			item["CollectionType"] = "movies"
		case "series":
			item["CollectionType"] = "tvshows"
		}
		items = append(items, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{"Items": items, "TotalRecordCount": len(items)})
}

func (s *server) embyLatestItems(w http.ResponseWriter, r *http.Request) {
	// Emby returns a bare array for Latest, unlike Items.
	user := currentUser(r)
	var userID int64
	if user != nil {
		userID = user.ID
	}
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("Limit"))
	if limit <= 0 {
		limit = 20
	}
	// Nova local alignment: IsPlayed explicit wins; otherwise the
	// user's Configuration.HidePlayedInLatest (default true) hides
	// played items. GroupItems=false returns Episode for series libs.
	fetchLimit := limit
	isPlayed := q.Get("IsPlayed")
	if isPlayed == "" && user != nil && user.HidePlayedInLatest {
		isPlayed = "false"
	}
	if isPlayed != "" {
		fetchLimit = 500
	}
	lq := library.ListQuery{Limit: fetchLimit, UserID: userID, Sort: "created"}
	restrictQuery(&lq, user)
	if strings.EqualFold(q.Get("GroupItems"), "false") {
		if types := q.Get("IncludeItemTypes"); strings.Contains(strings.ToLower(types), "episode") {
			lq.Type = "episode"
		}
	}
	if parentID := q.Get("ParentId"); strings.HasPrefix(parentID, "lib-") {
		lq.LibraryID, _ = strconv.ParseInt(strings.TrimPrefix(parentID, "lib-"), 10, 64)
		if !canSeeLibrary(user, lq.LibraryID) {
			writeJSON(w, http.StatusOK, []map[string]any{})
			return
		}
		if dq := s.dynamicQueryFor(lq.LibraryID, userID, user); dq != nil {
			keepType := lq.Type
			lq = *dq
			lq.Limit, lq.Sort = fetchLimit, "created"
			if keepType != "" {
				lq.Type = keepType
			}
		}
	}
	summaries, _, err := s.deps.Library.ListItems(lq)
	if err != nil {
		writeErr(w, err)
		return
	}
	items := []map[string]any{}
	for _, sum := range summaries {
		if isPlayed != "" {
			played := sum.UserData != nil && sum.UserData.Played
			if (isPlayed == "true") != played {
				continue
			}
		}
		items = append(items, s.embySummaryDTO(sum))
		if len(items) >= limit {
			break
		}
	}
	applyDTOOptions(items, r, user)
	writeJSON(w, http.StatusOK, items) // Latest is a bare array; empty is []
}

func (s *server) embySimilarItems(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	user := currentUser(r)
	var userID int64
	if user != nil {
		userID = user.ID
	}
	if !s.requireVisibleItem(w, user, id) {
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("Limit"))
	visible, restricted := visibleFor(user)
	summaries, err := s.deps.Library.SimilarItemsVisible(id, userID, limit, visible, restricted)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "item not found"})
		return
	}
	items := []map[string]any{}
	for _, sum := range summaries {
		items = append(items, s.embySummaryDTO(sum))
	}
	applyDTOOptions(items, r, user)
	writeJSON(w, http.StatusOK, map[string]any{"Items": items, "TotalRecordCount": len(items)})
}

// --- Shows endpoints (VidHub/Emby clients) ---

func (s *server) embyShowChildren(w http.ResponseWriter, r *http.Request, wantType string) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	userID := scopedUserID(r, getParam(r.URL.Query(), "UserId"))
	if !s.requireVisibleItem(w, currentUser(r), id) {
		return
	}
	lq := library.ListQuery{UserID: userID, Limit: clampLimit(getParam(r.URL.Query(), "Limit"), 500), Sort: "episode"}
	restrictQuery(&lq, currentUser(r))
	if wantType == "episode" {
		// Episodes of a series flatten across seasons; SeasonId narrows.
		if seasonID := getParam(r.URL.Query(), "SeasonId"); seasonID != "" {
			lq.ParentID, _ = strconv.ParseInt(seasonID, 10, 64)
		} else {
			detail, err := s.deps.Library.GetItem(id, userID)
			if err != nil {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "item not found"})
				return
			}
			if detail.Type == "series" {
				lq.ParentID = id
				lq.Recursive = true
			} else {
				lq.ParentID = id
			}
		}
		lq.Types = []string{"episode"}
	} else {
		lq.ParentID = id
		lq.Types = []string{wantType}
	}
	summaries, total, err := s.deps.Library.ListItems(lq)
	if err != nil {
		writeErr(w, err)
		return
	}
	items := []map[string]any{}
	for _, sum := range summaries {
		items = append(items, s.embySummaryDTO(sum))
	}
	applyDTOOptions(items, r, currentUser(r))
	writeJSON(w, http.StatusOK, map[string]any{"Items": items, "TotalRecordCount": total, "StartIndex": 0})
}

func (s *server) embyShowSeasons(w http.ResponseWriter, r *http.Request) {
	s.embyShowChildren(w, r, "season")
}

func (s *server) embyShowEpisodes(w http.ResponseWriter, r *http.Request) {
	s.embyShowChildren(w, r, "episode")
}

func (s *server) embyNextUp(w http.ResponseWriter, r *http.Request) {
	// First unwatched episode of the series (or empty).
	seriesID, _ := strconv.ParseInt(r.URL.Query().Get("SeriesId"), 10, 64)
	items := []map[string]any{}
	if seriesID == 0 {
		user := currentUser(r)
		var userID int64
		if user != nil {
			userID = user.ID
		}
		limit, _ := strconv.Atoi(r.URL.Query().Get("Limit"))
		visible, restricted := visibleFor(user)
		if summaries, err := s.deps.Library.NextUpItemsVisible(userID, limit, visible, restricted); err == nil {
			for _, sum := range summaries {
				items = append(items, s.embyEpisodeAwareDTO(sum, userID))
			}
		}
		applyDTOOptions(items, r, user)
		writeJSON(w, http.StatusOK, map[string]any{
			"Items": items, "TotalRecordCount": len(items), "StartIndex": 0,
		})
		return
	}
	if seriesID > 0 {
		user := currentUser(r)
		var userID int64
		if user != nil {
			userID = user.ID
		}
		// Unwatched episodes from the next one onward (Limit,
		// default 10): Hills' detail continue-watching rail shows
		// several, like a real Emby server. Summary DTO, same as
		// Resume/Episodes, so Thumb stills alias to Primary.
		if s.canSeeItem(user, seriesID) {
			limit, _ := strconv.Atoi(r.URL.Query().Get("Limit"))
			startIndex, _ := strconv.Atoi(r.URL.Query().Get("StartIndex"))
			if summaries, total, err := s.deps.Library.NextUpEpisodes(seriesID, userID, limit, startIndex); err == nil {
				for _, sum := range summaries {
					items = append(items, s.embySummaryDTO(sum))
				}
				applyDTOOptions(items, r, currentUser(r))
				writeJSON(w, http.StatusOK, map[string]any{
					"Items": items, "TotalRecordCount": total, "StartIndex": startIndex,
				})
				return
			}
		}
	}
	applyDTOOptions(items, r, currentUser(r))
	writeJSON(w, http.StatusOK, map[string]any{"Items": items, "TotalRecordCount": len(items)})
}

func (s *server) embyItemCounts(w http.ResponseWriter, r *http.Request) {
	visible, restricted := visibleFor(currentUser(r))
	counts, err := s.deps.Library.ItemCountsVisible(visible, restricted)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"MovieCount": counts["movie"], "SeriesCount": counts["series"], "EpisodeCount": counts["episode"],
		"ItemCount": counts["total"], "ProgramCount": 0, "TrailerCount": 0,
		"SongCount": 0, "AlbumCount": 0, "ArtistCount": 0, "MusicVideoCount": 0,
		"BoxSetCount": 0, "BookCount": 0, "GameCount": 0, "GameSystemCount": 0,
	})
}

func (s *server) embyItems(w http.ResponseWriter, r *http.Request) {
	// User scope: path {id} (Users/{id}/Items) or ?UserId= (GET /Items).
	rawUID := r.PathValue("id")
	if rawUID == "" {
		rawUID = getParam(r.URL.Query(), "UserId")
	}
	if !s.checkUserScope(w, r, rawUID) {
		return
	}
	userID := scopedUserID(r, rawUID)
	lq := parseItemsQuery(r, userID)
	user := currentUser(r)
	restrictQuery(&lq, user)
	if lq.LibraryID > 0 {
		if !canSeeLibrary(user, lq.LibraryID) {
			writeJSON(w, http.StatusOK, map[string]any{"Items": []map[string]any{}, "TotalRecordCount": 0, "StartIndex": lq.Offset})
			return
		}
		if dq := s.dynamicQueryFor(lq.LibraryID, userID, user); dq != nil {
			// Dynamic library: rule filters + caller params overlay.
			overlay := lq
			lq = *dq
			lq.Limit, lq.Offset, lq.Search = overlay.Limit, overlay.Offset, overlay.Search
			if len(overlay.Types) > 0 {
				lq.Types, lq.Type = overlay.Types, ""
			}
			lq.ExcludeTypes = overlay.ExcludeTypes
			lq.AnyProviderIDs = overlay.AnyProviderIDs
			lq.PersonIDs = overlay.PersonIDs
			lq.IsPlayed, lq.IsFavorite, lq.IsResumable = overlay.IsPlayed, overlay.IsFavorite, overlay.IsResumable
			if overlay.Sort != "" {
				lq.Sort, lq.SortDesc = overlay.Sort, overlay.SortDesc
			}
		}
	}
	if lq.ParentID > 0 && !s.canSeeItem(user, lq.ParentID) {
		writeJSON(w, http.StatusOK, map[string]any{"Items": []map[string]any{}, "TotalRecordCount": 0, "StartIndex": lq.Offset})
		return
	}
	// IncludeItemTypes=Person (with AnyProviderIdEquals=imdb.nm... /
	// tmdb.123, SearchTerm, PersonIds, IsFavorite): people are not
	// items rows, so they are queried from people with the same
	// library-visibility restriction. Mixed type lists return the
	// item page plus matching people; totals add up.
	wantPerson, itemTypes := false, []string{}
	for _, t := range lq.Types {
		if t == "person" {
			wantPerson = true
		} else {
			itemTypes = append(itemTypes, t)
		}
	}
	if wantPerson {
		visible, restricted := visibleFor(user)
		people, peopleTotal, err := s.deps.Library.PeopleListFilteredVisible(
			lq.LibraryID, lq.Search, nil, lq.AnyProviderIDs, 500, 0, visible, restricted)
		if err != nil {
			writeErr(w, err)
			return
		}
		if len(lq.PersonIDs) > 0 {
			keep := map[int64]bool{}
			for _, id := range lq.PersonIDs {
				raw, _ := rawPersonID(id)
				keep[raw] = true
			}
			filtered := people[:0]
			for _, p := range people {
				if keep[p.ID] {
					filtered = append(filtered, p)
				}
			}
			people, peopleTotal = filtered, len(filtered)
		}
		if lq.IsFavorite != nil {
			filtered := people[:0]
			for _, p := range people {
				if s.deps.Library.PersonFavorite(userID, p.ID) == *lq.IsFavorite {
					filtered = append(filtered, p)
				}
			}
			people, peopleTotal = filtered, len(filtered)
		}
		personItems := []map[string]any{}
		for _, p := range people {
			personItems = append(personItems, s.personDTO(p, userID))
		}
		if len(itemTypes) == 0 && len(lq.Types) > 0 {
			// Person-only: paginate people.
			total := peopleTotal
			page := personItems
			if lq.Offset > len(page) {
				page = []map[string]any{}
			} else if lq.Offset > 0 {
				page = page[lq.Offset:]
			}
			if lq.Limit >= 0 && len(page) > lq.Limit {
				page = page[:lq.Limit]
			}
			if lq.Limit < 0 {
				page = []map[string]any{}
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"Items": page, "TotalRecordCount": total, "StartIndex": lq.Offset,
			})
			return
		}
		lq.Types = itemTypes
		summaries, total, err := s.deps.Library.ListItems(lq)
		if err != nil {
			writeErr(w, err)
			return
		}
		items := []map[string]any{}
		for _, sum := range summaries {
			items = append(items, s.embySummaryDTO(sum))
		}
		applyDTOOptions(items, r, user)
		items = append(items, personItems...)
		writeJSON(w, http.StatusOK, map[string]any{
			"Items": items, "TotalRecordCount": total + peopleTotal, "StartIndex": lq.Offset,
		})
		return
	}
	summaries, total, err := s.deps.Library.ListItems(lq)
	if err != nil {
		writeErr(w, err)
		return
	}
	items := []map[string]any{}
	for _, sum := range summaries {
		items = append(items, s.embySummaryDTO(sum))
	}
	applyDTOOptions(items, r, user)
	writeJSON(w, http.StatusOK, map[string]any{
		"Items": items, "TotalRecordCount": total, "StartIndex": lq.Offset,
	})
}

func (s *server) embyResumeItems(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	var userID int64
	if user != nil {
		userID = user.ID
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("Limit"))
	if limit <= 0 {
		limit = 50
	}
	visible, restricted := visibleFor(user)
	summaries, err := s.deps.Library.ResumeItemsVisible(userID, limit, visible, restricted)
	if err != nil {
		writeErr(w, err)
		return
	}
	// 待 Nova 对照确认（小北建议口径）：IncludeNextUp 未传默认带下一集
	// （位置 0），传 false 只回真进度；同剧只出现一条。
	includeNextUp := !strings.EqualFold(r.URL.Query().Get("IncludeNextUp"), "false")
	if includeNextUp && userID > 0 && len(summaries) < limit {
		if next, err := s.deps.Library.NextUpItemsVisible(userID, limit, visible, restricted); err == nil {
			seenSeries := map[int64]bool{}
			seenItem := map[int64]bool{}
			for _, sum := range summaries {
				seenItem[sum.ID] = true
				if sum.SeriesID > 0 {
					seenSeries[sum.SeriesID] = true
				}
			}
			for _, sum := range next {
				if seenItem[sum.ID] || (sum.SeriesID > 0 && seenSeries[sum.SeriesID]) {
					continue
				}
				summaries = append(summaries, sum)
				if len(summaries) >= limit {
					break
				}
			}
		}
	}
	items := []map[string]any{}
	for _, sum := range summaries {
		items = append(items, s.embyEpisodeAwareDTO(sum, userID))
	}
	applyDTOOptions(items, r, user)
	writeJSON(w, http.StatusOK, map[string]any{
		"Items": items, "TotalRecordCount": len(items), "StartIndex": 0,
	})
}

// embyEpisodeAwareDTO: summary DTOs already carry Series/Season names,
// runtime and played percentage.
func (s *server) embyEpisodeAwareDTO(sum library.ItemSummary, userID int64) map[string]any {
	return s.embySummaryDTO(sum)
}

func (s *server) embyItemDetail(w http.ResponseWriter, r *http.Request) {
	idStr := r.PathValue("itemId")
	if idStr == "" {
		idStr = r.PathValue("id")
	}
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	user := currentUser(r)
	var userID int64
	if user != nil {
		userID = user.ID
	}
	if !s.requireVisibleItem(w, user, id) {
		return
	}
	detail, err := s.deps.Library.GetItem(id, userID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "item not found"})
		return
	}
	var dto map[string]any
	if sum, err := s.deps.Library.GetSummary(id, userID); err == nil {
		dto = s.embySummaryDTO(*sum)
	} else {
		dto = s.embyItemDTO(detail.Item, false, detail.UserData)
	}
	dto["ChildCount"] = len(detail.Children)
	genres := []string{}
	genreItems := []map[string]any{}
	studios := []map[string]any{}
	for _, t := range detail.Tags {
		if t.Kind == "genre" {
			genres = append(genres, t.Name)
			genreItems = append(genreItems, map[string]any{"Name": t.Name, "Id": strconv.FormatInt(t.ID, 10)})
		}
		if t.Kind == "studio" {
			studios = append(studios, map[string]any{"Name": t.Name, "Id": strconv.FormatInt(t.ID, 10)})
		}
	}
	dto["Genres"] = genres
	dto["GenreItems"] = genreItems
	dto["Studios"] = studios
	dto["CanDelete"] = user.CanDelete()
	dto["CanDownload"] = user.CanDownload()
	if user.CanPlayback() {
		dto["PlayAccess"] = "Full"
	} else {
		dto["PlayAccess"] = "None"
	}
	if len(detail.Files) > 0 {
		dto["Container"] = library.ContainerOf(detail.Files[0].Path)
		dto["MediaSourceCount"] = len(detail.Files)
	}
	if cr := s.deps.Library.CommunityRating(detail.Item); cr > 0 {
		dto["CommunityRating"] = cr
	}
	if detail.DoubanRating > 0 {
		dto["CriticRating"] = detail.DoubanRating
	}
	people := []map[string]any{}
	for _, p := range detail.People {
		person := map[string]any{"Id": strconv.FormatInt(personEmbyID(p.ID), 10), "Name": p.Name, "Role": p.Character, "Type": p.Role}
		if ids := embyProviderIds(p); ids != nil {
			person["ProviderIds"] = ids
		}
		if p.HasImage {
			person["PrimaryImageTag"] = personImageTag(p)
			person["ImageTags"] = map[string]string{"Primary": person["PrimaryImageTag"].(string)}
		}
		people = append(people, person)
	}
	dto["People"] = people
	if len(detail.Files) > 0 {
		dto["RunTimeTicks"] = library.RuntimeTicks(detail.Files[0])
		dto["MediaSources"] = s.embyMediaSources(detail, currentUser(r), bearerToken(r), newPlaySessionID())
	}
	writeJSON(w, http.StatusOK, dto)
}

type probeStream struct {
	Index          int    `json:"index"`
	CodecName      string `json:"codec_name"`
	CodecType      string `json:"codec_type"`
	Profile        string `json:"profile"`
	Level          int    `json:"level"`
	Width          int    `json:"width"`
	Height         int    `json:"height"`
	BitRate        string `json:"bit_rate"`
	Channels       int    `json:"channels"`
	ChannelLayout  string `json:"channel_layout"`
	SampleRate     string `json:"sample_rate"`
	ColorTransfer  string `json:"color_transfer"`
	ColorPrimaries string `json:"color_primaries"`
	ColorSpace     string `json:"color_space"`
	Tags           struct {
		Language string `json:"language"`
		Title    string `json:"title"`
		BPS      string `json:"BPS"`
	} `json:"tags"`
	Disposition struct {
		Default         int `json:"default"`
		Forced          int `json:"forced"`
		AttachedPic     int `json:"attached_pic"`
		HearingImpaired int `json:"hearing_impaired"`
	} `json:"disposition"`
	SideDataList []struct {
		SideDataType string `json:"side_data_type"`
	} `json:"side_data_list"`
	AvgFrameRate string `json:"avg_frame_rate"`
}

// parseProbeStreams returns ffprobe streams, or nil when unprobed/invalid.
func parseProbeStreams(f library.ItemFile) []probeStream {
	if f.MediainfoJSON == "" {
		return nil
	}
	var probe struct {
		Streams []probeStream `json:"streams"`
	}
	if err := json.Unmarshal([]byte(f.MediainfoJSON), &probe); err != nil || len(probe.Streams) == 0 {
		return nil
	}
	return probe.Streams
}

var textSubtitleCodecs = map[string]bool{
	"subrip": true, "srt": true, "ass": true, "ssa": true, "webvtt": true,
	"mov_text": true, "text": true, "ttml": true,
}

// mediaStreamsFromProbe builds Emby MediaStreams from stored ffprobe JSON;
// falls back to a minimal video stream when not probed yet (codec left
// empty rather than lying with the container name). Embedded subtitle
// occurrences in hiddenEmbedded (same-source duplicates: mediainfo
// external contamination / repeated index) are omitted; every other
// stream keeps its ffprobe index. Embedded + external same language
// both present.
func mediaStreamsFromProbe(f library.ItemFile, hiddenEmbedded map[int]map[int]bool) []map[string]any {
	fallback := []map[string]any{{"Type": "Video", "Index": 0, "IsDefault": true, "IsExternal": false}}
	streams := parseProbeStreams(f)
	if len(streams) == 0 {
		return fallback
	}
	out := []map[string]any{}
	subOccurrence := map[int]int{}
	for _, st := range streams {
		typ := ""
		switch st.CodecType {
		case "video":
			if st.Disposition.AttachedPic == 1 {
				continue // cover art, not a playable video stream
			}
			typ = "Video"
		case "audio":
			typ = "Audio"
		case "subtitle":
			occ := subOccurrence[st.Index]
			subOccurrence[st.Index]++
			if hiddenEmbedded[st.Index][occ] {
				continue // same-source duplicate (batch-5 follow-up)
			}
			typ = "Subtitle"
		default:
			continue
		}
		m := map[string]any{"Type": typ, "Index": st.Index, "Codec": st.CodecName,
			"IsDefault": st.Disposition.Default == 1, "IsForced": st.Disposition.Forced == 1,
			"IsExternal": false, "IsInterlaced": false}
		if st.Profile != "" {
			m["Profile"] = st.Profile
		}
		if st.Level > 0 {
			m["Level"] = st.Level
		}
		if st.Width > 0 {
			m["Width"] = st.Width
		}
		if st.Height > 0 {
			m["Height"] = st.Height
		}
		if st.Width > 0 && st.Height > 0 {
			g := gcd(st.Width, st.Height)
			m["AspectRatio"] = strconv.Itoa(st.Width/g) + ":" + strconv.Itoa(st.Height/g)
		}
		bitRate := st.BitRate
		if bitRate == "" {
			bitRate = st.Tags.BPS
		}
		if br, err := strconv.ParseInt(bitRate, 10, 64); err == nil && br > 0 {
			m["BitRate"] = br
		}
		if st.Channels > 0 {
			m["Channels"] = st.Channels
		}
		if st.ChannelLayout != "" {
			m["ChannelLayout"] = st.ChannelLayout
		}
		if sr, err := strconv.Atoi(st.SampleRate); err == nil && sr > 0 {
			m["SampleRate"] = sr
		}
		lang := library.NormalizeLanguage(st.Tags.Language)
		if lang != "" {
			m["Language"] = lang
		}
		if st.Tags.Title != "" {
			m["Title"] = st.Tags.Title
		}
		if typ == "Video" {
			// HDR classification from color metadata / Dolby Vision side data.
			videoRange, videoRangeType := "SDR", "SDR"
			switch st.ColorTransfer {
			case "smpte2084":
				videoRange, videoRangeType = "HDR", "HDR10"
			case "arib-std-b67":
				videoRange, videoRangeType = "HDR", "HLG"
			}
			for _, sd := range st.SideDataList {
				if strings.Contains(strings.ToLower(sd.SideDataType), "dovi") ||
					strings.Contains(strings.ToLower(sd.SideDataType), "dolby vision") {
					videoRange, videoRangeType = "HDR", "DolbyVision"
				}
			}
			m["VideoRange"] = videoRange
			m["VideoRangeType"] = videoRangeType
			if st.AvgFrameRate != "" {
				parts := strings.Split(st.AvgFrameRate, "/")
				if len(parts) == 2 {
					num, _ := strconv.ParseFloat(parts[0], 64)
					den, _ := strconv.ParseFloat(parts[1], 64)
					if den > 0 && num > 0 {
						m["AverageFrameRate"] = num / den
						m["RealFrameRate"] = num / den
					}
				}
			}
		}
		if typ == "Audio" || typ == "Subtitle" {
			m["DisplayTitle"] = streamDisplayTitle(st, lang)
		}
		if typ == "Subtitle" {
			m["IsTextSubtitleStream"] = textSubtitleCodecs[strings.ToLower(st.CodecName)]
			m["IsHearingImpaired"] = st.Disposition.HearingImpaired == 1
			m["DeliveryMethod"] = "Embed"
			m["SupportsExternalStream"] = false
		}
		out = append(out, m)
	}
	if len(out) == 0 {
		return fallback
	}
	// Default-track consistency: disposition.default wins; with no
	// marked audio default the first audio track is default, so
	// DefaultAudioStreamIndex and IsDefault agree.
	hasDefaultAudio := false
	for _, m := range out {
		if m["Type"] == "Audio" && m["IsDefault"] == true {
			hasDefaultAudio = true
		}
	}
	if !hasDefaultAudio {
		for _, m := range out {
			if m["Type"] == "Audio" {
				m["IsDefault"] = true
				break
			}
		}
	}
	return out
}

func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

// streamDisplayTitle builds e.g. "eng - AAC - 5.1" / "chi - SRT" when
// the stream has no title of its own.
func streamDisplayTitle(st probeStream, lang string) string {
	if st.Tags.Title != "" {
		return st.Tags.Title
	}
	parts := []string{}
	if lang != "" {
		parts = append(parts, lang)
	}
	if st.CodecName != "" {
		parts = append(parts, strings.ToUpper(st.CodecName))
	}
	if st.ChannelLayout != "" {
		parts = append(parts, st.ChannelLayout)
	} else if st.Channels > 0 {
		parts = append(parts, strconv.Itoa(st.Channels)+"ch")
	}
	if st.Disposition.Forced == 1 {
		parts = append(parts, "Forced")
	}
	return strings.Join(parts, " - ")
}

// externalSubtitleBase delegates to library.ExternalSubtitleBase
// (single source for presentation, dedup and the subtitle endpoint).
func externalSubtitleBase(f library.ItemFile) int {
	return library.ExternalSubtitleBase(f)
}

// mediaStreamsFromProbe builds Emby MediaStreams from stored ffprobe JSON;
// falls back to a minimal video stream when not probed yet.
func mediaMimeType(container string) string {
	switch strings.ToLower(container) {
	case "mp4", "m4v":
		return "video/mp4"
	case "mkv":
		return "video/x-matroska"
	case "webm":
		return "video/webm"
	case "avi":
		return "video/x-msvideo"
	case "mov":
		return "video/quicktime"
	case "ts", "m2ts":
		return "video/mp2t"
	case "mp3":
		return "audio/mpeg"
	case "flac":
		return "audio/flac"
	default:
		return "application/octet-stream"
	}
}

// externalSubtitleDisplayTitle mirrors Nova's observed form, e.g.
// "中文（简体） (外挂 SRT)" / "English (外挂 SRT)"; unknown languages
// fall back to the raw language code.
func externalSubtitleDisplayTitle(sub library.Subtitle) string {
	langName := map[string]string{
		"chs": "中文（简体）", "chi": "中文（简体）", "zho": "中文（简体）",
		"cht": "中文（繁体）", "eng": "English", "jpn": "日本語",
		"kor": "한국어", "fra": "Français", "deu": "Deutsch",
		"spa": "Español", "rus": "Русский", "por": "Português",
		"ita": "Italiano", "ara": "العربية", "hin": "हिन्दी",
		"tha": "ไทย", "vie": "Tiếng Việt",
	}[strings.ToLower(sub.Language)]
	if langName == "" {
		langName = sub.Language
	}
	display := "外挂 " + strings.ToUpper(sub.Format)
	if langName != "" {
		display = langName + " (" + display + ")"
	} else {
		display = "(" + display + ")"
	}
	if sub.Title != "" {
		display += " · " + sub.Title
	}
	if sub.IsForced {
		display += " Forced"
	}
	if sub.IsHearingImpaired {
		display += " SDH"
	}
	return display
}

// embyMediaSources builds MediaSources for detail/PlaybackInfo.
// Local absolute paths are always reduced to the file's base name.
// The strm target URL follows the library's hideStrmUrl option:
// hidden from non-admins when on (it may embed cloud-drive tokens),
// visible to admins always and to non-admins when off (direct-play
// clients). DirectStreamUrl and subtitle DeliveryUrl carry the
// caller's token so player kernels following the URL don't get a 401.
// URLs carry no /emby prefix (Nova form): VidHub prepends its server
// base (/emby) to relative URLs, so /emby/Videos/... became
// /emby/emby/Videos/... and 404'd (2026-12-23 real-device).
func (s *server) embyMediaSources(detail *library.ItemDetail, user *auth.User, token, playSessionID string) []map[string]any {
	tokenQ := ""
	if token != "" {
		tokenQ = "&api_key=" + url.QueryEscape(token)
	}
	sessionQ := ""
	if playSessionID != "" {
		sessionQ = "&PlaySessionId=" + url.QueryEscape(playSessionID)
	}
	hideStrm := false
	markersEnabled := true
	if lib, err := s.deps.Library.GetLibrary(detail.LibraryID); err == nil {
		hideStrm = lib.Options.HideStrmURL
		markersEnabled = lib.Options.MarkersEnabled
	}
	isAdmin := user != nil && user.IsAdmin
	out := []map[string]any{}
	for _, f := range detail.Files {
		protocol := "File"
		path := filepath.Base(f.Path)
		if f.IsStrm && strings.HasPrefix(f.StrmTarget, "http") {
			protocol = "Http"
			if isAdmin || !hideStrm {
				path = f.StrmTarget
			}
		}
		// Duplicate subtitles (batch 5b): hidden tracks are omitted
		// from presentation, but kept tracks retain the index they
		// had in the full sidecar list — indexes are never
		// renumbered, so DeliveryUrls stay stable.
		dedup := library.DedupSubtitles(f)
		streams := mediaStreamsFromProbe(f, dedup.HiddenEmbeddedOccurrences())
		for _, kept := range dedup.External {
			sub := kept.Subtitle
			idx := kept.Index
			display := externalSubtitleDisplayTitle(sub)
			m := map[string]any{
				"Type":                   "Subtitle",
				"Index":                  idx,
				"Codec":                  sub.Format,
				"Language":               sub.Language,
				"IsExternal":             true,
				"IsDefault":              kept.EffectiveDefault,
				"IsForced":               sub.IsForced,
				"DisplayTitle":           display,
				"DeliveryMethod":         "External",
				"DeliveryFormat":         sub.Format,
				"IsExternalUrl":          false,
				"IsHearingImpaired":      sub.IsHearingImpaired,
				"IsChunkedResponse":      false,
				"IsInterlaced":           false,
				"IsTextSubtitleStream":   true,
				"SupportsExternalStream": true,
				"Path":                   filepath.Base(sub.Path),
				"DeliveryUrl": "/Videos/" + strconv.FormatInt(detail.ID, 10) + "/" +
					strconv.FormatInt(f.ID, 10) + "/Subtitles/" + strconv.Itoa(idx) +
					"/0/Stream." + sub.Format + "?api_key=" + url.QueryEscape(token),
			}
			if sub.Title != "" {
				m["Title"] = sub.Title
			}
			streams = append(streams, m)
		}
		src := map[string]any{
			"Id":                         strconv.FormatInt(f.ID, 10),
			"Name":                       mediaSourceName(f, streams),
			"Path":                       path,
			"Protocol":                   protocol,
			"IsRemote":                   protocol == "Http",
			"Container":                  library.ContainerOf(f.Path),
			"Size":                       f.Size,
			"Bitrate":                    f.Bitrate,
			"RunTimeTicks":               library.RuntimeTicks(f),
			"SupportsDirectPlay":         true,
			"DirectStreamUrl":            "/Videos/" + strconv.FormatInt(detail.ID, 10) + "/stream." + library.ContainerOf(f.Path) + "?Static=true&MediaSourceId=" + strconv.FormatInt(f.ID, 10) + sessionQ + tokenQ,
			"SupportsDirectStream":       true,
			"SupportsTranscoding":        false,
			"Type":                       "Default",
			"ItemId":                     strconv.FormatInt(detail.ID, 10),
			"AddApiKeyToDirectStreamUrl": true,
			"HasMixedProtocols":          false,
			"MimeType":                   mediaMimeType(library.ContainerOf(f.Path)),
			"RequiredHttpHeaders":        map[string]string{},
			"SupportsProbing":            true,
			"IsInfiniteStream":           false,
			"ReadAtNativeFramerate":      false,
			"RequiresOpening":            false,
			"RequiresClosing":            false,
			"RequiresLooping":            false,
			"Formats":                    []string{library.ContainerOf(f.Path)},
			"MediaStreams":               streams,
			"Etag":                       strconv.FormatInt(f.ID, 10) + "-" + strconv.FormatInt(f.Size, 10) + "-" + strconv.FormatInt(f.Mtime, 10),
			"Chapters":                   s.embyChapters(detail.ID, f, markersEnabled),
		}
		if di, ok := defaultStreamIndex(streams, "Subtitle"); ok {
			src["DefaultSubtitleStreamIndex"] = di
		} else {
			src["DefaultSubtitleStreamIndex"] = -1 // no default subtitle
		}
		if di, ok := defaultStreamIndex(streams, "Audio"); ok {
			src["DefaultAudioStreamIndex"] = di
		}
		out = append(out, src)
	}
	return out
}

// defaultStreamIndex picks the IsDefault stream of a type, else the
// first audio stream; subtitles without a default report none (omitted).
func defaultStreamIndex(streams []map[string]any, typ string) (int, bool) {
	first := -1
	for _, st := range streams {
		if st["Type"] != typ {
			continue
		}
		idx, _ := st["Index"].(int)
		if first < 0 {
			first = idx
		}
		if d, _ := st["IsDefault"].(bool); d {
			return idx, true
		}
	}
	if typ == "Audio" && first >= 0 {
		return first, true
	}
	return 0, false
}

// mediaSourceName is a version display name like "MKV 1080p".
func mediaSourceName(f library.ItemFile, streams []map[string]any) string {
	name := strings.ToUpper(library.ContainerOf(f.Path))
	for _, st := range streams {
		if st["Type"] == "Video" {
			if h, _ := st["Height"].(int); h > 0 {
				name += " " + strconv.Itoa(h) + "p"
			}
			break
		}
	}
	return name
}

// embyChapters merges ffprobe chapters with intro/credits markers.
// markersEnabled=false (library option) suppresses the markers.
func (s *server) embyChapters(itemID int64, f library.ItemFile, markersEnabled bool) []map[string]any {
	out := []map[string]any{}
	for _, ch := range library.Chapters(f) {
		out = append(out, map[string]any{
			"StartPositionTicks": ch.StartTicks,
			"Name":               ch.Name,
		})
	}
	if markersEnabled {
		if markers, err := s.deps.Library.GetMarkers(itemID); err == nil {
			for _, m := range markers {
				switch m.Type {
				case "intro":
					out = append(out, map[string]any{"StartPositionTicks": m.StartTicks, "Name": "片头", "MarkerType": "IntroStart"})
					out = append(out, map[string]any{"StartPositionTicks": m.EndTicks, "Name": "片头结束", "MarkerType": "IntroEnd"})
				case "credits":
					out = append(out, map[string]any{"StartPositionTicks": m.StartTicks, "Name": "片尾", "MarkerType": "CreditsStart"})
				}
			}
		}
	}
	return out
}

func (s *server) embyPlaybackInfo(w http.ResponseWriter, r *http.Request) {
	// Item id arrives as {id} (/Items/{id}/PlaybackInfo) or {itemId}
	// (/Users/{userId}/Items/{itemId}/PlaybackInfo).
	rawID := r.PathValue("id")
	if rawID == "" {
		rawID = r.PathValue("itemId")
	}
	id, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	user := currentUser(r)
	// User-scoped spelling: the path user must be the caller, unless
	// the caller is an admin or an API key (synthetic user, scope set).
	if rawUID := r.PathValue("userId"); rawUID != "" {
		uid, err := strconv.ParseInt(rawUID, 10, 64)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad user id"})
			return
		}
		if user == nil || (user.APIKeyScope == "" && !user.IsAdmin && user.ID != uid) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "user mismatch"})
			return
		}
	}
	var userID int64
	if user != nil {
		userID = user.ID
	}
	if !s.requireVisibleItem(w, user, id) {
		return
	}
	if !user.CanPlayback() {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "playback not allowed"})
		return
	}
	detail, err := s.deps.Library.GetItem(id, userID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "item not found"})
		return
	}
	if len(detail.Files) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no playable files"})
		return
	}
	playSessionID := newPlaySessionID()
	writeJSON(w, http.StatusOK, map[string]any{
		"MediaSources":  s.embyMediaSources(detail, user, bearerToken(r), playSessionID),
		"PlaySessionId": playSessionID,
	})
}

// newPlaySessionID returns a unique id per PlaybackInfo call so
// concurrent devices playing the same item don't overwrite each other.
func newPlaySessionID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err == nil {
		return hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("hehe-%d", time.Now().UnixNano())
}

var videoContentTypes = map[string]string{
	".mkv": "video/x-matroska", ".mp4": "video/mp4", ".avi": "video/x-msvideo",
	".mov": "video/quicktime", ".webm": "video/webm", ".ts": "video/mp2t",
	".m2ts": "video/mp2t", ".wmv": "video/x-ms-wmv", ".flv": "video/x-flv",
	".mpg": "video/mpeg", ".mpeg": "video/mpeg", ".rmvb": "video/vnd.rn-realvideo",
}

func (s *server) embyStream(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.PathValue("file"), "stream") {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	user := currentUser(r)
	if !s.requireVisibleItem(w, user, id) {
		return
	}
	if !user.CanPlayback() {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "playback not allowed"})
		return
	}
	if dl := r.URL.Query().Get("Download"); (dl == "true" || dl == "1") && !user.CanDownload() {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "download not allowed"})
		return
	}
	// Concurrent-stream limit on the stream itself, not only on
	// Sessions reports (direct-link bypass). Range/seek requests of
	// the same play session refresh the same entry.
	if user.ID > 0 && user.MaxConcurrent > 0 {
		sessionKey := r.URL.Query().Get("PlaySessionId")
		if sessionKey == "" {
			sessionKey = "stream:" + strconv.FormatInt(id, 10) + ":" + s.clientIP(r)
		}
		if !s.deps.PlayState.Track(playstate.Entry{
			UserID: user.ID, UserName: user.Name, ItemID: id, SessionID: sessionKey,
		}, user.MaxConcurrent) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "concurrent playback limit reached"})
			return
		}
	}
	detail, err := s.deps.Library.GetItem(id, 0)
	if err != nil || len(detail.Files) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "item not found"})
		return
	}
	file := detail.Files[0]
	if msid := r.URL.Query().Get("MediaSourceId"); msid != "" {
		if fid, err := strconv.ParseInt(msid, 10, 64); err == nil {
			for _, f := range detail.Files {
				if f.ID == fid {
					file = f
					break
				}
			}
		}
	}
	servePath := file.Path
	if file.IsStrm {
		if strings.HasPrefix(file.StrmTarget, "http") {
			// allowStrmRelay: proxy through the server (Range
			// passthrough) instead of 302-redirecting the client
			// to the origin link.
			if lib, err := s.deps.Library.GetLibrary(detail.LibraryID); err == nil && lib.Options.AllowStrmRelay {
				s.relayStrm(w, r, file.StrmTarget, user)
				return
			}
			http.Redirect(w, r, file.StrmTarget, http.StatusFound)
			return
		}
		if file.StrmTarget == "" {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "empty strm target"})
			return
		}
		servePath = file.StrmTarget
	}
	f, err := os.Open(servePath)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "file not available"})
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		writeErr(w, err)
		return
	}
	if ct, ok := videoContentTypes[strings.ToLower(filepath.Ext(servePath))]; ok {
		w.Header().Set("Content-Type", ct)
	}
	http.ServeContent(s.maybeThrottle(w, user), r, filepath.Base(servePath), info.ModTime(), f)
}

// relayStrm proxies a strm target through the server, forwarding
// Range/If-Range and copying the origin's status and entity headers
// so seeking works exactly like the direct link.
func (s *server) relayStrm(w http.ResponseWriter, r *http.Request, target string, user *auth.User) {
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, target, nil)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "bad strm target"})
		return
	}
	for _, h := range []string{"Range", "If-Range", "User-Agent"} {
		if v := r.Header.Get(h); v != "" {
			req.Header.Set(h, v)
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "strm relay failed: " + err.Error()})
		return
	}
	defer resp.Body.Close()
	for _, h := range []string{"Content-Type", "Content-Length", "Content-Range",
		"Accept-Ranges", "ETag", "Last-Modified", "Content-Disposition"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	io.Copy(s.maybeThrottle(w, user), resp.Body)
}

func (s *server) embySubtitle(w http.ResponseWriter, r *http.Request) {
	msid, err := strconv.ParseInt(r.PathValue("msid"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad media source id"})
		return
	}
	idx, err := strconv.Atoi(r.PathValue("idx"))
	if err != nil || idx < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad subtitle index"})
		return
	}
	file, err := s.deps.Library.FileByID(msid)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "media source not found"})
		return
	}
	// Anonymous stays allowed (Nova 0.17.90); a presented token is
	// checked against library visibility + playback permission.
	if user := currentUser(r); user != nil {
		if !s.requireVisibleItem(w, user, file.ItemID) {
			return
		}
		if !user.CanPlayback() {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "playback not allowed"})
			return
		}
		if dl := r.URL.Query().Get("Download"); (dl == "true" || dl == "1") && !user.CanDownloadSubtitles() {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "subtitle downloading not allowed"})
			return
		}
	}
	// Decode against the FULL sidecar list, not the deduped
	// presentation (batch 5b): indexes were assigned before hiding,
	// so a kept track's DeliveryUrl serves the same file whether or
	// not a duplicate exists, and a previously issued URL for a
	// now-hidden duplicate still works.
	subs := library.SubtitlesForFile(file.Path)
	pos := idx - externalSubtitleBase(*file)
	if pos < 0 || pos >= len(subs) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "subtitle not found"})
		return
	}
	sub := subs[pos]
	data, err := os.ReadFile(sub.Path)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "subtitle not found"})
		return
	}
	// GBK subtitles are transcoded to UTF-8; already-UTF-8 passes through.
	// The {file} extension and ?Format=/?format= are advisory: a request
	// for another format (or Infuse's empty Stream./Stream) gets the
	// original format with its correct Content-Type, never mislabeled.
	if !utf8.Valid(data) {
		if decoded, _, err := transform.Bytes(simplifiedchinese.GBK.NewDecoder(), data); err == nil {
			data = decoded
		}
	}
	ct := "text/plain; charset=utf-8"
	switch sub.Format {
	case "srt":
		ct = "application/x-subrip; charset=utf-8"
	case "ass", "ssa":
		ct = "text/x-ssa; charset=utf-8"
	case "vtt":
		ct = "text/vtt; charset=utf-8"
	}
	sum := sha256.Sum256(data)
	etag := `"` + hex.EncodeToString(sum[:8]) + `"`
	w.Header().Set("Content-Type", ct)
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "private")
	if match := r.Header.Get("If-None-Match"); match == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	var modTime time.Time
	if info, err := os.Stat(sub.Path); err == nil {
		modTime = info.ModTime()
	}
	http.ServeContent(w, r, "Stream."+sub.Format, modTime, bytes.NewReader(data))
}

type embySessionReport struct {
	ItemId        string `json:"ItemId"`
	MediaSourceId string `json:"MediaSourceId"`
	PositionTicks int64  `json:"PositionTicks"`
	PlaySessionId string `json:"PlaySessionId"`
	IsPaused      bool   `json:"IsPaused"`
}

// embySessionReport handles Playing (mode 1), Progress (0) and Stopped (2).
func (s *server) embySessionReport(w http.ResponseWriter, r *http.Request, mode int) {
	var req embySessionReport
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	user := currentUser(r)
	itemID, err := strconv.ParseInt(req.ItemId, 10, 64)
	if err != nil || user == nil || user.ID == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !s.canSeeItem(user, itemID) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "item not found"})
		return
	}
	if mode == 1 && !user.CanPlayback() {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "playback not allowed"})
		return
	}
	sessionKey := req.PlaySessionId
	if sessionKey == "" {
		sessionKey = "item:" + req.ItemId
	}
	if mode == 1 {
		name := req.ItemId
		if detail, err := s.deps.Library.GetItem(itemID, user.ID); err == nil {
			name = detail.Name
		}
		if !s.deps.PlayState.Track(playstate.Entry{
			UserID: user.ID, UserName: user.Name, ItemID: itemID, ItemName: name, SessionID: sessionKey,
			PositionTicks: req.PositionTicks, Client: embyAuthField(r, "Client"),
			Device: embyAuthField(r, "Device"),
		}, user.MaxConcurrent) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "concurrent playback limit reached"})
			return
		}
		s.emit(activity.TypePlaybackStart, activity.SeverityInfo, user.Name,
			"item:"+strconv.FormatInt(itemID, 10),
			map[string]any{"item_id": itemID, "name": name, "user_id": user.ID,
				"client": embyAuthField(r, "Client")})
	}
	if mode == 0 {
		// Refresh the TTL so long playbacks aren't expired mid-stream;
		// registers the session if Playing was missed.
		s.deps.PlayState.Track(playstate.Entry{
			UserID: user.ID, UserName: user.Name, ItemID: itemID, SessionID: sessionKey,
			PositionTicks: req.PositionTicks, Paused: req.IsPaused,
			Client: embyAuthField(r, "Client"), Device: embyAuthField(r, "Device"),
		}, user.MaxConcurrent)
	}
	if mode == 2 {
		s.deps.PlayState.Untrack(user.ID, sessionKey)
		s.emit(activity.TypePlaybackStop, "", user.Name,
			"item:"+strconv.FormatInt(itemID, 10),
			map[string]any{"item_id": itemID, "user_id": user.ID,
				"position_ticks": req.PositionTicks})
	}
	var played *bool
	if mode == 2 && req.PositionTicks > 0 {
		if detail, err := s.deps.Library.GetItem(itemID, user.ID); err == nil {
			if rt := runtimeOf(detail, req.MediaSourceId); rt > 0 && req.PositionTicks*10 >= rt*9 {
				t := true
				played = &t
			}
		}
	}
	pos := req.PositionTicks
	if _, err := s.deps.Library.SetUserData(user.ID, itemID, played, nil, &pos); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// runtimeOf returns the runtime of the given media source, or the first
// known runtime among the item's files.
func runtimeOf(detail *library.ItemDetail, msid string) int64 {
	if fid, err := strconv.ParseInt(msid, 10, 64); err == nil {
		for _, f := range detail.Files {
			if f.ID == fid {
				if rt := library.RuntimeTicks(f); rt > 0 {
					return rt
				}
			}
		}
	}
	for _, f := range detail.Files {
		if rt := library.RuntimeTicks(f); rt > 0 {
			return rt
		}
	}
	return 0
}

func (s *server) embyMarkPlayed(w http.ResponseWriter, r *http.Request, played bool) {
	itemID, err := strconv.ParseInt(r.PathValue("itemId"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	user := currentUser(r)
	if user == nil || user.ID == 0 {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "login required"})
		return
	}
	if !s.requireVisibleItem(w, user, itemID) {
		return
	}
	if _, err := s.deps.Library.SetUserData(user.ID, itemID, &played, nil, nil); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) embyMarkFavorite(w http.ResponseWriter, r *http.Request, fav bool) {
	itemID, err := strconv.ParseInt(r.PathValue("itemId"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	user := currentUser(r)
	if user == nil || user.ID == 0 {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "login required"})
		return
	}
	if _, err := s.deps.Library.ItemLibraryID(itemID); err != nil || !s.canSeeItem(user, itemID) {
		// Not a visible item: maybe a Person (clients favorite people
		// through the same endpoint). Person favorites survive merges.
		visible, restricted := visibleFor(user)
		pid, _ := rawPersonID(itemID)
		if p, err := s.deps.Library.GetPerson(pid); err == nil && !p.Hidden &&
			s.deps.Library.PersonVisible(pid, visible, restricted) {
			if err := s.deps.Library.SetPersonFavorite(user.ID, pid, fav); err != nil {
				writeErr(w, err)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "item not found"})
		return
	}
	if _, err := s.deps.Library.SetUserData(user.ID, itemID, nil, &fav, nil); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) embyDeleteItem(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	if !s.requireVisibleItem(w, currentUser(r), id) {
		return
	}
	if libID, err := s.deps.Library.ItemLibraryID(id); err != nil || !currentUser(r).CanDeleteInLibrary(libID) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "deletion not allowed"})
		return
	}
	if err := s.deps.Library.DeleteItem(id, true); err != nil {
		writeErr(w, err)
		return
	}
	s.log.Info("item deep-deleted via emby api", "id", id)
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) deleteItem(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	if !s.requireVisibleItem(w, currentUser(r), id) {
		return
	}
	if libID, err := s.deps.Library.ItemLibraryID(id); err != nil || !currentUser(r).CanDeleteInLibrary(libID) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "deletion not allowed"})
		return
	}
	deep := r.URL.Query().Get("deep") == "1" || r.URL.Query().Get("deep") == "true"
	if err := s.deps.Library.DeleteItem(id, deep); err != nil {
		writeErr(w, err)
		return
	}
	s.log.Info("item deleted", "id", id, "deep", deep)
	s.emit(activity.TypeItemDeleted, "", actorName(r), "item:"+strconv.FormatInt(id, 10),
		map[string]any{"item_id": id, "deep": deep})
	writeJSON(w, http.StatusOK, map[string]any{"status": "deleted", "deep": deep})
}
