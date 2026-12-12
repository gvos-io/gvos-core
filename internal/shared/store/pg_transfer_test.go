package store

// Downward-transfer accounting against a live PostgreSQL. Skipped
// unless a DSN is exported, so `go test ./...` stays hermetic:
//
//	GVOS_TEST_DSN="postgres://gvos:...@127.0.0.1:5432/gvos?sslmode=disable" \
//	  go test ./internal/shared/store/ -run 'Transfer|Unfunded|RateGroupAvailable' -v

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gvos-io/gvos-core/internal/billingdomain/account"
	"github.com/gvos-io/gvos-core/internal/billingdomain/money"
)

const (
	txDemoTenant = "00000000-0000-0000-0000-000000000001"
	txTenantRoot = "00000000-0000-0000-0000-0000000000a1"
	txAgent1     = "00000000-0000-0000-0000-0000000000a2"
	txRival      = "00000000-0000-0000-0000-0000000000ad"
)

func livePG(t *testing.T) *PG {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("GVOs_TEST_DSN"))
	if dsn == "" {
		dsn = strings.TrimSpace(os.Getenv("GVOS_TEST_DSN"))
	}
	if dsn == "" {
		t.Skip("GVOS_TEST_DSN not set; skipping live-DB test")
	}
	pg, err := Open(context.Background(), dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(pg.Close)
	return pg
}

func newTestAccount(t *testing.T, pg *PG, tenantID, parentID, username string, credit money.Amount) string {
	t.Helper()
	ctx := context.Background()
	id, err := pg.CreateAccountWithHA1(ctx, tenantID, parentID, "audit "+username, username,
		strings.Repeat("0", 32), "demo", false, credit)
	if err != nil {
		t.Fatalf("create %s: %v", username, err)
	}
	return id
}

func uniqName(prefix string) string {
	return prefix + time.Now().Format("150405.000000000")
}

func pgCreditOf(t *testing.T, pg *PG, id string) money.Amount {
	t.Helper()
	acc := account.NewStore()
	if _, err := pg.LoadAccounts(context.Background(), acc); err != nil {
		t.Fatal(err)
	}
	bal, err := account.Balance(acc, id)
	if err != nil {
		t.Fatalf("account %s not loaded: %v", id, err)
	}
	return bal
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

// newestLedgerRow returns the newest balance_ledger row of an account.
func newestLedgerRow(t *testing.T, pg *PG, id string) LedgerRow {
	t.Helper()
	rows, _, err := pg.QueryLedger(context.Background(), id, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("account %s has no ledger row", id)
	}
	return rows[0]
}

// TestRecordTransferJournalsBothSides: the record of a transfer the
// balance authority committed — both ledger rows carry the
// post-movement balance the authority returned, and the snapshot
// column follows. Its predecessor bound a boolean where that balance
// belongs and failed every transfer at the ledger insert.
func TestRecordTransferJournalsBothSides(t *testing.T) {
	pg := livePG(t)
	ctx := context.Background()
	root := newTestAccount(t, pg, txDemoTenant, txAgent1, uniqName("txroot"), money.MustFromYuan(100))
	child := newTestAccount(t, pg, txDemoTenant, root, uniqName("txchild"), 0)

	if err := pg.RecordTransfer(ctx, root, child, money.MustFromYuan(30),
		money.MustFromYuan(70), money.MustFromYuan(30), "op-x"); err != nil {
		t.Fatalf("RecordTransfer: %v", err)
	}

	out := newestLedgerRow(t, pg, root)
	if out.Reason != "transfer-out" || ledgerAmt(t, out.Delta) != money.MustFromYuan(-30) || ledgerAmt(t, out.Balance) != money.MustFromYuan(70) || out.Operator != "op-x" {
		t.Errorf("source ledger row = %+v, want transfer-out -30.0000 @ 70.0000 by op-x", out)
	}
	in := newestLedgerRow(t, pg, child)
	if in.Reason != "transfer-in" || ledgerAmt(t, in.Delta) != money.MustFromYuan(30) || ledgerAmt(t, in.Balance) != money.MustFromYuan(30) || in.Operator != "op-x" {
		t.Errorf("destination ledger row = %+v, want transfer-in 30.0000 @ 30.0000 by op-x", in)
	}
	if got := pgCreditOf(t, pg, root); got != money.MustFromYuan(70) {
		t.Errorf("source snapshot credit = %s, want 70.0000", got)
	}
	if got := pgCreditOf(t, pg, child); got != money.MustFromYuan(30) {
		t.Errorf("destination snapshot credit = %s, want 30.0000", got)
	}

	// A second transfer lands on top; both rows are appended in order.
	if err := pg.RecordTransfer(ctx, root, child, money.MustFromYuan(5),
		money.MustFromYuan(65), money.MustFromYuan(35), "op-y"); err != nil {
		t.Fatalf("second RecordTransfer: %v", err)
	}
	if out = newestLedgerRow(t, pg, root); ledgerAmt(t, out.Balance) != money.MustFromYuan(65) || out.Operator != "op-y" {
		t.Errorf("second source ledger row = %+v", out)
	}
	if got := pgCreditOf(t, pg, child); got != money.MustFromYuan(35) {
		t.Errorf("destination snapshot credit after the second transfer = %s, want 35.0000", got)
	}
}

// TestRemoveUnfundedChildIsGuarded: the provisioning undo removes
// exactly what it is for — a child created moments ago that never held
// credit and has no ledger history — and nothing else.
func TestRemoveUnfundedChildIsGuarded(t *testing.T) {
	pg := livePG(t)
	ctx := context.Background()
	parent := newTestAccount(t, pg, txDemoTenant, txAgent1, uniqName("undopar"), 0)

	fresh := newTestAccount(t, pg, txDemoTenant, parent, uniqName("undofresh"), 0)
	if n, err := pg.RemoveUnfundedChild(ctx, fresh, parent); err != nil || n != 1 {
		t.Fatalf("remove fresh unfunded child = %d, %v; want 1", n, err)
	}
	if n, _ := pg.CountAccountChildren(ctx, parent); n != 0 {
		t.Errorf("child still present after the undo: %d children", n)
	}

	funded := newTestAccount(t, pg, txDemoTenant, parent, uniqName("undofunded"), money.MustFromYuan(5))
	if n, err := pg.RemoveUnfundedChild(ctx, funded, parent); err != nil || n != 0 {
		t.Errorf("funded child removed: %d, %v", n, err)
	}

	withHistory := newTestAccount(t, pg, txDemoTenant, parent, uniqName("undohist"), 0)
	if err := pg.AppendLedger(ctx, withHistory, 0, 0, "topup", ""); err != nil {
		t.Fatal(err)
	}
	if n, err := pg.RemoveUnfundedChild(ctx, withHistory, parent); err != nil || n != 0 {
		t.Errorf("child with ledger history removed: %d, %v", n, err)
	}

	other := newTestAccount(t, pg, txDemoTenant, parent, uniqName("undother"), 0)
	if n, err := pg.RemoveUnfundedChild(ctx, other, txAgent1); err != nil || n != 0 {
		t.Errorf("child removed under a parent that is not its own: %d, %v", n, err)
	}

	// The seeded demo agent is old: never a candidate.
	if n, err := pg.RemoveUnfundedChild(ctx, txAgent1, txTenantRoot); err != nil || n != 0 {
		t.Errorf("seeded account removed: %d, %v", n, err)
	}
	// Soft-deleted rows are out of reach too (deleted_at IS NULL guard).
	gone := newTestAccount(t, pg, txDemoTenant, parent, uniqName("undogone"), 0)
	if _, err := pg.SoftDeleteAccount(ctx, gone); err != nil {
		t.Fatal(err)
	}
	if n, err := pg.RemoveUnfundedChild(ctx, gone, parent); err != nil || n != 0 {
		t.Errorf("soft-deleted child purged: %d, %v", n, err)
	}
}

// TestRateGroupAvailableTo: a tenant may use the books its own tenant
// owns — not a book defined for another tenant, not a name that does
// not exist.
func TestRateGroupAvailableTo(t *testing.T) {
	pg := livePG(t)
	ctx := context.Background()
	if _, err := pg.pool.Exec(ctx,
		`INSERT INTO tenants (id, name) VALUES ($1::uuid, 'audit-rival') ON CONFLICT (id) DO NOTHING`, txRival); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pg.pool.Exec(ctx, `DELETE FROM rate_groups WHERE tenant_id = $1::uuid`, txRival)
		pg.pool.Exec(ctx, `DELETE FROM accounts WHERE tenant_id = $1::uuid`, txRival)
		pg.pool.Exec(ctx, `DELETE FROM tenants WHERE id = $1::uuid`, txRival)
	})
	rivalRoot, err := pg.CreateAccountWithHA1(ctx, txRival, "", "Audit Rival", uniqName("rivalroot"),
		strings.Repeat("0", 32), "demo", true, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pg.pool.Exec(ctx,
		`INSERT INTO rate_groups (tenant_id, name) VALUES ($1::uuid, 'audit-rival-book') ON CONFLICT (tenant_id, name) DO NOTHING`,
		txRival); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		book, root string
		want       bool
		what       string
	}{
		{"demo", txTenantRoot, true, "own book of the demo tenant"},
		{"demo", txAgent1, true, "own book, an agent of the same tenant"},
		{"audit-rival-book", txTenantRoot, false, "another tenant's book"},
		{"audit-rival-book", rivalRoot, true, "own book of the rival tenant"},
		{"no-such-book", txTenantRoot, false, "unknown book"},
		{"demo", "00000000-0000-0000-0000-0000000000ff", false, "root that is not an account"},
	} {
		if got, err := pg.RateGroupAvailableTo(ctx, tc.book, tc.root); err != nil || got != tc.want {
			t.Errorf("%s: RateGroupAvailableTo(%q, %s) = %v, %v; want %v", tc.what, tc.book, tc.root, got, err, tc.want)
		}
	}
}
