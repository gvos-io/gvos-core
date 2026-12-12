// Tenant-plane write operations (P1 M10, authorization ruling:
// role=tenant funds and provisions its own subtree; role=agent stays
// read-only). The money semantics are TRANSFER, not injection: a
// tenant reallocates its own credit downward, both sides are
// journaled (transfer-out / transfer-in) — a reseller cannot conjure
// credit, and the ledger keeps the conservation invariant auditable.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gvos-io/gvos-core/internal/billingdomain/account"
	"github.com/gvos-io/gvos-core/internal/billingdomain/money"
	"github.com/gvos-io/gvos-core/internal/shared/events"
)

// tenantScopedAccount resolves {id} to an account inside the caller's
// subtree, excluding the tenant root itself (a tenant's own balance is
// funded from above; it reallocates downward only).
func (s *Server) tenantScopedAccount(w http.ResponseWriter, tenantID, id string) (*account.Account, bool) {
	s.cfgMu.RLock()
	mapped, ok := s.userIndex[id]
	s.cfgMu.RUnlock()
	if ok {
		id = mapped
	}
	acc, err := s.store.Get(id)
	if err != nil || id == tenantID {
		httpErrorC(w, 404, "NOT_FOUND", "no such account in your scope")
		return nil, false
	}
	if !s.tenantAccountsCached(tenantID)[id] {
		// Escape attempt: do not reveal whether the account exists.
		httpErrorC(w, 404, "NOT_FOUND", "no such account in your scope")
		return nil, false
	}
	return acc, true
}

// liveBalance reads the balance call admission reserves against: the
// Redis authority when attached, else the in-memory mirror. Never
// accounts.credit — that column is a periodic snapshot.
func (s *Server) liveBalance(ctx context.Context, id string) (money.Amount, error) {
	if s.bal != nil {
		bal, err := s.bal.Get(ctx, id)
		if err != nil {
			// Callers have already established the account exists, so
			// this is the authority failing, never a missing account.
			return 0, fmt.Errorf("%w: %w", account.ErrUnavailable, err)
		}
		return bal, nil
	}
	return account.Balance(s.store, id)
}

// transferDown is the ONE primitive that moves credit inside a tenant's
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
func (s *Server) transferDown(ctx context.Context, fromID, toID string, amt money.Amount, operator string) (money.Amount, money.Amount, error) {
	if s.bal != nil {
		fromBal, toBal, err := s.bal.Transfer(ctx, fromID, toID, amt)
		if err != nil {
			return 0, 0, err
		}
		if s.pg != nil {
			if rerr := s.pg.RecordTransfer(ctx, fromID, toID, amt, fromBal, toBal, operator); rerr != nil {
				// The authority has committed. Same discipline as the
				// admin top-up write-back: loud, never a refusal — the
				// hourly snapshot re-syncs the balances.
				log.Printf("TRANSFER %s -> %s of %s NOT JOURNALED: %v", fromID, toID, amt, rerr)
			}
		}
		// The mirror follows the authority's own post-movement numbers.
		_ = s.store.SetCredit(fromID, fromBal)
		_ = s.store.SetCredit(toID, toBal)
		return fromBal, toBal, nil
	}
	fromBal, toBal, err := s.store.TransferCredit(fromID, toID, amt)
	if err != nil {
		return 0, 0, err
	}
	if s.pg != nil {
		if rerr := s.pg.RecordTransfer(ctx, fromID, toID, amt, fromBal, toBal, operator); rerr != nil {
			log.Printf("TRANSFER %s -> %s of %s NOT JOURNALED: %v", fromID, toID, amt, rerr)
		}
	}
	return fromBal, toBal, nil
}

// writeTransferError answers a refused or failed transfer. Only a
// genuine shortfall is the tenant's doing.
func writeTransferError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, account.ErrInsufficientBalance):
		httpErrorC(w, 403, "INSUFFICIENT_CREDIT", "tenant balance is below the requested amount")
	case errors.Is(err, account.ErrNotSeeded), errors.Is(err, account.ErrUnavailable):
		log.Printf("tenant transfer: balance authority: %v", err)
		httpErrorC(w, 503, "AUTHORITY_UNAVAILABLE", "billing authority unavailable, retry shortly")
	default:
		log.Printf("tenant transfer failed: %v", err)
		httpError(w, 500, err.Error())
	}
}

// handleTenantTopUp serves POST /v1/tenant/accounts/{id}/topup
// {"delta","reason"}: move delta from the tenant root's balance down
// to a child. Positive delta only — clawback is an admin action.
func (s *Server) handleTenantTopUp(w http.ResponseWriter, r *http.Request) {
	id, ok := s.requireTenant(w, r)
	if !ok {
		return
	}
	if id.Role != "tenant" {
		httpErrorC(w, 403, "FORBIDDEN", "role agent is read-only on the tenant plane")
		return
	}
	child, ok := s.tenantScopedAccount(w, id.TenantID, r.PathValue("id"))
	if !ok {
		return
	}
	var req struct {
		Delta  float64 `json:"delta"`
		Reason string  `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Delta <= 0 {
		httpErrorC(w, 400, "BAD_REQUEST", "delta must be > 0 (allocation downward)")
		return
	}
	deltaAmt, err := money.FromYuan(req.Delta)
	if err != nil {
		httpErrorC(w, 400, "BAD_AMOUNT", err.Error())
		return
	}

	// Fail fast on the visible balance, with the numbers in the message.
	// This is advisory: transferDown is what decides, atomically, against
	// the authority at the moment of the move.
	tenantBal, berr := s.liveBalance(r.Context(), id.TenantID)
	if berr != nil {
		writeTransferError(w, berr)
		return
	}
	if tenantBal < deltaAmt {
		httpErrorC(w, 403, "INSUFFICIENT_CREDIT", "tenant balance "+tenantBal.String()+" below delta "+deltaAmt.String())
		return
	}

	fromBal, toBal, err := s.transferDown(r.Context(), id.TenantID, child.ID, deltaAmt, id.Prefix)
	if err != nil {
		writeTransferError(w, err)
		return
	}
	reason := req.Reason
	if reason == "" {
		reason = "allocation"
	}
	s.audit(r, "transfer", "account", child.ID,
		map[string]any{"from_balance": tenantBal.String()}, map[string]any{"delta": deltaAmt.String(), "to_balance": toBal.String(), "reason": reason})
	s.emit(events.SubjectCfgReload, map[string]any{
		"entity": "credit", "op": "topup", "account_id": id.TenantID, "credit": fromBal,
	})
	s.emit(events.SubjectCfgReload, map[string]any{
		"entity": "credit", "op": "topup", "account_id": child.ID, "credit": toBal,
	})
	rearmLowBalance(child.ID)
	s.dropAccountIndex() // the list cache carries the mirror balance
	writeJSON(w, 200, map[string]any{
		"from_account_id": id.TenantID, "to_account_id": child.ID,
		"delta": deltaAmt.String(), "from_balance": fromBal, "to_balance": toBal,
	})
}

// usernameTaken reports whether some account already answers to
// username. PG backs this with UNIQUE (tenant_id, username); memory
// mode has no constraint behind it, so the index and the records are
// read directly — a tenant re-using another account's SIP identity
// would redirect that user's calls to the new child. The identity is
// the username, or the id where memory mode uses it as one ("1000" is
// both the demo user's SIP username and its id).
func (s *Server) usernameTaken(username string) bool {
	s.cfgMu.RLock()
	_, taken := s.userIndex[username]
	s.cfgMu.RUnlock()
	if taken {
		return true
	}
	if _, err := s.store.Get(username); err == nil {
		return true
	}
	return s.store.HasUsername(username)
}

// claimUsername reserves username for id under the index lock. False
// when a concurrent create claimed it first (memory mode has no unique
// constraint to arbitrate).
func (s *Server) claimUsername(username, id string) bool {
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	if s.userIndex != nil {
		if _, taken := s.userIndex[username]; taken {
			return false
		}
		s.userIndex[username] = id
	}
	return true
}

// tenantMayUseRateGroup reports whether a tenant may put a child on the
// named book. Rate groups are admin-defined and owned by a tenant: a
// tenant prices its subtree off its own books only. Memory mode knows
// nothing of ownership and checks the loaded tables — an unknown name
// must be refused HERE, because at call time it is silently priced off
// the default book. Fails closed: an unchecked name is never stored.
func (s *Server) tenantMayUseRateGroup(ctx context.Context, name, tenantRootID string) bool {
	if s.pg != nil {
		ok, err := s.pg.RateGroupAvailableTo(ctx, name, tenantRootID)
		if err != nil {
			log.Printf("rate group %q lookup failed: %v", name, err)
			return false
		}
		return ok
	}
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	if tbl, ok := s.rateTables[name]; ok && tbl != nil {
		return true
	}
	return name == "demo" && s.rates != nil
}

// undoProvision removes a child whose provisioning did not complete
// (the authority refused or was unreachable after the row existed).
// Without it a refused request leaves the username taken, and the
// tenant's retry with a smaller amount answers 409.
func (s *Server) undoProvision(childID, username, parentID string) {
	s.store.Delete(childID)
	s.cfgMu.Lock()
	if s.userIndex != nil && s.userIndex[username] == childID {
		delete(s.userIndex, username)
	}
	s.cfgMu.Unlock()
	s.dropAccountIndex()
	s.dropTenantSet()
	// Never funded (or already unwound): the authority key is empty and
	// the PG row carries no credit and no ledger history.
	if s.bal != nil {
		if err := s.bal.Discard(context.Background(), childID); err != nil {
			log.Printf("provision undo %s: authority key not discarded: %v", childID, err)
		}
	}
	if s.pg != nil {
		if n, err := s.pg.RemoveUnfundedChild(context.Background(), childID, parentID); err != nil || n != 1 {
			log.Printf("provision undo %s: rows removed=%d err=%v (an unfunded child row may remain)", childID, n, err)
		}
	}
}

// handleTenantAccountCreate serves POST /v1/tenant/accounts
// {"username","name","rate_group"?,"initial_credit"?}: the tenant
// provisions a child under itself. initial_credit (optional) is
// allocated from the tenant's own balance via the transfer primitive —
// not created from nothing, and an unaffordable amount creates nothing
// at all. rate_group defaults to the tenant's own.
func (s *Server) handleTenantAccountCreate(w http.ResponseWriter, r *http.Request) {
	id, ok := s.requireTenant(w, r)
	if !ok {
		return
	}
	if id.Role != "tenant" {
		httpErrorC(w, 403, "FORBIDDEN", "role agent is read-only on the tenant plane")
		return
	}
	tenantAcc, terr := s.store.Get(id.TenantID)
	if terr != nil {
		httpError(w, 500, "tenant root account missing: "+terr.Error())
		return
	}
	var req struct {
		Username      string  `json:"username"`
		Name          string  `json:"name"`
		RateGroup     string  `json:"rate_group"`
		InitialCredit float64 `json:"initial_credit"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Username == "" {
		httpErrorC(w, 400, "BAD_REQUEST", "username required")
		return
	}
	if s.usernameTaken(req.Username) {
		httpErrorC(w, 409, "DUPLICATE", "username already exists")
		return
	}
	rateGroup := req.RateGroup
	if rateGroup == "" {
		rateGroup = tenantAcc.RateGroup // inherit the reseller's own book
	} else if !s.tenantMayUseRateGroup(r.Context(), rateGroup, id.TenantID) {
		httpErrorC(w, 400, "BAD_REQUEST", "unknown rate group "+rateGroup)
		return
	}
	creditAmt, err := money.FromYuan(req.InitialCredit)
	if err != nil {
		httpErrorC(w, 400, "BAD_AMOUNT", err.Error())
		return
	}
	if creditAmt < 0 {
		httpErrorC(w, 400, "BAD_REQUEST", "initial_credit must be >= 0")
		return
	}
	// Refuse an unaffordable allocation before anything is created.
	// Advisory like the top-up check: transferDown decides atomically.
	if creditAmt > 0 {
		bal, berr := s.liveBalance(r.Context(), id.TenantID)
		if berr != nil {
			writeTransferError(w, berr)
			return
		}
		if bal < creditAmt {
			httpErrorC(w, 403, "INSUFFICIENT_CREDIT", "tenant balance "+bal.String()+" below initial_credit "+creditAmt.String())
			return
		}
	}

	sipPass := genSIPPassword(12)
	ha1 := computeHA1(req.Username, "gvos.local", sipPass)
	var childID string
	if s.pg != nil {
		// The row is created unfunded; the allocation below is a
		// transfer like any other and lands on an existing balance.
		childID, err = s.pg.CreateAccountWithHA1(r.Context(), demoTenant, id.TenantID,
			req.Name, req.Username, ha1, rateGroup, false, 0)
		if err != nil {
			if strings.Contains(err.Error(), "duplicate key") {
				httpErrorC(w, 409, "DUPLICATE", "username already exists")
				return
			}
			log.Printf("tenant account create failed: %v", err)
			httpError(w, 500, err.Error())
			return
		}
	} else {
		// UnixNano, as the admin path does: the HHMMSS form gave two
		// same-second creates of one username the same id.
		childID = "acc-" + req.Username + "-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	}
	if !s.claimUsername(req.Username, childID) {
		s.undoProvision(childID, req.Username, id.TenantID)
		httpErrorC(w, 409, "DUPLICATE", "username already exists")
		return
	}
	child := &account.Account{
		ID: childID, ParentID: id.TenantID, Name: req.Name, Username: req.Username,
		RateGroup: rateGroup, Credit: 0, Enabled: true,
	}
	if err := s.store.Put(child); err != nil {
		httpError(w, 500, err.Error())
		return
	}
	s.dropAccountIndex()
	s.dropTenantSet() // subtree membership changed

	// The authority must hold a key for the child before it can hold
	// money — or refuse a call with a clean 403 instead of a platform
	// 503. A child that was never seeded answered AUTHORITY_UNAVAILABLE
	// while the tenant had paid for its allocation.
	if s.bal != nil {
		if serr := s.bal.SeedOne(r.Context(), childID, 0); serr != nil {
			log.Printf("tenant provision %s: authority seed: %v", childID, serr)
			s.undoProvision(childID, req.Username, id.TenantID)
			httpErrorC(w, 503, "AUTHORITY_UNAVAILABLE", "billing authority unavailable, retry shortly")
			return
		}
	}
	var fromBal, toBal money.Amount
	if creditAmt > 0 {
		fromBal, toBal, err = s.transferDown(r.Context(), id.TenantID, childID, creditAmt, id.Prefix)
		if err != nil {
			s.undoProvision(childID, req.Username, id.TenantID)
			writeTransferError(w, err)
			return
		}
	}
	s.audit(r, "create", "account", childID, nil,
		map[string]any{"username": req.Username, "parent": id.TenantID, "initial_credit": creditAmt.String(),
			"from_balance": fromBal.String(), "to_balance": toBal.String()})
	s.emit(events.SubjectCfgReload, map[string]any{
		"entity": "account", "op": "create",
		"account": map[string]any{
			"id": childID, "username": req.Username, "name": req.Name,
			"parent_id": id.TenantID, "rate_group": rateGroup,
			"postpaid": false, "credit": creditAmt.String(),
			"enabled": true, // bench bug #5: must ride the bus (self-apply overwrites without it)
		},
	})
	writeJSON(w, 201, map[string]any{
		"id": childID, "username": req.Username, "credit": creditAmt.String(),
		"from_balance": fromBal, "to_balance": toBal,
		"sip_password": sipPass, "sip_realm": "gvos.local",
		"note": "sip password is shown once; store it now",
	})
}
