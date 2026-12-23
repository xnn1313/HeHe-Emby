package backup

import (
	"archive/zip"
	"os"
	"path/filepath"
	"testing"
)

func writeZip(t *testing.T, entries map[string]string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "b.zip")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for name, body := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()
	return p
}

func TestVerifyOK(t *testing.T) {
	p := writeZip(t, map[string]string{
		"manifest.json":     `{"version":1,"created_at":1,"server_version":"0.19.0","db_kind":"sqlite","include_metadata":true}`,
		"database.snapshot": "db",
		"config.json":       "{}",
		"metadata/a.jpg":    "img",
	})
	rep, err := Verify(p)
	if err != nil || !rep.OK {
		t.Fatalf("rep=%+v err=%v", rep, err)
	}
	if rep.Categories["metadata"] != 1 || rep.Categories["database"] != 1 {
		t.Fatalf("categories = %v", rep.Categories)
	}
	for _, e := range rep.Entries {
		if len(e.SHA256) != 64 {
			t.Fatalf("entry %s sha256 len %d", e.Name, len(e.SHA256))
		}
	}
}

func TestVerifyProblems(t *testing.T) {
	p := writeZip(t, map[string]string{
		"manifest.json": `{"version":1,"db_kind":"mysql","include_metadata":true}`,
		"../evil":       "x",
	})
	rep, err := Verify(p)
	if err != nil {
		t.Fatal(err)
	}
	if rep.OK || len(rep.Problems) < 3 {
		t.Fatalf("expected problems, got %+v", rep.Problems)
	}
}
