// Tenant self-service money paths under the Redis authority.
//
// The original defects (all reproduced before the fix):
//   - a provisioned child was never seeded in Redis, so its calls
//     answered 503 AUTHORITY_UNAVAILABLE while the tenant had paid for
//     the allocation; a top-up to such a child answered 500 AFTER the
//     tenant side was already debited;
//   - initial_credit had no affordability check on the memory/Redis
//     paths: a tenant could allocate 1e9 from a 1000 balance — credit
//     conjured from nothing, on a child that could spend it;
//   - an unknown rate_group was stored as given and then silently
//     priced off the default book at call time;
//   - nothing stopped a tenant from registering a child under ANOTHER
//     account's SIP username, which redirected that user's calls.
package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alicebob/miniredis/v2"

	"github.com/gvos-io/gvos-core/internal/billingdomain/account"
	"github.com/gvos-io/gvos-core/internal/billingdomain/money"
	"github.com/gvos-io/gvos-core/internal/billingdomain/rate"
	"github.com/gvos-io/gvos-core/internal/shared/acl"
	"github.com/gvos-io/gvos-core/internal/shared/rds"
)

// newRedisServer builds the memory-mode server with the Redis balance
// authority attached (the production shape for prepaid money).
func newRedisServer(t *testing.T) (*Server, *miniredis.Miniredis, http.Handler) {
	t.Helper()
	mr := miniredis.RunT(t)
	rc, err := rds.New("redis://" + mr.Addr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rc.Close() })
	s := NewServer()
	AttachRedis(s, rc)
	// Registered after the client's cleanup, so it runs BEFORE it
	// (cleanups are LIFO): the manager's loops must not tick on a
	// closed authority for the rest of the run.
	t.Cleanup(s.calls.StopBackground)
	return s, mr, MuxFor(s)
}

func authBal(t *testing.T, s *Server, id string) money.Amount {
	t.Helper()
	b, err := s.bal.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("authority balance %s: %v", id, err)
	}
	return b
}

// authKey reads the raw balance key: BalanceR.Get falls back to the
// memory mirror when the key is missing, so it cannot prove the key is
// there.
func authKey(mr *miniredis.Miniredis, id string) (string, bool) {
	v, err := mr.Get(rds.Prefix + "bal:" + id)
	return v, err == nil
}

func provision(t *testing.T, h http.Handler, key string, body map[string]any) (*httptest.ResponseRecorder, string) {
	t.Helper()
	rec := doKey(t, h, key, "POST", "/v1/tenant/accounts", body)
	var created struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	return rec, created.ID
}

func usernameExists(accs []*account.Account, username string) bool {
	for _, a := range accs {
		if a.Username == username {
			return true
		}
	}
	return false
}

func usernameClaimed(s *Server, username string) bool {
	s.cfg.mu.RLock()
	defer s.cfg.mu.RUnlock()
	_, ok := s.cfg.userIndex[username]
	return ok
}

func TestTenantProvisionUnderRedisSeedsChild(t *testing.T) {
	s, mr, h := newRedisServer(t)
	key := issueKey(s, acl.RoleTenant, "agent1")
	before := authBal(t, s, "agent1")

	rec, child := provision(t, h, key, map[string]any{"username": "seeded-child", "initial_credit": 5})
	if rec.Code != 201 || child == "" {
		t.Fatalf("provision = %d body=%s", rec.Code, rec.Body.String())
	}
	// The authority holds the child's balance — exactly what was allocated.
	if got := authBal(t, s, child); got != money.MustFromYuan(5) {
		t.Errorf("child authority balance = %s, want 5.0000", got)
	}
	if got := authBal(t, s, "agent1"); got != before.Sub(money.MustFromYuan(5)) {
		t.Errorf("tenant authority balance = %s, want %s", got, before.Sub(money.MustFromYuan(5)))
	}
	// …so the child is callable instead of 503 AUTHORITY_UNAVAILABLE.
	if code, body := s.callStart(callStartReq{CallID: "seeded-child-call", From: child, To: "13900005678"}); code != 200 {
		t.Fatalf("child callStart = %d body=%v, want 200", code, body)
	}
	// Zero-credit provisioning carries a seeded key too: a later
	// allocation lands on an existing balance, and a call answers a
	// clean 403 (no funds), not a platform 503.
	rec, bare := provision(t, h, key, map[string]any{"username": "bare-child", "initial_credit": 0})
	if rec.Code != 201 {
		t.Fatalf("zero-credit provision = %d body=%s", rec.Code, rec.Body.String())
	}
	if v, ok := authKey(mr, bare); !ok || v != "0" {
		t.Errorf("zero-credit child has no authority key (value %q, present %v)", v, ok)
	}
	if code, body := s.callStart(callStartReq{CallID: "bare-child-call", From: bare, To: "13900005678"}); code != 403 {
		t.Errorf("zero-credit child callStart = %d body=%v, want 403", code, body)
	}
}

func TestTenantProvisionOverAllocationMovesNothing(t *testing.T) {
	// Redis authority.
	s, _, h := newRedisServer(t)
	key := issueKey(s, acl.RoleTenant, "agent1")
	before := authBal(t, s, "agent1")
	nBefore, _ := s.store.List()

	rec, child := provision(t, h, key, map[string]any{"username": "greedy-child", "initial_credit": 1e9})
	if rec.Code != 403 {
		t.Fatalf("over-allocation = %d body=%s, want 403", rec.Code, rec.Body.String())
	}
	if got := authBal(t, s, "agent1"); got != before {
		t.Errorf("tenant balance moved on a refused allocation: %s -> %s", before, got)
	}
	if child != "" {
		if b, err := s.bal.Get(context.Background(), child); err == nil {
			t.Errorf("refused allocation still credited the child with %s", b)
		}
		if _, err := s.store.Get(child); err == nil {
			t.Error("refused allocation left the child account behind")
		}
	}
	if nAfter, _ := s.store.List(); len(nAfter) != len(nBefore) {
		t.Errorf("account count changed on a refused allocation: %d -> %d", len(nBefore), len(nAfter))
	}
	// The refused username is free: the tenant retries with a sane amount.
	rec, _ = provision(t, h, key, map[string]any{"username": "greedy-child", "initial_credit": 1})
	if rec.Code != 201 {
		t.Fatalf("retry after a refused allocation = %d body=%s, want 201", rec.Code, rec.Body.String())
	}

	// Memory authority (no Redis): same guarantee.
	sm := NewServer()
	hm := MuxFor(sm)
	km := issueKey(sm, acl.RoleTenant, "agent1")
	beforeM, _ := account.Balance(sm.store, "agent1")
	recM, childM := provision(t, hm, km, map[string]any{"username": "greedy-mem-child", "initial_credit": 1e9})
	if recM.Code != 403 {
		t.Fatalf("memory over-allocation = %d body=%s, want 403", recM.Code, recM.Body.String())
	}
	if after, _ := account.Balance(sm.store, "agent1"); after != beforeM {
		t.Errorf("memory tenant balance moved on a refused allocation: %s -> %s", beforeM, after)
	}
	if childM != "" {
		if _, err := sm.store.Get(childM); err == nil {
			t.Error("refused allocation left the child account behind (memory)")
		}
	}
}

// TestTenantTopUpChildWithoutAuthorityKeyIsAtomic: a child whose
// balance key went missing (created before the seeding fix, or a
// flushed authority) must not split the pair. The old path debited the
// tenant and then failed on the child — 500, money moved on one side.
// The movement is refused on both sides and reported as the platform
// fault it is — and no partial key is pinned, so the boot re-seed from
// the PG snapshot still restores the child's real balance.
func TestTenantTopUpChildWithoutAuthorityKeyIsAtomic(t *testing.T) {
	s, mr, h := newRedisServer(t)
	key := issueKey(s, acl.RoleTenant, "agent1")
	_, child := provision(t, h, key, map[string]any{"username": "keyless-child", "initial_credit": 5})
	if !mr.Del(rds.Prefix + "bal:" + child) {
		t.Fatal("could not drop the child's balance key")
	}
	before := authBal(t, s, "agent1")

	rec := doKey(t, h, key, "POST", "/v1/tenant/accounts/"+child+"/topup", map[string]any{"delta": 1})
	if rec.Code != 503 {
		t.Fatalf("top-up to a keyless child = %d body=%s, want 503 AUTHORITY_UNAVAILABLE", rec.Code, rec.Body.String())
	}
	if after := authBal(t, s, "agent1"); after != before {
		t.Errorf("refused transfer (code %d) still moved the tenant balance: %s -> %s", rec.Code, before, after)
	}
	if v, ok := authKey(mr, child); ok {
		t.Errorf("refused transfer pinned a partial balance %q for the keyless child", v)
	}
	// Once the authority is whole again the same request goes through
	// on both sides.
	mr.Set(rds.Prefix+"bal:"+child, "50000")
	rec = doKey(t, h, key, "POST", "/v1/tenant/accounts/"+child+"/topup", map[string]any{"delta": 1})
	if rec.Code != 200 {
		t.Fatalf("top-up after re-seed = %d body=%s", rec.Code, rec.Body.String())
	}
	if v, _ := authKey(mr, child); v != "60000" {
		t.Errorf("child balance after transfer = %s, want 6.0000", v)
	}
	if after := authBal(t, s, "agent1"); after != before.Sub(money.MustFromYuan(1)) {
		t.Errorf("tenant balance after transfer = %s, want %s", after, before.Sub(money.MustFromYuan(1)))
	}
}

// TestTenantMoneyPathsWhenAuthorityIsDown: with Redis unreachable,
// provisioning and top-up answer 503 and leave nothing behind — no
// half-created account, no username claimed, no memory-only balance.
func TestTenantMoneyPathsWhenAuthorityIsDown(t *testing.T) {
	s, mr, h := newRedisServer(t)
	key := issueKey(s, acl.RoleTenant, "agent1")
	_, child := provision(t, h, key, map[string]any{"username": "kept-child", "initial_credit": 5})
	nBefore, _ := s.store.List()
	mirrorBefore, _ := account.Balance(s.store, child)

	mr.Close()

	rec, ghost := provision(t, h, key, map[string]any{"username": "ghost-child", "initial_credit": 5})
	if rec.Code != 503 {
		t.Fatalf("provision with the authority down = %d body=%s, want 503", rec.Code, rec.Body.String())
	}
	if ghost != "" {
		if _, err := s.store.Get(ghost); err == nil {
			t.Error("failed provision left the child account behind")
		}
	}
	if usernameClaimed(s, "ghost-child") {
		t.Error("failed provision left the username claimed")
	}
	if nAfter, _ := s.store.List(); len(nAfter) != len(nBefore) {
		t.Errorf("account count changed on a failed provision: %d -> %d", len(nBefore), len(nAfter))
	}
	rec = doKey(t, h, key, "POST", "/v1/tenant/accounts/"+child+"/topup", map[string]any{"delta": 1})
	if rec.Code != 503 {
		t.Fatalf("top-up with the authority down = %d body=%s, want 503", rec.Code, rec.Body.String())
	}
	if mirror, _ := account.Balance(s.store, child); mirror != mirrorBefore {
		t.Errorf("mirror balance of the child moved while the authority was down: %s -> %s", mirrorBefore, mirror)
	}
}

func TestTenantProvisionRejectsUnknownRateGroup(t *testing.T) {
	s := NewServer()
	h := MuxFor(s)
	// A second price book of this tenant exists.
	s.cfg.mu.Lock()
	s.cfg.rateTables = map[string]*rate.Table{
		"demo":      s.cfg.rates,
		"wholesale": rate.NewTable([]rate.Rate{{Prefix: "1", Price: money.MustFromYuan(0.001), InitDur: 60, StepDur: 6}}),
	}
	s.cfg.mu.Unlock()
	key := issueKey(s, acl.RoleTenant, "agent1")

	// A book that does not exist used to be stored as given.
	rec, ghost := provision(t, h, key, map[string]any{"username": "sneaky", "rate_group": "no-such-book"})
	if rec.Code != 400 {
		t.Fatalf("unknown rate_group accepted: %d body=%s", rec.Code, rec.Body.String())
	}
	if ghost != "" {
		if all, _ := s.store.List(); usernameExists(all, "sneaky") {
			t.Error("rejected request still created the account")
		}
	}
	// One of the tenant's own books is its choice.
	rec, priced := provision(t, h, key, map[string]any{"username": "priced", "rate_group": "wholesale", "initial_credit": 1})
	if rec.Code != 201 {
		t.Fatalf("provision on an existing book = %d body=%s", rec.Code, rec.Body.String())
	}
	if acc, _ := s.store.Get(priced); acc.RateGroup != "wholesale" {
		t.Errorf("child rate_group = %q, want wholesale", acc.RateGroup)
	}
	// Omitted: the child inherits the tenant's own book.
	_, child := provision(t, h, key, map[string]any{"username": "honest", "initial_credit": 1})
	acc, err := s.store.Get(child)
	if err != nil {
		t.Fatalf("child lookup: %v", err)
	}
	tenant, _ := s.store.Get("agent1")
	if acc.RateGroup != tenant.RateGroup {
		t.Errorf("child rate_group = %q, want the tenant's own %q", acc.RateGroup, tenant.RateGroup)
	}
}

// TestTenantProvisionRefusesTakenUsername: the SIP username is the
// identity Kamailio authenticates. In memory mode nothing backed it:
// a tenant could register a child under "1000" — the demo SIP user —
// and the username index then resolved that user to the new child.
func TestTenantProvisionRefusesTakenUsername(t *testing.T) {
	s := NewServer()
	h := MuxFor(s)
	key := issueKey(s, acl.RoleTenant, "agent1")

	rec, ghost := provision(t, h, key, map[string]any{"username": "1000", "initial_credit": 1})
	if rec.Code != 409 {
		t.Fatalf("provision under a taken SIP username = %d body=%s, want 409", rec.Code, rec.Body.String())
	}
	if ghost != "" {
		s.cfg.mu.RLock()
		mapped := s.cfg.userIndex["1000"]
		s.cfg.mu.RUnlock()
		if mapped == ghost {
			t.Error("refused request still redirected the SIP username to the new child")
		}
	}
	// The same name twice: the second create is a duplicate, in memory
	// mode too (two same-second creates used to share one id).
	if rec, _ := provision(t, h, key, map[string]any{"username": "twice", "initial_credit": 1}); rec.Code != 201 {
		t.Fatalf("first create = %d", rec.Code)
	}
	before, _ := account.Balance(s.store, "agent1")
	if rec, second := provision(t, h, key, map[string]any{"username": "twice", "initial_credit": 1}); rec.Code != 409 {
		t.Fatalf("second create of the same username = %d body=%s, want 409", rec.Code, rec.Body.String())
	} else if second != "" {
		if _, err := s.store.Get(second); err == nil {
			t.Error("duplicate create left a second account behind")
		}
	}
	if after, _ := account.Balance(s.store, "agent1"); after != before {
		t.Errorf("duplicate create moved the tenant balance: %s -> %s", before, after)
	}
}
