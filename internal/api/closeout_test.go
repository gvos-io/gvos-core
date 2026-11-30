package api

import (
	"net/http"
	"testing"

	"github.com/gvos-io/gvos-core/internal/shared/acl"
)

// P1-3: a tenant reads recordings only for calls in its account tree.
// Memory mode has no recording rows, so an in-scope read is the 503
// that means "authorized, storage unavailable" — an out-of-scope read
// is 404 and must not reveal the call.
func TestRecordingTenantScope(t *testing.T) {
	s := NewServer()
	h := MuxFor(s)
	code, out := cov(t, h, "internal:test-internal-token", "POST", "/v1/call/start", map[string]any{
		"call_id": "rec-scope-1", "from_user": "1000", "to_user": "8613800138000",
	})
	if code != 200 {
		t.Fatalf("start = %d %v", code, out)
	}
	own := issueKey(s, acl.RoleTenant, "agent1")
	other := issueKey(s, acl.RoleTenant, "nobody")
	if code, out = cov(t, h, own, "GET", "/v1/recording/rec-scope-1", nil); code != 503 {
		t.Fatalf("in-scope recording = %d %v (want 503, pg off)", code, out)
	}
	if code, out = cov(t, h, other, "GET", "/v1/recording/rec-scope-1", nil); code != 404 {
		t.Fatalf("out-of-scope recording = %d %v (want 404)", code, out)
	}
	if code, _ = cov(t, h, other, "GET", "/v1/stream/rec-scope-1", nil); code != 404 {
		t.Fatalf("out-of-scope media = %d (want 404)", code)
	}
}

func TestBlocklistListUsesTotal(t *testing.T) {
	s := NewServer()
	h := MuxFor(s)
	if code, _ := cov(t, h, adminToken, "POST", "/v1/admin/blocklist-entries", map[string]any{
		"kind": "black", "scope": "dest", "pattern": "86139",
	}); code != 201 {
		t.Fatalf("add = %d", code)
	}
	code, out := cov(t, h, adminToken, "GET", "/v1/admin/blocklist-entries", nil)
	if code != 200 {
		t.Fatalf("list = %d %v", code, out)
	}
	if _, ok := out["rules"]; ok {
		t.Fatalf("blocklist list still exposes integer rules: %v", out["rules"])
	}
	if out["total"] == nil || out["count"] == nil {
		t.Fatalf("list missing total/count: %v", out)
	}
}

func TestCustomerPlanesAreRateLimited(t *testing.T) {
	if !rateLimitedPath("/v1/recording/abc") || !rateLimitedPath("/v1/calls") || !rateLimitedPath("/v1/calls/x") {
		t.Fatal("recording and origination must share the caller rate limit")
	}
	if rateLimitedPath("/v1/call/start") || rateLimitedPath("/healthz") || rateLimitedPath("/v1/stream/abc") {
		t.Fatal("signaling, health and the media websocket stay unlimited")
	}
	_ = http.StatusTooManyRequests
}
