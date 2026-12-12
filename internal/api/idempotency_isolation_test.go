// Idempotency-Key isolation and failure semantics.
//
// The original defects:
//   - the registry key was method+path+client-key with NO caller
//     identity: tenant B replaying tenant A's client key received A's
//     stored response verbatim — A's account ids, SIP credentials and
//     balances leaked across the tenancy boundary, and B's own request
//     never ran;
//   - 5xx responses were cached for the whole 24h TTL: one transient
//     platform failure pinned the key, and every retry replayed the
//     failure even after the platform recovered;
//   - the cfg.reload "keys" handler reset the ACL without setting
//     keysEverLoaded, so a replica that learned keys via the bus (and
//     then saw them all revoked) fell back to the legacy constant
//     admin token — the P0-1 downgrade the flag exists to prevent.
package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gvos-io/gvos-core/internal/shared/acl"
)

func doKeyIdem(t *testing.T, h http.Handler, key, idemKey, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Authorization", "Bearer "+key)
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// TestIdempotencyKeyIsScopedToCaller: the same client key from two
// different API keys are two different operations.
func TestIdempotencyKeyIsScopedToCaller(t *testing.T) {
	s := NewServer()
	h := MuxFor(s)
	keyA := issueKey(s, acl.RoleTenant, "agent1")
	keyB := issueKey(s, acl.RoleTenant, "agent1")

	recA := doKeyIdem(t, h, keyA, "shared-1", "POST", "/v1/tenant/accounts",
		map[string]any{"username": "idem-a", "initial_credit": 1})
	if recA.Code != 201 {
		t.Fatalf("first create = %d body=%s", recA.Code, recA.Body.String())
	}
	recB := doKeyIdem(t, h, keyB, "shared-1", "POST", "/v1/tenant/accounts",
		map[string]any{"username": "idem-b", "initial_credit": 1})
	if recB.Code != 201 {
		t.Fatalf("second caller with the same client key = %d body=%s, want its own 201", recB.Code, recB.Body.String())
	}
	if recB.Header().Get("X-Idempotent-Replay") == "true" {
		t.Fatal("caller B was served caller A's stored response (idempotency key is not scoped to the caller)")
	}
	var a, b struct {
		ID          string `json:"id"`
		Username    string `json:"username"`
		SIPPassword string `json:"sip_password"`
	}
	_ = json.Unmarshal(recA.Body.Bytes(), &a)
	_ = json.Unmarshal(recB.Body.Bytes(), &b)
	if b.Username != "idem-b" || b.ID == a.ID || b.SIPPassword == a.SIPPassword {
		t.Errorf("caller B got A's response: A=%+v B=%+v", a, b)
	}
	// Same caller, same key: a genuine replay (that is the feature).
	recA2 := doKeyIdem(t, h, keyA, "shared-1", "POST", "/v1/tenant/accounts",
		map[string]any{"username": "idem-a", "initial_credit": 1})
	if recA2.Code != 201 || recA2.Header().Get("X-Idempotent-Replay") != "true" {
		t.Errorf("same-caller replay = %d replay-header=%q, want a verbatim 201 replay",
			recA2.Code, recA2.Header().Get("X-Idempotent-Replay"))
	}
	if recA2.Body.String() != recA.Body.String() {
		t.Error("same-caller replay is not verbatim")
	}
}

// TestIdempotencyDoesNotCache5xx: a transient platform failure must
// not pin the key for the TTL — the retry after recovery runs for real.
func TestIdempotencyDoesNotCache5xx(t *testing.T) {
	s, mr, h := newRedisServer(t)
	key := issueKey(s, acl.RoleTenant, "agent1")

	mr.Close() // the balance authority dies
	rec := doKeyIdem(t, h, key, "retry-1", "POST", "/v1/tenant/accounts",
		map[string]any{"username": "retry-child", "initial_credit": 1})
	if rec.Code < 500 {
		t.Fatalf("provision with the authority down = %d, want a 5xx", rec.Code)
	}

	mr.Restart() // …and comes back
	rec2 := doKeyIdem(t, h, key, "retry-1", "POST", "/v1/tenant/accounts",
		map[string]any{"username": "retry-child", "initial_credit": 1})
	if rec2.Header().Get("X-Idempotent-Replay") == "true" {
		t.Fatalf("retry replayed the cached %d instead of running: body=%s", rec2.Code, rec2.Body.String())
	}
	if rec2.Code != 201 {
		t.Fatalf("retry after recovery = %d body=%s, want 201", rec2.Code, rec2.Body.String())
	}
	// The successful response IS cached (the feature still works).
	rec3 := doKeyIdem(t, h, key, "retry-1", "POST", "/v1/tenant/accounts",
		map[string]any{"username": "retry-child", "initial_credit": 1})
	if rec3.Code != 201 || rec3.Header().Get("X-Idempotent-Replay") != "true" {
		t.Errorf("replay after success = %d replay=%q, want verbatim 201",
			rec3.Code, rec3.Header().Get("X-Idempotent-Replay"))
	}
}
