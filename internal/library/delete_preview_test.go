package library

import "testing"

func TestPreviewDelete(t *testing.T) {
	versions := []VersionFile{{Path: "/media/a.mkv", Size: 100}, {Path: "/media2/b.mkv", Size: 50}, {Path: "/other/c.mkv", Size: 10}}
	p, err := PreviewDelete(DeleteDeep, versions, []string{"/media"})
	if err != nil {
		t.Fatal(err)
	}
	// /media2 must not match /media prefix
	if len(p.Files) != 1 || p.TotalBytes != 100 || len(p.KeptFiles) != 2 {
		t.Fatalf("preview = %+v", p)
	}
	n, _ := PreviewDelete(DeleteNormal, versions, []string{"/media"})
	if len(n.Files) != 0 || len(n.KeptFiles) != 3 {
		t.Fatalf("normal = %+v", n)
	}
	if _, err := PreviewDelete("nuke", versions, nil); err == nil {
		t.Fatal("unknown mode accepted")
	}
}
