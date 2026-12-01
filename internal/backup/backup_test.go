package backup

import (
	"os"
	"path/filepath"
	"testing"

	"nova-server/internal/store"
)

func TestBackupCreateAndStage(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "nova.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st.SetSetting("k", "v")
	os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"x":1}`), 0o600)

	svc := NewService(dir, "test", func(tmpPath string) (string, error) {
		_, err := st.DB.Exec(`VACUUM INTO '` + tmpPath + `'`)
		return "sqlite", err
	}, nil)
	info, err := svc.Create(false, 5)
	if err != nil {
		t.Fatal(err)
	}
	p, err := svc.Path(info.Name)
	if err != nil {
		t.Fatal(err)
	}
	m, err := ReadManifest(p)
	if err != nil || m.DBKind != "sqlite" {
		t.Fatalf("manifest = %+v, %v", m, err)
	}
	// Extract and verify snapshot is a readable DB with the setting.
	out := t.TempDir()
	if err := ExtractTo(p, out); err != nil {
		t.Fatal(err)
	}
	st2, err := store.Open(filepath.Join(out, "database.snapshot"))
	if err != nil {
		t.Fatal(err)
	}
	v, _ := st2.GetSetting("k")
	st2.Close()
	if v != "v" {
		t.Fatalf("setting in snapshot = %q", v)
	}
	// Stage restore.
	if _, err := svc.StageRestore(info.Name); err != nil {
		t.Fatal(err)
	}
	if PendingRestore(dir) != p {
		t.Fatalf("pending = %q, want %q", PendingRestore(dir), p)
	}
	// List + delete.
	list, _ := svc.List()
	if len(list) != 1 {
		t.Fatalf("list = %d", len(list))
	}
	if err := svc.Delete(info.Name); err != nil {
		t.Fatal(err)
	}
	list, _ = svc.List()
	if len(list) != 0 {
		t.Fatalf("list after delete = %d", len(list))
	}
}
