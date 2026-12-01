package auth

import "testing"

func TestPasswordHashVerify(t *testing.T) {
	h, err := HashPassword("secret-123")
	if err != nil {
		t.Fatal(err)
	}
	if !VerifyPassword("secret-123", h) {
		t.Error("correct password rejected")
	}
	if VerifyPassword("wrong", h) {
		t.Error("wrong password accepted")
	}
	if VerifyPassword("secret-123", "garbage") {
		t.Error("garbage hash accepted")
	}
}
