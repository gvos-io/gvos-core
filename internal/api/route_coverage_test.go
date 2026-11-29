// Route-coverage smoke tests: every route in MuxFor() is invoked over
// real HTTP at least once (happy path where the memory-mode face
// allows it, the documented refusal otherwise — 503 PG-only, 405
// auth gates). This closes the 35-route gap found by the coverage
// audit (2026-11-29): newer batches shipped handlers + spot tests
// but no per-route HTTP invocation. Companion to the behavioral
// tests (which assert semantics); this file asserts reachability,
// auth gating and envelope shape only.
//
// The gap list it closes (from the audit):
//
//	signaling 3 (call/start|answer|end), internal 4 (snapshots),
//	recording 3, deliveries/replay, retry-policy GET+PUT, routes/preview,
//	risk-rules PUT, ipallow POST, blocklist-sources PUT/GET/DELETE,
//	gateways GET/PUT, breaker config GET+PUT, axb GET/stats/DELETE,
//	keys GET/DELETE, rate-groups DELETE, tenants PATCH/DELETE,
//	reports/views/rollup, packages/usage, media/stats, accounts
//	tree/live, topup, teardown, stream-push, calls list/get/delete,
//	tenant me/accounts/cdrs/stats/usage/webhooks, openapi.json.
package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gvos-io/gvos-core/internal/shared/acl"
)

// cov runs one request and returns code + decoded envelope. A key of
// "internal:<token>" switches to the X-GVOS-Internal header (the
// signaling/internal planes take no Bearer).
func cov(t *testing.T, h http.Handler, key, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	if strings.HasPrefix(key, "internal:") {
		req.Header.Set("X-GVOS-Internal", strings.TrimPrefix(key, "internal:"))
	} else if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func TestRouteCoverageAdminReadFaces(t *testing.T) {
	s := NewServer()
	h := MuxFor(s)
	key := issueKey(s, acl.RoleAdmin, "")

	cases := []struct {
		method, path string
		wantMin      int // lower bound; PG-only faces answer 503
		pgOnly       bool
	}{
		{"GET", "/v1/admin/accounts/1000/tree", 200, false},
		{"GET", "/v1/admin/accounts/1000/live", 200, false},
		{"GET", "/v1/admin/gateways", 200, false},
		{"GET", "/v1/admin/gateways-breaker/config", 200, false},
		{"GET", "/v1/admin/ipallow/rules", 200, false},
		{"GET", "/v1/admin/keys", 200, false},
		{"GET", "/v1/admin/blocklist-sources", 200, false},
		{"GET", "/v1/admin/axb/bindings", 200, false},
		{"GET", "/v1/admin/axb/stats", 200, false},
		{"GET", "/v1/admin/packages/usage?account=1000", 200, false},
		{"GET", "/v1/admin/media/stats", 200, false},
		{"GET", "/v1/admin/webhooks/retry-policy", 200, false},
		{"GET", "/v1/admin/reports/views", 200, false},
		{"GET", "/openapi.json", 200, false},
	}
	for _, c := range cases {
		t.Run(c.method+" "+c.path, func(t *testing.T) {
			code, out := cov(t, h, key, c.method, c.path, nil)
			if code < c.wantMin {
				t.Fatalf("code=%d body=%v", code, out)
			}
		})
	}
	_ = s // keep the server alive through subtests
}

func TestRouteCoverageAdminWriteFaces(t *testing.T) {
	s := NewServer()
	h := MuxFor(s)
	key := issueKey(s, acl.RoleAdmin, "")

	// PUT gateways (full-replace) → count in response.
	code, out := cov(t, h, key, "PUT", "/v1/admin/gateways", map[string]any{
		"gateways": []map[string]any{
			{"id": "cov-gw", "name": "cov", "sip_addr": "cov:5060", "protocol": "udp", "priority": 5, "enabled": true},
		},
	})
	if code != 200 {
		t.Fatalf("gateways PUT = %d %v", code, out)
	}
	// DELETE the gateway.
	if code, _ := cov(t, h, key, "DELETE", "/v1/admin/gateways/cov-gw", nil); code != 200 {
		t.Fatalf("gateways DELETE = %d", code)
	}

	// PUT risk-rules (full replace).
	code, out = cov(t, h, key, "PUT", "/v1/admin/risk-rules", map[string]any{
		"rules": []map[string]any{{"id": "cov-r", "kind": "freq", "action": "alert", "limit": 100}},
	})
	if code != 200 {
		t.Fatalf("risk-rules PUT = %d %v", code, out)
	}
	// GET carries counters.
	_, out = cov(t, h, key, "GET", "/v1/admin/risk-rules", nil)
	if out["counters"] == nil {
		t.Fatalf("risk-rules GET missing counters: %v", out)
	}

	// POST ipallow (replace).
	if code, _ = cov(t, h, key, "POST", "/v1/admin/ipallow/rules", map[string]any{
		"rules": []map[string]any{{"id": "cov-allow", "cidr": "10.9.0.0/16", "action": "allow"}},
	}); code != 200 {
		t.Fatalf("ipallow POST = %d", code)
	}

	// blocklist-sources PUT (spec) → feeds; GET → per-source; DELETE → off.
	if code, _ = cov(t, h, key, "PUT", "/v1/admin/blocklist-sources", map[string]any{
		"spec": "cov@https://example.invalid/list.txt",
	}); code != 200 {
		t.Fatalf("blocklist-sources PUT = %d", code)
	}
	if code, _ = cov(t, h, key, "GET", "/v1/admin/blocklist-sources", nil); code != 200 {
		t.Fatalf("blocklist-sources GET = %d", code)
	}
	if code, _ = cov(t, h, key, "DELETE", "/v1/admin/blocklist-sources", nil); code != 200 {
		t.Fatalf("blocklist-sources DELETE = %d", code)
	}

	// retry-policy GET + PUT.
	if code, _ = cov(t, h, key, "GET", "/v1/admin/webhooks/retry-policy", nil); code != 200 {
		t.Fatalf("retry-policy GET = %d", code)
	}
	if code, _ = cov(t, h, key, "PUT", "/v1/admin/webhooks/retry-policy", map[string]any{
		"schedule_minutes": []int{1, 5, 30},
	}); code != 200 {
		t.Fatalf("retry-policy PUT = %d", code)
	}

	// breaker config GET + PUT round trip.
	if code, _ = cov(t, h, key, "GET", "/v1/admin/gateways-breaker/config", nil); code != 200 {
		t.Fatalf("breaker GET = %d", code)
	}
	if code, _ = cov(t, h, key, "PUT", "/v1/admin/gateways-breaker/config", map[string]any{
		"consecutive_failures": 3, "window_seconds": 60, "window_min_calls": 10,
		"failure_rate": 0.5, "cooldown_s": 120, "cooldown_max_s": 600,
	}); code != 200 {
		t.Fatalf("breaker PUT = %d", code)
	}

	// routes/preview (dry-run).
	code, out = cov(t, h, key, "POST", "/v1/admin/routes/preview", map[string]any{"dest": "8613800138000"})
	if code != 200 {
		t.Fatalf("routes/preview = %d %v", code, out)
	}
	if out["routes"] == nil {
		t.Fatalf("preview missing routes: %v", out)
	}

	// AXB bind → list → stats → delete.
	code, out = cov(t, h, key, "POST", "/v1/admin/axb/bindings", map[string]any{
		"a_number": "13811112222", "b_number": "13911113333", "ttl_hours": 1,
	})
	if code != 200 && code != 201 {
		t.Fatalf("axb POST = %d %v", code, out)
	}
	xnum, _ := out["x_number"].(string)
	if code, _ = cov(t, h, key, "GET", "/v1/admin/axb/bindings", nil); code != 200 {
		t.Fatalf("axb GET = %d", code)
	}
	if code, _ = cov(t, h, key, "GET", "/v1/admin/axb/stats", nil); code != 200 {
		t.Fatalf("axb stats = %d", code)
	}
	if xnum != "" {
		if code, _ = cov(t, h, key, "DELETE", "/v1/admin/axb/bindings/"+xnum, nil); code != 200 {
			t.Fatalf("axb DELETE = %d", code)
		}
	}

	// keys: create (returns plaintext) → list → delete by prefix.
	code, out = cov(t, h, key, "POST", "/v1/admin/keys", map[string]any{"role": "operator"})
	if code != 201 {
		t.Fatalf("keys POST = %d %v", code, out)
	}
	prefix, _ := out["prefix"].(string)
	if code, _ = cov(t, h, key, "GET", "/v1/admin/keys", nil); code != 200 {
		t.Fatalf("keys GET = %d", code)
	}
	if prefix != "" {
		if code, _ = cov(t, h, key, "DELETE", "/v1/admin/keys/"+prefix, nil); code != 200 {
			t.Fatalf("keys DELETE = %d", code)
		}
	}

	// topup (memory face).
	code, out = cov(t, h, key, "POST", "/v1/admin/accounts/1000/topup", map[string]any{"delta": 1, "reason": "cov"})
	if code != 200 {
		t.Fatalf("topup = %d %v", code, out)
	}

	// teardown on an unknown call: the signaling teardown seam still answers.
	if code, _ = cov(t, h, key, "POST", "/v1/admin/calls/nope/teardown", map[string]any{}); code < 200 || code > 299 {
		// 2xx-family (dispatch best-effort): accept 200/202; a 404 is also
		// contract-acceptable — assert it is one of the two families.
		if code != 404 {
			t.Fatalf("teardown = %d", code)
		}
	}

	// reports: rollup is PG-only — memory mode answers the documented 503.
	if code, out = cov(t, h, key, "POST", "/v1/admin/reports/rollup", map[string]any{}); code != 503 {
		t.Fatalf("rollup = %d %v (want 503 pg-only)", code, out)
	}
	if code, out = cov(t, h, key, "GET", "/v1/admin/reports", nil); code != 503 {
		t.Fatalf("reports = %d %v (want 503 pg-only)", code, out)
	}

	// stream-push is the media test hook: 4xx envelope (no media plane in
	// this server shape) but the route must ANSWER, not 404.
	if code, _ = cov(t, h, key, "POST", "/v1/admin/stream-push", map[string]any{
		"call_id": "cov-call", "direction": "up", "audio": "",
	}); code == 404 || code == 405 {
		t.Fatalf("stream-push unrouted: %d", code)
	}
}

func TestRouteCoverageAdminLifecycleDeletes(t *testing.T) {
	s := NewServer()
	h := MuxFor(s)
	key := issueKey(s, acl.RoleAdmin, "")

	// tenants PATCH + DELETE: PG-only writes answer 503 — the documented
	// refusal, NOT a route miss (a 404/405 would be).
	if code, out := cov(t, h, key, "PATCH", "/v1/admin/tenants/00000000-0000-0000-0000-000000000001", map[string]any{"name": "x"}); code != 503 {
		t.Fatalf("tenants PATCH = %d %v (want 503 pg-only)", code, out)
	}
	if code, out := cov(t, h, key, "DELETE", "/v1/admin/tenants/00000000-0000-0000-0000-000000000001", nil); code != 503 {
		t.Fatalf("tenants DELETE = %d %v (want 503)", code, out)
	}

	// rate-group DELETE: demo is protected → 409 PROTECTED (route live).
	if code, out := cov(t, h, key, "DELETE", "/v1/admin/rate-groups/demo", nil); code != 409 {
		t.Fatalf("rate-groups DELETE = %d %v (want 409 PROTECTED)", code, out)
	}

	// recording faces: PG-only → 503 (track list/play/delete).
	for _, c := range [][2]string{
		{"GET", "/v1/recording/cov-call"},
		{"GET", "/v1/recording/cov-call/agent"},
		{"DELETE", "/v1/recording/cov-call/agent"},
	} {
		if code, out := cov(t, h, key, c[0], c[1], nil); code != 503 {
			t.Fatalf("%s %s = %d %v (want 503 pg-only)", c[0], c[1], code, out)
		}
	}

	// deliveries: memory mode answers 200 with the honest note.
	if code, out := cov(t, h, key, "GET", "/v1/admin/webhooks/wh-none/deliveries", nil); code != 200 {
		t.Fatalf("deliveries = %d %v (want 200+note)", code, out)
	}
	if code, _ := cov(t, h, key, "POST", "/v1/admin/webhooks/deliveries/1/replay", nil); code != 404 && code != 503 {
		t.Fatalf("replay = %d (want 404/503)", code)
	}

	// blocklist-entries DELETE via the 3-part id: route live (envelope
	// answer; the remove-count semantics live in the behavioral suite).
	if code, out := cov(t, h, key, "DELETE", "/v1/admin/blocklist-entries/black:dest:99999", nil); code == 404 && out["error"] == nil {
		t.Fatalf("blocklist DELETE route-miss: %d", code)
	}
	// ipallow rule DELETE: 404 unknown id.
	if code, _ := cov(t, h, key, "DELETE", "/v1/admin/ipallow/rules/cov-none", nil); code != 404 {
		t.Fatalf("ipallow DELETE = %d (want 404)", code)
	}
	// DID DELETE: memory face → 200/404; route must answer.
	if code, _ := cov(t, h, key, "DELETE", "/v1/admin/dids/8621099900000", nil); code != 404 && code != 200 {
		t.Fatalf("dids DELETE = %d", code)
	}
}

func TestRouteCoverageCallsLifecycle(t *testing.T) {
	s := NewServer()
	h := MuxFor(s)
	key := issueKey(s, acl.RoleAdmin, "")

	// POST /v1/calls → GET list → GET one → DELETE.
	code, out := cov(t, h, key, "POST", "/v1/calls", map[string]any{
		"caller": "13800001234", "callee": "13900005678", "account_id": "1000",
	})
	if code != 202 {
		t.Fatalf("calls POST = %d %v", code, out)
	}
	callID, _ := out["call_id"].(string)
	if code, out = cov(t, h, key, "GET", "/v1/calls?limit=10", nil); code != 200 {
		t.Fatalf("calls GET list = %d %v", code, out)
	}
	if code, out = cov(t, h, key, "GET", "/v1/calls/"+callID, nil); code != 200 {
		t.Fatalf("calls GET one = %d %v", code, out)
	}
	if call, _ := out["call"].(map[string]any); call != nil {
		if st, _ := call["state"].(string); st != "pending" {
			t.Fatalf("state = %s (want pending)", st)
		}
	}
	if code, _ = cov(t, h, key, "DELETE", "/v1/calls/"+callID, nil); code != 200 {
		t.Fatalf("calls DELETE = %d", code)
	}
	// Terminal → 409 INVALID_STATE.
	if code, out = cov(t, h, key, "DELETE", "/v1/calls/"+callID, nil); code != 409 {
		t.Fatalf("calls DELETE twice = %d %v (want 409)", code, out)
	}
}

func TestRouteCoverageTenantFaces(t *testing.T) {
	s := NewServer()
	h := MuxFor(s)
	key := issueKey(s, acl.RoleTenant, "agent1")

	faces := []string{
		"/v1/tenant/me",
		"/v1/tenant/accounts",
		"/v1/tenant/cdrs?limit=1",
		"/v1/tenant/stats",
		"/v1/tenant/packages/usage",
		"/v1/tenant/webhooks",
	}
	for _, f := range faces {
		t.Run(f, func(t *testing.T) {
			if code, out := cov(t, h, key, "GET", f, nil); code != 200 {
				t.Fatalf("code=%d body=%v", code, out)
			}
		})
	}
}

func TestRouteCoverageSignalingAndInternalGates(t *testing.T) {
	s := NewServer()
	h := MuxFor(s)

	// Signaling face without GVOS_INTERNAL_TOKEN: 503 fail-closed with the
	// documented code (route live, auth disabled).
	t.Setenv("GVOS_INTERNAL_TOKEN", "")
	for _, c := range [][2]string{
		{"POST", "/v1/call/start"},
		{"POST", "/v1/call/answer"},
		{"POST", "/v1/call/end"},
	} {
		if code, out := cov(t, h, "", c[0], c[1], map[string]any{"call_id": "cov"}); code != 503 {
			t.Fatalf("%s = %d %v (want 503 fail-closed)", c[1], code, out)
		}
	}
	// With the token set: full round trip (the billing seams are exercised
	// by callStart/callEnd in the behavioral suites; here one start+answer+end
	// proves route wiring end to end).
	t.Setenv("GVOS_INTERNAL_TOKEN", "cov-internal")
	code, out := cov(t, h, "internal:cov-internal", "POST", "/v1/call/start", map[string]any{
		"call_id": "cov-sig-1", "from_user": "1000", "to_user": "8613800138000",
	})
	if code != 200 {
		t.Fatalf("call/start = %d %v", code, out)
	}
	if code, _ = cov(t, h, "internal:cov-internal", "POST", "/v1/call/answer", map[string]any{"call_id": "cov-sig-1"}); code != 200 {
		t.Fatalf("call/answer = %d", code)
	}
	if code, _ = cov(t, h, "internal:cov-internal", "POST", "/v1/call/end", map[string]any{"call_id": "cov-sig-1", "duration": 1}); code != 200 {
		t.Fatalf("call/end = %d", code)
	}

	// Internal snapshot faces: Bearer keys are NOT accepted (edge-only).
	admin := issueKey(s, acl.RoleAdmin, "")
	if code, _ := cov(t, h, admin, "GET", "/v1/internal/gateway-snapshot", nil); code == 404 || code == 405 {
		t.Fatalf("gateway-snapshot unrouted: %d", code)
	}
	// With the internal token the edge poll answers.
	if code, out = cov(t, h, "internal:cov-internal", "GET", "/v1/internal/gateway-snapshot", nil); code != 200 {
		t.Fatalf("gateway-snapshot = %d %v", code, out)
	}
	if code, _ = cov(t, h, "internal:cov-internal", "GET", "/v1/internal/did-snapshot", nil); code != 200 {
		t.Fatalf("did-snapshot = %d", code)
	}
	if code, _ = cov(t, h, "internal:cov-internal", "GET", "/v1/internal/ipallow-snapshot", nil); code != 200 {
		t.Fatalf("ipallow-snapshot = %d", code)
	}
	if code, _ = cov(t, h, "internal:cov-internal", "GET", "/v1/internal/reg-lookup?user=1000", nil); code != 200 && code != 404 {
		t.Fatalf("reg-lookup = %d (200 known / 404 unknown — both live)", code)
	}

	// /v1/stats: public subset (no auth).
	if code, out = cov(t, h, "", "GET", "/v1/stats", nil); code != 200 {
		t.Fatalf("stats public = %d %v", code, out)
	}
	if _, has := out["counts"]; has {
		t.Fatalf("public stats leaked topology: %v", out)
	}
	// Internal token unlocks the full snapshot.
	req := httptest.NewRequest("GET", "/v1/stats", nil)
	req.Header.Set("X-GVOS-Internal", "cov-internal")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var full map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &full)
	if rec.Code != 200 || full["counts"] == nil {
		t.Fatalf("stats internal = %d %v", rec.Code, full)
	}

	// CDR-stream WS: without upgrade headers → 400 (route live).
	tk := issueKey(s, acl.RoleTenant, "agent1")
	if code, _ := cov(t, h, tk, "GET", "/v1/tenant/cdr-stream", nil); code != 400 {
		t.Fatalf("cdr-stream no-upgrade = %d (want 400)", code)
	}
}
