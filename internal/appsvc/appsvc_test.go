// Smoke tests proving the application layer stands on the domain
// packages alone: no Server, no HTTP, no bus. The end-to-end behavior
// of these orchestrations stays covered by the internal/api suites
// (they exercise the same code through the thin Server delegates).
package appsvc

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/gvos-io/gvos-core/internal/billingdomain/account"
	"github.com/gvos-io/gvos-core/internal/billingdomain/money"
	"github.com/gvos-io/gvos-core/internal/callcore"
	"github.com/gvos-io/gvos-core/internal/customerdomain/gateway"
)

// TestTransferDownMemoryAuthority exercises the no-Redis branch (the
// shape production runs without Redis): the store lock moves both
// sides atomically and conserves the total.
func TestTransferDownMemoryAuthority(t *testing.T) {
	st := account.NewStore()
	st.Put(&account.Account{ID: "t1", Credit: money.MustFromYuan(100), Enabled: true})
	st.Put(&account.Account{ID: "c1", Credit: 0, Enabled: true})
	svc := NewTransferService(TransferDeps{Store: st, Bal: func() *account.BalanceR { return nil }})

	from, to, err := svc.TransferDown(context.Background(), "t1", "c1", money.MustFromYuan(30), "op")
	if err != nil {
		t.Fatalf("transfer: %v", err)
	}
	if from != money.MustFromYuan(70) || to != money.MustFromYuan(30) {
		t.Fatalf("post balances = %s / %s, want 70 / 30", from, to)
	}
	if bal, err := svc.LiveBalance(context.Background(), "t1"); err != nil || bal != money.MustFromYuan(70) {
		t.Fatalf("live balance = %s (%v), want 70", bal, err)
	}
}

// TestTransferDownInsufficientIsTenantFault: a shortfall surfaces the
// domain error the interface layer maps to 403 (never a platform 503).
func TestTransferDownInsufficientIsTenantFault(t *testing.T) {
	st := account.NewStore()
	st.Put(&account.Account{ID: "t1", Credit: money.MustFromYuan(1), Enabled: true})
	st.Put(&account.Account{ID: "c1", Credit: 0, Enabled: true})
	svc := NewTransferService(TransferDeps{Store: st, Bal: func() *account.BalanceR { return nil }})

	_, _, err := svc.TransferDown(context.Background(), "t1", "c1", money.MustFromYuan(2), "op")
	if !errors.Is(err, account.ErrInsufficientBalance) {
		t.Fatalf("err = %v, want ErrInsufficientBalance", err)
	}
	if bal, _ := svc.LiveBalance(context.Background(), "t1"); bal != money.MustFromYuan(1) {
		t.Fatalf("refused transfer moved money: balance = %s, want 1", bal)
	}
}

// TestObserveBreakerWithoutServer feeds the breaker decision table
// with no Server in sight: carrier failures on unanswered calls trip,
// and a nil breaker (zero-value Deps) is a no-op, never a panic.
func TestObserveBreakerWithoutServer(t *testing.T) {
	b := gateway.NewBreaker(gateway.DefaultBreakerConfig(), nil)
	svc := NewCallService(CallDeps{Breaker: b})
	for i := 0; i < 5; i++ {
		svc.ObserveBreaker(&callcore.CDR{CallID: "c", GatewayID: "gw-dead", SIPCode: 503, Release: "no-answer"})
	}
	if !b.TrippedOut("gw-dead") {
		t.Error("a gateway whose INVITEs end in 503 is still routed: 5 in a row did not trip it")
	}
	// Zero-value service: nil breaker short-circuits.
	(&CallService{}).ObserveBreaker(&callcore.CDR{GatewayID: "gw", SIPCode: 503, Release: "no-answer"})
}

// TestImportsExcludeAPI is the package-side proof of the deprules
// edge (internal/deprules forbids appsvc → api): a regression fails
// here too, and the non-empty match proves the deprules pattern
// "internal/appsvc/..." addresses a real package.
func TestImportsExcludeAPI(t *testing.T) {
	out, err := exec.Command("go", "list", "-f", "{{join .Imports \" \"}}",
		"github.com/gvos-io/gvos-core/internal/appsvc").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	if strings.TrimSpace(string(out)) == "" {
		t.Fatal("go list matched no packages: rule would never fire")
	}
	for _, imp := range strings.Fields(string(out)) {
		if imp == "github.com/gvos-io/gvos-core/internal/api" {
			t.Fatal("appsvc imports internal/api: dependency direction inverted (ADR-0007)")
		}
	}
}
