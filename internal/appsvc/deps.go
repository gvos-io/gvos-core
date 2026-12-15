// Package appsvc is the application service layer (ADR-0007): the
// cross-domain orchestrations that used to live inside the interface
// layer (internal/api). It coordinates the domain packages (billing,
// customer, callcore, media) into the two operations both transports
// need — the call lifecycle (start/answer/end settlement) and the
// tenant credit transfer — without knowing HTTP or NATS: results are
// (code, payload) tuples each face projects onto its own envelope.
//
// Boundary rules (enforced by internal/deprules):
//
//	api    → appsvc            ✅ (the interface layer assembles and calls it)
//	appsvc → domain / shared   ✅
//	appsvc → api               ❌ (never reaches back into the interface layer)
//
// Interface-layer state that the orchestration still needs (the
// cfgMu-guarded rate tables and user index, the in-memory CDR ring,
// webhook fan-out, the bus publisher, runtime toggles) is NOT copied
// here: it arrives as injected functions (CallHooks) whose closures
// run the exact critical sections, against the same Server fields and
// the same locks, as the pre-split code.
package appsvc

import (
	"context"

	"github.com/gvos-io/gvos-core/internal/billingdomain/account"
	"github.com/gvos-io/gvos-core/internal/billingdomain/pkgplan"
	"github.com/gvos-io/gvos-core/internal/billingdomain/rate"
	"github.com/gvos-io/gvos-core/internal/callcore"
	"github.com/gvos-io/gvos-core/internal/customerdomain/axb"
	"github.com/gvos-io/gvos-core/internal/customerdomain/blocklist"
	"github.com/gvos-io/gvos-core/internal/customerdomain/did"
	"github.com/gvos-io/gvos-core/internal/customerdomain/gateway"
	"github.com/gvos-io/gvos-core/internal/customerdomain/riskctrl"
	"github.com/gvos-io/gvos-core/internal/mediamain/mediastream"
	"github.com/gvos-io/gvos-core/internal/shared/store"
)

// CallDeps carries what the call-lifecycle orchestration needs. The
// domain handles are held directly: they are constructed once at
// Server assembly, never reassigned, and internally synchronized. PG
// is nil in memory mode (fixed at construction, like the pre-split
// s.pg field read).
type CallDeps struct {
	Calls     *callcore.Manager
	Store     *account.Store
	PG        *store.PG
	DIDs      *did.Store
	AXB       *axb.Store
	Blocklist *blocklist.List
	Risk      *riskctrl.Engine
	Gateways  *gateway.List
	Breaker   *gateway.Breaker
	Media     *mediastream.Manager
	Packages  *pkgplan.Engine
	Hooks     CallHooks
}

// CallHooks are the interface-layer seams: callbacks injected by
// api.Server at assembly. Each closure executes the same read/write
// against the same Server-owned state (and the same lock, in the same
// order, over the same critical section) as the code did before the
// split — appsvc calls them at exactly the points where the Server
// methods used to be called.
type CallHooks struct {
	// Emit publishes one event-bus payload (Server.emit: webhook
	// fan-out + bus publish + edge alias dual-publish).
	Emit func(subject string, payload any)
	// RateTableFor resolves the rate table for an account: the
	// cfgMu-RLock'd read of s.rates with the per-group override
	// (including the store.Get inside the critical section — the
	// cfgMu→store lock order is preserved verbatim).
	RateTableFor func(accID string) *rate.Table
	// UserIndexLookup reads the SIP-username index under cfgMu.RLock.
	UserIndexLookup func(username string) (string, bool)
	// RecordEnabled reads the global recording toggle at call time
	// (admin face and bus apply mutate it after assembly).
	RecordEnabled func() bool
	// AsyncCDR reports whether the CDRW worker owns CDR persistence
	// (flipped when the durable consumer starts, after assembly).
	AsyncCDR func() bool
	// NotifyDialed/NotifyAnswered/NotifyEnded drive the origination
	// lifecycle (Server.advanceOrigination with the api-owned state
	// constants; only originated calls are affected).
	NotifyDialed   func(callID string)
	NotifyAnswered func(callID string)
	NotifyEnded    func(callID, release string)
	// PublishRiskBlocked/PublishPackageExhausted/PublishLowBalance
	// fan the webhook contract events (interface-layer dispatchers).
	PublishRiskBlocked      func(accID, username, dest, ruleID, reason string)
	PublishPackageExhausted func(accID, pkgID string, freeMinutes int)
	PublishLowBalance       func(accID string)
	// StoreCDR appends into the Server's bounded, cdrsMu-guarded
	// in-memory ring and taps the tenant streams / webhook envelope.
	// The ring stays in the interface layer: its readers (CDR list,
	// stats, tenant scan) live there under the same mutex.
	StoreCDR func(cdr *callcore.CDR)
	// EnqueueCDR offers the CDR to the bus publisher (false when the
	// bus is off or the pump is full — the caller then falls back to
	// direct persistence, exactly as before).
	EnqueueCDR func(cdr *callcore.CDR) bool
	// PersistSettlement writes the CDR + settlement ledger row
	// (Server-side: it reads the live balance authority).
	PersistSettlement func(ctx context.Context, cdr *callcore.CDR) error
}

// TransferDeps carries what the credit-transfer primitive needs. Bal
// is an accessor, not a handle: the Redis balance face is attached
// after Server construction (AttachRedis), so the nil-check must read
// the live field every time, exactly as `s.bal != nil` did.
type TransferDeps struct {
	Store *account.Store
	PG    *store.PG
	Bal   func() *account.BalanceR
}
