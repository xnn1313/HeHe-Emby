package plugins

import (
	"archive/zip"
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hehe-emby/internal/store"
)

func testManager(t *testing.T) (*Manager, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	mgr := NewManager(store.NewHolder(st), dir, nil)
	t.Cleanup(mgr.StopAll)
	return mgr, dir
}

// pluginZip builds a minimal valid plugin zip; extra files may be
// added (or used to smuggle hostile entries).
func pluginZip(t *testing.T, name, version string, hooks []string, extra map[string]string) []byte {
	t.Helper()
	hooksJSON, _ := json.Marshal(hooks)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	mw, _ := zw.Create("plugin.json")
	fmt.Fprintf(mw, `{"name":%q,"version":%q,"entry":"run.sh","hooks":%s}`, name, version, hooksJSON)
	hdr := &zip.FileHeader{Name: "run.sh", Method: zip.Deflate}
	hdr.SetMode(0o755)
	rw, _ := zw.CreateHeader(hdr)
	rw.Write([]byte("#!/bin/sh\necho ready-out\necho ready-err >&2\nwhile IFS= read -r line; do echo \"got:$line\"; done\n"))
	for path, content := range extra {
		w, _ := zw.Create(path)
		w.Write([]byte(content))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func rawZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, _ := zw.Create(name)
		w.Write([]byte(content))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// repoServer serves a signed index + zips for the given entries.
// entries: name -> version -> zip bytes. Returns server + pubkey b64.
func repoServer(t *testing.T, plugins map[string]map[string][]byte) (*httptest.Server, string, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/index.json" {
			idx := RepoIndex{}
			for name, versions := range plugins {
				for version, data := range versions {
					sum := sha256.Sum256(data)
					idx.Plugins = append(idx.Plugins, RepoEntry{
						Name: name, Version: version,
						URL:       fmt.Sprintf("%s/%s-%s.zip", srv.URL, name, version),
						SHA256:    hex.EncodeToString(sum[:]),
						Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(priv, data)),
					})
				}
			}
			json.NewEncoder(w).Encode(idx)
			return
		}
		for name, versions := range plugins {
			for version, data := range versions {
				if r.URL.Path == fmt.Sprintf("/%s-%s.zip", name, version) {
					w.Write(data)
					return
				}
			}
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, base64.StdEncoding.EncodeToString(pub), priv
}

func strptr(s string) *string { return &s }
func boolptr(b bool) *bool    { return &b }

func TestValidatePluginNameAndTraversal(t *testing.T) {
	for _, bad := range []string{"", "../evil", "..", "a/b", `a\b`, ".hidden", "-x", "a..b", "a b", strings.Repeat("a", 65)} {
		if err := ValidatePluginName(bad); err == nil {
			t.Errorf("ValidatePluginName(%q) accepted", bad)
		}
	}
	for _, good := range []string{"echoer", "my-plugin_1.2", "A9"} {
		if err := ValidatePluginName(good); err != nil {
			t.Errorf("ValidatePluginName(%q) rejected: %v", good, err)
		}
	}

	mgr, dir := testManager(t)
	// A file outside the plugin dir must survive a traversal uninstall.
	outside := filepath.Join(dir, "keep.txt")
	os.WriteFile(outside, []byte("keep"), 0o644)
	if err := mgr.Uninstall("../keep.txt"); err == nil {
		t.Fatal("Uninstall traversal accepted")
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatal("outside file removed by traversal uninstall")
	}
	if _, err := mgr.Install("../../etc"); err == nil {
		t.Fatal("Install traversal accepted")
	}
	if err := mgr.SetEnabled("../x", true); err == nil {
		t.Fatal("SetEnabled traversal accepted")
	}
	if _, err := mgr.Detail("../x"); err == nil {
		t.Fatal("Detail traversal accepted")
	}
}

func TestUploadValidation(t *testing.T) {
	mgr, _ := testManager(t)
	good := pluginZip(t, "up1", "1.0.0", []string{"playback.start"}, nil)

	// Unsigned upload allowed, flagged, sha reported, op recorded.
	res, err := mgr.Upload(good, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Unsigned || res.Signed || res.SHA256 == "" || res.Plugin.Version != "1.0.0" {
		t.Fatalf("unsigned upload result = %+v", res)
	}
	ops, _ := mgr.Ops("up1", 10)
	if len(ops) != 1 || ops[0].Action != "upload" || !strings.Contains(ops[0].Detail, "signed=false") {
		t.Fatalf("ops = %+v", ops)
	}

	// Signed upload verifies; wrong key/signature rejected.
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	sig := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, good))
	pubB64 := base64.StdEncoding.EncodeToString(pub)
	res, err = mgr.Upload(good, sig, pubB64)
	if err != nil || !res.Signed || res.Unsigned {
		t.Fatalf("signed upload = %+v, %v", res, err)
	}
	otherPub, _, _ := ed25519.GenerateKey(rand.Reader)
	if _, err := mgr.Upload(good, sig, base64.StdEncoding.EncodeToString(otherPub)); err == nil {
		t.Fatal("bad signature accepted")
	}
	if _, err := mgr.Upload(good, sig, ""); err == nil {
		t.Fatal("signature without pubkey accepted")
	}
	if _, err := mgr.Upload(good, "", pubB64); err == nil {
		t.Fatal("pubkey without signature accepted")
	}

	// Hostile / malformed zips.
	cases := map[string][]byte{
		"not a zip":        []byte("hello"),
		"missing manifest": rawZip(t, map[string]string{"run.sh": "#!/bin/sh\n"}),
		"traversal entry": pluginZip(t, "evil", "1.0.0", nil,
			map[string]string{"../escape.txt": "x"}),
		"abs entry": pluginZip(t, "evil", "1.0.0", nil,
			map[string]string{"/tmp/escape.txt": "x"}),
		"missing version": rawZip(t, map[string]string{
			"plugin.json": `{"name":"nv","entry":"run.sh"}`, "run.sh": "#!/bin/sh\n"}),
		"missing entry field": rawZip(t, map[string]string{
			"plugin.json": `{"name":"ne","version":"1.0.0"}`, "run.sh": "#!/bin/sh\n"}),
		"entry not in zip": rawZip(t, map[string]string{
			"plugin.json": `{"name":"ne2","version":"1.0.0","entry":"nope.sh"}`, "run.sh": "#!/bin/sh\n"}),
		"entry traversal": rawZip(t, map[string]string{
			"plugin.json": `{"name":"et","version":"1.0.0","entry":"../run.sh"}`, "run.sh": "#!/bin/sh\n"}),
		"manifest name traversal": rawZip(t, map[string]string{
			"plugin.json": `{"name":"../evil","version":"1.0.0","entry":"run.sh"}`, "run.sh": "#!/bin/sh\n"}),
	}
	for label, data := range cases {
		if _, err := mgr.Upload(data, "", ""); err == nil {
			t.Errorf("%s: upload accepted", label)
		}
	}

	// Symlink entry rejected.
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	mw, _ := zw.Create("plugin.json")
	mw.Write([]byte(`{"name":"linky","version":"1.0.0","entry":"run.sh"}`))
	hdr := &zip.FileHeader{Name: "run.sh", Method: zip.Deflate}
	hdr.SetMode(os.ModeSymlink | 0o777)
	lw, _ := zw.CreateHeader(hdr)
	lw.Write([]byte("/bin/sh"))
	zw.Close()
	if _, err := mgr.Upload(buf.Bytes(), "", ""); err == nil {
		t.Fatal("symlink entry accepted")
	}

	// Size cap.
	old := maxPluginZipBytes
	maxPluginZipBytes = 16
	defer func() { maxPluginZipBytes = old }()
	if _, err := mgr.Upload(good, "", ""); err == nil {
		t.Fatal("oversize upload accepted")
	}
}

func TestMultiRepoCatalogInstallUpdate(t *testing.T) {
	mgr, _ := testManager(t)

	// Repo A: alpha 1.0.0; repo B: alpha 2.0.0 + beta 0.9; broken repo C.
	srvA, pubA, _ := repoServer(t, map[string]map[string][]byte{
		"alpha": {"1.0.0": pluginZip(t, "alpha", "1.0.0", []string{"playback.start"}, nil)},
	})
	srvB, pubB, _ := repoServer(t, map[string]map[string][]byte{
		"alpha": {"2.0.0": pluginZip(t, "alpha", "2.0.0", []string{"playback.start"}, nil)},
		"beta":  {"0.9.0": pluginZip(t, "beta", "0.9.0", nil, nil)},
	})
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer broken.Close()

	repoA, err := mgr.CreateRepo(RepoInput{Name: strptr("A"), URL: strptr(srvA.URL + "/index.json"), Pubkey: strptr(pubA)})
	if err != nil {
		t.Fatal(err)
	}
	repoB, err := mgr.CreateRepo(RepoInput{Name: strptr("B"), URL: strptr(srvB.URL + "/index.json"), Pubkey: strptr(pubB)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.CreateRepo(RepoInput{Name: strptr("C"), URL: strptr(broken.URL + "/index.json")}); err != nil {
		t.Fatal(err)
	}
	disabled, err := mgr.CreateRepo(RepoInput{Name: strptr("D"), URL: strptr(srvA.URL + "/index.json"), Enabled: boolptr(false)})
	if err != nil {
		t.Fatal(err)
	}
	// Duplicate name + bad url/pubkey rejected.
	if _, err := mgr.CreateRepo(RepoInput{Name: strptr("a"), URL: strptr(srvA.URL)}); err == nil {
		t.Fatal("duplicate repo name accepted")
	}
	if _, err := mgr.CreateRepo(RepoInput{Name: strptr("E"), URL: strptr("ftp://x")}); err == nil {
		t.Fatal("non-http repo url accepted")
	}
	if _, err := mgr.CreateRepo(RepoInput{Name: strptr("E"), URL: strptr(srvA.URL), Pubkey: strptr("zz")}); err == nil {
		t.Fatal("bad pubkey accepted")
	}
	// Install from disabled repo refused.
	if _, err := mgr.InstallFromRepo(disabled.ID, "alpha"); err == nil {
		t.Fatal("install from disabled repo accepted")
	}

	// Catalog aggregates A+B, reports C's failure, skips disabled D.
	cat, err := mgr.Catalog()
	if err != nil {
		t.Fatal(err)
	}
	if len(cat.Errors) != 1 || cat.Errors[0].RepoName != "C" {
		t.Fatalf("catalog errors = %+v", cat.Errors)
	}
	if len(cat.Plugins) != 3 {
		t.Fatalf("catalog plugins = %+v", cat.Plugins)
	}
	byRepo := map[string]int{}
	for _, e := range cat.Plugins {
		byRepo[e.RepoName]++
		if e.Installed {
			t.Fatalf("nothing installed yet: %+v", e)
		}
	}
	if byRepo["A"] != 1 || byRepo["B"] != 2 {
		t.Fatalf("catalog by repo = %v", byRepo)
	}

	// Install alpha from A (1.0.0), then catalog marks update from B.
	p, err := mgr.InstallFromRepo(repoA.ID, "alpha")
	if err != nil || p.Version != "1.0.0" {
		t.Fatalf("install from A = %+v, %v", p, err)
	}
	cat, _ = mgr.Catalog()
	var sawUpdate bool
	for _, e := range cat.Plugins {
		if e.Name == "alpha" && e.RepoName == "B" {
			sawUpdate = e.Installed && e.InstalledVersion == "1.0.0" && e.UpdateAvailable
		}
	}
	if !sawUpdate {
		t.Fatalf("update not marked: %+v", cat.Plugins)
	}

	// Update picks the highest version across repos (B's 2.0.0).
	res, err := mgr.Update("alpha")
	if err != nil || !res.Updated || res.FromVersion != "1.0.0" || res.ToVersion != "2.0.0" || res.RepoName != "B" {
		t.Fatalf("update = %+v, %v", res, err)
	}
	// Second update is a no-op.
	res, err = mgr.Update("alpha")
	if err != nil || res.Updated {
		t.Fatalf("second update = %+v, %v", res, err)
	}
	// Update of uninstalled / unknown plugin errors.
	if _, err := mgr.Update("beta"); err == nil {
		t.Fatal("update of uninstalled accepted")
	}
	if _, err := mgr.InstallFromRepo(repoB.ID, "nope"); err == nil {
		t.Fatal("install of missing plugin accepted")
	}

	// Ops trail: install then update.
	ops, _ := mgr.Ops("alpha", 10)
	if len(ops) != 2 || ops[0].Action != "update" || ops[1].Action != "install" {
		t.Fatalf("alpha ops = %+v", ops)
	}

	// Repo update/delete round-trip.
	upd, err := mgr.UpdateRepo(repoB.ID, RepoInput{Enabled: boolptr(false)})
	if err != nil || upd.Enabled {
		t.Fatalf("disable repo B = %+v, %v", upd, err)
	}
	if err := mgr.DeleteRepo(repoB.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.GetRepo(repoB.ID); err == nil {
		t.Fatal("deleted repo still readable")
	}
	if err := mgr.DeleteRepo(9999); err == nil {
		t.Fatal("delete missing repo accepted")
	}
}

func TestInstallFromRepoBadSignature(t *testing.T) {
	mgr, _ := testManager(t)
	zipData := pluginZip(t, "gamma", "1.0.0", nil, nil)
	srv, _, _ := repoServer(t, map[string]map[string][]byte{"gamma": {"1.0.0": zipData}})
	// Register with a different repo's key: signature must fail.
	otherPub, _, _ := ed25519.GenerateKey(rand.Reader)
	repo, err := mgr.CreateRepo(RepoInput{
		Name: strptr("wrongkey"), URL: strptr(srv.URL + "/index.json"),
		Pubkey: strptr(base64.StdEncoding.EncodeToString(otherPub)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.InstallFromRepo(repo.ID, "gamma"); err == nil ||
		!strings.Contains(err.Error(), "signature") {
		t.Fatalf("bad-signature install err = %v", err)
	}
	if list, _ := mgr.List(); len(list) != 0 {
		t.Fatalf("bad-signature plugin installed: %+v", list)
	}
}

func TestConfigDetailEventCatalog(t *testing.T) {
	mgr, _ := testManager(t)
	if _, err := mgr.Upload(pluginZip(t, "cfg1", "1.0.0", []string{"playback.start"}, nil), "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Upload(pluginZip(t, "wild1", "1.0.0", []string{"*"}, nil), "", ""); err != nil {
		t.Fatal(err)
	}

	// Config: object only.
	restart, err := mgr.SetConfig("cfg1", []byte(`{"token":"x","n":1}`))
	if err != nil || restart {
		t.Fatalf("set config = restart %v, %v", restart, err)
	}
	for _, bad := range []string{`[1,2]`, `"str"`, `null`, `{bad`, `{} {}`} {
		if _, err := mgr.SetConfig("cfg1", []byte(bad)); err == nil {
			t.Errorf("config %s accepted", bad)
		}
	}
	if _, err := mgr.SetConfig("nope", []byte(`{}`)); err == nil {
		t.Fatal("config for missing plugin accepted")
	}
	raw, err := mgr.GetConfig("cfg1")
	if err != nil || !strings.Contains(string(raw), `"token":"x"`) {
		t.Fatalf("get config = %s, %v", raw, err)
	}

	// Detail bundles manifest/config/stats/ops/logs.
	d, err := mgr.Detail("cfg1")
	if err != nil {
		t.Fatal(err)
	}
	if d.Manifest.Name != "cfg1" || !d.ConfigAppliesOnRestart ||
		!strings.Contains(string(d.Config), `"token"`) || len(d.Ops) == 0 {
		t.Fatalf("detail = %+v config=%s", d, d.Config)
	}
	foundConfigOp := false
	for _, op := range d.Ops {
		if op.Action == "config" {
			foundConfigOp = true
		}
	}
	if !foundConfigOp {
		t.Fatalf("config op missing: %+v", d.Ops)
	}

	// Event catalog: registry types + explicit/wildcard subscribers.
	ec, err := mgr.EventCatalog()
	if err != nil {
		t.Fatal(err)
	}
	if len(ec.Plugins) != 2 {
		t.Fatalf("event catalog plugins = %+v", ec.Plugins)
	}
	var playback *EventTypeInfo
	for i := range ec.Events {
		if ec.Events[i].Key == "playback.start" {
			playback = &ec.Events[i]
		}
	}
	if playback == nil || len(playback.Subscribers) != 1 || playback.Subscribers[0] != "cfg1" ||
		len(playback.WildcardSubscribers) != 1 || playback.WildcardSubscribers[0] != "wild1" {
		t.Fatalf("playback.start catalog = %+v", playback)
	}
}

func TestRuntimeStatsAndLogRing(t *testing.T) {
	mgr, _ := testManager(t)
	if _, err := mgr.Upload(pluginZip(t, "runner", "1.0.0", []string{"playback.start"}, nil), "", ""); err != nil {
		t.Fatal(err)
	}
	if err := mgr.SetEnabled("runner", true); err != nil {
		t.Fatal(err)
	}
	// Wait for stdout/stderr to land in the ring.
	deadline := time.Now().Add(5 * time.Second)
	for {
		lines := mgr.Logs("runner", 0)
		joined := ""
		for _, l := range lines {
			joined += l.Stream + ":" + l.Line + "\n"
		}
		if strings.Contains(joined, "stdout:ready-out") && strings.Contains(joined, "stderr:ready-err") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("log ring missing output:\n%s", joined)
		}
		time.Sleep(50 * time.Millisecond)
	}
	mgr.Dispatch("playback.start", map[string]any{"title": "X"})
	mgr.Dispatch("playback.stop", map[string]any{"title": "ignored"})

	p, err := mgr.get("runner")
	if err != nil {
		t.Fatal(err)
	}
	if p.LastStartedAt == 0 || p.RestartCount != 0 || p.EventCount != 1 || !p.Running {
		t.Fatalf("stats after first start = %+v", p)
	}
	// Config while running reports restart_required.
	if restart, err := mgr.SetConfig("runner", []byte(`{"a":1}`)); err != nil || !restart {
		t.Fatalf("config while running = %v, %v", restart, err)
	}
	// Disable + enable counts as a restart; ops recorded.
	if err := mgr.SetEnabled("runner", false); err != nil {
		t.Fatal(err)
	}
	if err := mgr.SetEnabled("runner", true); err != nil {
		t.Fatal(err)
	}
	p, _ = mgr.get("runner")
	if p.RestartCount != 1 {
		t.Fatalf("restart_count = %d, want 1", p.RestartCount)
	}
	ops, _ := mgr.Ops("runner", 20)
	actions := []string{}
	for _, op := range ops {
		actions = append(actions, op.Action)
	}
	joined := strings.Join(actions, ",")
	for _, want := range []string{"enable", "disable", "upload"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("ops %q missing %q", joined, want)
		}
	}
	// Uninstall records op and drops the row/dir.
	if err := mgr.Uninstall("runner"); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.get("runner"); err == nil {
		t.Fatal("uninstalled plugin still in db")
	}
	ops, _ = mgr.Ops("runner", 5)
	if len(ops) == 0 || ops[0].Action != "uninstall" {
		t.Fatalf("uninstall op = %+v", ops)
	}
}

func TestLogRingCap(t *testing.T) {
	mgr, _ := testManager(t)
	for i := 0; i < maxLogLines+50; i++ {
		mgr.appendLog("p", "stdout", fmt.Sprintf("line %d", i))
	}
	lines := mgr.Logs("p", 0)
	if len(lines) != maxLogLines || lines[0].Line != "line 50" {
		t.Fatalf("ring = %d lines, first %q", len(lines), lines[0].Line)
	}
	if got := mgr.Logs("p", 3); len(got) != 3 || got[2].Line != fmt.Sprintf("line %d", maxLogLines+49) {
		t.Fatalf("limited logs = %+v", got)
	}
}

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.0.0", "1.0.0", 0}, {"v1.2", "1.2.0", 0}, {"2.0.0", "1.9.9", 1},
		{"0.9.0", "1.0.0", -1}, {"1.0.0", "1.0.0-beta", 1}, {"1.0.0-alpha", "1.0.0-beta", -1},
		{"1.10.0", "1.9.0", 1},
	}
	for _, c := range cases {
		if got := compareVersions(c.a, c.b); got != c.want {
			t.Errorf("compareVersions(%q,%q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

// Guard against accidental goroutine leak in catalog fan-out: many
// repos, one slow, still completes.
func TestCatalogSlowRepo(t *testing.T) {
	mgr, _ := testManager(t)
	var hits atomic.Int64
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		time.Sleep(200 * time.Millisecond)
		json.NewEncoder(w).Encode(RepoIndex{})
	}))
	defer slow.Close()
	for i := 0; i < 3; i++ {
		if _, err := mgr.CreateRepo(RepoInput{
			Name: strptr(fmt.Sprintf("slow%d", i)), URL: strptr(slow.URL + "/index.json"),
		}); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Now()
	cat, err := mgr.Catalog()
	if err != nil || len(cat.Errors) != 0 || hits.Load() != 3 {
		t.Fatalf("catalog = %+v, %v, hits %d", cat, err, hits.Load())
	}
	if time.Since(start) > 550*time.Millisecond {
		t.Fatalf("catalog not concurrent: %v", time.Since(start))
	}
}
