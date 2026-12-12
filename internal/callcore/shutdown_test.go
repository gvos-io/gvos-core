package callcore

// Lifecycle of the manager's background loops (zombie sweeper, interim
// driver, ledger sweeper).
//
// The original defects:
//   - the three Start* functions returned a stop func that nobody kept,
//     so no shutdown path ever stopped the loops;
//   - each stop func was `close(done)` — calling it twice panicked;
//   - with the loops still running, closing the balance authority
//     (main.go closes Redis right after api.Shutdown) turned the next
//     tick into a nil-pointer panic — in a goroutine, i.e. the process.

import (
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/gvos-io/gvos-core/internal/billingdomain/account"
	"github.com/gvos-io/gvos-core/internal/billingdomain/money"
	"github.com/gvos-io/gvos-core/internal/shared/rds"
)

func TestBackgroundLoopsStopAndWait(t *testing.T) {
	store := regStore(t, &account.Account{ID: "u1", Credit: money.MustFromYuan(100), RateGroup: "g"})
	m := NewManager(store, nil, 0)
	stopSweep := m.StartSweeper(0, 2*time.Millisecond)
	m.StartInterimDriver(2 * time.Millisecond)
	m.StartLedgerSweeper(2 * time.Millisecond)
	if n := m.BackgroundLoops(); n != 3 {
		t.Fatalf("background loops = %d, want 3", n)
	}
	// They tick…
	deadline := time.Now().Add(3 * time.Second)
	for m.Ticks() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if m.Ticks() == 0 {
		t.Fatal("loops never ticked")
	}

	// …until they are stopped, all at once.
	m.StopBackground()
	if n := m.BackgroundLoops(); n != 0 {
		t.Fatalf("background loops after StopBackground = %d, want 0", n)
	}
	stopped := m.Ticks()
	time.Sleep(40 * time.Millisecond)
	if got := m.Ticks(); got != stopped {
		t.Fatalf("loops ticked %d more times after StopBackground", got-stopped)
	}

	// Idempotent — the stop path runs once per loop however it is reached.
	m.StopBackground()
	stopSweep()
	stopSweep()
	// Nothing starts on a manager that is shutting down.
	m.StartInterimDriver(time.Millisecond)
	if n := m.BackgroundLoops(); n != 0 {
		t.Fatalf("a loop started after StopBackground: %d", n)
	}
}

// TestTickAfterAuthorityClosedIsAnError: a tick that lands after the
// Redis client was closed answers with an error. It used to dereference
// the poisoned (nil) handle.
func TestTickAfterAuthorityClosedIsAnError(t *testing.T) {
	mr := miniredis.RunT(t)
	c, err := rds.New("redis://" + mr.Addr())
	if err != nil {
		t.Fatal(err)
	}
	store := regStore(t, &account.Account{ID: "u1", Credit: money.MustFromYuan(100), RateGroup: "g"})
	bal := account.NewBalanceR(store, c)
	if err := bal.Seed(t.Context()); err != nil {
		t.Fatal(err)
	}
	m := NewManager(store, nil, 10*time.Second)
	m.SetBalanceAuthority(bal)
	m.SetAdmissionLedger(NewAdmissionR(c))
	t.Cleanup(m.StopBackground)
	if err := m.Start("c1", "u1", "8613800138000", regEntry(), 60, false); err != nil {
		t.Fatal(err)
	}

	// The authority goes away under a live call.
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	// The next interim tick must come back, not take the process down.
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("interim tick panicked on a closed authority: %v", r)
			}
		}()
		_, _ = m.Interim("c1")
		m.touchLedger(m.calls["c1"], true)
	}()
	// A direct admission heartbeat on the closed handle too.
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("admission heartbeat panicked on a closed authority: %v", r)
			}
		}()
		if err := m.adm.Touch(t.Context(), "c1", []string{"u1"}, time.Now()); err == nil {
			t.Error("admission heartbeat succeeded on a closed authority")
		}
	}()
}
