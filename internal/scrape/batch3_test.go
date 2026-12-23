package scrape

import (
	"path/filepath"
	"testing"
	"time"

	"hehe-emby/internal/library"
	"hehe-emby/internal/settings"
	"hehe-emby/internal/store"
)

func batch3Svc(t *testing.T) (*Service, *library.Service, *store.Holder) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	holder := store.NewHolder(st)
	lib := library.NewService(holder)
	svc := NewService(holder, lib, filepath.Join(dir, "metadata"), nil)
	return svc, lib, holder
}

func TestStrmBreakerLifecycle(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	b := newStrmBreaker(func() time.Time { return now })
	threshold, cooldown := 3, 30*time.Minute
	for i := 0; i < 2; i++ {
		if !b.admit() {
			t.Fatal("closed breaker must admit")
		}
		b.record(false, threshold, cooldown)
	}
	if b.state != breakerClosed {
		t.Fatalf("state = %s after 2 failures, want closed", b.state)
	}
	b.record(false, threshold, cooldown)
	if b.state != breakerOpen {
		t.Fatalf("state = %s after threshold, want open", b.state)
	}
	if b.admit() {
		t.Fatal("open breaker must skip probes during cooldown")
	}
	now = now.Add(31 * time.Minute)
	if !b.admit() {
		t.Fatal("half-open must admit one trial after cooldown")
	}
	if b.admit() {
		t.Fatal("half-open admits exactly one trial")
	}
	b.record(false, threshold, cooldown)
	if b.state != breakerOpen || b.admit() {
		t.Fatal("failed trial must re-open for another cooldown")
	}
	now = now.Add(31 * time.Minute)
	if !b.admit() {
		t.Fatal("second half-open trial must be admitted")
	}
	b.record(true, threshold, cooldown)
	if b.state != breakerClosed || b.consecFail != 0 {
		t.Fatalf("success must close and reset, state=%s fails=%d", b.state, b.consecFail)
	}
}

func TestBreakerStatusVisible(t *testing.T) {
	svc, _, holder := batch3Svc(t)
	holder.Get().SetSetting("cfg_strm_probe_breaker_threshold", "2")
	now := time.Unix(1_700_000_000, 0)
	svc.now = func() time.Time { return now }
	svc.breaker.now = svc.now
	svc.breaker.record(false, 2, 30*time.Minute)
	svc.breaker.record(false, 2, 30*time.Minute)
	st := svc.breakerStatus()
	if st.State != "open" || st.ConsecutiveFailures != 2 || st.Threshold != 2 {
		t.Fatalf("breaker status = %+v", st)
	}
	if st.CooldownUntil == nil || *st.CooldownUntil != now.Add(30*time.Minute).Unix() {
		t.Fatalf("cooldown_until = %v", st.CooldownUntil)
	}
	if st.CooldownRemainingS == nil || *st.CooldownRemainingS != 1800 {
		t.Fatalf("cooldown_remaining_s = %v", st.CooldownRemainingS)
	}
	now = now.Add(31 * time.Minute)
	if st := svc.breakerStatus(); st.State != "half-open" {
		t.Fatalf("after cooldown state = %s, want half-open", st.State)
	}
}

func TestPauseStopsClaimingAndResumes(t *testing.T) {
	svc, _, holder := batch3Svc(t)
	// Pause on: pool must not claim; resume mid-run lets it finish.
	holder.Get().SetSetting("cfg_scrape_paused", "1")
	claimed := make(chan int, 4)
	done := make(chan struct{})
	go func() {
		svc.runPool(2,
			func() int { return 2 },
			func() bool { return settings.Paused(holder, "scrapePaused") },
			func(i int) { claimed <- i }, nil)
		close(done)
	}()
	select {
	case i := <-claimed:
		t.Fatalf("claimed job %d while paused", i)
	case <-time.After(350 * time.Millisecond):
	}
	holder.Get().SetSetting("cfg_scrape_paused", "0")
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("pool did not finish after resume")
	}
	if len(claimed) != 2 {
		t.Fatalf("claimed = %d, want 2", len(claimed))
	}
}

func TestDynamicConcurrencyGate(t *testing.T) {
	svc, _, _ := batch3Svc(t)
	limit := 1
	var inFlight, maxInFlight int
	var mu = make(chan struct{}, 1)
	mu <- struct{}{}
	done := make(chan struct{})
	go func() {
		svc.runPool(4,
			func() int { return limit },
			func() bool { return false },
			func(i int) {
				<-mu
				inFlight++
				if inFlight > maxInFlight {
					maxInFlight = inFlight
				}
				mu <- struct{}{}
				time.Sleep(120 * time.Millisecond)
				<-mu
				inFlight--
				mu <- struct{}{}
			}, nil)
		close(done)
	}()
	time.Sleep(60 * time.Millisecond)
	limit = 4 // raise mid-run: later claims may parallelize
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("pool did not finish")
	}
	if maxInFlight < 2 {
		t.Fatalf("raising concurrency mid-run had no effect, max in flight = %d", maxInFlight)
	}
}

func TestAdminStatusShape(t *testing.T) {
	svc, _, holder := batch3Svc(t)
	settings.RecordUsage(holder, "tmdb")
	st, err := svc.AdminStatusFor(0, "0.17.0")
	if err != nil {
		t.Fatal(err)
	}
	if st.Version != "0.17.0" {
		t.Fatalf("version = %q", st.Version)
	}
	if st.Queues.MarkersPending != nil {
		t.Fatal("markers_pending must be null (untracked), not fake 0")
	}
	if st.Rates.ScrapePerMinute != nil {
		t.Fatal("scrape rate with no completions must be null")
	}
	if len(st.Usage) != 1 || st.Usage[0].Provider != "tmdb" || st.Usage[0].Count != 1 {
		t.Fatalf("usage = %+v", st.Usage)
	}
	if st.Paused["scrapePaused"] {
		t.Fatal("scrapePaused default must be false")
	}
	if st.Breaker.State != "closed" || st.Breaker.CooldownUntil != nil {
		t.Fatalf("breaker = %+v", st.Breaker)
	}
}
