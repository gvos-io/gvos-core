// The gvos.cfg.reload broadcast apply path: the subscriber assembly,
// the entity dispatcher (applyCfgReload) with one small applyCfg*
// function per entity branch, and the gateway-set apply shared by the
// bus subscriber and tests. Every apply runs on every replica, the
// publisher included; snapshot payloads are full-array and idempotent,
// operation payloads (blocklist/account/credit/package) are applied
// exactly as the admin API would.
package api

import (
	"context"
	"encoding/json"
	"log"

	"github.com/gvos-io/gvos-core/internal/billingdomain/account"
	"github.com/gvos-io/gvos-core/internal/billingdomain/money"
	"github.com/gvos-io/gvos-core/internal/billingdomain/pkgplan"
	"github.com/gvos-io/gvos-core/internal/customerdomain/axb"
	"github.com/gvos-io/gvos-core/internal/customerdomain/blocklist"
	"github.com/gvos-io/gvos-core/internal/customerdomain/did"
	"github.com/gvos-io/gvos-core/internal/customerdomain/gateway"
	"github.com/gvos-io/gvos-core/internal/customerdomain/ipallow"
	"github.com/gvos-io/gvos-core/internal/customerdomain/riskctrl"
	"github.com/gvos-io/gvos-core/internal/shared/events"
)

// gatewayApply applies one decoded cfg.reload gateway payload (the
// full-array set; idempotent). Shared by the bus subscriber and tests.
func (s *Server) gatewayApply(m map[string]any) error {
	// Core replicas own the gateway CONFIGURATION, not the route set:
	// apply "directory" (the full admin set, configured priorities) when
	// the publisher sent it, and fall back to "gateways" only for
	// payloads from an older core. Applying the LCR route set as the
	// directory dropped tripped gateways from the config for good and
	// overwrote admin priorities with the transient cost rank.
	src := m["directory"]
	if src == nil {
		src = m["gateways"]
	}
	raw, err := json.Marshal(src)
	if err != nil {
		return err
	}
	var gws []gateway.Gateway
	if err := json.Unmarshal(raw, &gws); err != nil {
		return err
	}
	n, err := s.gws.Reload(gws)
	if err == nil {
		log.Printf("CFG-RELOAD gateway set applied via bus (%d entries)", n)
	}
	return err
}

// payloadOf decodes a broadcast body to a generic map (subscriber
// entity dispatch).
func payloadOf(data []byte) map[string]any {
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		return map[string]any{}
	}
	return m
}

// startCfgReloadSubscriber turns the broadcast channel into snapshot
// rebuilds: on gvos.cfg.reload every replica (including the sender —
// rebuilds are idempotent and cheap) reloads from PostgreSQL, which is
// the authoritative source. Memory-mode peers can only honor rate
// rebuilds from their own list; blocklist reloads require PG.
func StartCfgReloadSubscriber(s *Server) {
	if err := s.evgw.events.Subscribe(events.SubjectCfgReload, func(data []byte) {
		s.applyCfgReload(data)
	}); err != nil {
		log.Printf("cfg-reload subscriber disabled: %v", err)
	}
}

// applyCfgReload is the body of the gvos.cfg.reload subscriber, on its
// own so every apply path can be driven directly in tests — each one
// runs on every replica, the publisher included. Round-6 split: this
// is a thin dispatcher; each entity branch moved verbatim (critical
// sections, lock order, logs and incident notes untouched) into its
// own applyCfg* function below.
func (s *Server) applyCfgReload(data []byte) {
	var r struct {
		Entity string `json:"entity"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		log.Printf("CFG-RELOAD bad payload: %v", err)
		return
	}
	switch r.Entity {
	case "rate":
		s.applyCfgRate()
	case "did":
		s.applyCfgDID(data)
	case "axb":
		s.applyCfgAXB(data)
	case "keys":
		s.applyCfgKeys(data)
	case "gateway":
		s.applyCfgGateway(data)
	case "blocklist":
		s.applyCfgBlocklist(data)
	case "account":
		s.applyCfgAccount(data)
	case "credit":
		s.applyCfgCredit(data)
	case "recording":
		s.applyCfgRecording(data)
	case "risk":
		s.applyCfgRisk(data)
	case "ip_allowlist":
		s.applyCfgIPAllow(data)
	case "package":
		s.applyCfgPackage(data)
	default:
		log.Printf("CFG-RELOAD unknown entity %q ignored", r.Entity)
	}
}

// applyCfgRate is the "rate" branch of applyCfgReload (moved verbatim,
// round-6 split).
func (s *Server) applyCfgRate() {
	s.rebuildRates()
	log.Printf("CFG-RELOAD rate snapshot rebuilt via bus")
}

// applyCfgDID is the "did" branch of applyCfgReload (moved verbatim,
// round-6 split).
func (s *Server) applyCfgDID(data []byte) {
	// Full-array snapshot: peers and the edge share the same
	// idempotent apply (reload is a replace, not a merge).
	var snap struct {
		Dids []did.DID `json:"dids"`
	}
	if err := json.Unmarshal(data, &snap); err != nil {
		log.Printf("CFG-RELOAD did bad payload: %v", err)
		return
	}
	s.dids.Reload(snap.Dids)
	log.Printf("CFG-RELOAD did registry reloaded via bus (%d)", len(snap.Dids))
}

// applyCfgAXB is the "axb" branch of applyCfgReload (moved verbatim,
// round-6 split).
func (s *Server) applyCfgAXB(data []byte) {
	// Full-snapshot apply: bindings resolve in core (call start),
	// not at the edge, so peers converge on the live set (replace,
	// not merge — mirrors "did").
	var snap struct {
		Bindings []axb.Binding `json:"bindings"`
	}
	if err := json.Unmarshal(data, &snap); err != nil {
		log.Printf("CFG-RELOAD axb bad payload: %v", err)
		return
	}
	s.axb.Restore(snap.Bindings)
	log.Printf("CFG-RELOAD axb bindings applied via bus (%d)", len(snap.Bindings))
}

// applyCfgKeys is the "keys" branch of applyCfgReload (moved verbatim,
// round-6 split).
func (s *Server) applyCfgKeys(data []byte) {
	// API-key set changed on a peer: re-pull the durable source
	// (the bus never carries hashes — the table is the truth).
	// A replica that misses this keeps serving stale auth until
	// its next boot: acceptable for key churn, fatal for none.
	if s.pg != nil {
		keys, err := s.pg.LoadAPIKeys(context.Background())
		if err != nil {
			log.Printf("CFG-RELOAD keys reload failed: %v", err)
			return
		}
		s.acl.Reset(keys)
		if len(keys) > 0 {
			// P0-1, sticky: a replica that has seen real keys
			// must never fall back to the legacy constant
			// token — including after a later revoke-all reset
			// (the flag previously armed only at boot/mint, so
			// a bus-fed replica revived the legacy token once
			// the table emptied).
			s.keysEverLoaded = true
		}
		log.Printf("CFG-RELOAD api keys reloaded via bus (%d)", len(keys))
	}
}

// applyCfgGateway is the "gateway" branch of applyCfgReload (moved verbatim,
// round-6 split).
func (s *Server) applyCfgGateway(data []byte) {
	if err := s.gatewayApply(payloadOf(data)); err != nil {
		log.Printf("CFG-RELOAD gateway apply failed: %v", err)
	}
}

// applyCfgBlocklist is the "blocklist" branch of applyCfgReload (moved verbatim,
// round-6 split).
func (s *Server) applyCfgBlocklist(data []byte) {
	// Operation payload: peers apply the rule change directly
	// (reloading from PG here would revert memory-only state).
	var op struct {
		Op    string `json:"op"`
		Entry struct {
			TenantID string `json:"tenant_id"`
			Kind     string `json:"kind"`
			Scope    string `json:"scope"`
			Pattern  string `json:"pattern"`
			IsRegex  bool   `json:"is_regex"`
		} `json:"entry"`
	}
	if err := json.Unmarshal(data, &op); err != nil || op.Entry.Pattern == "" {
		log.Printf("CFG-RELOAD blocklist bad payload: %v", err)
		return
	}
	entry := blocklist.Entry{
		TenantID: op.Entry.TenantID, Kind: op.Entry.Kind, Scope: op.Entry.Scope,
		Pattern: op.Entry.Pattern, IsRegex: op.Entry.IsRegex,
	}
	if op.Op == "remove" {
		n := s.blocklist.Remove(op.Entry.TenantID, op.Entry.Kind, op.Entry.Scope, op.Entry.Pattern)
		log.Printf("CFG-RELOAD blocklist rule removed via bus (%d)", n)
	} else {
		s.blocklist.Add(entry)
		log.Printf("CFG-RELOAD blocklist rule added via bus (%s %s %s)", op.Entry.Kind, op.Entry.Scope, op.Entry.Pattern)
	}
}

// applyCfgAccount is the "account" branch of applyCfgReload (moved verbatim,
// round-6 split).
func (s *Server) applyCfgAccount(data []byte) {
	// Peer replicas learn the new account immediately (HA1 stays
	// in PG: the payload carries billing fields only) so caller
	// resolution does not fall back to the demo account. Every
	// billing-relevant field rides along — replicas missing
	// concurrent/CPS/max_debt used to admit against defaults
	// until the next full reload.
	var op struct {
		Op      string `json:"op"`
		Account struct {
			ID            string       `json:"id"`
			Username      string       `json:"username"`
			Name          string       `json:"name"`
			ParentID      string       `json:"parent_id"`
			RateGroup     string       `json:"rate_group"`
			Postpaid      bool         `json:"postpaid"`
			Credit        money.Amount `json:"credit"`
			MaxDebt       money.Amount `json:"max_debt"`
			MaxConcurrent int          `json:"max_concurrent"`
			MaxCPS        int          `json:"max_cps"`
			LowBalance    money.Amount `json:"low_balance"`
			Enabled       bool         `json:"enabled"`
		} `json:"account"`
	}
	if err := json.Unmarshal(data, &op); err != nil || op.Account.ID == "" {
		log.Printf("CFG-RELOAD account bad payload: %v", err)
		return
	}
	if op.Op == "delete" {
		s.store.Delete(op.Account.ID)
		s.cfg.dropUserIndexFor(op.Account.ID)
		log.Printf("CFG-RELOAD account deleted via bus (%s)", op.Account.ID)
		return
	}
	// Every replica runs this, the publisher included. On a
	// replica that already holds the account only the management
	// fields move: Credit is never part of an update (PATCH
	// cannot move money), and a whole-record Put stamped the
	// publisher's balance over a settle or top-up that landed
	// after it built the payload — in memory mode that is real
	// money. First sight of the account takes the full record.
	if a, err := s.store.Update(op.Account.ID, func(a *account.Account) {
		a.Username, a.Name, a.ParentID = op.Account.Username, op.Account.Name, op.Account.ParentID
		a.RateGroup, a.Postpaid = op.Account.RateGroup, op.Account.Postpaid
		a.MaxDebt, a.Concurrent, a.CPS = op.Account.MaxDebt, op.Account.MaxConcurrent, op.Account.MaxCPS
		a.LowBalance, a.Enabled = op.Account.LowBalance, op.Account.Enabled
	}); err == nil {
		s.dropAccountIndex()
		s.cfg.putUserIndex(a.Username, a.ID)
		log.Printf("CFG-RELOAD account fields applied via bus (%s %s)", a.ID, a.Username)
		return
	}
	a := &account.Account{
		ID: op.Account.ID, Username: op.Account.Username, Name: op.Account.Name,
		ParentID: op.Account.ParentID, RateGroup: op.Account.RateGroup,
		Postpaid: op.Account.Postpaid, Credit: op.Account.Credit,
		MaxDebt: op.Account.MaxDebt, Concurrent: op.Account.MaxConcurrent, CPS: op.Account.MaxCPS,
		LowBalance: op.Account.LowBalance, Enabled: op.Account.Enabled,
	}
	if err := s.store.Put(a); err != nil {
		log.Printf("CFG-RELOAD account apply failed (%s): %v", op.Account.ID, err)
		return
	}
	s.dropAccountIndex()
	s.cfg.putUserIndex(op.Account.Username, op.Account.ID)
	log.Printf("CFG-RELOAD account applied via bus (%s %s)", op.Account.ID, op.Account.Username)
}

// applyCfgCredit is the "credit" branch of applyCfgReload (moved verbatim,
// round-6 split).
func (s *Server) applyCfgCredit(data []byte) {
	// Absolute balance (idempotent on replay), not the delta.
	var op struct {
		AccountID string       `json:"account_id"`
		Credit    money.Amount `json:"credit"`
	}
	if err := json.Unmarshal(data, &op); err != nil || op.AccountID == "" {
		log.Printf("CFG-RELOAD credit bad payload: %v", err)
		return
	}
	// Balance only: a Get → Put of the whole record here wrote
	// a stale copy of every management field back.
	if err := s.store.SetCredit(op.AccountID, op.Credit); err != nil {
		log.Printf("CFG-RELOAD credit skipped (%s unknown on this replica): %v", op.AccountID, err)
	} else {
		s.dropAccountIndex()
		log.Printf("CFG-RELOAD credit applied via bus (%s -> %s)", op.AccountID, op.Credit)
	}
}

// applyCfgRecording is the "recording" branch of applyCfgReload (moved verbatim,
// round-6 split).
func (s *Server) applyCfgRecording(data []byte) {
	var op struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.Unmarshal(data, &op); err != nil {
		log.Printf("CFG-RELOAD recording bad payload: %v", err)
		return
	}
	s.cfg.recordEnabled = op.Enabled
	log.Printf("CFG-RELOAD recording toggle applied via bus (enabled=%v)", op.Enabled)
}

// applyCfgRisk is the "risk" branch of applyCfgReload (moved verbatim,
// round-6 split).
func (s *Server) applyCfgRisk(data []byte) {
	// Full-rule-set replace, same semantics as the admin API.
	var op struct {
		Rules []riskctrl.Rule `json:"rules"`
	}
	if err := json.Unmarshal(data, &op); err != nil {
		log.Printf("CFG-RELOAD risk bad payload: %v", err)
		return
	}
	s.risk.SetRules(op.Rules)
	log.Printf("CFG-RELOAD risk rules applied via bus (%d rules)", len(op.Rules))
}

// applyCfgIPAllow is the "ip_allowlist" branch of applyCfgReload (moved verbatim,
// round-6 split).
func (s *Server) applyCfgIPAllow(data []byte) {
	// Full-set replace, same semantics as the admin API. The
	// Kamailio edge picks the change up via the snapshot
	// endpoint's version bump on its next poll.
	var op struct {
		Rules []ipallow.Rule `json:"rules"`
	}
	if err := json.Unmarshal(data, &op); err != nil {
		log.Printf("CFG-RELOAD ip_allowlist bad payload: %v", err)
		return
	}
	s.ipallow.Reload(op.Rules)
	log.Printf("CFG-RELOAD IP allowlist applied via bus (%d rules)", len(op.Rules))
}

// applyCfgPackage is the "package" branch of applyCfgReload (moved verbatim,
// round-6 split).
func (s *Server) applyCfgPackage(data []byte) {
	var op struct {
		Op        string          `json:"op"`
		Package   pkgplan.Package `json:"package"`
		Account   string          `json:"account"`
		PackageID string          `json:"package_id"`
	}
	if err := json.Unmarshal(data, &op); err != nil {
		log.Printf("CFG-RELOAD package bad payload: %v", err)
		return
	}
	switch op.Op {
	case "define":
		s.pkg.Define(op.Package)
		log.Printf("CFG-RELOAD package defined via bus (%s)", op.Package.ID)
	case "assign":
		if err := s.pkg.Assign(op.Account, op.PackageID); err != nil {
			// Define-then-assign ordering is preserved by the
			// publisher's queue; a missing definition means a
			// genuinely broken upstream sequence.
			log.Printf("CFG-RELOAD package assign failed (%s -> %s): %v", op.Account, op.PackageID, err)
			return
		}
		log.Printf("CFG-RELOAD package assigned via bus (%s -> %s)", op.Account, op.PackageID)
	default:
		log.Printf("CFG-RELOAD package unknown op %q", op.Op)
	}
}
