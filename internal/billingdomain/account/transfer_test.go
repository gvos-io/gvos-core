package account

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gvos-io/gvos-core/internal/billingdomain/money"
)

// The downward-transfer primitive behind tenant provisioning and
// top-up, on both authorities. It had no test at all — the Lua script
// was unreachable code — and nothing pinned "both sides move, or
// neither".

func TestRedisTransferMovesBothSidesOrNeither(t *testing.T) {
	_, b := newRedisStore(t)
	ctx := context.Background()

	from, to, err := b.Transfer(ctx, "agent1", "end1", money.MustFromYuan(30))
	if err != nil {
		t.Fatalf("transfer: %v", err)
	}
	if from != money.MustFromYuan(70) || to != money.MustFromYuan(40) {
		t.Fatalf("post-transfer balances = %s / %s, want 70 / 40", from, to)
	}

	// More than the source holds: the tenant's doing, nothing moves.
	if _, _, err := b.Transfer(ctx, "agent1", "end1", money.MustFromYuan(1e9)); !errors.Is(err, ErrInsufficientBalance) {
		t.Fatalf("over-transfer error = %v, want ErrInsufficientBalance", err)
	}
	if bal, _ := b.Get(ctx, "agent1"); bal != money.MustFromYuan(70) {
		t.Errorf("refused transfer moved the source: %s", bal)
	}
	if bal, _ := b.Get(ctx, "end1"); bal != money.MustFromYuan(40) {
		t.Errorf("refused transfer moved the destination: %s", bal)
	}

	// A non-positive amount is a programming error, not a transfer.
	if _, _, err := b.Transfer(ctx, "agent1", "end1", 0); err == nil {
		t.Error("zero transfer accepted")
	}

	// Source key missing (authority lost its data): a platform fault,
	// told apart from a shortfall.
	if err := b.Discard(ctx, "agent1"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.Transfer(ctx, "agent1", "end1", money.MustFromYuan(1)); !errors.Is(err, ErrNotSeeded) || errors.Is(err, ErrInsufficientBalance) {
		t.Fatalf("keyless source error = %v, want ErrNotSeeded", err)
	}
	if bal, _ := b.Get(ctx, "end1"); bal != money.MustFromYuan(40) {
		t.Errorf("transfer from a keyless source moved the destination: %s", bal)
	}
	if err := b.SeedOne(ctx, "agent1", money.MustFromYuan(70)); err != nil {
		t.Fatal(err)
	}

	// Destination key missing: refused, and NO key is created. A key
	// materialised here would carry a partial balance and the boot
	// re-seed (SETNX) would refuse to overwrite it.
	if err := b.Discard(ctx, "end1"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.Transfer(ctx, "agent1", "end1", money.MustFromYuan(5)); !errors.Is(err, ErrNotSeeded) {
		t.Fatalf("keyless destination error = %v, want ErrNotSeeded", err)
	}
	if exists, _ := b.rdb.Raw().Exists(ctx, balKey("end1")).Result(); exists != 0 {
		t.Error("refused transfer created the destination key")
	}
	if bal, _ := b.Get(ctx, "agent1"); bal != money.MustFromYuan(70) {
		t.Errorf("refused transfer moved the source: %s", bal)
	}
	// Seeded by its creator at 0 — the provisioning path — it works.
	if err := b.SeedOne(ctx, "end1", 0); err != nil {
		t.Fatal(err)
	}
	if _, to, err := b.Transfer(ctx, "agent1", "end1", money.MustFromYuan(5)); err != nil || to != money.MustFromYuan(5) {
		t.Fatalf("transfer to a seeded-at-zero account = %s, %v", to, err)
	}
}

// TestRedisTransferConservesUnderConcurrency: parallel transfers out
// of one source are serialised by the script. No lost update, no
// balance below what the source actually held.
func TestRedisTransferConservesUnderConcurrency(t *testing.T) {
	_, b := newRedisStore(t)
	ctx := context.Background()
	const workers, each = 16, 25
	var ok atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < each; j++ {
				if _, _, err := b.Transfer(ctx, "tenant", "agent1", money.MustFromYuan(1)); err == nil {
					ok.Add(1)
				} else if !errors.Is(err, ErrInsufficientBalance) {
					t.Errorf("transfer: %v", err)
				}
			}
		}()
	}
	wg.Wait()
	// Each transfer moves one yuan; only what the source held could move.
	moved := money.MustFromYuan(1) * money.Amount(ok.Load())
	if ok.Load() > 100 {
		t.Fatalf("%d transfers of 1 succeeded from a balance of 100", ok.Load())
	}
	if bal, _ := b.Get(ctx, "tenant"); bal != money.MustFromYuan(100).Sub(moved) {
		t.Errorf("source = %s after %d successful transfers, want %s", bal, ok.Load(), money.MustFromYuan(100).Sub(moved))
	}
	if bal, _ := b.Get(ctx, "agent1"); bal != money.MustFromYuan(100).Add(moved) {
		t.Errorf("destination = %s after %d successful transfers, want %s", bal, ok.Load(), money.MustFromYuan(100).Add(moved))
	}
}

func TestStoreTransferCredit(t *testing.T) {
	s := NewStore()
	s.Put(&Account{ID: "tenant", Credit: money.MustFromYuan(100), MaxDebt: money.MustFromYuan(50)})
	s.Put(&Account{ID: "end1", ParentID: "tenant", Credit: money.MustFromYuan(10)})

	from, to, err := s.TransferCredit("tenant", "end1", money.MustFromYuan(30))
	if err != nil || from != money.MustFromYuan(70) || to != money.MustFromYuan(40) {
		t.Fatalf("transfer = %s / %s, %v; want 70 / 40", from, to, err)
	}
	if a, _ := s.Get("tenant"); a.Credit != from {
		t.Errorf("record credit = %s, want %s", a.Credit, from)
	}

	// More than the source HOLDS: refused, nothing moves.
	if _, _, err := s.TransferCredit("tenant", "end1", money.MustFromYuan(1e9)); !errors.Is(err, ErrInsufficientBalance) {
		t.Fatalf("over-transfer error = %v, want ErrInsufficientBalance", err)
	}
	// …and the credit line does not fund children: it pays for the
	// account's own calls, it is not credit to hand out.
	s.Put(&Account{ID: "lined", ParentID: "tenant", Credit: 0, MaxDebt: money.MustFromYuan(50)})
	if _, _, err := s.TransferCredit("lined", "end1", money.MustFromYuan(1)); !errors.Is(err, ErrInsufficientBalance) {
		t.Fatalf("allocation out of a credit line error = %v, want ErrInsufficientBalance", err)
	}
	for id, want := range map[string]money.Amount{"tenant": money.MustFromYuan(70), "end1": money.MustFromYuan(40)} {
		if a, _ := s.Get(id); a.Credit != want {
			t.Errorf("refused transfer moved %s: %s, want %s", id, a.Credit, want)
		}
	}

	// An unknown side is an error, not a half-move.
	if _, _, err := s.TransferCredit("ghost", "end1", money.MustFromYuan(1)); err == nil {
		t.Error("transfer from an unknown account accepted")
	}
	if _, _, err := s.TransferCredit("tenant", "ghost", money.MustFromYuan(1)); err == nil {
		t.Error("transfer to an unknown account accepted")
	}
	if a, _ := s.Get("tenant"); a.Credit != money.MustFromYuan(70) {
		t.Errorf("failed transfer moved the source: %s", a.Credit)
	}
	if _, _, err := s.TransferCredit("tenant", "end1", 0); err == nil {
		t.Error("zero transfer accepted")
	}
}

// TestStoreFieldWritersLeaveMoneyAndKnobsAlone: SetCredit moves the
// balance and nothing else; Update moves what fn touches and never
// the balance another writer moved meanwhile.
func TestStoreFieldWritersLeaveMoneyAndKnobsAlone(t *testing.T) {
	s := NewStore()
	s.Put(&Account{ID: "acc", Name: "A", Credit: money.MustFromYuan(5), RateGroup: "demo", Enabled: true})

	if err := s.SetCredit("acc", money.MustFromYuan(9)); err != nil {
		t.Fatal(err)
	}
	if a, _ := s.Get("acc"); a.Name != "A" || a.RateGroup != "demo" || !a.Enabled || a.Credit != money.MustFromYuan(9) {
		t.Errorf("SetCredit touched more than the balance: %+v", a)
	}
	// The returned record is a copy: mutating it must not leak in.
	a, err := s.Update("acc", func(a *Account) { a.Name = "B" })
	if err != nil {
		t.Fatal(err)
	}
	a.Credit = 0
	if live, _ := s.Get("acc"); live.Name != "B" || live.Credit != money.MustFromYuan(9) {
		t.Errorf("after Update: %+v, want name B and credit 9", live)
	}
	if err := s.SetCredit("missing", 0); err == nil {
		t.Error("SetCredit on an unknown account accepted")
	}
	if _, err := s.Update("missing", func(a *Account) {}); err == nil {
		t.Error("Update on an unknown account accepted")
	}
}

// TestStoreUpdateDoesNotLoseConcurrentCredit: field updates and
// balance deltas race under the lock; the final balance is exactly the
// sum of the deltas. A Get → modify → Put writer loses some of them.
func TestStoreUpdateDoesNotLoseConcurrentCredit(t *testing.T) {
	s := NewStore()
	s.Put(&Account{ID: "acc", Name: "A", Credit: 0})
	const writers, each = 8, 500
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < each; j++ {
				s.AddCredit("acc", 1)
				s.Update("acc", func(a *Account) { a.Name = "writer" })
			}
		}(i)
	}
	wg.Wait()
	if a, _ := s.Get("acc"); a.Credit != writers*each {
		t.Errorf("credit = %s after %d top-ups of 1 interleaved with field updates", a.Credit, writers*each)
	}
}

func TestStoreHasUsername(t *testing.T) {
	s := NewStore()
	s.Put(&Account{ID: "a", Username: "1000"})
	if !s.HasUsername("1000") || s.HasUsername("1001") {
		t.Error("HasUsername does not reflect the registry")
	}
}
