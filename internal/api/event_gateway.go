// EventGateway: the outbound event plane in one type (Server god-object
// split, round 5). It owns the NATS bus handle, the webhook fan-out
// entry and the edge alias table; Server keeps a thin s.emit delegate
// so every call site is unchanged. The handles are attached after
// construction (AttachBus / StartWebhookFanout) exactly as before —
// the gateway is their new home, not a new lifecycle.
package api

import (
	"github.com/gvos-io/gvos-core/internal/shared/events"
	"github.com/gvos-io/gvos-core/internal/webhook"
)

// edgeAliases is the dot-free alias table: the Kamailio nats module's
// event_route lexer cannot express dots, so these three subjects are
// dual-published — core replicas subscribe to the canonical dotted
// name while the signaling edge subscribes to the alias. Payloads are
// identical — aliases are transport copies, not semantic forks.
var edgeAliases = map[string]string{
	events.SubjectCfgReload:    events.SubjectEdgeCfgReload,
	events.SubjectRiskAlert:    events.SubjectEdgeRiskAlert,
	events.SubjectCallTeardown: events.SubjectEdgeTeardown,
}

// EventGateway holds the bus poster and the webhook fan-out entry.
// srv resolves event ownership (store.Chain / calls.AccountOf) and is
// read at call time — s.calls is assigned after the constructors wire
// the gateway, same as the pre-split inline code.
type EventGateway struct {
	srv        *Server
	events     *events.Publisher   // NATS event bus (nil = publishing off)
	whDispatch *webhook.Dispatcher // outbound webhook fan-out (nil = off)
}

func newEventGateway(srv *Server) *EventGateway { return &EventGateway{srv: srv} }

// Emit is the single event-bus seam: nil-safe and best-effort. The
// billing answer never waits on the bus (publisher queues internally).
// Three subjects carry a dot-free edge alias (the Kamailio nats module's
// event_route lexer cannot express dots): cfg.reload, risk.alert and
// call.teardown are dual-published so core replicas subscribe to the
// canonical dotted name while the signaling edge subscribes to the
// alias. Payloads are identical — aliases are transport copies, not
// semantic forks.
func (g *EventGateway) Emit(subject string, payload any) {
	if g.whDispatch != nil && subject != events.SubjectCDRCompleted {
		// Phase D fan-out: customer endpoints subscribed to this
		// subject receive the same payload (signed; retries in the
		// dispatcher). CDR completed is owned solely by tapAndPublish
		// (contract envelope) — publishing here too double-delivers
		// and double-increments seq.
		g.whDispatch.PublishScoped(subject, g.eventOwners(subject, payload), payload)
	}
	if g.events == nil {
		return
	}
	g.events.Publish(subject, payload)
	if alias, ok := edgeAliases[subject]; ok {
		g.events.Publish(alias, payload)
	}
}

// callOwners lists the tenant identities whose scope holds an account:
// the account itself and every ancestor up to its root. A tenant/agent
// key is bound to one of them (see tenantAccounts), so a webhook
// subscription owned by that key sees exactly the calls under it.
func (g *EventGateway) callOwners(accountID string) []string {
	chain, err := g.srv.store.Chain(accountID)
	if err != nil {
		return []string{accountID}
	}
	owners := make([]string, 0, len(chain))
	for _, a := range chain {
		owners = append(owners, a.ID)
	}
	return owners
}

// eventOwners names the tenant identities an event belongs to, for
// webhook scoping. An event whose account cannot be named from its
// payload belongs to nobody: platform subscriptions alone see it.
func (g *EventGateway) eventOwners(subject string, payload any) []string {
	m, _ := payload.(map[string]string)
	accountID := m["account"]
	if accountID == "" {
		accountID = m["account_id"]
	}
	if accountID == "" && m["call_id"] != "" {
		if acc, ok := g.srv.calls.AccountOf(m["call_id"]); ok {
			accountID = acc
		}
	}
	if accountID == "" {
		return []string{}
	}
	return g.callOwners(accountID)
}

// emitContractEvent fans one contract event to the webhook
// dispatcher (typed projection, tenant-scoped, non-blocking).
func (g *EventGateway) emitContractEvent(event string, owners []string, data any) {
	if g.whDispatch == nil {
		return
	}
	g.whDispatch.PublishEnvelopeScoped(event, demoTenant, owners, data)
}
