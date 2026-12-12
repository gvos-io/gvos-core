package callcore

// Admission-counter consistency: the local concurrent/CPS caps and
// the LiveByAccounts face read maintained counters instead of
// re-scanning the call map. The counters must agree with the map on
// every path that inserts or removes a call — including the reserve
// rollback and the cross-replica abandon.

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/gvos-io/gvos-core/internal/billingdomain/account"
	"github.com/gvos-io/gvos-core/internal/billingdomain/money"
)

func counterStore(t *testing.T) *account.Store {
	t.Helper()
	return regStore(t,
		&account.Account{ID: "tenant", RateGroup: "g", Postpaid: true},
		&account.Account{ID: "agent", ParentID: "tenant", Credit: money.MustFromYuan(1e6), RateGroup: "g"},
		&account.Account{ID: "u1", ParentID: "agent", Credit: money.MustFromYuan(100), RateGroup: "g"},
		&account.Account{ID: "u2", ParentID: "agent", Credit: money.MustFromYuan(100), RateGroup: "g"},
	)
}

// TestAdmissionCountersTrackTheCallMap: live/subtree counters follow
// inserts, ends, sweeps and failed reserves exactly.
func TestAdmissionCountersTrackTheCallMap(t *testing.T) {
	store := counterStore(t)
	m := NewManager(store, nil, time.Second)

	assertCounts := func(what string, want map[string]int, wantAgentSub int) {
		t.Helper()
		m.mu.Lock()
		defer m.mu.Unlock()
		for id, n := range want {
			if m.live[id] != n {
				t.Errorf("%s: live[%s] = %d, want %d", what, id, m.live[id], n)
			}
		}
		if got := m.subtreeLive["agent"]; got != wantAgentSub {
			t.Errorf("%s: subtreeLive[agent] = %d, want %d", what, got, wantAgentSub)
		}
		// The counters must never drift from the map itself.
		byAcct := map[string]int{}
		for _, c := range m.calls {
			byAcct[c.AccountID]++
		}
		for id, n := range byAcct {
			if m.live[id] != n {
				t.Errorf("%s: counter live[%s]=%d disagrees with the map (%d)", what, id, m.live[id], n)
			}
		}
		for id := range m.live {
			if byAcct[id] == 0 {
				t.Errorf("%s: stale counter live[%s]=%d, map has none", what, id, m.live[id])
			}
		}
	}

	assertCounts("empty", map[string]int{"u1": 0, "u2": 0}, 0)

	if err := m.Start("c1", "u1", "86", entry2(), 60, false); err != nil {
		t.Fatal(err)
	}
	if err := m.Start("c2", "u2", "86", entry2(), 60, false); err != nil {
		t.Fatal(err)
	}
	assertCounts("two starts", map[string]int{"u1": 1, "u2": 1}, 2)

	if _, err := m.End("c1", 30); err != nil {
		t.Fatal(err)
	}
	assertCounts("one end", map[string]int{"u1": 0, "u2": 1}, 1)

	// A failed reserve must roll the counters back with the map entry.
	broke := regStore(t, &account.Account{ID: "b1", Credit: money.MustFromYuan(0.001), RateGroup: "g"})
	mb := NewManager(broke, nil, time.Second)
	if err := mb.Start("x1", "b1", "86", entry2(), 60, false); err == nil {
		t.Fatal("start on a broke account should fail the reserve")
	}
	mb.mu.Lock()
	live, calls := len(mb.live), len(mb.calls)
	mb.mu.Unlock()
	if live != 0 || calls != 0 {
		t.Errorf("failed reserve left live=%d calls=%d, want 0/0", live, calls)
	}

	// LiveByAccounts agrees with the counters (tenant live face).
	if n := m.LiveByAccounts(map[string]bool{"u1": true, "u2": true}); n != 1 {
		t.Errorf("LiveByAccounts = %d, want 1", n)
	}
	if n := m.LiveByAccounts(map[string]bool{"u2": true}); n != 1 {
		t.Errorf("LiveByAccounts(u2) = %d, want 1", n)
	}
	if n := m.LiveByAccounts(map[string]bool{"nobody": true}); n != 0 {
		t.Errorf("LiveByAccounts(nobody) = %d, want 0", n)
	}
}

// TestSubtreeCapViaCounters: an ancestor cap blocks any descendant's
// start once the sub-tree is full, and frees up exactly when a
// descendant call ends — driven entirely by the counters.
func TestSubtreeCapViaCounters(t *testing.T) {
	store := regStore(t,
		&account.Account{ID: "tenant", RateGroup: "g", Postpaid: true},
		&account.Account{ID: "agent", ParentID: "tenant", Credit: money.MustFromYuan(1e6), RateGroup: "g", Concurrent: 2},
		&account.Account{ID: "u1", ParentID: "agent", Credit: money.MustFromYuan(100), RateGroup: "g"},
		&account.Account{ID: "u2", ParentID: "agent", Credit: money.MustFromYuan(100), RateGroup: "g"},
	)
	m := NewManager(store, nil, time.Second)

	if err := m.Start("s1", "u1", "86", entry2(), 60, false); err != nil {
		t.Fatal(err)
	}
	if err := m.Start("s2", "u2", "86", entry2(), 60, false); err != nil {
		t.Fatal(err)
	}
	err := m.Start("s3", "u1", "86", entry2(), 60, false)
	var limit *ErrLimit
	if !errors.As(err, &limit) || limit.Kind != "concurrent" || limit.AccountID != "agent" {
		t.Fatalf("third start = %v, want the agent sub-tree cap", err)
	}
	if _, err := m.End("s1", 30); err != nil {
		t.Fatal(err)
	}
	if err := m.Start("s3", "u1", "86", entry2(), 60, false); err != nil {
		t.Fatalf("start after end = %v, want pass (counter freed the slot)", err)
	}
}

// TestAncestorCPSViaCounters: an ancestor CPS cap counts the starts
// of the whole sub-tree in the same second, and resets next second.
func TestAncestorCPSViaCounters(t *testing.T) {
	store := regStore(t,
		&account.Account{ID: "agent", Credit: money.MustFromYuan(1e6), RateGroup: "g", CPS: 2},
		&account.Account{ID: "u1", ParentID: "agent", Credit: money.MustFromYuan(100), RateGroup: "g"},
		&account.Account{ID: "u2", ParentID: "agent", Credit: money.MustFromYuan(100), RateGroup: "g"},
	)
	m := NewManager(store, nil, time.Second)
	base := time.Unix(1_700_000_000, 0)
	cur := base
	m.SetClock(func() time.Time { return cur })

	if err := m.Start("k1", "u1", "86", entry2(), 60, false); err != nil {
		t.Fatal(err)
	}
	if err := m.Start("k2", "u2", "86", entry2(), 60, false); err != nil {
		t.Fatal(err)
	}
	err := m.Start("k3", "u1", "86", entry2(), 60, false)
	var limit *ErrLimit
	if !errors.As(err, &limit) || limit.Kind != "cps" || limit.AccountID != "agent" {
		t.Fatalf("third start in the second = %v, want the agent sub-tree cps cap", err)
	}
	cur = base.Add(time.Second)
	if err := m.Start("k3", "u1", "86", entry2(), 60, false); err != nil {
		t.Fatalf("next second = %v, want pass", err)
	}
}

// BenchmarkAdmissionUnderLoad measures one start+end against a
// manager holding thousands of live calls under a capped ancestor —
// the shape of a traffic spike on a big platform. The pre-counter
// code re-scanned every live call (and copied the whole account
// registry for the ancestor check) per start, under m.mu.
func BenchmarkAdmissionUnderLoad(b *testing.B) {
	const agents, users, live = 10, 500, 5000
	accs := make([]*account.Account, 0, agents+users+1)
	accs = append(accs, &account.Account{ID: "tenant", RateGroup: "g", Postpaid: true})
	for i := 0; i < agents; i++ {
		accs = append(accs, &account.Account{
			ID: fmt.Sprintf("agent-%d", i), ParentID: "tenant",
			Credit: money.MustFromYuan(1e9), RateGroup: "g", Concurrent: 100000,
		})
	}
	for i := 0; i < users; i++ {
		accs = append(accs, &account.Account{
			ID: fmt.Sprintf("user-%d", i), ParentID: fmt.Sprintf("agent-%d", i%agents),
			Credit: money.MustFromYuan(1e9), RateGroup: "g",
		})
	}
	store := account.NewStore()
	for _, a := range accs {
		store.Put(a)
	}
	m := NewManager(store, nil, time.Hour)
	for i := 0; i < live; i++ {
		if err := m.Start(fmt.Sprintf("bg-%d", i), fmt.Sprintf("user-%d", i%users), "86", entry2(), 60, false); err != nil {
			b.Fatal(err)
		}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		id := fmt.Sprintf("hot-%d", i)
		if err := m.Start(id, "user-7", "86", entry2(), 60, false); err != nil {
			b.Fatal(err)
		}
		if _, err := m.End(id, 1); err != nil {
			b.Fatal(err)
		}
	}
}
