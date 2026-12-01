package ratelimit

import (
	"testing"
	"time"
)

func TestBurstThenBlock(t *testing.T) {
	l := New()
	now := time.Unix(1000, 0)
	l.now = func() time.Time { return now }
	for i := 0; i < 5; i++ {
		if !l.Allow(Login, "1.2.3.4") {
			t.Fatalf("request %d should pass within burst", i)
		}
	}
	if l.Allow(Login, "1.2.3.4") {
		t.Fatal("6th request should be blocked")
	}
	// Different key has its own bucket.
	if !l.Allow(Login, "5.6.7.8") {
		t.Fatal("other key should pass")
	}
	// After 12s one token refills (5/min).
	now = now.Add(12 * time.Second)
	if !l.Allow(Login, "1.2.3.4") {
		t.Fatal("should pass after refill")
	}
}
