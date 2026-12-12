package api

// Tenant money paths in the two PostgreSQL deployment shapes
// (GVOS_TEST_DSN-gated):
//
//	PG + Redis   — the production shape. Redis is the balance
//	              authority, PG holds the rows and the ledger.
//	PG, no Redis — the in-memory mirror is the authority and PG
//	              mirrors it, so a restart loads what was allocated.
//
// Before the fix PG "decided" the transfer first, and its ledger
// insert could not succeed (a boolean bound where the post-movement
// balance belongs): every tenant allocation in PG mode answered 403
// "insufficient", and the child row stayed behind, unfunded.

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/gvos-io/gvos-core/internal/billingdomain/account"
	"github.com/gvos-io/gvos-core/internal/billingdomain/money"
	"github.com/gvos-io/gvos-core/internal/shared/acl"
	"github.com/gvos-io/gvos-core/internal/shared/rds"
	"github.com/gvos-io/gvos-core/internal/shared/store"
)

const pgAgent1 = "00000000-0000-0000-0000-0000000000a2"

// pgTenantServer boots a PG-mode server with a tenant key bound to the
// seeded demo agent, and restores the agent's balance afterwards.
func pgTenantServer(t *testing.T) (*Server, http.Handler, string) {
	t.Helper()
	dsn := pgDSN(t)
	ctx := context.Background()
	s, err := NewPGServer(ctx, dsn)
	if err != nil {
		t.Fatalf("NewPGServer: %v", err)
	}
	if err := s.pg.TestResetRuntimeState(ctx); err != nil {
		t.Fatalf("reset runtime state: %v", err)
	}
	s.acl.Reset(nil)
	t.Cleanup(func() {
		_ = s.pg.WriteBalance(context.Background(), pgAgent1, money.MustFromYuan(1000))
		if err := s.pg.TestResetRuntimeState(context.Background()); err != nil {
			t.Logf("runtime state cleanup: %v", err)
		}
		s.pg.Close()
	})
	return s, MuxFor(s), issueKey(s, acl.RoleTenant, pgAgent1)
}

func TestPGWithRedisTenantAllocation(t *testing.T) {
	s, h, key := pgTenantServer(t)
	ctx := context.Background()

	mr := miniredis.RunT(t)
	rc, err := rds.New("redis://" + mr.Addr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rc.Close() })
	t.Cleanup(s.calls.StopBackground) // LIFO: runs before the client is closed
	AttachRedis(s, rc)

	before, _ := s.bal.Get(ctx, pgAgent1)
	uname := "alloc" + time.Now().Format("150405.000000000")

	// Provision with an initial allocation: the authority moves it…
	rec, child := provision(t, h, key, map[string]any{"username": uname, "initial_credit": 5})
	if rec.Code != 201 || child == "" {
		t.Fatalf("provision with initial_credit = %d body=%s", rec.Code, rec.Body.String())
	}
	if v, ok := authKey(mr, child); !ok || v != "50000" {
		t.Errorf("child authority balance = %q (present %v), want 5.0000", v, ok)
	}
	if after, _ := s.bal.Get(ctx, pgAgent1); after != before.Sub(money.MustFromYuan(5)) {
		t.Errorf("tenant authority balance = %s, want %s", after, before.Sub(money.MustFromYuan(5)))
	}
	// …PG records it: the row, the snapshot balances, both ledger rows.
	if got := pgCredit(t, s, child); got != money.MustFromYuan(5) {
		t.Errorf("PG credit of the child = %s, want 5.0000", got)
	}
	if got := pgCredit(t, s, pgAgent1); got != before.Sub(money.MustFromYuan(5)) {
		t.Errorf("PG credit of the tenant = %s, want %s", got, before.Sub(money.MustFromYuan(5)))
	}
	if k, _ := s.acl.Lookup(key); k.Prefix == "" {
		t.Fatal("tenant key has no prefix to attribute the ledger rows to")
	} else {
		out := newestLedgerRow(t, s, pgAgent1)
		if out.Reason != "transfer-out" || ledgerAmt(t, out.Delta) != money.MustFromYuan(-5) || ledgerAmt(t, out.Balance) != before.Sub(money.MustFromYuan(5)) || out.Operator != k.Prefix {
			t.Errorf("tenant ledger row = %+v", out)
		}
		in := newestLedgerRow(t, s, child)
		if in.Reason != "transfer-in" || ledgerAmt(t, in.Delta) != money.MustFromYuan(5) || ledgerAmt(t, in.Balance) != money.MustFromYuan(5) || in.Operator != k.Prefix {
			t.Errorf("child ledger row = %+v", in)
		}
	}

	// A top-up is the same primitive on an existing child.
	if rec := doKey(t, h, key, "POST", "/v1/tenant/accounts/"+child+"/topup", map[string]any{"delta": 1}); rec.Code != 200 {
		t.Fatalf("top-up = %d body=%s", rec.Code, rec.Body.String())
	}
	if v, _ := authKey(mr, child); v != "60000" {
		t.Errorf("child authority balance after top-up = %s, want 6.0000", v)
	}
	if in := newestLedgerRow(t, s, child); ledgerAmt(t, in.Delta) != money.MustFromYuan(1) || ledgerAmt(t, in.Balance) != money.MustFromYuan(6) {
		t.Errorf("child ledger row after top-up = %+v", in)
	}

	// An unaffordable allocation creates nothing — in PG either.
	greedy := uname + "greedy"
	if rec, _ := provision(t, h, key, map[string]any{"username": greedy, "initial_credit": 1e9}); rec.Code != 403 {
		t.Fatalf("over-allocation = %d body=%s, want 403", rec.Code, rec.Body.String())
	}
	accs := account.NewStore()
	if _, err := s.pg.LoadAccounts(ctx, accs); err != nil {
		t.Fatal(err)
	}
	if list, _ := accs.List(); usernameExists(list, greedy) {
		t.Error("refused allocation left a PG row behind")
	}
	if rec, _ := provision(t, h, key, map[string]any{"username": greedy, "initial_credit": 1}); rec.Code != 201 {
		t.Fatalf("retry of the refused allocation = %d body=%s, want 201 (the username must be free)", rec.Code, rec.Body.String())
	}

	// The username is unique in PG: a second create is a duplicate and
	// moves nothing.
	tenantBal, _ := s.bal.Get(ctx, pgAgent1)
	if rec, dup := provision(t, h, key, map[string]any{"username": uname, "initial_credit": 5}); rec.Code != 409 || dup != "" {
		t.Fatalf("duplicate username = %d id=%q, want 409", rec.Code, dup)
	}
	if after, _ := s.bal.Get(ctx, pgAgent1); after != tenantBal {
		t.Errorf("duplicate create moved the tenant balance: %s -> %s", tenantBal, after)
	}

	// A book that does not exist is refused before any row is written.
	if rec, ghost := provision(t, h, key, map[string]any{"username": uname + "priced", "rate_group": "no-such-book"}); rec.Code != 400 || ghost != "" {
		t.Fatalf("unknown rate_group = %d id=%q body=%s, want 400", rec.Code, ghost, rec.Body.String())
	}
}

func TestPGWithoutRedisTenantAllocation(t *testing.T) {
	s, h, key := pgTenantServer(t)
	uname := "mem" + time.Now().Format("150405.000000000")
	before, _ := account.Balance(s.store, pgAgent1)

	rec, child := provision(t, h, key, map[string]any{"username": uname, "initial_credit": 5})
	if rec.Code != 201 || child == "" {
		t.Fatalf("provision with initial_credit = %d body=%s", rec.Code, rec.Body.String())
	}
	// The mirror is the authority here, and PG mirrors the mirror.
	if bal, _ := account.Balance(s.store, child); bal != money.MustFromYuan(5) {
		t.Errorf("child balance = %s, want 5.0000", bal)
	}
	if bal, _ := account.Balance(s.store, pgAgent1); bal != before.Sub(money.MustFromYuan(5)) {
		t.Errorf("tenant balance = %s, want %s", bal, before.Sub(money.MustFromYuan(5)))
	}
	if got := pgCredit(t, s, child); got != money.MustFromYuan(5) {
		t.Errorf("PG credit of the child = %s, want 5.0000", got)
	}
	if in := newestLedgerRow(t, s, child); in.Reason != "transfer-in" || ledgerAmt(t, in.Balance) != money.MustFromYuan(5) {
		t.Errorf("child ledger row = %+v", in)
	}
	if out := newestLedgerRow(t, s, pgAgent1); out.Reason != "transfer-out" || ledgerAmt(t, out.Balance) != before.Sub(money.MustFromYuan(5)) {
		t.Errorf("tenant ledger row = %+v", out)
	}
	if rec := doKey(t, h, key, "POST", "/v1/tenant/accounts/"+child+"/topup", map[string]any{"delta": 1}); rec.Code != 200 {
		t.Fatalf("top-up = %d body=%s", rec.Code, rec.Body.String())
	}
	if got := pgCredit(t, s, child); got != money.MustFromYuan(6) {
		t.Errorf("PG credit of the child after top-up = %s, want 6.0000", got)
	}

	// A restart loads what was allocated, on both accounts.
	restarted, err := NewPGServer(context.Background(), pgDSN(t))
	if err != nil {
		t.Fatalf("restart: %v", err)
	}
	defer restarted.pg.Close()
	if bal, _ := account.Balance(restarted.store, child); bal != money.MustFromYuan(6) {
		t.Errorf("child balance after a restart = %s, want 6.0000 (the allocation was lost)", bal)
	}
	if bal, _ := account.Balance(restarted.store, pgAgent1); bal != before.Sub(money.MustFromYuan(6)) {
		t.Errorf("tenant balance after a restart = %s, want %s (the allocation was handed back)", bal, before.Sub(money.MustFromYuan(6)))
	}

	// An unaffordable allocation creates nothing.
	if rec, _ := provision(t, h, key, map[string]any{"username": uname + "greedy", "initial_credit": 1e9}); rec.Code != 403 {
		t.Fatalf("over-allocation = %d body=%s, want 403", rec.Code, rec.Body.String())
	}
	accs := account.NewStore()
	if _, err := restarted.pg.LoadAccounts(context.Background(), accs); err != nil {
		t.Fatal(err)
	}
	if list, _ := accs.List(); usernameExists(list, uname+"greedy") {
		t.Error("refused allocation left a PG row behind")
	}
}

// ledgerAmt parses what PG returns for a NUMERIC(18,7): seven
// decimals, not the four the domain prints.
func ledgerAmt(t *testing.T, s string) money.Amount {
	t.Helper()
	a, err := money.FromDecimal(s)
	if err != nil {
		t.Fatalf("ledger amount %q: %v", s, err)
	}
	return a
}

// newestLedgerRow returns an account's newest balance-ledger row.
func newestLedgerRow(t *testing.T, s *Server, id string) store.LedgerRow {
	t.Helper()
	rows, _, err := s.pg.QueryLedger(context.Background(), id, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("account %s has no ledger row", id)
	}
	return rows[0]
}
