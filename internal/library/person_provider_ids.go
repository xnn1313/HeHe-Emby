package library

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Person external IDs (batch 5a). Identity is the external ID, not the
// name: people.provider_ids holds a JSON object with lowercase provider
// keys (tmdb, imdb, tvdb, douban, wikidata, ...), and the tmdb_id /
// imdb_id columns mirror the two hot providers for indexed lookup.
// Every write path (scrape, NFO scan, merge) goes through the helpers
// here so the JSON and the columns never drift apart; every read path
// re-derives ProviderIDs from JSON + columns so a legacy row whose
// JSON was never backfilled still reports its ids.

// NormalizeProviderIDs lowercases provider keys, trims values, drops
// empties and canonicalizes IMDb ids to lowercase (nm0000206). It
// returns nil for an empty set.
func NormalizeProviderIDs(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		if k == "" || v == "" {
			continue
		}
		if k == "imdb" {
			v = strings.ToLower(v)
		}
		out[k] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// providerIDsJSON encodes a normalized set for storage ("{}" when empty).
func providerIDsJSON(ids map[string]string) string {
	ids = NormalizeProviderIDs(ids)
	if len(ids) == 0 {
		return "{}"
	}
	raw, err := json.Marshal(ids) // map keys marshal in sorted order
	if err != nil {
		return "{}"
	}
	return string(raw)
}

// parseProviderIDs decodes stored JSON and merges the synced tmdb/imdb
// columns over it (columns win: they are what indexed lookups use).
func parseProviderIDs(raw, tmdbID, imdbID string) map[string]string {
	out := map[string]string{}
	if strings.TrimSpace(raw) != "" {
		var m map[string]string
		if err := json.Unmarshal([]byte(raw), &m); err == nil {
			for k, v := range NormalizeProviderIDs(m) {
				out[k] = v
			}
		}
	}
	if tmdbID != "" {
		out["tmdb"] = tmdbID
	}
	if imdbID != "" {
		out["imdb"] = strings.ToLower(imdbID)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// fillPersonIDs derives TmdbID/ImdbID/ProviderIDs from the raw stored
// values scanned into the person.
func fillPersonIDs(p *Person, raw string) {
	p.ProviderIDs = parseProviderIDs(raw, p.TmdbID, p.ImdbID)
	p.TmdbID = p.ProviderIDs["tmdb"]
	p.ImdbID = p.ProviderIDs["imdb"]
}

// sortedProviderKeys orders providers deterministically with the hot
// two first, so match/merge decisions do not depend on map order.
func sortedProviderKeys(ids map[string]string) []string {
	keys := make([]string, 0, len(ids))
	for k := range ids {
		keys = append(keys, k)
	}
	rank := func(k string) int {
		switch k {
		case "tmdb":
			return 0
		case "imdb":
			return 1
		}
		return 2
	}
	sort.Slice(keys, func(i, j int) bool {
		if rank(keys[i]) != rank(keys[j]) {
			return rank(keys[i]) < rank(keys[j])
		}
		return keys[i] < keys[j]
	})
	return keys
}

// providerIDFragment is the exact JSON substring a normalized entry
// encodes to, e.g. "imdb":"nm0000206". Stored JSON is produced by
// providerIDsJSON (compact, sorted keys), so substring matching is
// exact for providers without a dedicated column.
func providerIDFragment(key, value string) string {
	quoted, _ := json.Marshal(value)
	return `"` + key + `":` + string(quoted)
}

// personProviderClause builds a WHERE fragment (for people alias) plus
// args matching ALL given external ids. tmdb/imdb use their columns
// (with a JSON fallback for un-backfilled rows); other providers use
// an exact JSON substring test, spelled per dialect (instr on SQLite,
// position on PostgreSQL — both portable within their dialect).
func (s *Service) personProviderClause(alias string, ids map[string]string) (string, []any) {
	ids = NormalizeProviderIDs(ids)
	if len(ids) == 0 {
		return "", nil
	}
	var parts []string
	var args []any
	for _, k := range sortedProviderKeys(ids) {
		v := ids[k]
		frag := providerIDFragment(k, v)
		substr := "instr(" + alias + ".provider_ids, ?) > 0"
		if s.db().Dialect().IsPostgres() {
			substr = "position(? in " + alias + ".provider_ids) > 0"
		}
		switch k {
		case "tmdb":
			parts = append(parts, "("+alias+".tmdb_id = ? OR "+substr+")")
			args = append(args, v, frag)
		case "imdb":
			parts = append(parts, "("+alias+".imdb_id = ? OR "+substr+")")
			args = append(args, v, frag)
		default:
			parts = append(parts, substr)
			args = append(args, frag)
		}
	}
	return strings.Join(parts, " AND "), args
}

// personRow is the stored state merge/upsert decisions need.
type personRow struct {
	id        int64
	name      string
	ids       map[string]string
	imagePath string
	hidden    bool
}

func scanPersonRow(exec executor, id int64) (*personRow, error) {
	var r personRow
	var tmdbID, imdbID, raw string
	var hidden int
	err := exec.QueryRow(`SELECT id, name, tmdb_id, imdb_id, provider_ids, image_path, hidden FROM people WHERE id = ?`, id).
		Scan(&r.id, &r.name, &tmdbID, &imdbID, &raw, &r.imagePath, &hidden)
	if err != nil {
		return nil, err
	}
	r.ids = parseProviderIDs(raw, tmdbID, imdbID)
	r.hidden = hidden == 1
	return &r, nil
}

// findPersonByProviderID returns the lowest-id person carrying one
// external id, or 0. (Duplicates sharing an id are dedupe fodder; the
// lowest id is the stable pick until they are merged.)
func (s *Service) findPersonByProviderID(exec executor, key, value string) (int64, error) {
	clause, args := s.personProviderClause("p", map[string]string{key: value})
	var id int64
	err := exec.QueryRow(`SELECT p.id FROM people p WHERE `+clause+` ORDER BY p.id LIMIT 1`, args...).Scan(&id)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return id, err
}

// PersonByProviderID looks up one person by external id (e.g.
// ("tmdb", "11") or ("imdb", "nm0000206")).
func (s *Service) PersonByProviderID(provider, value string) (*Person, error) {
	ids := NormalizeProviderIDs(map[string]string{provider: value})
	if len(ids) == 0 {
		return nil, sql.ErrNoRows
	}
	for k, v := range ids {
		id, err := s.findPersonByProviderID(s.db(), k, v)
		if err != nil {
			return nil, err
		}
		if id == 0 {
			return nil, sql.ErrNoRows
		}
		return s.GetPerson(id)
	}
	return nil, sql.ErrNoRows
}

// idsConflict reports whether two id sets disagree on a shared provider
// (same provider, different value = different people).
func idsConflict(a, b map[string]string) bool {
	for k, v := range a {
		if bv, ok := b[k]; ok && bv != v {
			return true
		}
	}
	return false
}

// mergeIDSets unions src into dst without overwriting dst values.
func mergeIDSets(dst, src map[string]string) map[string]string {
	out := NormalizeProviderIDs(dst)
	if out == nil {
		out = map[string]string{}
	}
	for k, v := range NormalizeProviderIDs(src) {
		if _, ok := out[k]; !ok {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// storePersonIDs writes an id set to a person row, syncing the
// tmdb_id/imdb_id columns with the JSON.
func storePersonIDs(exec executor, personID int64, ids map[string]string) error {
	ids = NormalizeProviderIDs(ids)
	_, err := exec.Exec(`UPDATE people SET provider_ids = ?, tmdb_id = ?, imdb_id = ? WHERE id = ?`,
		providerIDsJSON(ids), ids["tmdb"], ids["imdb"], personID)
	return err
}

// mergePeopleExec merges fromID into toID inside the caller's
// transaction/executor: item links move over (duplicates dropped by
// the item_people primary key), provider ids union (target wins on a
// conflicting provider), the avatar survives (target's if its file
// exists, else the source's), then the source row is deleted.
func mergePeopleExec(exec executor, fromID, toID int64) error {
	if fromID == toID {
		return fmt.Errorf("cannot merge a person into themselves")
	}
	from, err := scanPersonRow(exec, fromID)
	if err != nil {
		return fmt.Errorf("source person not found")
	}
	to, err := scanPersonRow(exec, toID)
	if err != nil {
		return fmt.Errorf("target person not found")
	}
	if _, err := exec.Exec(`INSERT INTO item_people(item_id, person_id, role, character_name, sort_order)
		SELECT item_id, ?, role, character_name, sort_order FROM item_people WHERE person_id = ?
		ON CONFLICT DO NOTHING`, toID, fromID); err != nil {
		return err
	}
	if _, err := exec.Exec(`DELETE FROM item_people WHERE person_id = ?`, fromID); err != nil {
		return err
	}
	if err := storePersonIDs(exec, toID, mergeIDSets(to.ids, from.ids)); err != nil {
		return err
	}
	image := to.imagePath
	if image == "" || !fileExists(image) {
		if from.imagePath != "" && (image == "" || fileExists(from.imagePath)) {
			image = from.imagePath
		}
	}
	if image != to.imagePath {
		if _, err := exec.Exec(`UPDATE people SET image_path = ? WHERE id = ?`, image, toID); err != nil {
			return err
		}
	}
	// Bio fields: fill blanks on the target from the source.
	if _, err := exec.Exec(`UPDATE people SET
		birthday = CASE WHEN birthday = '' THEN (SELECT birthday FROM people WHERE id = ?) ELSE birthday END,
		deathday = CASE WHEN deathday = '' THEN (SELECT deathday FROM people WHERE id = ?) ELSE deathday END,
		place_of_birth = CASE WHEN place_of_birth = '' THEN (SELECT place_of_birth FROM people WHERE id = ?) ELSE place_of_birth END
		WHERE id = ?`, fromID, fromID, fromID, toID); err != nil {
		return err
	}
	// Favorites survive the merge (OR per user), then source rows go.
	if _, err := exec.Exec(`INSERT INTO person_user_data(user_id, person_id, favorite, updated_at)
		SELECT user_id, ?, favorite, updated_at FROM person_user_data WHERE person_id = ?
		ON CONFLICT(user_id, person_id) DO UPDATE SET
		favorite = CASE WHEN person_user_data.favorite = 1 OR excluded.favorite = 1 THEN 1 ELSE 0 END,
		updated_at = CASE WHEN excluded.updated_at > person_user_data.updated_at THEN excluded.updated_at ELSE person_user_data.updated_at END`,
		toID, fromID); err != nil {
		return err
	}
	if _, err := exec.Exec(`DELETE FROM person_user_data WHERE person_id = ?`, fromID); err != nil {
		return err
	}
	_, err = exec.Exec(`DELETE FROM people WHERE id = ?`, fromID)
	return err
}

// MergePeople merges person fromID into toID transactionally: item
// links move over (duplicates dropped), provider ids union, missing
// avatar on the target is filled from the source, then the source row
// is deleted. Any failure rolls the whole merge back.
func (s *Service) MergePeople(fromID, toID int64) error {
	tx, err := s.db().Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := mergePeopleExec(tx, fromID, toID); err != nil {
		return err
	}
	return tx.Commit()
}

// upsertPersonExec resolves a person by external id first, then by
// exact name, creating the row when neither matches, and fills in any
// newly learned ids. Rules that keep homonyms apart and duplicates
// merged:
//   - different external ids matching different rows (tmdb -> A,
//     imdb -> B) prove A and B are one person: B merges into A.
//   - a name match with no conflicting id merges into the external-id
//     match (renamed/localized spelling of the same person).
//   - a name match whose ids conflict with the incoming ids is a
//     different person with the same name: it is left alone and the
//     external-id match (or a new same-name row) is used.
//   - with no external ids at all, the earliest exact-name row wins
//     (ambiguous homonyms cannot be told apart without ids).
func (s *Service) upsertPersonExec(exec executor, name string, ids map[string]string) (int64, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return 0, fmt.Errorf("person name is required")
	}
	ids = NormalizeProviderIDs(ids)

	if len(ids) == 0 {
		// Fast path (most NFO actors): earliest exact-name row wins.
		var id int64
		err := exec.QueryRow(`SELECT id FROM people WHERE name = ? ORDER BY id LIMIT 1`, name).Scan(&id)
		if err == nil {
			return id, nil
		}
		if err != sql.ErrNoRows {
			return 0, err
		}
		return exec.Insert(`INSERT INTO people(name) VALUES (?)`, name)
	}

	var externalMatches []int64
	seen := map[int64]bool{}
	for _, k := range sortedProviderKeys(ids) {
		id, err := s.findPersonByProviderID(exec, k, ids[k])
		if err != nil {
			return 0, err
		}
		if id > 0 && !seen[id] {
			seen[id] = true
			externalMatches = append(externalMatches, id)
		}
	}

	// Exact-name candidates, earliest first.
	var nameMatches []int64
	rows, err := exec.Query(`SELECT id FROM people WHERE name = ? ORDER BY id`, name)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			nameMatches = append(nameMatches, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	primary := int64(0)
	if len(externalMatches) > 0 {
		primary = externalMatches[0]
	} else {
		// No external match: reuse a name row only when it does not
		// conflict with the incoming ids (a conflicting row is a
		// homonym; fall through to creating a second same-name row).
		for _, id := range nameMatches {
			row, err := scanPersonRow(exec, id)
			if err != nil {
				return 0, err
			}
			if !idsConflict(row.ids, ids) {
				primary = id
				break
			}
		}
	}

	if primary == 0 {
		primary, err = exec.Insert(`INSERT INTO people(name, tmdb_id, imdb_id, provider_ids) VALUES (?, ?, ?, ?)`,
			name, ids["tmdb"], ids["imdb"], providerIDsJSON(ids))
		if err != nil {
			return 0, err
		}
		return primary, nil
	}

	// Merge every other proven-same row into the primary: extra
	// external matches, plus non-conflicting name matches.
	merged := map[int64]bool{primary: true}
	extraMatches := []int64{}
	if len(externalMatches) > 1 {
		extraMatches = externalMatches[1:]
	}
	for _, id := range extraMatches {
		if err := mergePeopleExec(exec, id, primary); err != nil {
			return 0, err
		}
		merged[id] = true
	}
	if len(externalMatches) > 0 {
		for _, id := range nameMatches {
			if merged[id] {
				continue
			}
			row, err := scanPersonRow(exec, id)
			if err != nil {
				return 0, err
			}
			if idsConflict(row.ids, ids) {
				continue // homonym: different person, leave it
			}
			if err := mergePeopleExec(exec, id, primary); err != nil {
				return 0, err
			}
			merged[id] = true
		}
	}

	// Fill in newly learned ids on the primary (existing values win;
	// a conflicting incoming value belongs to a homonym, not here).
	row, err := scanPersonRow(exec, primary)
	if err != nil {
		return 0, err
	}
	union := mergeIDSets(row.ids, ids)
	if providerIDsJSON(union) != providerIDsJSON(row.ids) {
		if err := storePersonIDs(exec, primary, union); err != nil {
			return 0, err
		}
	}
	return primary, nil
}

// UpsertPerson returns the person id, matching by TMDB id first, then
// name. Kept for existing callers; see UpsertPersonWithProviderIDs.
func (s *Service) UpsertPerson(name, tmdbID string) (int64, error) {
	var ids map[string]string
	if tmdbID != "" {
		ids = map[string]string{"tmdb": tmdbID}
	}
	return s.UpsertPersonWithProviderIDs(name, ids)
}

// UpsertPersonWithProviderIDs resolves/creates a person by external
// ids (see upsertPersonExec for the matching rules) in one transaction,
// so a dedupe merge triggered by the upsert is atomic with it.
func (s *Service) UpsertPersonWithProviderIDs(name string, ids map[string]string) (int64, error) {
	tx, err := s.db().Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	id, err := s.upsertPersonExec(tx, name, ids)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return id, nil
}

// DedupePeople merges every group of people sharing at least one
// external id (transitively: A=B by tmdb and B=C by imdb merges all
// three) into one canonical row per group, in a single transaction.
// The canonical row prefers a visible person with an avatar and the
// most item links, then the lowest id; avatars and provider ids of
// merged rows survive via mergePeopleExec. Returns how many rows were
// merged away. People without external ids are never touched (name
// alone does not prove identity).
func (s *Service) DedupePeople() (int, error) {
	tx, err := s.db().Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	rows, err := tx.Query(`SELECT p.id, p.name, p.tmdb_id, p.imdb_id, p.provider_ids, p.image_path, p.hidden,
		(SELECT COUNT(*) FROM item_people ip WHERE ip.person_id = p.id)
		FROM people p ORDER BY p.id`)
	if err != nil {
		return 0, err
	}
	type entry struct {
		row   personRow
		links int
	}
	var entries []entry
	for rows.Next() {
		var e entry
		var tmdbID, imdbID, raw string
		var hidden int
		if err := rows.Scan(&e.row.id, &e.row.name, &tmdbID, &imdbID, &raw, &e.row.imagePath, &hidden, &e.links); err != nil {
			rows.Close()
			return 0, err
		}
		e.row.ids = parseProviderIDs(raw, tmdbID, imdbID)
		e.row.hidden = hidden == 1
		if len(e.row.ids) > 0 {
			entries = append(entries, e)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	// Union-find over shared provider ids.
	parent := make([]int, len(entries))
	for i := range parent {
		parent[i] = i
	}
	var find func(int) int
	find = func(i int) int {
		for parent[i] != i {
			parent[i] = parent[parent[i]]
			i = parent[i]
		}
		return i
	}
	byID := map[string]int{}
	for i, e := range entries {
		for k, v := range e.row.ids {
			key := k + "\x00" + v
			if j, ok := byID[key]; ok {
				parent[find(i)] = find(j)
			} else {
				byID[key] = i
			}
		}
	}
	groups := map[int][]int{}
	for i := range entries {
		groups[find(i)] = append(groups[find(i)], i)
	}

	merged := 0
	for _, group := range groups {
		if len(group) < 2 {
			continue
		}
		canonical := group[0]
		for _, i := range group[1:] {
			if personRank(entries[i].row, entries[i].links) > personRank(entries[canonical].row, entries[canonical].links) {
				canonical = i
			}
		}
		for _, i := range group {
			if i == canonical {
				continue
			}
			if err := mergePeopleExec(tx, entries[i].row.id, entries[canonical].row.id); err != nil {
				return 0, err
			}
			merged++
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return merged, nil
}

// personRank scores canonical-row preference for dedupe. The id
// tiebreak is handled by scanning in id order and only replacing on a
// strictly higher rank.
func personRank(r personRow, links int) int {
	rank := links
	if r.imagePath != "" && fileExists(r.imagePath) {
		rank += 1 << 20
	}
	if !r.hidden {
		rank += 1 << 21
	}
	return rank
}

// --- AnyProviderIdEquals (Emby form, batch-5 follow-up) ---

// ProviderIDRef is one provider.id pair from AnyProviderIdEquals,
// e.g. {imdb, nm0000206} or {tmdb, 123}. Provider is lowercase.
type ProviderIDRef struct {
	Provider string
	Value    string
}

// ParseAnyProviderIDEquals parses Emby's AnyProviderIdEquals value:
// comma-separated provider.id pairs (imdb.nm0000206,tmdb.123). The
// provider name is case-insensitive; the value keeps its spelling
// except IMDb ids, which canonicalize to lowercase (nm/tt prefix
// preserved). A pair without a dot, or with an empty side, is ignored
// rather than failing the whole query (client tolerance).
func ParseAnyProviderIDEquals(raw string) []ProviderIDRef {
	var out []ProviderIDRef
	seen := map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		dot := strings.Index(part, ".")
		if dot <= 0 || dot == len(part)-1 {
			continue
		}
		provider := strings.ToLower(strings.TrimSpace(part[:dot]))
		value := strings.TrimSpace(part[dot+1:])
		if provider == "" || value == "" {
			continue
		}
		if provider == "imdb" {
			value = strings.ToLower(value)
		}
		key := provider + "\x00" + value
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, ProviderIDRef{Provider: provider, Value: value})
	}
	return out
}

// providerRefClause builds the single-pair test for one ref against a
// row alias carrying tmdb_id/imdb_id columns plus provider_ids JSON.
// doubanColumn names the douban column when the table has one
// (items), else "".
func (s *Service) providerRefClause(alias, doubanColumn string, ref ProviderIDRef) (string, []any) {
	frag := providerIDFragment(ref.Provider, ref.Value)
	substr := "instr(" + alias + ".provider_ids, ?) > 0"
	if s.db().Dialect().IsPostgres() {
		substr = "position(? in " + alias + ".provider_ids) > 0"
	}
	switch ref.Provider {
	case "tmdb":
		return "(" + alias + ".tmdb_id = ? OR " + substr + ")", []any{ref.Value, frag}
	case "imdb":
		// Stored imdb_id may predate lowercase canonicalization.
		return "(lower(" + alias + ".imdb_id) = ? OR " + substr + ")", []any{ref.Value, frag}
	case "douban":
		if doubanColumn != "" {
			return "(" + alias + "." + doubanColumn + " = ? OR " + substr + ")", []any{ref.Value, frag}
		}
	}
	return substr, []any{frag}
}

// personAnyProviderClause ORs the refs against a people alias:
// matching ANY pair is enough (Emby AnyProviderIdEquals semantics).
func (s *Service) personAnyProviderClause(alias string, refs []ProviderIDRef) (string, []any) {
	return s.anyProviderClause(alias, "", refs)
}

// itemAnyProviderClause ORs the refs against an items alias.
func (s *Service) itemAnyProviderClause(alias string, refs []ProviderIDRef) (string, []any) {
	return s.anyProviderClause(alias, "douban_id", refs)
}

func (s *Service) anyProviderClause(alias, doubanColumn string, refs []ProviderIDRef) (string, []any) {
	if len(refs) == 0 {
		return "", nil
	}
	var parts []string
	var args []any
	for _, ref := range refs {
		clause, cargs := s.providerRefClause(alias, doubanColumn, ref)
		parts = append(parts, clause)
		args = append(args, cargs...)
	}
	return strings.Join(parts, " OR "), args
}

// fillItemIDs derives ProviderIDs from stored JSON + hot columns
// (columns win), mirroring fillPersonIDs for items. Legacy rows whose
// provider_ids was never backfilled still report their ids, so the
// upgrade needs no rescan.
func fillItemIDs(it *Item, raw string) {
	ids := parseProviderIDs(raw, it.TmdbID, it.ImdbID)
	if ids == nil {
		ids = map[string]string{}
	}
	if it.DoubanID != "" {
		ids["douban"] = it.DoubanID
	}
	if len(ids) == 0 {
		it.ProviderIDs = nil
		return
	}
	it.ProviderIDs = ids
	it.TmdbID = ids["tmdb"]
	it.ImdbID = ids["imdb"]
	it.DoubanID = ids["douban"]
}

// itemProviderIDsJSON encodes an item's full id set for storage,
// syncing the hot columns into the JSON.
func itemProviderIDsJSON(it *Item) string {
	ids := mergeIDSets(map[string]string{
		"tmdb": it.TmdbID, "imdb": it.ImdbID, "douban": it.DoubanID,
	}, it.ProviderIDs)
	// Hot columns are authoritative when set.
	if it.TmdbID != "" {
		ids["tmdb"] = it.TmdbID
	}
	if it.ImdbID != "" {
		ids["imdb"] = strings.ToLower(it.ImdbID)
	}
	if it.DoubanID != "" {
		ids["douban"] = it.DoubanID
	}
	return providerIDsJSON(ids)
}

// SetPersonBio fills birth/death/place blanks for a person (never
// overwrites a known value with an empty one; a non-empty incoming
// value wins so a corrected scrape can fix a wrong date).
func (s *Service) SetPersonBio(personID int64, birthday, deathday, placeOfBirth string) error {
	if birthday == "" && deathday == "" && placeOfBirth == "" {
		return nil
	}
	_, err := s.db().Exec(`UPDATE people SET
		birthday = CASE WHEN ? <> '' THEN ? ELSE birthday END,
		deathday = CASE WHEN ? <> '' THEN ? ELSE deathday END,
		place_of_birth = CASE WHEN ? <> '' THEN ? ELSE place_of_birth END
		WHERE id = ?`,
		birthday, birthday, deathday, deathday, placeOfBirth, placeOfBirth, personID)
	return err
}

// PersonFavorite reports whether the user favorited the person.
func (s *Service) PersonFavorite(userID, personID int64) bool {
	if userID <= 0 {
		return false
	}
	var fav int
	err := s.db().QueryRow(`SELECT favorite FROM person_user_data WHERE user_id = ? AND person_id = ?`,
		userID, personID).Scan(&fav)
	return err == nil && fav == 1
}

// SetPersonFavorite upserts the user's favorite flag for a person.
func (s *Service) SetPersonFavorite(userID, personID int64, favorite bool) error {
	_, err := s.db().Exec(`INSERT INTO person_user_data(user_id, person_id, favorite, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(user_id, person_id) DO UPDATE SET favorite = excluded.favorite,
		updated_at = excluded.updated_at`, userID, personID, boolInt(favorite), time.Now().Unix())
	return err
}
