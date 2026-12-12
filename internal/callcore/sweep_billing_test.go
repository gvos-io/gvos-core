package callcore

// The zombie sweeper's billable window for a call core ALREADY tore
// down.
//
// Interim marks "balance-exhausted" and dispatches the teardown at
// time T; the call stays in the map until the edge's BYE settles it.
// When that BYE is lost, the sweeper picks the call up after the
// zombie timeout — and used to bill it to the SWEEP instant: a call
// killed at T for having no money was charged T + 10min, driving the
// balance deeper negative for time nobody could talk. The billable
// window must end when core decided to end the call.

import (
	"testing"
	"time"

	"github.com/gvos-io/gvos-core/internal/billingdomain/account"
	"github.com/gvos-io/gvos-core/internal/billingdomain/money"
)

func TestSweepDoesNotBillPastForcedTeardown(t *testing.T) {
	store := regStore(t, &account.Account{ID: "u1", Credit: money.MustFromYuan(10.06), RateGroup: "g"})
	r := newRegRig(store, 10*time.Second)

	var cdrs []*CDR
	r.m.SetCDRHandler(func(c *CDR) { cdrs = append(cdrs, c) })

	if err := r.m.Start("z1", "u1", "8613800138000", regEntry(), 60, false); err != nil {
		t.Fatal(err)
	}
	if err := r.m.Answer("z1"); err != nil {
		t.Fatal(err)
	}
	// 60s in, the balance can no longer cover the tick: forced teardown.
	r.advance(60 * time.Second)
	if _, err := store.Reserve("u1", money.MustFromYuan(10)); err != nil { // leave 0.06 < the next tick
		t.Fatal(err)
	}
	if alive, err := r.m.Interim("z1"); err != nil || alive {
		t.Fatalf("interim: alive=%v err=%v (teardown expected)", alive, err)
	}
	torn := r.teardowns()
	if len(torn) != 1 || torn[0] != "z1|balance-exhausted" {
		t.Fatalf("teardowns = %v, want [z1|balance-exhausted]", torn)
	}
	tornAt := r.cur // the instant core killed the call

	// The BYE never arrives. Ten minutes past the last activity the
	// zombie sweeper settles the call.
	r.advance(11 * time.Minute)
	r.m.sweep(10 * time.Minute)

	if len(cdrs) != 1 {
		t.Fatalf("CDRs = %d, want exactly the zombie settle", len(cdrs))
	}
	cdr := cdrs[0]
	if cdr.Release != "balance-exhausted" {
		t.Errorf("release = %q, want balance-exhausted", cdr.Release)
	}
	// Billable window: answer (t0+0) → teardown (t0+60s). The sweep ran
	// at t0+60s+11min; billing that whole span is the bug.
	want := int(tornAt.Sub(regBase).Seconds()) // 60
	if cdr.Duration != want || cdr.BilledSecs < want || cdr.BilledSecs > want+6 {
		t.Errorf("zombie settle billed duration=%d billed=%d, want duration %d and billed within one 6s step of it (sweep time would be %d)",
			cdr.Duration, cdr.BilledSecs, want, int(r.cur.Sub(regBase).Seconds()))
	}
	// The money agrees with the window: 60s at 0.06/min = 0.06, not
	// 11min+ at the same rate (0.72+).
	if cdr.Cost > money.MustFromYuan(0.07) {
		t.Errorf("zombie settle cost = %s, want ~0.06 (the talk time before the teardown)", cdr.Cost)
	}
}

// A plain zombie (no core-side teardown decision) still bills to the
// sweep instant — the call may have been talking the whole time, the
// edge just vanished. The cap applies only to calls core killed.
func TestSweepBillsUntornZombieToSweepTime(t *testing.T) {
	store := regStore(t, &account.Account{ID: "u1", Credit: money.MustFromYuan(100), RateGroup: "g"})
	r := newRegRig(store, time.Hour) // interim never runs in this test

	var cdrs []*CDR
	r.m.SetCDRHandler(func(c *CDR) { cdrs = append(cdrs, c) })

	if err := r.m.Start("z2", "u1", "8613800138000", regEntry(), 60, false); err != nil {
		t.Fatal(err)
	}
	if err := r.m.Answer("z2"); err != nil {
		t.Fatal(err)
	}
	r.advance(11 * time.Minute)
	r.m.sweep(10 * time.Minute)

	if len(cdrs) != 1 {
		t.Fatalf("CDRs = %d, want 1", len(cdrs))
	}
	if cdrs[0].Release != "zombie-timeout" {
		t.Errorf("release = %q, want zombie-timeout", cdrs[0].Release)
	}
	if got := cdrs[0].Duration; got < 10*60 {
		t.Errorf("untorn zombie billed duration = %d, want the full span to the sweep (~660)", got)
	}
}
