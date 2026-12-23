package web

import (
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Batch 5a: Person ProviderIds DTO (Persons list/detail, item People),
// Persons external-id filters in every accepted spelling, Items
// person-external-id filter, admin dedupe endpoint.
func TestBatch5aPersonExternalIDs(t *testing.T) {
	h, code := testHandler(t)
	_, out := do(t, h, "POST", "/api/setup", map[string]any{"code": code, "username": "admin", "password": "secret1", "database": "sqlite"}, "")
	adminToken, _ := out["token"].(string)

	media := t.TempDir()
	movieDir := filepath.Join(media, "The Matrix (1999)")
	os.MkdirAll(movieDir, 0o755)
	os.WriteFile(filepath.Join(movieDir, "The.Matrix.1999.mkv"), []byte("fake"), 0o644)
	os.WriteFile(filepath.Join(movieDir, "movie.nfo"), []byte(`<movie><title>The Matrix</title><year>1999</year><uniqueid type="tmdb">603</uniqueid><actor><name>Keanu Reeves</name><role>Neo</role><uniqueid type="tmdb">6384</uniqueid><uniqueid type="imdb">nm0000206</uniqueid></actor><actor><name>Other Actor</name><role>Sidekick</role><uniqueid type="tmdb">777</uniqueid></actor></movie>`), 0o644)
	if c, _ := do(t, h, "POST", "/api/libraries", map[string]any{
		"name": "Films", "type": "movie", "mode": "normal", "paths": []string{media},
	}, adminToken); c != 200 {
		t.Fatalf("create library = %d", c)
	}
	do(t, h, "POST", "/api/libraries/1/scan", nil, adminToken)
	deadline := time.Now().Add(15 * time.Second)
	for {
		_, out = do(t, h, "GET", "/api/libraries/1/scan-status", nil, adminToken)
		if scan, _ := out["scan"].(map[string]any); scan != nil && scan["status"] == "done" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("scan timeout")
		}
		time.Sleep(100 * time.Millisecond)
	}

	providerIds := func(m map[string]any) map[string]any {
		pids, _ := m["ProviderIds"].(map[string]any)
		return pids
	}

	// Persons list DTO carries ProviderIds with Emby casing.
	_, out = do(t, h, "GET", "/emby/Persons", nil, adminToken)
	persons := itemsOf(t, out)
	keanu := findByName(persons, "Keanu Reeves")
	if keanu == nil {
		t.Fatalf("persons = %v", persons)
	}
	if pids := providerIds(keanu); pids["Tmdb"] != "6384" || pids["Imdb"] != "nm0000206" {
		t.Fatalf("keanu ProviderIds = %v", keanu["ProviderIds"])
	}
	keanuID, _ := keanu["Id"].(string)

	// Every accepted external-id filter spelling finds exactly Keanu.
	for _, path := range []string{
		"/emby/Persons?TmdbId=6384",
		"/emby/Persons?ImdbId=nm0000206",
		"/emby/Persons?ImdbId=NM0000206",
		"/emby/Persons?tmdbid=6384",
		"/emby/Persons?ProviderIds=" + url.QueryEscape("Tmdb:6384,Imdb:nm0000206"),
		"/emby/Persons?ProviderIds=" + url.QueryEscape("tmdb=6384"),
		"/emby/Persons?ProviderIds=" + url.QueryEscape(`{"Tmdb":"6384"}`),
	} {
		_, out = do(t, h, "GET", path, nil, adminToken)
		got := itemsOf(t, out)
		if len(got) != 1 || got[0]["Id"] != keanuID {
			t.Fatalf("%s -> %v, want only Keanu %s", path, got, keanuID)
		}
	}
	// Unknown / mismatched ids match nobody.
	for _, path := range []string{
		"/emby/Persons?TmdbId=424242",
		"/emby/Persons?TmdbId=6384&ImdbId=nm0000777",
	} {
		_, out = do(t, h, "GET", path, nil, adminToken)
		if got := itemsOf(t, out); len(got) != 0 {
			t.Fatalf("%s -> %v, want empty", path, got)
		}
	}

	// Person detail DTO.
	c, out := do(t, h, "GET", "/emby/Persons/"+keanuID, nil, adminToken)
	if c != 200 || providerIds(out)["Imdb"] != "nm0000206" {
		t.Fatalf("person detail = %d %v", c, out)
	}

	// Item detail People entries carry ProviderIds.
	_, out = do(t, h, "GET", "/emby/Users/1/Items?ParentId=lib-1", nil, adminToken)
	items := itemsOf(t, out)
	if len(items) != 1 {
		t.Fatalf("items = %v", items)
	}
	movieID, _ := items[0]["Id"].(string)
	_, out = do(t, h, "GET", "/emby/Users/1/Items/"+movieID, nil, adminToken)
	people, _ := out["People"].([]any)
	found := false
	for _, raw := range people {
		p, _ := raw.(map[string]any)
		if p["Name"] == "Keanu Reeves" && providerIds(p)["Tmdb"] == "6384" && providerIds(p)["Imdb"] == "nm0000206" {
			found = true
		}
	}
	if !found {
		t.Fatalf("item People lack ProviderIds: %v", people)
	}

	// Items filtered by person external id.
	for _, path := range []string{
		"/emby/Users/1/Items?PersonTmdbId=6384",
		"/emby/Users/1/Items?PersonImdbId=nm0000206",
		"/emby/Users/1/Items?PersonProviderIds=" + url.QueryEscape("Tmdb:6384"),
	} {
		_, out = do(t, h, "GET", path, nil, adminToken)
		if got := itemsOf(t, out); len(got) != 1 || got[0]["Id"] != movieID {
			t.Fatalf("%s -> %v, want the movie", path, got)
		}
	}
	_, out = do(t, h, "GET", "/emby/Users/1/Items?PersonTmdbId=424242", nil, adminToken)
	if got := itemsOf(t, out); len(got) != 0 {
		t.Fatalf("unknown PersonTmdbId -> %v, want empty", got)
	}

	// Admin dedupe endpoint: nothing to merge here.
	c, out = do(t, h, "POST", "/api/people/dedupe", nil, adminToken)
	if c != 200 || out["merged"] != float64(0) {
		t.Fatalf("dedupe = %d %v", c, out)
	}
}
