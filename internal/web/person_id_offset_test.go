package web

import (
	"testing"

	"hehe-emby/internal/library"
)

func TestPersonIDOffsetRoundTrip(t *testing.T) {
	if got := personEmbyID(31); got != 10000031 {
		t.Fatalf("personEmbyID(31)=%d", got)
	}
	if raw, ok := rawPersonID(10000031); !ok || raw != 31 {
		t.Fatalf("rawPersonID offset = %d,%v", raw, ok)
	}
	if raw, ok := rawPersonID(31); ok || raw != 31 {
		t.Fatalf("rawPersonID plain = %d,%v", raw, ok)
	}
}

func TestPersonImageTagRemoteNotConstant(t *testing.T) {
	a := personImageTag(library.Person{ImagePath: "https://image.tmdb.org/t/p/original/a.jpg"})
	b := personImageTag(library.Person{ImagePath: "https://image.tmdb.org/t/p/original/b.jpg"})
	if a == "1" || a == b || len(a) != 16 {
		t.Fatalf("tags %q %q", a, b)
	}
}
