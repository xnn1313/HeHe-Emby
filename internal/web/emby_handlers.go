package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"hehe-emby/internal/auth"
	"hehe-emby/internal/library"
	"hehe-emby/internal/notify"
	"hehe-emby/internal/playstate"
)

// --- Emby-compatible API (M2 playback surface) ---

const embyServerID = "heheemby"

func embyUserDTO(u *auth.User) map[string]any {
	return map[string]any{
		"Id":                    strconv.FormatInt(u.ID, 10),
		"Name":                  u.Name,
		"ServerId":              embyServerID,
		"HasPassword":           true,
		"HasConfiguredPassword": true,
		"Policy":                map[string]any{"IsAdministrator": u.IsAdmin},
	}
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

func embyItemDTO(it library.Item, hasPrimary bool, ud *library.UserData) map[string]any {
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
	if it.SeasonNumber >= 0 {
		dto["ParentIndexNumber"] = it.SeasonNumber
	}
	if it.EpisodeNumber >= 0 {
		dto["IndexNumber"] = it.EpisodeNumber
	}
	if hasPrimary {
		dto["ImageTags"] = map[string]string{"Primary": "1"}
	}
	udDTO := map[string]any{"PlaybackPositionTicks": int64(0), "Played": false, "IsFavorite": false, "PlayCount": 0}
	if ud != nil {
		udDTO["PlaybackPositionTicks"] = ud.PositionTicks
		udDTO["Played"] = ud.Played
		udDTO["IsFavorite"] = ud.Favorite
	}
	dto["UserData"] = udDTO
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
	token, user, err := s.deps.Auth.Login(req.Username, pw, s.clientIP(r), r.UserAgent())
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid username or password"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"User":        embyUserDTO(user),
		"AccessToken": token,
		"ServerId":    embyServerID,
		"SessionInfo": map[string]any{
			"Id":       token[:min(16, len(token))],
			"UserId":   strconv.FormatInt(user.ID, 10),
			"UserName": user.Name,
			"ServerId": embyServerID,
		},
	})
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
	items := []map[string]any{}
	for _, l := range libs {
		ct := "mixed"
		switch l.Type {
		case "movie":
			ct = "movies"
		case "series":
			ct = "tvshows"
		}
		items = append(items, map[string]any{
			"Id":             "lib-" + strconv.FormatInt(l.ID, 10),
			"Name":           l.Name,
			"Type":           "CollectionFolder",
			"CollectionType": ct,
			"ServerId":       embyServerID,
			"IsFolder":       true,
			"ChildCount":     l.ItemCount,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"Items": items, "TotalRecordCount": len(items)})
}

func (s *server) embyItems(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	var userID int64
	if user != nil {
		userID = user.ID
	}
	q := r.URL.Query()
	parentID := q.Get("ParentId")
	limit, _ := strconv.Atoi(q.Get("Limit"))
	start, _ := strconv.Atoi(q.Get("StartIndex"))

	// Children of a series/season.
	if parentID != "" && !strings.HasPrefix(parentID, "lib-") {
		pid, err := strconv.ParseInt(parentID, 10, 64)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad ParentId"})
			return
		}
		detail, err := s.deps.Library.GetItem(pid, userID)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "item not found"})
			return
		}
		items := []map[string]any{}
		for _, c := range detail.Children {
			var ud *library.UserData
			if cd, err := s.deps.Library.GetItem(c.ID, userID); err == nil {
				ud = cd.UserData
			}
			hasPrimary := false
			if _, err := s.deps.Library.ImagePath(c.ID, "Primary"); err == nil {
				hasPrimary = true
			}
			items = append(items, embyItemDTO(c, hasPrimary, ud))
		}
		writeJSON(w, http.StatusOK, map[string]any{"Items": items, "TotalRecordCount": len(items)})
		return
	}

	lq := library.ListQuery{Search: q.Get("SearchTerm"), Limit: limit, Offset: start, UserID: userID}
	if strings.HasPrefix(parentID, "lib-") {
		lq.LibraryID, _ = strconv.ParseInt(strings.TrimPrefix(parentID, "lib-"), 10, 64)
	}
	if types := q.Get("IncludeItemTypes"); types != "" {
		first := strings.ToLower(strings.Split(types, ",")[0])
		if first == "movie" || first == "series" || first == "season" || first == "episode" {
			lq.Type = first
		}
	}
	summaries, total, err := s.deps.Library.ListItems(lq)
	if err != nil {
		writeErr(w, err)
		return
	}
	items := []map[string]any{}
	for _, sum := range summaries {
		items = append(items, embyItemDTO(sum.Item, sum.HasPrimary, sum.UserData))
	}
	writeJSON(w, http.StatusOK, map[string]any{"Items": items, "TotalRecordCount": total})
}

func (s *server) embyResumeItems(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	var userID int64
	if user != nil {
		userID = user.ID
	}
	summaries, _, err := s.deps.Library.ListItems(library.ListQuery{Limit: 500, UserID: userID})
	if err != nil {
		writeErr(w, err)
		return
	}
	items := []map[string]any{}
	for _, sum := range summaries {
		if sum.UserData != nil && sum.UserData.PositionTicks > 0 && !sum.UserData.Played {
			items = append(items, embyItemDTO(sum.Item, sum.HasPrimary, sum.UserData))
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"Items": items, "TotalRecordCount": len(items)})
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
	detail, err := s.deps.Library.GetItem(id, userID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "item not found"})
		return
	}
	hasPrimary := false
	for _, t := range detail.Images {
		if t == "Primary" {
			hasPrimary = true
		}
	}
	dto := embyItemDTO(detail.Item, hasPrimary, detail.UserData)
	genres := []string{}
	studios := []map[string]any{}
	for _, t := range detail.Tags {
		if t.Kind == "genre" {
			genres = append(genres, t.Name)
		}
		if t.Kind == "studio" {
			studios = append(studios, map[string]any{"Name": t.Name})
		}
	}
	dto["Genres"] = genres
	dto["Studios"] = studios
	if detail.Rating > 0 {
		dto["CommunityRating"] = detail.Rating
	}
	if detail.DoubanRating > 0 {
		dto["CriticRating"] = detail.DoubanRating
	}
	people := []map[string]any{}
	for _, p := range detail.People {
		people = append(people, map[string]any{"Id": strconv.FormatInt(p.ID, 10), "Name": p.Name, "Role": p.Character, "Type": p.Role})
	}
	dto["People"] = people
	if len(detail.Files) > 0 {
		dto["RunTimeTicks"] = library.RuntimeTicks(detail.Files[0])
		dto["MediaSources"] = s.embyMediaSources(detail)
	}
	writeJSON(w, http.StatusOK, dto)
}

func (s *server) embyMediaSources(detail *library.ItemDetail) []map[string]any {
	out := []map[string]any{}
	for _, f := range detail.Files {
		protocol := "File"
		path := f.Path
		if f.IsStrm && strings.HasPrefix(f.StrmTarget, "http") {
			protocol = "Http"
			path = f.StrmTarget
		}
		streams := []map[string]any{
			{"Type": "Video", "Index": 0, "Codec": library.ContainerOf(f.Path)},
		}
		idx := 1
		for _, sub := range library.SubtitlesForFile(f.Path) {
			streams = append(streams, map[string]any{
				"Type":           "Subtitle",
				"Index":          idx,
				"Codec":          sub.Format,
				"Language":       sub.Language,
				"IsExternal":     true,
				"DeliveryMethod": "External",
				"Path":           sub.Path,
			})
			idx++
		}
		out = append(out, map[string]any{
			"Id":                   strconv.FormatInt(f.ID, 10),
			"Path":                 path,
			"Protocol":             protocol,
			"Container":            library.ContainerOf(f.Path),
			"Size":                 f.Size,
			"Bitrate":              f.Bitrate,
			"RunTimeTicks":         library.RuntimeTicks(f),
			"SupportsDirectPlay":   true,
			"SupportsDirectStream": true,
			"SupportsTranscoding":  false,
			"MediaStreams":         streams,
			"Chapters":             s.embyChapters(detail.ID, f),
		})
	}
	return out
}

// embyChapters merges ffprobe chapters with intro/credits markers.
func (s *server) embyChapters(itemID int64, f library.ItemFile) []map[string]any {
	out := []map[string]any{}
	for _, ch := range library.Chapters(f) {
		out = append(out, map[string]any{
			"StartPositionTicks": ch.StartTicks,
			"Name":               ch.Name,
		})
	}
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
	return out
}

func (s *server) embyPlaybackInfo(w http.ResponseWriter, r *http.Request) {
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
	detail, err := s.deps.Library.GetItem(id, userID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "item not found"})
		return
	}
	if len(detail.Files) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no playable files"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"MediaSources":  s.embyMediaSources(detail),
		"PlaySessionId": fmt.Sprintf("hehe-%d", id),
	})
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
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "file not available: " + servePath})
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
	http.ServeContent(w, r, filepath.Base(servePath), info.ModTime(), f)
}

func (s *server) embySubtitle(w http.ResponseWriter, r *http.Request) {
	msid, err := strconv.ParseInt(r.PathValue("msid"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad media source id"})
		return
	}
	idx, err := strconv.Atoi(r.PathValue("idx"))
	if err != nil || idx < 1 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad subtitle index"})
		return
	}
	file, err := s.deps.Library.FileByID(msid)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "media source not found"})
		return
	}
	subs := library.SubtitlesForFile(file.Path)
	if idx-1 >= len(subs) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "subtitle not found"})
		return
	}
	http.ServeFile(w, r, subs[idx-1].Path)
}

type embySessionReport struct {
	ItemId        string `json:"ItemId"`
	MediaSourceId string `json:"MediaSourceId"`
	PositionTicks int64  `json:"PositionTicks"`
	PlaySessionId string `json:"PlaySessionId"`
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
		}, user.MaxConcurrent) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "concurrent playback limit reached"})
			return
		}
		if s.deps.Notify != nil {
			s.deps.Notify.Notify(notify.EventPlaybackStart, "开始播放", user.Name+" 正在播放 "+name)
		}
	}
	if mode == 2 {
		s.deps.PlayState.Untrack(user.ID, sessionKey)
		if s.deps.Notify != nil {
			s.deps.Notify.Notify(notify.EventPlaybackStop, "播放结束", user.Name+" 停止播放 "+req.ItemId)
		}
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
	deep := r.URL.Query().Get("deep") == "1" || r.URL.Query().Get("deep") == "true"
	if err := s.deps.Library.DeleteItem(id, deep); err != nil {
		writeErr(w, err)
		return
	}
	s.log.Info("item deleted", "id", id, "deep", deep)
	writeJSON(w, http.StatusOK, map[string]any{"status": "deleted", "deep": deep})
}
