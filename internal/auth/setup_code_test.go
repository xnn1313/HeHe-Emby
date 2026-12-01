package auth

import (
	"path/filepath"
	"testing"
	"time"

	"nova-server/internal/store"
)

func TestVerifySetupCodeFullWidth(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := NewService(store.NewHolder(st), filepath.Join(dir, "setup_code.txt"), time.Hour)
	code, err := svc.EnsureSetupCode()
	if err != nil || len(code) != 6 {
		t.Fatalf("code = %q, %v", code, err)
	}
	// Full-width version of the same digits must verify.
	fw := ""
	for _, c := range code {
		fw += string('０' + (c - '0'))
	}
	if err := svc.VerifySetupCode(fw); err != nil {
		t.Fatalf("full-width code rejected: %v", err)
	}
	if err := svc.VerifySetupCode(" " + code + " "); err != nil {
		t.Fatalf("padded code rejected: %v", err)
	}
	if err := svc.VerifySetupCode("000000"); err == nil {
		t.Fatal("wrong code accepted")
	}
}
