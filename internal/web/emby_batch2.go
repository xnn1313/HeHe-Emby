package web

import (
	"encoding/json"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"

	"hehe-emby/internal/library"
)

// --- Batch 2 protocol alignment: parameter parsing + missing routes ---

// getParam reads a query parameter case-insensitively (clients vary:
// ParentId / parentid / ParentID all occur in the wild).
func getParam(q url.Values, name string) string {
	if v := q.Get(name); v != "" {
		return v
	}
	for k, vs := range q {
		if strings.EqualFold(k, name) && len(vs) > 0 {
			return vs[0]
		}
	}
	return ""
}

func parseBoolParam(v string) *bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "true", "1", "yes":
		t := true
		return &t
	case "false", "0", "no":
		f := false
		return &f
	}
	return nil
}

func parseIDList(v string) []int64 {
	var out []int64
	for _, part := range strings.Split(v, ",") {
		if id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64); err == nil && id > 0 {
			out = append(out, id)
		}
	}
	return out
}

// embyProviderIds renders a person's external ids with Emby provider
// casing (Tmdb/Imdb/Tvdb/Douban/...). Returns nil when the person has
// no external ids, so DTOs omit ProviderIds entirely.
func embyProviderIds(p library.Person) map[string]string {
	ids := library.NormalizeProviderIDs(p.ProviderIDs)
	if ids == nil {
		ids = map[string]string{}
	}
	if p.TmdbID != "" {
		ids["tmdb"] = p.TmdbID
	}
	if p.ImdbID != "" {
		ids["imdb"] = strings.ToLower(p.ImdbID)
	}
	return embyProviderIdsMap(ids)
}

// embyProviderIdsMap renders an external-id set with Emby provider
// casing (Tmdb/Imdb/Tvdb/Douban/...), string values, IMDb nm/tt
// prefix preserved (lowercase). Nil when empty so DTOs omit the key.
func embyProviderIdsMap(ids map[string]string) map[string]string {
	ids = library.NormalizeProviderIDs(ids)
	if len(ids) == 0 {
		return nil
	}
	casing := map[string]string{
		"tmdb": "Tmdb", "imdb": "Imdb", "tvdb": "Tvdb", "douban": "Douban",
		"wikidata": "Wikidata", "facebook": "Facebook",
		"instagram": "Instagram", "twitter": "Twitter",
	}
	out := make(map[string]string, len(ids))
	for k, v := range ids {
		name, ok := casing[k]
		if !ok {
			name = strings.ToUpper(k[:1]) + k[1:]
		}
		out[name] = v
	}
	return out
}

// parseAnyProviderIDEquals reads Emby's AnyProviderIdEquals
// (imdb.nm0000206,tmdb.123; comma multi-value, any match wins).
func parseAnyProviderIDEquals(q url.Values) []library.ProviderIDRef {
	return library.ParseAnyProviderIDEquals(getParam(q, "AnyProviderIdEquals"))
}

// parseProviderIDsParam parses an external-id filter in any of the
// accepted spellings (batch 5a; Emby has no standard Persons
// external-id parameter, so all of these are supported and ANDed):
//   - dedicated params: TmdbId=11, ImdbId=nm0000206 (prefix selects
//     which params are read: "" for Persons, "Person" for Items)
//   - ProviderIds=Tmdb:11,Imdb:nm0000206 (comma/semicolon separated
//     key:value or key=value pairs; "PersonProviderIds" on Items)
//   - ProviderIds={"Tmdb":"11"} (JSON object)
func parseProviderIDsParam(q url.Values, prefix string) map[string]string {
	out := map[string]string{}
	if v := getParam(q, prefix+"TmdbId"); v != "" {
		out["tmdb"] = v
	}
	if v := getParam(q, prefix+"ImdbId"); v != "" {
		out["imdb"] = v
	}
	raw := strings.TrimSpace(getParam(q, prefix+"ProviderIds"))
	if raw == "" {
		raw = strings.TrimSpace(getParam(q, prefix+"ProviderId"))
	}
	if strings.HasPrefix(raw, "{") {
		var m map[string]string
		if err := json.Unmarshal([]byte(raw), &m); err == nil {
			for k, v := range m {
				out[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
			}
		}
	} else if raw != "" {
		for _, part := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ';' }) {
			kv := strings.SplitN(part, ":", 2)
			if len(kv) != 2 {
				kv = strings.SplitN(part, "=", 2)
			}
			if len(kv) == 2 {
				out[strings.ToLower(strings.TrimSpace(kv[0]))] = strings.TrimSpace(kv[1])
			}
		}
	}
	return library.NormalizeProviderIDs(out)
}

func parseIntList(v string) []int {
	var out []int
	for _, part := range strings.Split(v, ",") {
		if n, err := strconv.Atoi(strings.TrimSpace(part)); err == nil && n > 0 {
			out = append(out, n)
		}
	}
	return out
}

func parseNameList(v string) []string {
	var out []string
	for _, part := range strings.Split(v, "|") { // Emby joins names with |
		for _, p2 := range strings.Split(part, ",") {
			if p2 = strings.TrimSpace(p2); p2 != "" {
				out = append(out, p2)
			}
		}
	}
	return out
}

// clampLimit: Limit>500 clamps to 500 (never resets to a smaller page).
func clampLimit(v string, def int) int {
	limit, _ := strconv.Atoi(v)
	if limit <= 0 {
		return def
	}
	if limit > 500 {
		return 500
	}
	return limit
}

// checkUserScope verifies a path/query user id matches the caller
// (admins and API keys may act for any user). Writes 403 and returns
// false on mismatch.
func (s *server) checkUserScope(w http.ResponseWriter, r *http.Request, rawID string) bool {
	if rawID == "" || strings.EqualFold(rawID, "Me") {
		return true
	}
	uid, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad user id"})
		return false
	}
	user := currentUser(r)
	if user == nil || (user.APIKeyScope == "" && !user.IsAdmin && user.ID != uid) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "user mismatch"})
		return false
	}
	return true
}

// scopedUserID resolves whose user_data to read: explicit UserId when
// allowed, else the caller.
func scopedUserID(r *http.Request, rawID string) int64 {
	user := currentUser(r)
	if rawID != "" && !strings.EqualFold(rawID, "Me") {
		if uid, err := strconv.ParseInt(rawID, 10, 64); err == nil {
			if user != nil && (user.IsAdmin || user.APIKeyScope != "") {
				return uid
			}
			if user != nil && user.ID == uid {
				return uid
			}
		}
	}
	if user != nil {
		return user.ID
	}
	return 0
}

// parseItemsQuery builds a ListQuery from Emby Items parameters.
func parseItemsQuery(r *http.Request, userID int64) library.ListQuery {
	q := r.URL.Query()
	lq := library.ListQuery{
		Search: getParam(q, "SearchTerm"),
		Limit:  clampLimit(getParam(q, "Limit"), 100),
		UserID: userID,
	}
	if getParam(q, "Limit") == "0" {
		lq.Limit = -1 // Limit=0: count only, empty Items
	}
	lq.IDs = parseIDList(getParam(q, "Ids"))
	lq.NamePrefix = getParam(q, "NameStartsWith")
	if v := getParam(q, "MinCommunityRating"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			lq.RatingMin = f
		}
	}
	lq.Offset, _ = strconv.Atoi(getParam(q, "StartIndex"))
	if lq.Offset < 0 {
		lq.Offset = 0
	}
	parentID := getParam(q, "ParentId")
	if strings.HasPrefix(parentID, "lib-") {
		lq.LibraryID, _ = strconv.ParseInt(strings.TrimPrefix(parentID, "lib-"), 10, 64)
	} else if parentID != "" {
		lq.ParentID, _ = strconv.ParseInt(parentID, 10, 64)
	}
	if b := parseBoolParam(getParam(q, "Recursive")); b != nil && *b {
		lq.Recursive = true
	}
	// IncludeItemTypes: multi-value, Emby type names.
	if types := getParam(q, "IncludeItemTypes"); types != "" {
		for _, t := range strings.Split(types, ",") {
			switch strings.ToLower(strings.TrimSpace(t)) {
			case "movie":
				lq.Types = append(lq.Types, "movie")
			case "series":
				lq.Types = append(lq.Types, "series")
			case "season":
				lq.Types = append(lq.Types, "season")
			case "episode":
				lq.Types = append(lq.Types, "episode")
			case "person":
				lq.Types = append(lq.Types, "person")
			}
		}
		if len(lq.Types) == 0 {
			lq.Types = []string{"__none__"} // asked for types we don't have
		}
	}
	if types := getParam(q, "ExcludeItemTypes"); types != "" {
		for _, t := range strings.Split(types, ",") {
			switch strings.ToLower(strings.TrimSpace(t)) {
			case "movie", "series", "season", "episode":
				lq.ExcludeTypes = append(lq.ExcludeTypes, strings.ToLower(strings.TrimSpace(t)))
			}
		}
	}
	// Filters + explicit flags.
	for _, f := range strings.Split(getParam(q, "Filters"), ",") {
		switch strings.ToLower(strings.TrimSpace(f)) {
		case "isplayed":
			t := true
			lq.IsPlayed = &t
		case "isunplayed":
			f2 := false
			lq.IsPlayed = &f2
		case "isfavorite":
			t := true
			lq.IsFavorite = &t
		case "isresumable":
			lq.IsResumable = true
		}
	}
	if b := parseBoolParam(getParam(q, "IsPlayed")); b != nil {
		lq.IsPlayed = b
	}
	if b := parseBoolParam(getParam(q, "IsFavorite")); b != nil {
		lq.IsFavorite = b
	}
	if b := parseBoolParam(getParam(q, "IsResumable")); b != nil && *b {
		lq.IsResumable = true
	}
	lq.GenreIDs = parseIDList(getParam(q, "GenreIds"))
	if len(lq.GenreIDs) == 0 {
		lq.GenreIDs = parseIDList(getParam(q, "GenreId"))
	}
	// StudioIds share the tags table with genres.
	lq.GenreIDs = append(lq.GenreIDs, parseIDList(getParam(q, "StudioIds"))...)
	lq.PersonIDs = parseIDList(getParam(q, "PersonIds"))
	if len(lq.PersonIDs) == 0 {
		lq.PersonIDs = parseIDList(getParam(q, "PersonId"))
	}
	for i, id := range lq.PersonIDs {
		lq.PersonIDs[i], _ = rawPersonID(id)
	}
	lq.Years = parseIntList(getParam(q, "Years"))
	if len(lq.Years) == 0 {
		lq.Years = parseIntList(getParam(q, "Year"))
	}
	lq.GenreNames = parseNameList(getParam(q, "Genres"))
	if len(lq.GenreNames) == 0 {
		lq.GenreNames = parseNameList(getParam(q, "Genre"))
	}
	lq.PersonNames = parseNameList(getParam(q, "Person"))
	if len(lq.PersonNames) == 0 {
		lq.PersonNames = parseNameList(getParam(q, "Persons"))
	}
	// Items linked to a person by external id:
	// ?PersonTmdbId=11 / ?PersonImdbId=nm... / ?PersonProviderIds=Tmdb:11
	lq.PersonProviderIDs = parseProviderIDsParam(q, "Person")
	lq.AnyProviderIDs = parseAnyProviderIDEquals(q)
	if studio := getParam(q, "Studios"); studio != "" {
		lq.Studio = parseNameList(studio)[0]
	}
	// SortBy (first value wins) + SortOrder.
	sortBy := strings.ToLower(strings.TrimSpace(strings.Split(getParam(q, "SortBy"), ",")[0]))
	switch sortBy {
	case "sortname", "name":
		lq.Sort = "name"
	case "datecreated", "dateadded":
		lq.Sort = "created"
	case "premieredate", "releasedate":
		lq.Sort = "premiere"
	case "productionyear", "year":
		lq.Sort = "year"
	case "communityrating", "criticrating", "rating":
		lq.Sort = "rating"
	case "dateplayed", "datelastplayed":
		lq.Sort = "dateplayed"
	case "random":
		lq.Sort = "random"
	case "indexnumber":
		lq.Sort = "episode"
	}
	switch strings.ToLower(getParam(q, "SortOrder")) {
	case "descending", "desc":
		t := true
		lq.SortDesc = &t
	case "ascending", "asc":
		f := false
		lq.SortDesc = &f
	}
	return lq
}

// --- missing-route handlers (correctly shaped, wired where data exists) ---

func (s *server) embyUsersPublic(w http.ResponseWriter, r *http.Request) {
	users, err := s.deps.Auth.ListUsers()
	if err != nil {
		writeErr(w, err)
		return
	}
	out := []map[string]any{}
	for i := range users {
		if users[i].Disabled || users[i].IsHidden {
			continue
		}
		entry := map[string]any{
			"Id":                    strconv.FormatInt(users[i].ID, 10),
			"Name":                  users[i].Name,
			"ServerId":              embyServerID,
			"HasPassword":           true,
			"HasConfiguredPassword": true,
		}
		if users[i].HasAvatar && users[i].AvatarTag != "" {
			entry["PrimaryImageTag"] = users[i].AvatarTag
		}
		out = append(out, entry)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *server) embySystemPing(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write([]byte(s.deps.ServerName))
}

func (s *server) embySearchHints(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	term := getParam(q, "SearchTerm")
	if term == "" {
		term = getParam(q, "q")
	}
	if !s.checkUserScope(w, r, getParam(q, "UserId")) {
		return
	}
	userID := scopedUserID(r, getParam(q, "UserId"))
	limit := clampLimit(getParam(q, "Limit"), 20)
	hints := []map[string]any{}
	if strings.TrimSpace(term) != "" {
		lq := parseItemsQuery(r, userID)
		restrictQuery(&lq, currentUser(r))
		lq.Search = term
		lq.Limit = limit
		if len(lq.Types) == 0 {
			lq.Types = []string{"movie", "series", "episode"}
		}
		if summaries, _, err := s.deps.Library.ListItems(lq); err == nil {
			for _, sum := range summaries {
				hint := map[string]any{
					"Id":             strconv.FormatInt(sum.ID, 10),
					"ItemId":         strconv.FormatInt(sum.ID, 10),
					"ServerId":       embyServerID,
					"Name":           sum.Name,
					"Type":           embyType(sum.Type),
					"MediaType":      "Video",
					"ProductionYear": sum.Year,
					"RunTimeTicks":   sum.RunTimeTicks,
				}
				if sum.OriginalName != "" {
					hint["OriginalTitle"] = sum.OriginalName
				}
				if tag := sum.ImageTags["Primary"]; tag != "" {
					hint["PrimaryImageTag"] = tag
				}
				if sum.SeriesName != "" {
					hint["Series"] = sum.SeriesName
				}
				hints = append(hints, hint)
			}
		}
		// People hints unless IncludeItemTypes restricted them away.
		visible, restricted := visibleFor(currentUser(r))
		wantPeople := true
		if types := getParam(q, "IncludeItemTypes"); types != "" {
			wantPeople = false
			for _, t := range strings.Split(types, ",") {
				if strings.EqualFold(strings.TrimSpace(t), "Person") {
					wantPeople = true
				}
			}
		}
		if wantPeople {
			if people, _, err := s.deps.Library.PeopleListVisible(0, term, limit, 0, visible, restricted); err == nil {
				for _, p := range people {
					hint := map[string]any{
						"Id":       strconv.FormatInt(personEmbyID(p.ID), 10),
						"ItemId":   strconv.FormatInt(personEmbyID(p.ID), 10),
						"ServerId": embyServerID,
						"Name":     p.Name,
						"Type":     "Person",
					}
					if p.HasImage {
						hint["PrimaryImageTag"] = personImageTag(p)
					}
					if ids := embyProviderIds(p); ids != nil {
						hint["ProviderIds"] = ids
					}
					hints = append(hints, hint)
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"SearchHints": hints, "TotalRecordCount": len(hints)})
}

func displayPrefsDefault(id, client string) map[string]any {
	return map[string]any{
		"Id":                 id,
		"Client":             client,
		"SortBy":             "SortName",
		"IndexBy":            "",
		"RememberIndexing":   false,
		"PrimaryImageHeight": 250,
		"PrimaryImageWidth":  250,
		"CustomPrefs":        map[string]any{},
		"ScrollDirection":    "Horizontal",
		"ShowBackdrop":       true,
		"RememberSorting":    false,
		"SortOrder":          "Ascending",
		"ShowSidebar":        false,
	}
}

func (s *server) embyDisplayPreferences(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	q := r.URL.Query()
	if !s.checkUserScope(w, r, getParam(q, "UserId")) {
		return
	}
	userID := scopedUserID(r, getParam(q, "UserId"))
	client := getParam(q, "Client")
	if r.Method == http.MethodPost {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
			return
		}
		if userID > 0 {
			if err := s.deps.Auth.SetDisplayPrefs(userID, id, client, body); err != nil {
				writeErr(w, err)
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	out := displayPrefsDefault(id, client)
	if userID > 0 {
		if stored, err := s.deps.Auth.GetDisplayPrefs(userID, id, client); err == nil {
			for k, v := range stored {
				out[k] = v
			}
		}
	}
	out["Id"] = id
	out["Client"] = client
	writeJSON(w, http.StatusOK, out)
}

func (s *server) embyBrandingConfiguration(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"LoginDisclaimer":      "",
		"CustomCss":            "",
		"SplashscreenEnabled":  false,
		"AllowCustomCss":       false,
		"AllowLoginDisclaimer": false,
	})
}

func (s *server) embyBrandingCss(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.Write([]byte(""))
}

func (s *server) embySessions(w http.ResponseWriter, r *http.Request) {
	out := []map[string]any{}
	for _, e := range s.deps.PlayState.All() {
		out = append(out, map[string]any{
			"Id":                    e.SessionID,
			"UserId":                strconv.FormatInt(e.UserID, 10),
			"UserName":              e.UserName,
			"Client":                "",
			"DeviceName":            "",
			"DeviceId":              "",
			"ApplicationVersion":    "",
			"RemoteEndPoint":        "",
			"ServerId":              embyServerID,
			"LastActivityDate":      embyTime(e.LastSeen.Unix()),
			"LastPlaybackCheckIn":   embyTime(e.LastSeen.Unix()),
			"IsActive":              true,
			"SupportsRemoteControl": false,
			"PlayableMediaTypes":    []string{"Video"},
			"SupportedCommands":     []string{},
			"NowPlayingItem": map[string]any{
				"Id":   strconv.FormatInt(e.ItemID, 10),
				"Name": e.ItemName,
				"Type": "Movie",
			},
			"PlayState": map[string]any{
				"PositionTicks": int64(0),
				"CanSeek":       true,
				"IsPaused":      false,
				"IsMuted":       false,
				"PlayMethod":    "DirectPlay",
				"RepeatMode":    "RepeatNone",
				"PlaybackOrder": "Default",
			},
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *server) embySessionsCapabilities(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) embyTagList(kind, embyTyp string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		var libID int64
		if parentID := getParam(q, "ParentId"); strings.HasPrefix(parentID, "lib-") {
			libID, _ = strconv.ParseInt(strings.TrimPrefix(parentID, "lib-"), 10, 64)
		}
		visible, restricted := visibleFor(currentUser(r))
		if libID > 0 && !canSeeLibrary(currentUser(r), libID) {
			writeJSON(w, http.StatusOK, map[string]any{"Items": []map[string]any{}, "TotalRecordCount": 0, "StartIndex": 0})
			return
		}
		tags, counts, err := s.deps.Library.TagListVisible(kind, libID, visible, restricted)
		if err != nil {
			writeErr(w, err)
			return
		}
		items := []map[string]any{}
		for i, t := range tags {
			items = append(items, map[string]any{
				"Id":                 strconv.FormatInt(t.ID, 10),
				"Name":               t.Name,
				"Type":               embyTyp,
				"ServerId":           embyServerID,
				"IsFolder":           false,
				"ChildCount":         counts[i],
				"RecursiveItemCount": counts[i],
				"ImageTags":          map[string]string{},
				"BackdropImageTags":  []string{},
				"UserData":           embyUserDataDTO(nil),
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{"Items": items, "TotalRecordCount": len(items), "StartIndex": 0})
	}
}

func (s *server) embyPersons(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var libID int64
	if parentID := getParam(q, "ParentId"); strings.HasPrefix(parentID, "lib-") {
		libID, _ = strconv.ParseInt(strings.TrimPrefix(parentID, "lib-"), 10, 64)
	}
	limit := clampLimit(getParam(q, "Limit"), 100)
	offset, _ := strconv.Atoi(getParam(q, "StartIndex"))
	visible, restricted := visibleFor(currentUser(r))
	if libID > 0 && !canSeeLibrary(currentUser(r), libID) {
		writeJSON(w, http.StatusOK, map[string]any{"Items": []map[string]any{}, "TotalRecordCount": 0, "StartIndex": offset})
		return
	}
	// External-id filters: ?TmdbId= / ?ImdbId= / ?ProviderIds=Tmdb:11
	// (AND) and Emby ?AnyProviderIdEquals=imdb.nm...,tmdb.123 (OR).
	people, total, err := s.deps.Library.PeopleListFilteredVisible(libID, getParam(q, "SearchTerm"),
		parseProviderIDsParam(q, ""), parseAnyProviderIDEquals(q), limit, offset, visible, restricted)
	if err != nil {
		writeErr(w, err)
		return
	}
	var userID int64
	if u := currentUser(r); u != nil {
		userID = u.ID
	}
	items := []map[string]any{}
	for _, p := range people {
		items = append(items, s.personDTO(p, userID))
	}
	writeJSON(w, http.StatusOK, map[string]any{"Items": items, "TotalRecordCount": total, "StartIndex": offset})
}

// personDTO renders a Person BaseItemDto: PremiereDate=birthday,
// EndDate=deathday, ProductionLocations=[place of birth] (Emby form),
// ProviderIds with Emby casing, favorite in UserData.
func (s *server) personDTO(p library.Person, userID int64) map[string]any {
	ud := &library.UserData{Favorite: s.deps.Library.PersonFavorite(userID, p.ID)}
	dto := map[string]any{
		"Id":                strconv.FormatInt(personEmbyID(p.ID), 10),
		"Name":              p.Name,
		"Type":              "Person",
		"ServerId":          embyServerID,
		"IsFolder":          false,
		"ImageTags":         map[string]string{},
		"BackdropImageTags": []string{},
		"UserData":          embyUserDataDTO(ud),
	}
	if ids := embyProviderIds(p); ids != nil {
		dto["ProviderIds"] = ids
	}
	if pd := embyPremiereDate(p.Birthday); pd != "" {
		dto["PremiereDate"] = pd
	}
	if ed := embyPremiereDate(p.Deathday); ed != "" {
		dto["EndDate"] = ed
	}
	if p.PlaceOfBirth != "" {
		dto["ProductionLocations"] = []string{p.PlaceOfBirth}
	}
	if p.HasImage {
		dto["PrimaryImageTag"] = personImageTag(p)
		dto["ImageTags"] = map[string]string{"Primary": personImageTag(p)}
	}
	return dto
}

func (s *server) embyPersonDetail(w http.ResponseWriter, r *http.Request) {
	raw := r.PathValue("id")
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		// Persons/{Name}: exact-name lookup.
		visible, restricted := visibleFor(currentUser(r))
		people, _, perr := s.deps.Library.PeopleListVisible(0, raw, 500, 0, visible, restricted)
		if perr == nil {
			for _, p := range people {
				if strings.EqualFold(p.Name, raw) {
					var uid int64
					if u := currentUser(r); u != nil {
						uid = u.ID
					}
					writeJSON(w, http.StatusOK, s.personDTO(p, uid))
					return
				}
			}
		}
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "person not found"})
		return
	}
	id, _ = rawPersonID(id)
	visible, restricted := visibleFor(currentUser(r))
	if !s.deps.Library.PersonVisible(id, visible, restricted) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "person not found"})
		return
	}
	p, err := s.deps.Library.GetPerson(id)
	if err != nil || p.Hidden {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "person not found"})
		return
	}
	var uid int64
	if u := currentUser(r); u != nil {
		uid = u.ID
	}
	writeJSON(w, http.StatusOK, s.personDTO(*p, uid))
}

// embyUserDataWrite handles POST/DELETE /Users/{id}/Items/{itemId}/UserData.
func (s *server) embyUserDataWrite(w http.ResponseWriter, r *http.Request) {
	if !s.checkUserScope(w, r, r.PathValue("id")) {
		return
	}
	itemID, err := strconv.ParseInt(r.PathValue("itemId"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	userID := scopedUserID(r, r.PathValue("id"))
	if userID == 0 {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "login required"})
		return
	}
	var played, fav *bool
	var pos *int64
	if r.Method == http.MethodDelete {
		f, z := false, int64(0)
		played, fav, pos = &f, &f, &z
	} else {
		var req struct {
			Played                *bool  `json:"Played"`
			IsFavorite            *bool  `json:"IsFavorite"`
			PlaybackPositionTicks *int64 `json:"PlaybackPositionTicks"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
			return
		}
		played, fav, pos = req.Played, req.IsFavorite, req.PlaybackPositionTicks
	}
	if !s.requireVisibleItem(w, currentUser(r), itemID) {
		return
	}
	ud, err := s.deps.Library.SetUserData(userID, itemID, played, fav, pos)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, embyUserDataDTO(ud))
}

func (s *server) embyVirtualFolders(w http.ResponseWriter, r *http.Request) {
	out, err := s.virtualFoldersOut()
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// embyVirtualFoldersQuery is the QueryResult-wrapped form MoviePilot
// reads (Library/VirtualFolders/Query -> Items[].LibraryOptions.PathInfos).
func (s *server) embyVirtualFoldersQuery(w http.ResponseWriter, r *http.Request) {
	out, err := s.virtualFoldersOut()
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"Items":            out,
		"TotalRecordCount": len(out),
	})
}

// embySelectableMediaFolders serves Library/SelectableMediaFolders in
// Emby's MediaFolderInfo shape; MoviePilot matches refresh targets
// against SubFolders[].Path and refreshes the owning folder Id.
func (s *server) embySelectableMediaFolders(w http.ResponseWriter, r *http.Request) {
	libs, err := s.deps.Library.ListLibraries()
	if err != nil {
		writeErr(w, err)
		return
	}
	out := []map[string]any{}
	for _, l := range libs {
		if l.Type == "dynamic" || len(l.Paths) == 0 {
			continue
		}
		subs := []map[string]any{}
		for i, p := range l.Paths {
			subs = append(subs, map[string]any{
				"Name": filepath.Base(strings.TrimSuffix(p, "/")),
				"Id":   "lib-" + strconv.FormatInt(l.ID, 10) + "-" + strconv.Itoa(i),
				"Path": p,
			})
		}
		out = append(out, map[string]any{
			"Name":       l.Name,
			"Id":         "lib-" + strconv.FormatInt(l.ID, 10),
			"SubFolders": subs,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *server) virtualFoldersOut() ([]map[string]any, error) {
	libs, err := s.deps.Library.ListLibraries()
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	for _, l := range libs {
		collectionType := ""
		switch l.Type {
		case "movie":
			collectionType = "movies"
		case "series":
			collectionType = "tvshows"
		}
		out = append(out, map[string]any{
			"Name":           l.Name,
			"ItemId":         "lib-" + strconv.FormatInt(l.ID, 10),
			"CollectionType": collectionType,
			"Locations":      l.Paths,
			// Read-only projection of the library options (batch 2);
			// never written back from the Emby surface.
			"LibraryOptions": libraryOptionsProjection(l),
		})
	}
	return out, nil
}

// libraryOptionsProjection maps library options onto the 9 Emby
// VirtualFolders LibraryOptions fields we can faithfully project:
//
//	PreferredMetadataLanguage <- effective metadataLanguage
//	MetadataCountryCode       <- effective metadataCountry
//	PreferredImageLanguage    <- imageLanguage (follow -> effective
//	                             metadata language, none -> "")
//	EnableEmbeddedTitles      <- retryExternalEpisodeTitles
//	EnableRealtimeMonitor     <- refreshScan != "none"
//	SaveLocalMetadata         <- metadataMode == "normal"
//	EnableAutomaticSeriesGrouping <- mergeSame
//	EnableChapterImageExtraction  <- markersEnabled
//	ExtractChapterImagesDuringLibraryScan <- markerDetection
func libraryOptionsProjection(l library.Library) map[string]any {
	eff := l.EffectiveOptions
	imageLang := eff.ImageLanguage
	if imageLang == "none" {
		imageLang = ""
	}
	pathInfos := []map[string]any{}
	for _, p := range l.Paths {
		pathInfos = append(pathInfos, map[string]any{"Path": p, "NetworkPath": ""})
	}
	return map[string]any{
		"PathInfos":                             pathInfos,
		"PreferredMetadataLanguage":             eff.MetadataLanguage,
		"MetadataCountryCode":                   eff.MetadataCountry,
		"PreferredImageLanguage":                imageLang,
		"EnableEmbeddedTitles":                  l.Options.RetryExternalEpisodeTitles,
		"EnableRealtimeMonitor":                 l.Options.RefreshScan != "none",
		"SaveLocalMetadata":                     l.Options.MetadataMode == "normal",
		"EnableAutomaticSeriesGrouping":         l.Options.MergeSame,
		"EnableChapterImageExtraction":          l.Options.MarkersEnabled,
		"ExtractChapterImagesDuringLibraryScan": l.Options.MarkerDetection,
	}
}

func (s *server) embyLibraryRefresh(w http.ResponseWriter, r *http.Request) {
	libs, err := s.deps.Library.ListLibraries()
	if err != nil {
		writeErr(w, err)
		return
	}
	for _, l := range libs {
		if l.Type != "dynamic" {
			s.startScanRefreshMode(l)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) embySystemConfiguration(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"IsStartupWizardCompleted":         true,
		"ServerName":                       s.deps.ServerName,
		"Version":                          s.deps.Version,
		"EnableCaseSensitiveItemIds":       false,
		"DisableLiveTvChannelUserDataName": false,
		"MetadataPath":                     "",
		"PreferredMetadataLanguage":        "zh",
		"MetadataCountryCode":              "CN",
		"SortRemoveWords":                  []string{},
		"MinResumePct":                     5,
		"MaxResumePct":                     90,
		"MinResumeDurationSeconds":         300,
		"LibraryMonitorDelay":              60,
		"EnableFolderWatching":             false,
		"EnableUPnP":                       false,
		"EnableDlnaPlayTo":                 false,
		"EnableDlnaServer":                 false,
		"EnablePortMapper":                 false,
		"EnableHttps":                      false,
		"RequireHttps":                     false,
	})
}

// embyPersonImage serves a person's Primary image (Emby spelling).
func (s *server) embyPersonImage(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	id, _ = rawPersonID(id)
	visible, restricted := visibleFor(currentUser(r))
	if !s.deps.Library.PersonVisible(id, visible, restricted) {
		http.NotFound(w, r)
		return
	}
	path, err := s.deps.Library.PersonImagePath(id)
	if err != nil || path == "" {
		http.NotFound(w, r)
		return
	}
	s.serveImagePath(w, r, path)
}

// --- Auth/Keys (admin): plaintext key list like Nova/Emby ---

func (s *server) embyAuthKeys(w http.ResponseWriter, r *http.Request) {
	keys, err := s.deps.Auth.ListAPIKeysWithSecret()
	if err != nil {
		writeErr(w, err)
		return
	}
	items := []map[string]any{}
	for _, k := range keys {
		item := map[string]any{
			"Id":               strconv.FormatInt(k.ID, 10),
			"AppName":          k.Name,
			"AccessToken":      k.Secret, // empty for pre-0010 keys (hash only)
			"DateCreated":      embyTime(k.CreatedAt),
			"DateLastActivity": embyTime(k.LastUsedAt),
		}
		items = append(items, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{"Items": items, "TotalRecordCount": len(items)})
}

func (s *server) embyAuthKeysCreate(w http.ResponseWriter, r *http.Request) {
	name := getParam(r.URL.Query(), "App")
	if name == "" {
		name = "emby-client"
	}
	var by int64
	if u := currentUser(r); u != nil {
		by = u.ID
	}
	secret, key, err := s.deps.Auth.CreateAPIKey(name, by, "admin")
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"Id": strconv.FormatInt(key.ID, 10), "AppName": name, "AccessToken": secret,
	})
}

func (s *server) embyAuthKeysDelete(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	if err := s.deps.Auth.DeleteAPIKey(id); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// embyFavoritePlayedList backs GET Users/{id}/FavoriteItems|PlayedItems.
func (s *server) embyFavoritePlayedList(favorite bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.checkUserScope(w, r, r.PathValue("id")) {
			return
		}
		userID := scopedUserID(r, r.PathValue("id"))
		lq := parseItemsQuery(r, userID)
		restrictQuery(&lq, currentUser(r))
		// IncludeItemTypes=Person on FavoriteItems: favorite people.
		if favorite {
			for _, t := range lq.Types {
				if t == "person" {
					visible, restricted := visibleFor(currentUser(r))
					people, _, err := s.deps.Library.PeopleListFilteredVisible(
						lq.LibraryID, lq.Search, nil, lq.AnyProviderIDs, 500, 0, visible, restricted)
					if err != nil {
						writeErr(w, err)
						return
					}
					items := []map[string]any{}
					for _, p := range people {
						if s.deps.Library.PersonFavorite(userID, p.ID) {
							items = append(items, s.personDTO(p, userID))
						}
					}
					writeJSON(w, http.StatusOK, map[string]any{
						"Items": items, "TotalRecordCount": len(items), "StartIndex": 0,
					})
					return
				}
			}
		}
		t := true
		if favorite {
			lq.IsFavorite = &t
		} else {
			lq.IsPlayed = &t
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
		writeJSON(w, http.StatusOK, map[string]any{"Items": items, "TotalRecordCount": total, "StartIndex": lq.Offset})
	}
}

// embyPlugins: GET /emby/Plugins shaped like Emby/Nova
// [{Id,Name,Version,Description,ConfigurationFileName}].
func (s *server) embyPlugins(w http.ResponseWriter, r *http.Request) {
	out := []map[string]any{}
	if s.deps.Plugins != nil {
		installed, _ := s.deps.Plugins.List()
		for _, p := range installed {
			out = append(out, map[string]any{
				"Id":                    strconv.FormatInt(p.ID, 10),
				"Name":                  p.Name,
				"Version":               p.Version,
				"Description":           p.Manifest.Description,
				"ConfigurationFileName": "",
			})
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// embyScheduledTasks: GET /emby/ScheduledTasks from our scheduler.
func (s *server) embyScheduledTasks(w http.ResponseWriter, r *http.Request) {
	out := []map[string]any{}
	if s.deps.Scheduler != nil {
		tasks, _ := s.deps.Scheduler.ListTasks()
		for _, t := range tasks {
			state := "Idle"
			triggers := []map[string]any{}
			if t.IntervalMinutes > 0 {
				triggers = append(triggers, map[string]any{
					"Type":          "IntervalTrigger",
					"IntervalTicks": t.IntervalMinutes * 60 * 10000000,
				})
			}
			item := map[string]any{
				"Id":          strconv.FormatInt(t.ID, 10),
				"Name":        t.Name,
				"Key":         t.Kind,
				"Description": "",
				"Category":    "Library",
				"State":       state,
				"IsHidden":    false,
				"Triggers":    triggers,
			}
			if runs, err := s.deps.Scheduler.ListRuns(t.ID, 1); err == nil && len(runs) > 0 {
				run := runs[0]
				status := "Completed"
				if run.Status == "failed" {
					status = "Failed"
				} else if run.Status == "running" {
					status = "Running"
					item["State"] = "Running"
				}
				item["LastExecutionResult"] = map[string]any{
					"StartTimeUtc": embyTime(run.StartedAt),
					"EndTimeUtc":   embyTime(run.FinishedAt),
					"Status":       status,
					"Name":         t.Name,
					"Key":          t.Kind,
					"Id":           strconv.FormatInt(run.ID, 10),
				}
			}
			out = append(out, item)
		}
	}
	writeJSON(w, http.StatusOK, out)
}
