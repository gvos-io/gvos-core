package callcore

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/gvos-io/gvos-core/internal/billingdomain/account"
	"github.com/gvos-io/gvos-core/internal/billingdomain/money"
	"github.com/gvos-io/gvos-core/internal/billingdomain/rate"
	"github.com/gvos-io/gvos-core/internal/shared/rds"
)

func newAdm(t *testing.T) (*AdmissionR, *rds.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	c, err := rds.New("redis://" + mr.Addr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return NewAdmissionR(c), c
}

// zcardLive reads a ledger ZSET's cardinality straight off Redis: the
// production face exposes no read-only counter (the old LiveConcurrent
// helper died with the two-step admission path).
func zcardLive(t *testing.T, c *rds.Client, id string) int {
	t.Helper()
	n, err := c.Raw().ZCard(context.Background(), callsKey(id)).Result()
	if err != nil {
		t.Fatalf("zcard %s: %v", id, err)
	}
	return int(n)
}

func TestZombiesAndSelfClean(t *testing.T) {
	mr := miniredis.RunT(t)
	c, _ := rds.New("redis://" + mr.Addr())
	t.Cleanup(func() { _ = c.Close() })
	a := NewAdmissionR(c)
	ctx := context.Background()

	// Seed the ledger the way a crashed replica would leave it: raw
	// ZADDs with an over-age heartbeat plus the key TTL. The admit
	// script cannot seed this state — it sweeps over-age members
	// before registering new ones.
	old := time.Now().Add(-ZombieTTL - time.Minute)
	if err := c.Raw().ZAdd(ctx, callsKey("end1"),
		redis.Z{Score: float64(old.Unix()), Member: "z-1"},
		redis.Z{Score: float64(time.Now().Unix()), Member: "fresh-1"},
	).Err(); err != nil {
		t.Fatal(err)
	}
	if err := c.Raw().Expire(ctx, callsKey("end1"), ZombieTTL).Err(); err != nil {
		t.Fatal(err)
	}
	z, err := a.Zombies(ctx, "end1")
	if err != nil || len(z) != 1 || z[0] != "z-1" {
		t.Fatalf("zombies = %v err=%v, want [z-1]", z, err)
	}
	if err := a.Remove(ctx, "end1", "z-1"); err != nil {
		t.Fatal(err)
	}
	if z, _ = a.Zombies(ctx, "end1"); len(z) != 0 {
		t.Fatalf("after remove zombies = %v", z)
	}
	// Ledger TTL self-clean: fast-forward, the whole set evaporates.
	mr.FastForward(ZombieTTL + time.Minute)
	if n := zcardLive(t, c, "end1"); n != 0 {
		t.Fatalf("TTL should have evicted the ledger, live = %d", n)
	}
}

// TestManagerUsesAdmissionLedger: with the ledger wired, Start admits
// against Redis counts (not the local map) — the ×N oversell closes.
func TestManagerUsesAdmissionLedger(t *testing.T) {
	mr := miniredis.RunT(t)
	rc, _ := rds.New("redis://" + mr.Addr())
	t.Cleanup(func() { _ = rc.Close() })

	store := account.NewStore()
	store.Put(&account.Account{ID: "agent1", Credit: money.MustFromYuan(100), RateGroup: "g", Concurrent: 2})
	store.Put(&account.Account{ID: "end1", ParentID: "agent1", Credit: money.MustFromYuan(100), RateGroup: "g"})
	m := NewManager(store, func(string, string) {}, time.Second)
	m.SetAdmissionLedger(NewAdmissionR(rc))

	e := testEntry()
	// Two calls admitted (chain cap 2 via the ledger).
	if err := m.Start("c1", "end1", "86", e, 60, false); err != nil {
		t.Fatal(err)
	}
	if err := m.Start("c2", "end1", "86", e, 60, false); err != nil {
		t.Fatal(err)
	}
	// Third: the ledger's chain count refuses (agent1 cap 2).
	if err := m.Start("c3", "end1", "86", e, 60, false); err == nil {
		t.Fatal("chain concurrent cap must be enforced by the ledger")
	}
	// End one: ledger frees headroom.
	if _, err := m.End("c1", 66); err != nil {
		t.Fatal(err)
	}
	if err := m.Start("c3", "end1", "86", e, 60, false); err != nil {
		t.Fatalf("after end, headroom should exist: %v", err)
	}
}

func testEntry() *rate.Entry {
	return &rate.Entry{Prefix: "86", Price: money.MustFromYuan(0.06), InitDur: 60, StepDur: 6}
}

func TestAdmitCallChainSemantics(t *testing.T) {
	a, c := newAdm(t)
	ctx := context.Background()
	now := time.Now()

	// Chain end1 -> agent1 (own first, ancestor second).
	chain := []string{"end1", "agent1"}

	// 1) Admitted: registers on every chain key.
	if err := a.AdmitCallChain(ctx, chain, map[string]int{"agent1": 2, "end1": 5}, nil, "c1", now); err != nil {
		t.Fatalf("first admit: %v", err)
	}
	for _, id := range chain {
		if n := zcardLive(t, c, id); n != 1 {
			t.Fatalf("%s live = %d, want 1", id, n)
		}
	}
	// ZADD re-registration of the same call-id must not double-count.
	if err := a.AdmitCallChain(ctx, chain, nil, nil, "c1", now); err != nil {
		t.Fatalf("re-admit same id: %v", err)
	}
	if n := zcardLive(t, c, "end1"); n != 1 {
		t.Fatalf("after re-admit live = %d, want 1", n)
	}

	// 2) Own cap refuses and registers nothing.
	if err := a.AdmitCallChain(ctx, chain, map[string]int{"end1": 1}, nil, "c2", now); err == nil {
		t.Fatal("own cap must refuse")
	}
	if n := zcardLive(t, c, "end1"); n != 1 {
		t.Fatalf("refused call must not register: live = %d, want 1", n)
	}

	// 3) Ancestor sub-tree cap refuses; the OWN key counts the reject
	// candidate (live+1 check), the whole registration never happens.
	if err := a.AdmitCallChain(ctx, chain, map[string]int{"agent1": 1, "end1": 5}, nil, "c3", now); err == nil {
		t.Fatal("sub-tree cap must refuse")
	}
	for _, id := range chain {
		if n := zcardLive(t, c, id); n != 1 {
			t.Fatalf("refused call must not register (%s live = %d)", id, n)
		}
	}

	// 4) CPS: a single-account cap bounds the second's window.
	own := map[string]int{"end1": 1}
	if err := a.AdmitCallChain(ctx, chain, nil, own, "c4", now); err != nil {
		t.Fatalf("cps first admit: %v", err)
	}
	if err := a.AdmitCallChain(ctx, chain, nil, own, "c5", now); err == nil {
		t.Fatal("cps over cap must refuse")
	}
	// Next second: fresh window admits.
	if err := a.AdmitCallChain(ctx, chain, nil, own, "c6", now.Add(time.Second)); err != nil {
		t.Fatalf("fresh window: %v", err)
	}

	// 5) Concurrent-reject must NOT burn the CPS slot (check order).
	now2 := now.Add(2 * time.Second)
	if err := a.AdmitCallChain(ctx, chain, map[string]int{"end1": 1}, own, "c7", now2); err == nil {
		t.Fatal("cap reject")
	}
	// Same second, still under CPS cap — proves the reject did not INCR.
	if err := a.AdmitCallChain(ctx, chain, nil, own, "c8", now2); err != nil {
		t.Fatalf("cap reject must not consume the CPS slot: %v", err)
	}
}

func TestAdmitCallChainAtomicOversell(t *testing.T) {
	// The TOCTOU regression: N goroutines race the cap edge; the atomic
	// script must admit exactly cap and register no more.
	a, c := newAdm(t)
	ctx := context.Background()
	now := time.Now()
	chain := []string{"end1", "agent1"}
	const cap = 5
	const racers = 32

	var wg sync.WaitGroup
	var admitted atomic.Int32
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := a.AdmitCallChain(ctx, chain, map[string]int{"end1": cap, "agent1": cap}, nil, fmt.Sprintf("race-%d", i), now); err == nil {
				admitted.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if got := admitted.Load(); got != cap {
		t.Fatalf("admitted %d, want exactly %d", got, cap)
	}
	if n := zcardLive(t, c, "end1"); n != cap {
		t.Fatalf("ledger live = %d, want %d", n, cap)
	}
	if n := zcardLive(t, c, "agent1"); n != cap {
		t.Fatalf("ancestor ledger live = %d, want %d", n, cap)
	}
}
