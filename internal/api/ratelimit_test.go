package api

import (
	"net/http"
	"net/http/httptest"
	"strconv"

	"github.com/gvos-io/gvos-core/internal/shared/acl"
	"testing"
	"time"
)

func TestRateLimiterBurstAndRefill(t *testing.T) {
	rl := newRateLimiter(5, 2) // 5 burst, 2/s refill
	now := time.Now()
	for i := 0; i < 5; i++ {
		if !rl.allow("k", now.Add(time.Duration(i)*time.Millisecond)) {
			t.Fatalf("burst %d rejected", i)
		}
	}
	if rl.allow("k", now.Add(5*time.Millisecond)) {
		t.Fatal("6th request within burst must be rejected")
	}
	// Refill: 1s later 2 more tokens.
	if !rl.allow("k", now.Add(time.Second)) {
		t.Fatal("refill after 1s failed")
	}
	if !rl.allow("k", now.Add(time.Second+time.Millisecond)) {
		t.Fatal("second refilled token rejected")
	}
	// Separate key has its own bucket.
	if !rl.allow("other", now) {
		t.Fatal("independent bucket contaminated")
	}
}

func TestWithRateLimit429AndRetryAfter(t *testing.T) {
	t.Setenv("GVOS_RATE_BURST", "3")
	t.Setenv("GVOS_RATE_RPS", "1")
	s := NewServer()
	h := s.MuxForTest()
	probe := func() int {
		req := httptest.NewRequest("GET", "/v1/admin/rates", nil)
		req.RemoteAddr = "10.9.9.9:1234"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	for i := 0; i < 3; i++ {
		if c := probe(); c == http.StatusTooManyRequests {
			t.Fatalf("request %d limited too early", i)
		}
	}
	if c := probe(); c != http.StatusTooManyRequests {
		t.Fatalf("4th request = %d, want 429", c)
	}
	// Retry-After present and positive.
	req := httptest.NewRequest("GET", "/v1/admin/rates", nil)
	req.RemoteAddr = "10.9.9.9:1234"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("429 without Retry-After")
	}
}

func TestWithRateLimitDisabled(t *testing.T) {
	t.Setenv("GVOS_RATE_BURST", "0")
	s := NewServer()
	h := s.MuxForTest()
	for i := 0; i < 50; i++ {
		req := httptest.NewRequest("GET", "/v1/admin/rates", nil)
		req.RemoteAddr = "10.9.9.8:1234"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code == http.StatusTooManyRequests {
			t.Fatalf("limiter active while disabled (request %d)", i)
		}
	}
}

// The signaling plane must never be token-bucketed: its natural rate
// IS the CPS admission gate and a limiter here would shadow the
// billing gate's own 429s (regression: the limiter used to wrap the
// whole mux, clamping /v1/call/* to ~20 rps per IP).
func TestRateLimitSkipsSignalingPlane(t *testing.T) {
	t.Setenv("GVOS_RATE_BURST", "1")
	t.Setenv("GVOS_RATE_RPS", "1")
	s := NewServer()
	h := s.MuxForTest()
	for i := 0; i < 30; i++ {
		req := httptest.NewRequest("GET", "/v1/stats", nil)
		req.RemoteAddr = "10.9.9.7:1234"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code == http.StatusTooManyRequests {
			t.Fatalf("signaling plane request %d was rate-limited", i)
		}
	}
	// Control: the admin plane on the same mux does limit.
	req := httptest.NewRequest("GET", "/v1/admin/rates", nil)
	req.RemoteAddr = "10.9.9.7:1234"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	// First admin hit may pass (fresh bucket); exhaust it.
	for i := 0; i < 3 && rec.Code != http.StatusTooManyRequests; i++ {
		req = httptest.NewRequest("GET", "/v1/admin/rates", nil)
		req.RemoteAddr = "10.9.9.7:1234"
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
	}
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("admin plane never limited (last code %d)", rec.Code)
	}
}

// Keying: two callers with different KNOWN bearer tokens get
// independent buckets; unknown tokens and tokenless callers share the
// source-IP bucket (rotating random bearer values must not mint fresh
// buckets — TestRateLimitRotatingBearerDoesNotBypass).
func TestClientKeyBearerSeparation(t *testing.T) {
	s := NewServer()
	keyA := issueKey(s, acl.RoleAdmin, demoTenant)
	keyB := issueKey(s, acl.RoleAdmin, demoTenant)
	mk := func(tok string) *http.Request {
		req := httptest.NewRequest("GET", "/v1/admin/rates", nil)
		req.RemoteAddr = "10.9.9.4:1234"
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		return req
	}
	if s.clientKey(mk(keyA)) == s.clientKey(mk(keyB)) {
		t.Fatal("different known bearer tokens share one bucket")
	}
	if s.clientKey(mk(keyA)) != s.clientKey(mk(keyA)) {
		t.Fatal("same bearer token must map to one stable bucket")
	}
	if s.clientKey(mk("")) != s.clientKey(mk("")) {
		t.Fatal("tokenless callers must share the IP bucket")
	}
	// Unknown tokens fall back to the IP bucket — the same bucket a
	// tokenless caller from that IP gets.
	if s.clientKey(mk("gvos_admin_unknown")) != s.clientKey(mk("")) {
		t.Fatal("unknown bearer token must fall back to the IP bucket")
	}
}

// Rotating random bearer values must not bypass the per-IP bucket.
// Each unknown token used to mint a fresh full-burst bucket, so an
// attacker got unlimited attempts AND unbounded bucket-map growth.
func TestRateLimitRotatingBearerDoesNotBypass(t *testing.T) {
	t.Setenv("GVOS_RATE_BURST", "3")
	t.Setenv("GVOS_RATE_RPS", "1")
	s := NewServer()
	h := s.MuxForTest()
	limited := false
	for i := 0; i < 12; i++ {
		req := httptest.NewRequest("GET", "/v1/admin/rates", nil)
		req.RemoteAddr = "10.9.9.6:1234"
		req.Header.Set("Authorization", "Bearer gvos_admin_random"+strconv.Itoa(i))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code == http.StatusTooManyRequests {
			limited = true
			break
		}
	}
	if !limited {
		t.Fatal("12 requests with 12 different unknown bearer tokens all passed: rotating tokens bypasses the per-IP limit")
	}
}

// A KNOWN key keeps its own bucket (the documented per-key isolation),
// and exhausting one key's bucket does not starve another key.
func TestRateLimitKnownKeysKeepOwnBuckets(t *testing.T) {
	t.Setenv("GVOS_RATE_BURST", "3")
	t.Setenv("GVOS_RATE_RPS", "1")
	s := NewServer()
	h := s.MuxForTest()
	keyA := issueKey(s, acl.RoleAdmin, demoTenant)
	keyB := issueKey(s, acl.RoleAdmin, demoTenant)
	probe := func(tok string) int {
		req := httptest.NewRequest("GET", "/v1/admin/rates", nil)
		req.RemoteAddr = "10.9.9.5:1234"
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	// Exhaust key A's bucket.
	limited := false
	for i := 0; i < 8; i++ {
		if probe(keyA) == http.StatusTooManyRequests {
			limited = true
			break
		}
	}
	if !limited {
		t.Fatal("known key A was never rate-limited")
	}
	// Key B still has its own full bucket.
	if c := probe(keyB); c == http.StatusTooManyRequests {
		t.Fatal("key B shares key A's exhausted bucket")
	}
}
