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
	"testing"
	"time"

	"hehe-emby/internal/store"
)

func TestPluginInstallAndDispatch(t *testing.T) {
	// Build a plugin zip: manifest + shell script entry that appends events to a file.
	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	mw, _ := zw.Create("plugin.json")
	mw.Write([]byte(`{"name":"echoer","version":"1.0.0","entry":"run.sh","hooks":["playback.start"]}`))
	hdr := &zip.FileHeader{Name: "run.sh", Method: zip.Deflate}
	hdr.SetMode(0o755)
	rw, _ := zw.CreateHeader(hdr)
	rw.Write([]byte("#!/bin/sh\nwhile IFS= read -r line; do echo \"$line\" >> \"$HEHE_PLUGIN_DIR/events.log\"; done\n"))
	zw.Close()
	zipBytes := zipBuf.Bytes()

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sig := ed25519.Sign(priv, zipBytes)
	sum := sha256.Sum256(zipBytes)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/index.json":
			json.NewEncoder(w).Encode(RepoIndex{Plugins: []RepoEntry{{
				Name: "echoer", Version: "1.0.0", URL: srv.URL + "/echoer.zip",
				SHA256: hex.EncodeToString(sum[:]), Signature: base64.StdEncoding.EncodeToString(sig),
			}}})
		case "/echoer.zip":
			w.Write(zipBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	holder := store.NewHolder(st)
	st.SetSetting(SettingRepoURL, srv.URL+"/index.json")
	st.SetSetting(SettingRepoPubkey, base64.StdEncoding.EncodeToString(pub))

	mgr := NewManager(holder, dir, nil)
	defer mgr.StopAll()
	p, err := mgr.Install("echoer")
	if err != nil {
		t.Fatal(err)
	}
	if p.Version != "1.0.0" {
		t.Fatalf("version = %q", p.Version)
	}
	if err := mgr.SetEnabled("echoer", true); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	mgr.Dispatch("playback.start", map[string]any{"title": "Test Movie"})
	mgr.Dispatch("playback.stop", map[string]any{"title": "Ignored"})
	deadline := time.Now().Add(5 * time.Second)
	logPath := filepath.Join(dir, "plugins", "echoer", "events.log")
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(logPath); err == nil && strings.Contains(string(data), "Test Movie") {
			if strings.Contains(string(data), "Ignored") {
				t.Fatal("unsubscribed event was delivered")
			}
			fmt.Println("plugin event delivered")
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("plugin did not receive event")
}
