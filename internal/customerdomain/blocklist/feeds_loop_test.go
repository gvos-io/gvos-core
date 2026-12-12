package blocklist

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// TestRunFeedLoopStopReturns: stop() must terminate the loop even when
// the parent context is never cancelled (the boot path hands in
// context.Background()). It used to only stop the ticker and then wait
// on a goroutine that exits on ctx.Done() alone — a permanent block.
func TestRunFeedLoopStopReturns(t *testing.T) {
	l := New()
	l.Add(Entry{Kind: "black", Scope: "dest", Pattern: "99999", Source: "api"})
	feeds := ParseFeedSpec("fraud@http://127.0.0.1:1/x")
	stop := RunFeedLoop(context.Background(), l, feeds, time.Hour, time.Minute)

	done := make(chan struct{})
	go func() { stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("stop() did not return: the feed loop ignores stop without ctx cancellation")
	}
	// Idempotent: a second call must not panic or block.
	stop()
}

// TestFeedRefreshKeepsLiveStaticEntries: the API-owned (permanent)
// entries must survive every refresh — including ones added AFTER the
// loop started — and entries the API removed must not come back. The
// loop used to be handed one Snapshot() at start and Reload that
// captured set on every tick.
// waitFor polls cond until it holds or the budget runs out.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("condition never met: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// blocked reports whether number is rejected by a black prefix.
func blocked(l *List, number, scope string) bool {
	ok, _ := l.CheckScreen(number, scope)
	return !ok
}

func TestFeedRefreshKeepsLiveStaticEntries(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write([]byte("8613\n"))
	}))
	defer srv.Close()

	// The white entry sits in the src scope on purpose: a white entry in
	// dest would put that whole scope in default-deny.
	l := New()
	l.Add(Entry{Kind: "black", Scope: "dest", Pattern: "99999", Source: "api"})
	l.Add(Entry{Kind: "white", Scope: "src", Pattern: "1390000", Source: "api"})
	stop := RunFeedLoop(context.Background(), l, ParseFeedSpec("fraud@"+srv.URL), 20*time.Millisecond, time.Minute)
	defer stop()
	waitFor(t, "first feed entry applied", func() bool { return blocked(l, "8613800138000", "dest") })

	// Mutate the API-owned set after the loop is running.
	l.Add(Entry{Kind: "black", Scope: "dest", Pattern: "17000", Source: "api"})
	if n := l.Remove("", "black", "dest", "99999"); n != 1 {
		t.Fatalf("remove static = %d", n)
	}
	// Let at least two more refreshes land, then the state must hold.
	base := hits.Load()
	waitFor(t, "refresh after the mutation", func() bool { return hits.Load() >= base+2 })

	if !blocked(l, "170001234", "dest") {
		t.Error("static entry added after loop start was wiped by the refresh")
	}
	if blocked(l, "999991234", "dest") {
		t.Error("static entry removed by the API resurrected on refresh")
	}
	if ok, _ := l.CheckScreen("13900001234", "src"); !ok {
		t.Error("static white entry lost on refresh")
	}
	if !blocked(l, "8613800138000", "dest") {
		t.Error("feed entry missing after refresh")
	}
	// The white entry keeps its provenance (Source/Expiry) through a snapshot.
	for _, e := range l.Snapshot() {
		if e.Kind == "white" && e.Pattern == "1390000" {
			if e.Source != "api" {
				t.Errorf("white snapshot lost provenance: %+v", e)
			}
		}
	}
}

// TestFeedLoopSurvivesStallingFeed: a feed server that accepts the
// connection and never answers must not park the refresh loop. Before
// the fix each fetch ran on http.DefaultClient (no timeout) with the
// loop's own never-cancelled context, so the first tick blocked
// forever: the healthy feed was never fetched again and stop() hung.
func TestFeedLoopSurvivesStallingFeed(t *testing.T) {
	saved := feedFetchTimeout
	feedFetchTimeout = 100 * time.Millisecond
	defer func() { feedFetchTimeout = saved }()

	stall := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done() // never answer
	}))
	defer stall.Close()
	var goodHits atomic.Int32
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		goodHits.Add(1)
		w.Write([]byte("8613\n"))
	}))
	defer good.Close()

	l := New()
	feeds := []Feed{{Tag: "stall", URL: stall.URL + "/x"}, {Tag: "good", URL: good.URL + "/y"}}
	stop := RunFeedLoop(context.Background(), l, feeds, 20*time.Millisecond, time.Minute)

	// The stalling feed is listed first; the healthy one must still be
	// applied, and refreshed more than once (the loop keeps ticking).
	deadline := time.Now().Add(5 * time.Second)
	for goodHits.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := goodHits.Load(); n < 2 {
		t.Fatalf("healthy feed fetched %d times: the refresh loop is parked on the stalling feed", n)
	}
	if ok, pat := l.CheckScreen("8613800138000", "dest"); ok || pat != "8613" {
		t.Errorf("healthy feed entry not applied: ok=%v pat=%q", ok, pat)
	}

	done := make(chan struct{})
	go func() { stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("stop() blocked behind an in-flight stalling fetch")
	}
}

// TestRefreshDoesNotUndoConcurrentAPIMutation: a rule removed (or
// added) through the API while feeds are being fetched must not be
// resurrected (or wiped) by the refresh that started before it. The
// swap has to be atomic with Add/Remove — "read static, fetch, reload
// everything" leaves a window as long as the fetch.
func TestRefreshDoesNotUndoConcurrentAPIMutation(t *testing.T) {
	inFetch := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(inFetch)
		<-release
		w.Write([]byte("8613\n"))
	}))
	defer srv.Close()

	l := New()
	l.Add(Entry{Kind: "black", Scope: "dest", Pattern: "99999", Source: "api"})
	done := make(chan int, 1)
	go func() { done <- RefreshAll(context.Background(), l, ParseFeedSpec("fraud@"+srv.URL), time.Minute) }()
	<-inFetch // the fetch is in flight: its caller already started the pass
	l.Remove("", "black", "dest", "99999")
	l.Add(Entry{Kind: "black", Scope: "dest", Pattern: "17000", Source: "api"})
	close(release)
	<-done

	if ok, _ := l.CheckScreen("999991234", "dest"); !ok {
		t.Error("entry removed during the fetch was resurrected by the refresh")
	}
	if ok, _ := l.CheckScreen("170001234", "dest"); ok {
		t.Error("entry added during the fetch was wiped by the refresh")
	}
	if ok, _ := l.CheckScreen("8613800138000", "dest"); ok {
		t.Error("feed entry not applied")
	}
	// Switching the feed off keeps the API-owned set and drops only
	// the dynamic entries.
	l.ReloadDynamic(nil)
	if ok, _ := l.CheckScreen("8613800138000", "dest"); !ok {
		t.Error("dynamic entry survived ReloadDynamic(nil)")
	}
	if ok, _ := l.CheckScreen("170001234", "dest"); ok {
		t.Error("static entry lost on ReloadDynamic(nil)")
	}
}
