// Origination admission (POST /v1/calls): what is accepted must be
// dialable, and the anti-storm slot must only ever be held by requests
// that actually dialled.
package api

import (
	"net/http"
	"testing"
	"time"

	"github.com/gvos-io/gvos-core/internal/shared/acl"
)

func originateCode(t *testing.T, h http.Handler, key, caller, callee string) int {
	t.Helper()
	return doKey(t, h, key, "POST", "/v1/calls", map[string]any{
		"caller": caller, "callee": callee, "account_id": "1000",
	}).Code
}

// TestCallOriginationRejectsUnratableCaller: the dialler INVITEs the
// caller number first (leg A), and /v1/call/start answers 404 for an
// unratable destination. A precheck that only looked at the callee
// accepted an origination that was doomed to fail on its first INVITE —
// after a call row, a risk reservation and an originate event.
func TestCallOriginationRejectsUnratableCaller(t *testing.T) {
	s := NewServer()
	h := MuxFor(s)
	key := issueKey(s, acl.RoleTenant, "agent1")

	if code := originateCode(t, h, key, "99999999999", "13900005678"); code != 404 {
		t.Fatalf("unratable caller = %d, want 404", code)
	}
	if code := originateCode(t, h, key, "13800001234", "99999999999"); code != 404 {
		t.Fatalf("unratable callee = %d, want 404", code)
	}
	// Both parties rateable: accepted.
	if code := originateCode(t, h, key, "13800001234", "13900005678"); code != 202 {
		t.Fatalf("rateable pair = %d, want 202", code)
	}
	if len(s.origCalls) != 1 {
		t.Errorf("%d origination rows after three requests, want 1 (refused requests created rows)", len(s.origCalls))
	}
}

// TestCallOriginationRefusedRequestDoesNotHoldThePair: the anti-storm
// slot is per (caller, callee). A request that was refused — blocked
// number, no rate — dialled nothing, and must not hold the pair: the
// tenant's retry right after the rule was lifted used to answer 409
// DUP_ORIGINATION.
func TestCallOriginationRefusedRequestDoesNotHoldThePair(t *testing.T) {
	s := NewServer()
	h := MuxFor(s)
	key := issueKey(s, acl.RoleTenant, "agent1")

	s.blocklist.Add(blocklistEntry("dest", "13800009999", false))
	if code := originateCode(t, h, key, "13800001234", "13800009999"); code != 403 {
		t.Fatalf("blocked destination = %d, want 403", code)
	}
	s.blocklist.Remove("", "black", "dest", "13800009999")
	if code := originateCode(t, h, key, "13800001234", "13800009999"); code != 202 {
		t.Fatalf("retry of a refused pair = %d, want 202 (the refused request held the anti-storm slot)", code)
	}

	// Same for a request refused by the rate check.
	if code := originateCode(t, h, key, "13900007777", "99999999999"); code != 404 {
		t.Fatalf("unratable callee = %d, want 404", code)
	}
	if code := originateCode(t, h, key, "13900007777", "13900005678"); code != 202 {
		t.Fatalf("same caller right after a no-rate refusal = %d, want 202", code)
	}

	// A request that DID dial still holds its pair.
	if code := originateCode(t, h, key, "13900007777", "13900005678"); code != 409 {
		t.Fatalf("repeat of a dialled pair = %d, want 409", code)
	}
}

// TestOriginationDedupeIsPruned: the dedupe map used to keep every pair
// ever dialled for the life of the process — a slow leak on a busy
// platform, one entry per distinct (caller, callee).
func TestOriginationDedupeIsPruned(t *testing.T) {
	s := NewServer()
	base := time.Now()
	s.origMu.Lock()
	for i := 0; i < 5000; i++ {
		s.origDedup[string(rune('A'+i%26))+string(rune('a'+i%23))+time.Duration(i).String()] = base.Add(-time.Hour)
	}
	s.origDedup["live|pair"] = base
	s.origMu.Unlock()

	// The next reservation, still inside the live pair's window, prunes
	// everything that has expired.
	if !s.origDedupReserve("fresh|pair", base.Add(origDedupWindow-time.Second)) {
		t.Fatal("fresh pair refused")
	}
	s.origMu.Lock()
	n := len(s.origDedup)
	_, liveHeld := s.origDedup["live|pair"]
	s.origMu.Unlock()
	if n > 10 {
		t.Errorf("dedupe map holds %d entries after the prune; entries past the window are never dropped", n)
	}
	if !liveHeld {
		t.Error("prune dropped a pair still inside its window")
	}
	// A pair inside its window is refused; the same pair after the
	// window is accepted again.
	if s.origDedupReserve("fresh|pair", base.Add(origDedupWindow+time.Second)) {
		t.Error("repeat inside the window accepted")
	}
	if !s.origDedupReserve("fresh|pair", base.Add(2*origDedupWindow+time.Second)) {
		t.Error("repeat after the window refused")
	}
	// Releasing a reservation frees the pair at once (a refused request).
	s.origDedupReserve("once|pair", base.Add(3*origDedupWindow))
	s.origDedupRelease("once|pair")
	if !s.origDedupReserve("once|pair", base.Add(3*origDedupWindow)) {
		t.Error("released pair still refused")
	}
}
