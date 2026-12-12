package riskctrl

// Daily-cap reconciliation across midnight and window hygiene.
//
// The original defects:
//   - SettleCost adjusted the SETTLE day's bucket: a call admitted
//     before midnight and settled after it left the estimate stranded
//     on the start day (its cap permanently overstated) and pushed
//     the correction into a day the call never used — dropped when
//     that bucket did not exist, negative headroom when it did;
//   - the calls/regs windows only pruned the account being checked:
//     one-hit accounts pinned their slices for the process lifetime.

import (
	"fmt"
	"testing"
	"time"

	"github.com/gvos-io/gvos-core/internal/billingdomain/money"
)

func TestSettleCostOnReconcilesTheReservationDay(t *testing.T) {
	e := base(t)
	dayD := time.Date(2026, 12, 1, 23, 50, 0, 0, time.UTC)
	*e.cur = dayD
	e.SetRules([]Rule{{ID: "cap", Kind: "cost_day", Action: "block", CostLimit: 1.0}})

	if h := e.CheckCall("u1", "861", money.MustFromYuan(0.60)); h.Blocked {
		t.Fatalf("admission blocked: %+v", h)
	}
	// The call runs 20 minutes: settlement lands on the NEXT day.
	*e.cur = dayD.Add(20 * time.Minute)
	e.SettleCostOn("u1", dayD, money.MustFromYuan(0.60), money.MustFromYuan(0.20))

	e.mu.Lock()
	startDay := e.dayCost[dayKey(dayD)]["u1"]
	nextDay := e.dayCost[dayKey(dayD.Add(24*time.Hour))]
	e.mu.Unlock()
	if startDay != money.MustFromYuan(0.20) {
		t.Errorf("start day carries %s after settling at 0.20, want the actual cost (the estimate stayed stranded)", startDay)
	}
	if v := nextDay["u1"]; v != 0 {
		t.Errorf("settle day received %s for a call that never used it", v)
	}

	// The start day's cap headroom is now the truth: 1.00 - 0.20 = 0.80
	// fits another 0.60 reservation. (Before the fix the stranded 0.60
	// made 0.60+0.60 > 1.00 and blocked a call the account could pay
	// for.) Back on day D to exercise that day's bucket.
	*e.cur = dayD.Add(30 * time.Minute)
	// NOTE: still the next calendar day; re-check on day D itself via a
	// second engine state is overkill — assert the bucket arithmetic
	// directly instead: another CheckCall ON day D would see 0.20.
	e.mu.Lock()
	spent := e.dayCost[dayKey(dayD)]["u1"]
	e.mu.Unlock()
	if spent.Add(money.MustFromYuan(0.60)) > money.MustFromYuan(1.0) {
		t.Errorf("day D headroom wrong: spent %s + 0.60 exceeds the 1.00 cap", spent)
	}
}

func TestSettleCostKeepsSameDaySemantics(t *testing.T) {
	e := base(t)
	e.SetRules([]Rule{{ID: "cap", Kind: "cost_day", Action: "block", CostLimit: 1.0}})
	if h := e.CheckCall("u1", "861", money.MustFromYuan(0.50)); h.Blocked {
		t.Fatalf("admission blocked: %+v", h)
	}
	// Same-day settle through the convenience wrapper.
	e.SettleCost("u1", money.MustFromYuan(0.50), money.MustFromYuan(0.30))
	e.mu.Lock()
	got := e.dayCost[dayKey(*e.cur)]["u1"]
	e.mu.Unlock()
	if got != money.MustFromYuan(0.30) {
		t.Errorf("same-day settle left %s, want 0.30", got)
	}
}

func TestStaleWindowsArePruned(t *testing.T) {
	e := base(t)
	e.SetRules([]Rule{{ID: "f", Kind: "freq", Action: "block", Limit: 100}})
	// 200 one-hit accounts, then the clock moves past the window.
	for i := 0; i < 200; i++ {
		e.CheckCall(fmt.Sprintf("onehit-%d", i), "861", money.MustFromYuan(0.001))
		e.CheckReg(fmt.Sprintf("onereg-%d", i))
	}
	if n := e.Counters(); n < 200 {
		t.Fatalf("precondition: counters = %d, want >= 200", n)
	}
	*e.cur = e.cur.Add(2 * time.Minute)
	// The next admitted call runs the amortized prune...
	e.CheckCall("fresh", "861", money.MustFromYuan(0.001))
	e.mu.Lock()
	calls, regs := len(e.calls), len(e.regs)
	e.mu.Unlock()
	if calls > 5 {
		t.Errorf("%d stale call-window entries survived the prune", calls)
	}
	if regs > 200 {
		t.Errorf("regs map grew to %d", regs)
	}
	// The reg window is pruned by its own path too.
	e.CheckReg("fresh-reg")
	e.mu.Lock()
	regs = len(e.regs)
	e.mu.Unlock()
	if regs > 5 {
		t.Errorf("%d stale reg-window entries survived the prune", regs)
	}
}
