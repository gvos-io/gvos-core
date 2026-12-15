// Tenant credit transfer: the ONE primitive that moves money inside a
// tenant's subtree, plus the live-balance read the advisory checks use.
// Moved verbatim out of internal/api/tenant_write.go (ADR-0007); the
// money semantics are TRANSFER, not injection — a tenant reallocates
// its own credit downward, both sides are journaled, and a reseller
// cannot conjure credit.
package appsvc

import (
	"context"
	"fmt"
	"log"

	"github.com/gvos-io/gvos-core/internal/billingdomain/account"
	"github.com/gvos-io/gvos-core/internal/billingdomain/money"
)

// TransferService is the tenant-plane money application service.
type TransferService struct {
	d TransferDeps
}

// NewTransferService assembles the service.
func NewTransferService(d TransferDeps) *TransferService { return &TransferService{d: d} }

// LiveBalance reads the balance call admission reserves against: the
// Redis authority when attached, else the in-memory mirror. Never
// accounts.credit — that column is a periodic snapshot.
func (t *TransferService) LiveBalance(ctx context.Context, id string) (money.Amount, error) {
	if b := t.d.Bal(); b != nil {
		bal, err := b.Get(ctx, id)
		if err != nil {
			// Callers have already established the account exists, so
			// this is the authority failing, never a missing account.
			return 0, fmt.Errorf("%w: %w", account.ErrUnavailable, err)
		}
		return bal, nil
	}
	return account.Balance(t.d.Store, id)
}

// TransferDown is the ONE primitive that moves credit inside a tenant's
// subtree (provisioning with initial_credit, top-up). The system that
// answers call admission decides, and decides BOTH sides in the same
// atomic step — a tenant reallocates credit, it never conjures it:
//
//	Redis attached → bal.Transfer, a single Lua tick.
//	no Redis       → store.TransferCredit, under the store lock.
//
// PostgreSQL only records what the authority committed (RecordTransfer).
// It used to be the other way round — PG "decided" first and Redis was
// "mirrored" in two separate steps — so in PG mode every transfer failed
// (a boolean bound where the balance belongs), and without PG a failed
// second step left the tenant debited and the child not credited.
//
// Errors: account.ErrInsufficientBalance is the tenant's doing (403);
// account.ErrNotSeeded / account.ErrUnavailable are platform faults
// and must never be reported as "insufficient credit" (503).
func (t *TransferService) TransferDown(ctx context.Context, fromID, toID string, amt money.Amount, operator string) (money.Amount, money.Amount, error) {
	if b := t.d.Bal(); b != nil {
		fromBal, toBal, err := b.Transfer(ctx, fromID, toID, amt)
		if err != nil {
			return 0, 0, err
		}
		if t.d.PG != nil {
			if rerr := t.d.PG.RecordTransfer(ctx, fromID, toID, amt, fromBal, toBal, operator); rerr != nil {
				// The authority has committed. Same discipline as the
				// admin top-up write-back: loud, never a refusal — the
				// hourly snapshot re-syncs the balances.
				log.Printf("TRANSFER %s -> %s of %s NOT JOURNALED: %v", fromID, toID, amt, rerr)
			}
		}
		// The mirror follows the authority's own post-movement numbers.
		_ = t.d.Store.SetCredit(fromID, fromBal)
		_ = t.d.Store.SetCredit(toID, toBal)
		return fromBal, toBal, nil
	}
	fromBal, toBal, err := t.d.Store.TransferCredit(fromID, toID, amt)
	if err != nil {
		return 0, 0, err
	}
	if t.d.PG != nil {
		if rerr := t.d.PG.RecordTransfer(ctx, fromID, toID, amt, fromBal, toBal, operator); rerr != nil {
			log.Printf("TRANSFER %s -> %s of %s NOT JOURNALED: %v", fromID, toID, amt, rerr)
		}
	}
	return fromBal, toBal, nil
}
