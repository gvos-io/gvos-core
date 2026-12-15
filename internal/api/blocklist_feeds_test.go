// Regression tests for the dynamic blocklist feed lifecycle
// (PUT/DELETE /v1/admin/blocklist-sources, boot attach).
//
// The original defect: RunFeedLoop's stop only halted the ticker and
// then waited on a goroutine that exits on ctx.Done() alone. The boot
// path hands in a context that is never cancelled, and the DELETE
// handler called that stop while holding cfgMu for writing — so the
// handler blocked forever, the write lock stayed held, and callStart
// (which takes cfgMu.RLock for the rate table) never returned again.
package api

import (
	"context"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// callStartOK probes the hot path that reads the rate table under
// cfgMu.RLock; it must answer within the budget on every path.
func callStartOK(t *testing.T, s *Server) {
	t.Helper()
	done := make(chan int, 1)
	go func() {
		code, _ := s.callStart(callStartReq{CallID: "probe-" + time.Now().Format("150405.000000000"), From: "1000", To: "13900005678"})
		done <- code
	}()
	select {
	case code := <-done:
		if code != 200 && code != 409 {
			t.Fatalf("callStart probe = %d, want 200", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("callStart is wedged: cfgMu is still held by the feed admin path")
	}
}

// runsIn invokes fn on its own goroutine and fails when it does not
// return within the budget.
func runsIn(t *testing.T, what string, d time.Duration, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { fn(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s did not return within %s", what, d)
	}
}

func TestBlocklistFeedDeleteDoesNotWedgeCallPlane(t *testing.T) {
	s := NewServer()
	h := MuxFor(s)
	// Boot with feeds on and a context that is never cancelled — the
	// production shape (main.go passes a Background-derived ctx).
	AttachBlocklistFeeds(s, "fraud@http://127.0.0.1:1/feed", context.Background())
	s.blocklist.Add(blocklistEntry("dest", "8613", false))

	runsIn(t, "DELETE /v1/admin/blocklist-sources", 3*time.Second, func() {
		if rec := doAdmin(t, h, "DELETE", "/v1/admin/blocklist-sources", nil); rec.Code != 200 {
			t.Errorf("delete = %d, want 200", rec.Code)
		}
	})
	callStartOK(t, s)
	// Feeds off: the loop is gone and the spec is cleared.
	s.feedMu.Lock()
	stopped := s.feedStop == nil
	s.feedMu.Unlock()
	if !stopped {
		t.Error("feed loop still registered after DELETE")
	}
	s.cfg.mu.RLock()
	spec := s.cfg.feedsSpec
	s.cfg.mu.RUnlock()
	if spec != "" {
		t.Errorf("feedsSpec = %q after DELETE, want empty", spec)
	}
	// The API-owned rule survived the feeds-off reload.
	if ok, _ := s.blocklist.CheckScreen("8613800138000", "dest"); ok {
		t.Error("API-owned blocklist entry lost when feeds were switched off")
	}
}

func TestBlocklistFeedPutReplacesBootLoopWithoutHanging(t *testing.T) {
	s := NewServer()
	h := MuxFor(s)
	AttachBlocklistFeeds(s, "old@http://127.0.0.1:1/old", context.Background())

	// A PUT after a boot-attached loop used to block on the boot loop's
	// stop (ctx never cancelled) — with cfgMu held.
	runsIn(t, "PUT /v1/admin/blocklist-sources (after boot attach)", 3*time.Second, func() {
		rec := doAdmin(t, h, "PUT", "/v1/admin/blocklist-sources", map[string]any{"spec": "new@http://127.0.0.1:1/new"})
		if rec.Code != 200 {
			t.Errorf("put = %d, want 200", rec.Code)
		}
	})
	callStartOK(t, s)
	// Two more PUTs back to back: each restart stops the previous
	// loop first (cancel, then wait) — never a stop-then-cancel hang.
	for i := 0; i < 2; i++ {
		runsIn(t, "PUT /v1/admin/blocklist-sources (restart)", 3*time.Second, func() {
			if rec := doAdmin(t, h, "PUT", "/v1/admin/blocklist-sources", map[string]any{"spec": "new@http://127.0.0.1:1/new"}); rec.Code != 200 {
				t.Errorf("put = %d, want 200", rec.Code)
			}
		})
	}
	callStartOK(t, s)
}

func TestBlocklistSourcesPutAppliesNewSpec(t *testing.T) {
	s := NewServer()
	h := MuxFor(s)
	// Feeds off at boot (the common shape): the admin turns them on.
	AttachBlocklistFeeds(s, "", context.Background())
	if rec := doAdmin(t, h, "PUT", "/v1/admin/blocklist-sources", map[string]any{"spec": "fraud@http://127.0.0.1:1/feed"}); rec.Code != 200 {
		t.Fatalf("put = %d", rec.Code)
	}
	// The spec the loop runs must be the one that was just saved.
	s.cfg.mu.RLock()
	spec := s.cfg.feedsSpec
	s.cfg.mu.RUnlock()
	if spec != "fraud@http://127.0.0.1:1/feed" {
		t.Errorf("feedsSpec = %q, want the PUT body (the loop ran the stale spec)", spec)
	}
	s.feedMu.Lock()
	running := s.feedStop != nil
	s.feedMu.Unlock()
	if !running {
		t.Error("feed loop not running after a PUT with a non-empty spec")
	}
	// GET reports what is live.
	if rec := doAdmin(t, h, "GET", "/v1/admin/blocklist-sources", nil); rec.Code != 200 {
		t.Errorf("get = %d", rec.Code)
	}
}

// TestBlocklistFeedRestartConcurrent: concurrent PUT/DELETE calls are
// serialised — exactly one loop is left behind, and it is stoppable.
func TestBlocklistFeedRestartConcurrent(t *testing.T) {
	s := NewServer()
	h := MuxFor(s)
	AttachBlocklistFeeds(s, "a@http://127.0.0.1:1/a", context.Background())

	var wg sync.WaitGroup
	var mu sync.Mutex
	codes := map[int]int{}
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var rec *httptest.ResponseRecorder
			if i%2 == 0 {
				rec = doAdmin(t, h, "PUT", "/v1/admin/blocklist-sources", map[string]any{"spec": "b@http://127.0.0.1:1/b"})
			} else {
				rec = doAdmin(t, h, "DELETE", "/v1/admin/blocklist-sources", nil)
			}
			mu.Lock()
			codes[rec.Code]++
			mu.Unlock()
		}(i)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("concurrent feed admin calls deadlocked")
	}
	for code, n := range codes {
		if code != 200 {
			t.Errorf("%d calls answered %d, want 200", n, code)
		}
	}
	callStartOK(t, s)
	// Leave feeds off and prove the surviving loop (if any) stops.
	runsIn(t, "final DELETE", 3*time.Second, func() {
		doAdmin(t, h, "DELETE", "/v1/admin/blocklist-sources", nil)
	})
}

// TestBlocklistFeedStallingServer: switching feeds off must not wait on
// anything even when the configured feed server is unreachable/stalling.
func TestBlocklistFeedStallingServer(t *testing.T) {
	s := NewServer()
	h := MuxFor(s)
	AttachBlocklistFeeds(s, "", context.Background())
	runsIn(t, "PUT with a dead feed", 3*time.Second, func() {
		rec := doAdmin(t, h, "PUT", "/v1/admin/blocklist-sources", map[string]any{"spec": "dead@http://127.0.0.1:1/x"})
		if rec.Code != 200 {
			t.Errorf("put = %d", rec.Code)
		}
	})
	runsIn(t, "DELETE after a dead feed", 3*time.Second, func() {
		doAdmin(t, h, "DELETE", "/v1/admin/blocklist-sources", nil)
	})
	callStartOK(t, s)
}
