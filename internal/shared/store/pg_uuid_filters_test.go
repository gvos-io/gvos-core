package store

// UUID-typed filter behaviour of the read faces (GVOS_TEST_DSN-gated).
//
// The filters used to compare `col::text = $1`, which no index can
// serve: every page of the CDR/ledger/calls history seq-scanned its
// table (measured on 3M CDR rows: 3.2s for a sparse account). They now
// bind native uuid — and because a uuid column can only ever match
// canonical uuid text, a non-uuid filter (a username, a memory-mode
// id, garbage) is answered in Go with the empty result the old text
// comparison produced, instead of reaching PG as an invalid cast.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gvos-io/gvos-core/internal/billingdomain/money"
	"github.com/gvos-io/gvos-core/internal/callcore"
	"github.com/gvos-io/gvos-core/internal/customerdomain/blocklist"
)

func TestQueryFacesUseUUIDFilters(t *testing.T) {
	pg := livePG(t)
	ctx := context.Background()
	uname := "uuidq" + time.Now().Format("150405.000000000")
	acc := newTestAccount(t, pg, txDemoTenant, txAgent1, uname, money.MustFromYuan(10))

	// One settled CDR + its ledger row for the account.
	now := time.Now().UTC().Truncate(time.Second)
	cdr := &callcore.CDR{
		CallID: "uuidq-" + uname, AccountID: acc, Dest: "8613800138000",
		StartTime: now, AnswerTime: now.Add(2 * time.Second), Duration: 30,
		BilledSecs: 30, Cost: money.MustFromYuan(0.05), Release: "normal", SIPCode: 200,
	}
	// The production settle path writes the CDR and its ledger row in
	// one transaction (deductCredit=false: credit is not this test's
	// subject).
	if _, err := pg.InsertCDRWithSettle(ctx, cdr, money.MustFromYuan(9.95), false); err != nil {
		t.Fatalf("insert cdr: %v", err)
	}
	if _, err := pg.CreateCall(ctx, CallRow{TenantID: txDemoTenant, AccountID: acc, Caller: "13800001234", Callee: "8613800138000", MaxDurationS: 600}); err != nil {
		t.Fatalf("create call: %v", err)
	}

	// QueryCDRs: valid uuid finds the row…
	rows, _, err := pg.QueryCDRs(ctx, CDRQuery{AccountID: acc, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].CallID != cdr.CallID {
		t.Errorf("QueryCDRs(account) = %d rows, want exactly %s", len(rows), cdr.CallID)
	}
	// …the ANY scope finds it too…
	rows, _, err = pg.QueryCDRs(ctx, CDRQuery{Accounts: []string{pgAgent1ID, acc}, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range rows {
		if r.CallID == cdr.CallID {
			found = true
		}
	}
	if !found {
		t.Error("QueryCDRs(accounts ANY) lost the row")
	}
	// …and non-uuid filters answer empty instead of erroring (this is
	// what a username or a memory-mode id like "acc-x-123" used to hit
	// as a text comparison — same outcome, no seq scan, no cast error).
	for _, bad := range []string{"1000", "acc-x-123", "not-a-uuid", strings.Repeat("f", 36)} {
		if rows, _, err := pg.QueryCDRs(ctx, CDRQuery{AccountID: bad, Limit: 10}); err != nil || len(rows) != 0 {
			t.Errorf("QueryCDRs(%q) = %d rows, %v; want empty without error", bad, len(rows), err)
		}
		if rows, _, err := pg.QueryCDRs(ctx, CDRQuery{Accounts: []string{bad}, Limit: 10}); err != nil || len(rows) != 0 {
			t.Errorf("QueryCDRs(ANY [%q]) = %d rows, %v; want empty without error", bad, len(rows), err)
		}
	}
	// Mixed ANY list: the invalid entry is dropped, the valid one matches.
	rows, _, err = pg.QueryCDRs(ctx, CDRQuery{Accounts: []string{"garbage", acc}, Limit: 10})
	if err != nil || len(rows) != 1 {
		t.Errorf("QueryCDRs(mixed ANY) = %d rows, %v; want 1", len(rows), err)
	}

	// QueryLedger.
	led, _, err := pg.QueryLedger(ctx, acc, 10, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(led) == 0 || led[0].CallID != cdr.CallID {
		t.Errorf("QueryLedger = %+v, want the call-settle row", led)
	}
	if led, _, err := pg.QueryLedger(ctx, "1000", 10, ""); err != nil || len(led) != 0 {
		t.Errorf("QueryLedger(non-uuid) = %d rows, %v; want empty", len(led), err)
	}

	// ListCalls.
	calls, _, err := pg.ListCalls(ctx, "", []string{acc}, 10, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 {
		t.Errorf("ListCalls = %d rows, want 1", len(calls))
	}
	if calls, _, err := pg.ListCalls(ctx, "", []string{"garbage"}, 10, ""); err != nil || len(calls) != 0 {
		t.Errorf("ListCalls(non-uuid scope) = %d rows, %v; want empty", len(calls), err)
	}

	// QueryAudit by tenant.
	if err := pg.AppendAudit(ctx, txDemoTenant, "op", "create", "account", acc, nil, nil); err != nil {
		t.Fatal(err)
	}
	audit, _, err := pg.QueryAudit(ctx, "account", acc, txDemoTenant, 10, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(audit) == 0 {
		t.Error("QueryAudit(tenant uuid) found nothing")
	}
	if audit, _, err := pg.QueryAudit(ctx, "", "", "not-a-uuid", 10, ""); err != nil || len(audit) != 0 {
		t.Errorf("QueryAudit(non-uuid tenant) = %d rows, %v; want empty", len(audit), err)
	}

	// TenantDaySpend with a mixed id list must not error.
	if _, _, err := pg.TenantDaySpend(ctx, time.Now().Format("2006-01-02"), []string{"garbage", acc}); err != nil {
		t.Errorf("TenantDaySpend(mixed) errored: %v", err)
	}
	if n, cost, err := pg.TenantDaySpend(ctx, time.Now().Format("2006-01-02"), []string{"garbage"}); err != nil || n != 0 || cost != 0 {
		t.Errorf("TenantDaySpend(all-invalid) = %d/%s/%v, want zeros", n, cost, err)
	}

	// QueryDaily/QueryDailyRange: the account filter still filters.
	day := time.Now().Format("2006-01-02")
	if _, err := pg.pool.Exec(ctx, `
        INSERT INTO usage_daily (day, tenant_id, account_id, calls, answered, duration, billed_secs, cost)
        VALUES ($1::date, $2::uuid, $3::uuid, 1, 1, 30, 30, 0.05)
        ON CONFLICT (day, tenant_id, account_id) DO NOTHING`, day, txDemoTenant, acc); err != nil {
		t.Fatal(err)
	}
	daily, err := pg.QueryDaily(ctx, day, acc)
	if err != nil {
		t.Fatal(err)
	}
	if len(daily) != 1 {
		t.Errorf("QueryDaily(day, account) = %d rows, want 1", len(daily))
	}
	if daily, err := pg.QueryDaily(ctx, day, "garbage"); err != nil || len(daily) != 0 {
		t.Errorf("QueryDaily(non-uuid) = %d rows, %v; want empty", len(daily), err)
	}
	if daily, err := pg.QueryDaily(ctx, "", ""); err != nil || len(daily) == 0 {
		t.Errorf("QueryDaily(no filters) = %d rows, %v; want the rollup back", len(daily), err)
	}
	rng, err := pg.QueryDailyRange(ctx, day, day, acc)
	if err != nil {
		t.Fatal(err)
	}
	if len(rng) != 1 {
		t.Errorf("QueryDailyRange(account) = %d rows, want 1", len(rng))
	}
	if rng, err := pg.QueryDailyRange(ctx, day, day, "garbage"); err != nil || len(rng) != 0 {
		t.Errorf("QueryDailyRange(non-uuid) = %d rows, %v; want empty", len(rng), err)
	}

	// RemoveNumberList: tenant scoping still works, garbage matches nothing.
	if err := pg.UpsertNumberList(ctx, blocklist.Entry{
		TenantID: txDemoTenant, Kind: "black", Scope: "dest", Pattern: "uuidq-block",
	}); err != nil {
		t.Fatalf("upsert number_lists: %v", err)
	}
	if n, err := pg.RemoveNumberList(ctx, "garbage", "black", "dest", "uuidq-block"); err != nil || n != 0 {
		t.Errorf("RemoveNumberList(non-uuid tenant) = %d, %v; want 0", n, err)
	}
	if n, err := pg.RemoveNumberList(ctx, txDemoTenant, "black", "dest", "uuidq-block"); err != nil || n != 1 {
		t.Errorf("RemoveNumberList(tenant uuid) = %d, %v; want 1", n, err)
	}

	// HasLedgerForCall now rides idx_ledger_call (migration 020).
	if ok, err := pg.HasLedgerForCall(ctx, cdr.CallID); err != nil || !ok {
		t.Errorf("HasLedgerForCall = %v, %v; want true", ok, err)
	}
	if ok, err := pg.HasLedgerForCall(ctx, "no-such-call"); err != nil || ok {
		t.Errorf("HasLedgerForCall(unknown) = %v, %v; want false", ok, err)
	}
}

const pgAgent1ID = "00000000-0000-0000-0000-0000000000a2"

func TestIsUUIDText(t *testing.T) {
	for _, ok := range []string{
		"00000000-0000-0000-0000-0000000000a2",
		"a553985e-5b1e-4a26-9f0c-256be9d28288",
		"A553985E-5B1E-4A26-9F0C-256BE9D28288", // PG accepts upper-case
	} {
		if !isUUIDText(ok) {
			t.Errorf("isUUIDText(%q) = false, want true", ok)
		}
	}
	for _, bad := range []string{
		"", "1000", "acc-user-123", "agent1",
		"00000000-0000-0000-0000-0000000000g2", // non-hex
		"000000000000000000000000000000a2",     // no dashes: never matched ::text either
		"00000000-0000-0000-00000000000000a2",  // wrong dash positions
		"{00000000-0000-0000-0000-0000000000a2}",
	} {
		if isUUIDText(bad) {
			t.Errorf("isUUIDText(%q) = true, want false", bad)
		}
	}
}
