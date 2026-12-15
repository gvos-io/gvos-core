// Call-lifecycle core: the INVITE lock, answer acknowledgement, and
// BYE settlement logic shared by both transports — the HTTP surface
// (Kamailio http_connect) and the NATS service endpoints
// (gvos.svc.call.start|answer|end). Moved verbatim out of
// internal/api/callapi.go (ADR-0007): the interface layer keeps thin
// projections (parse, call core, write response), this package keeps
// the orchestration. Status codes are HTTP codes; the NATS responder
// carries them in the reply envelope.
package appsvc

import (
	"context"
	"errors"
	"log"
	"math"
	"strings"
	"time"

	"github.com/gvos-io/gvos-core/internal/billingdomain/account"
	"github.com/gvos-io/gvos-core/internal/billingdomain/billing"
	"github.com/gvos-io/gvos-core/internal/billingdomain/money"
	"github.com/gvos-io/gvos-core/internal/callcore"
	"github.com/gvos-io/gvos-core/internal/customerdomain/did"
	"github.com/gvos-io/gvos-core/internal/customerdomain/gateway"
	"github.com/gvos-io/gvos-core/internal/shared/events"
	"github.com/gvos-io/gvos-core/internal/shared/metrics"
)

// Call-lifecycle metrics (registered on the process-wide registry the
// interface layer's /metrics renders; names, help texts and buckets
// unchanged from the pre-split declarations).
var (
	mCallsStarted = metrics.Default.Counter("gvos_calls_started_total", "calls accepted through call/start (200s only)")
	mCallsEnded   = metrics.Default.Counter("gvos_calls_ended_total", "calls finalized through call/end (both HTTP and bus faces)")
	mRPCSeconds   = metrics.Default.Histogram("gvos_callstart_seconds", "call/start (bill-lock) handler duration",
		[]float64{0.001, 0.005, 0.01, 0.05, 0.1, 0.5, 1, 5})
)

// ErrorEnvelope is the stable error contract (api-conventions §3):
// {"error":{"code","message"}}. Codes are stable, machine-readable
// SCREAMING_SNAKE strings the callers branch on; message is the
// human detail. The interface layer aliases this type, so both faces
// serialize (and clients parse) the identical shape.
type ErrorEnvelope struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// CallStartReq is the INVITE lock request (HTTP /v1/call/start body
// and gvos.svc.call.start payload — one shape, two transports).
type CallStartReq struct {
	CallID string `json:"call_id"`
	From   string `json:"from_user"`
	To     string `json:"to_user"`
	// FromTag is the SIP From-tag. With call_id it names the dialog:
	// a second dialog under a live Call-ID is refused instead of riding
	// it unbilled. Edges that predate it send none.
	FromTag string `json:"from_tag"`
	// Direction: "inbound" marks a carrier INVITE for a DID number
	// (trunk-admitted, no Digest credentials). The billing account is
	// then the DID owner (callee-billed) instead of the From user.
	// Absent/any other value = the historical outbound path.
	Direction string `json:"direction"`
}

// CallEndReq is the BYE settlement request (HTTP /v1/call/end body,
// gvos.svc.call.end payload and gvos.cdr.raw event — one shape).
type CallEndReq struct {
	CallID     string `json:"call_id"`
	DurSecs    int    `json:"duration"`    // optional: defaulted from call start
	DurMs      int    `json:"duration_ms"` // µs-clock duration from the edge (sub-second precision; the $TS second-granular field truncated 11% of calls to 0)
	AnswerTsMs int64  `json:"answer_ts"`   // epoch-ms of the 200 answer (0 = unanswered)
	PDDMs      int    `json:"pdd_ms"`      // post-dial delay measured by Kamailio
	SIPCode    int    `json:"sip_code"`
	Release    string `json:"release"`    // normal | balance-exhausted | ...
	QoS        string `json:"qos"`        // rtpengine $rtpstat text (U6)
	GatewayID  string `json:"gateway_id"` // carrier leg chosen by the edge (meta gw:<ci>)
}

// CallService is the call-lifecycle application service: one entry
// point set (Start/Answer/End) that both the HTTP face and the NATS
// responders call, so the two transports cannot diverge.
type CallService struct {
	d CallDeps
}

// NewCallService assembles the service. Every hook must be wired: the
// orchestration calls them at the exact points where the pre-split
// code called the Server methods.
func NewCallService(d CallDeps) *CallService { return &CallService{d: d} }

// Start is the pre-answer lock: screen, resolve the caller, check
// risk, rate, and reserve. Status: 200 locked, 403 blocked/broke,
// 404 unratable/unknown, 429 limits (Retry-After on the HTTP face).
//
// Inbound (direction="inbound"): a carrier INVITE for a DID. The
// billing account is the DID OWNER (callee-billed, pipecat O1
// resolved 2026-11) — $fU is the carrier's MSISDN and must never
// resolve to a billing account. The DID's destination pre-resolves
// the routing: "user" terminates locally, "external" dispatches out
// via the answer's gw_id, "media_agent" is the reserved AI seam and
// answers 501 (billing never locks a call the platform cannot route).
func (c *CallService) Start(req CallStartReq) (int, any) {
	start := time.Now()
	defer func() {
		mRPCSeconds.Observe(time.Since(start).Seconds())
	}()
	var inbound did.DID
	if req.Direction == "inbound" {
		bd, ok := c.d.DIDs.Resolve(req.To)
		if !ok {
			return 404, map[string]ErrorEnvelope{"error": {Code: "NOT_FOUND", Message: "no DID registered for " + req.To}}
		}
		inbound = bd
	}
	// Caller resolution first: the risk engine and billing both need
	// the final account ID. Inbound skips it entirely: the DID owner
	// below IS the billing account.
	accID := req.From
	if accID == "" {
		accID = "1000" // spike default caller
	}
	if req.Direction != "inbound" {
		// Unknown callers resolve by SIP username (Kamailio sends $fU,
		// the auth username). The "fall back to the demo account" spike
		// shortcut is memory-mode only: in PG mode an unknown caller is a
		// hard 404 — billing must never silently land on another
		// account's balance.
		if _, err := c.d.Store.Get(accID); err != nil {
			id, ok := c.d.Hooks.UserIndexLookup(accID)
			if ok {
				accID = id
			} else if c.d.PG == nil {
				if _, err2 := c.d.Store.Get("1000"); err2 == nil {
					accID = "1000"
				}
			}
		}
	}
	// Disabled accounts: admission refuses while the row, balance and
	// ledger stay intact (re-enable is instant). Placed after the
	// account resolution, before any billing state is touched.
	if acc, aerr := c.d.Store.Get(accID); aerr == nil && !acc.Enabled {
		return 403, map[string]ErrorEnvelope{"error": {Code: "DISABLED", Message: "account " + accID + " is disabled"}}
	}
	if req.Direction == "inbound" {
		// Callee-billed: the DID owner's account is the lock target.
		// An owner that no longer exists is a 404, never a silent
		// fallback — the number must be deregistered first.
		if _, err := c.d.Store.Get(inbound.AccountID); err != nil {
			return 404, map[string]ErrorEnvelope{"error": {Code: "NOT_FOUND", Message: "DID " + req.To + " owner account missing: " + inbound.AccountID}}
		}
		accID = inbound.AccountID
		if inbound.DestinationType == did.DestAgent {
			// Reserved AI voice-agent seam: refuse to bill what we
			// cannot route (501, not 403 — the callee is not at fault).
			return 501, map[string]ErrorEnvelope{"error": {Code: "NOT_IMPLEMENTED", Message: "DID " + req.To + " destination media_agent is not implemented yet"}}
		}
	}
	// AXB privacy resolution: dialing a virtual X number rewrites the
	// destination to the bound B number (billing + routing follow B;
	// the edge rewrites the R-URI from the rewrite_dest instruction).
	// Inbound DID calls skip AXB: the DID binding IS the translation.
	actualDest := req.To
	if req.Direction != "inbound" {
		if c.d.AXB != nil {
			if bd, ok := c.d.AXB.Resolve(req.To); ok {
				actualDest = bd.BNumber
			}
		}
	}
	// Number screening AFTER the AXB resolve: the blacklist semantics
	// is "this destination is forbidden" — screening only the dialed
	// X would let a banned B number be reached through any binding.
	// Both the dialed number and the real destination are screened.
	// Inbound: the caller ID is screened as src (the carrier's caller
	// is the untrusted party), the DID as dest.
	screenScope := "dest"
	if req.Direction == "inbound" {
		screenScope = "src"
	}
	for _, screened := range []string{req.To, actualDest} {
		if ok, why := c.d.Blocklist.CheckScreen(screened, screenScope); !ok {
			return 403, map[string]ErrorEnvelope{"error": {Code: "FORBIDDEN", Message: "number blocked: " + why}}
		}
	}
	if req.Direction == "inbound" && inbound.DestinationType == did.DestExternal {
		// Outbound screening of the DID's real destination still
		// applies (an external second leg must pass dest rules).
		if ok, why := c.d.Blocklist.CheckScreen(inbound.Destination, "dest"); !ok {
			return 403, map[string]ErrorEnvelope{"error": {Code: "FORBIDDEN", Message: "DID second-leg blocked: " + why}}
		}
	}

	// Rate lookup: inbound rates by the DID prefix (the callee's own
	// tariff — a dedicated inbound rate group is just a different
	// group on the owner account), outbound as before on the dialed
	// destination.
	now := time.Now()
	rates := c.d.Hooks.RateTableFor(accID)
	rateDest := actualDest
	if req.Direction == "inbound" {
		rateDest = inbound.Number // rate the DID leg, not the carrier's caller
	}
	entry := rates.Lookup(rateDest, int(now.Weekday()), now.Hour()*60+now.Minute())
	if entry == nil {
		return 404, map[string]ErrorEnvelope{"error": {Code: "NOT_FOUND", Message: "no rate for destination " + actualDest}}
	}
	// Fraud engine: frequency/cost/prefix rules against the REAL
	// destination (post-AXB). Daily-cost estimate uses the same 60s
	// lock basis as Start — never a hardcoded stub amount.
	estCost := (&billing.Charger{}).EstimatedCost(entry, 60)
	if h := c.d.Risk.CheckCall(accID, actualDest, estCost); h.Blocked {
		c.d.Hooks.Emit(events.SubjectRiskBlocked, map[string]string{
			"account_id": accID, "dest": actualDest, "rule_id": h.RuleID, "reason": h.Reason,
		})
		username := req.From
		if a, gerr := c.d.Store.Get(accID); gerr == nil {
			username = a.Username
		}
		c.d.Hooks.PublishRiskBlocked(accID, username, actualDest, h.RuleID, h.Reason)
		return 403, map[string]ErrorEnvelope{"error": {Code: "FORBIDDEN", Message: "risk-blocked [" + h.RuleID + "]: " + h.Reason}}
	} else if h.Alerted {
		log.Printf("RISK-ALERT account=%s rule=%s: %s", accID, h.RuleID, h.Reason)
		username := req.From
		if a, err := c.d.Store.Get(accID); err == nil {
			username = a.Username
		}
		c.d.Hooks.Emit(events.SubjectRiskAlert, map[string]string{
			"account": accID, "username": username, "rule_id": h.RuleID, "reason": h.Reason, "to": actualDest,
		})
	}
	opts := callcore.CallOpts{
		Direction: req.Direction, // callcore normalizes "inbound" -> "in"
	}
	if req.Direction == "inbound" && inbound.DestinationType == did.DestExternal {
		if gw, ok := c.d.Gateways.PickForDest(inbound.Destination); ok {
			opts.GatewayID = gw.ID
		}
	}
	if err := c.d.Calls.StartDialogOpts(req.CallID, accID, req.FromTag, actualDest, entry, 60, c.d.Hooks.RecordEnabled(), opts); err != nil {
		// CheckCall already reserved the 60s estimate. A rejected
		// start must give it back — against the day that holds the
		// reservation, not the settle instant's day.
		c.d.Risk.SettleCostOn(accID, now, estCost, 0)
		// Insufficient balance is a 403 for the caller; account limits
		// are a 429 (retry later); unknown account a 404.
		var limit *callcore.ErrLimit
		switch {
		case errors.As(err, &limit):
			return 429, map[string]ErrorEnvelope{"error": {Code: "RATE_LIMITED", Message: err.Error()}}
		case errors.Is(err, callcore.ErrCallIDInUse):
			// Another dialog is live under this Call-ID: the edge must
			// not let a second call ride it unbilled.
			return 409, map[string]ErrorEnvelope{"error": {Code: "CALL_ID_INUSE", Message: err.Error()}}
		case errors.Is(err, account.ErrUnavailable), errors.Is(err, account.ErrNotSeeded),
			errors.Is(err, callcore.ErrAdmissionUnavailable):
			// A platform fault (authority down, or holding no balance for
			// the account). 503, not 403: the caller is not broke and the
			// answer must not tell the edge that it is.
			return 503, map[string]ErrorEnvelope{"error": {Code: "AUTHORITY_UNAVAILABLE", Message: "billing authority unavailable, retry shortly"}}
		case strings.Contains(err.Error(), "not found"):
			return 404, map[string]ErrorEnvelope{"error": {Code: "NOT_FOUND", Message: err.Error()}}
		}
		return 403, map[string]ErrorEnvelope{"error": {Code: "INSUFFICIENT_CREDIT", Message: err.Error()}}
	}
	// Media plane: open the bidirectional stream so AI subscribers
	// can attach even before the first RTP chunk.
	c.d.Media.Open(req.CallID)

	// Origination lifecycle: the UAC dialer uses the resource id as
	// the SIP Call-ID, so this event IS the A-leg dial confirmation.
	c.d.Hooks.NotifyDialed(req.CallID)

	answer := map[string]any{
		"call_id":     req.CallID,
		"rate_prefix": entry.Prefix,
		"price":       entry.Price,
		"lock":        entry.Price,
		// Recording opt-in: Kamailio calls start_recording() when true.
		"record": c.d.Hooks.RecordEnabled(),
	}
	if req.Direction == "inbound" {
		// Routing instruction for the edge (pipecat §7 item 2): the
		// control plane pre-resolved the DID's destination.
		answer["direction"] = "inbound"
		answer["destination_type"] = string(inbound.DestinationType)
		switch inbound.DestinationType {
		case did.DestUser:
			// lookup("location") target: the edge rewrites the R-URI
			// user part to the registered username.
			answer["rewrite_dest"] = inbound.Destination
		case did.DestExternal:
			// Second leg out via the carrier: the destination rides
			// rewrite_dest AND the gateway is pre-picked (per-dest LCR,
			// replacing the global best-index approximation). The same
			// id was stored on the call before the lock, so the CDR
			// and the breaker see it even when the edge omits it.
			answer["rewrite_dest"] = inbound.Destination
			if opts.GatewayID != "" {
				answer["gw_id"] = opts.GatewayID
			}
			// No gateway serves this prefix: the edge falls back to
			// global GW_DISPATCH, which 503s when the table is empty.
		case did.DestAgent:
			// unreachable: refused with 501 above
		}
	} else if actualDest != req.To {
		// AXB rewrite instruction: the edge replaces the R-URI user
		// part with the real destination before relaying to the gateway.
		answer["rewrite_dest"] = actualDest
	}
	mCallsStarted.Inc(1)
	return 200, answer
}

// Answer records the 200 OK: the billing clock starts here, and
// Interim only charges answered calls (a ringing or failed INVITE
// accrues nothing). A call this replica does not own still gets its
// answer parked on the shared meta for the owner; the edge gets a 200
// either way — it has nothing to retry.
func (c *CallService) Answer(callID string) (int, any) {
	_ = c.d.Calls.Answer(callID)
	c.d.Hooks.NotifyAnswered(callID)
	return 200, map[string]string{"call_id": callID, "status": "live"}
}

// AnsweredSeconds is the fallback duration for an end event without a
// usable one: the wall clock since the answer, when the call is known
// to have been answered (the edge's answer timestamp, else the locally
// recorded one); 0 otherwise. Must run before End (it reads the call).
func (c *CallService) AnsweredSeconds(callID string, answerTsMs int64) int {
	var at time.Time
	if answerTsMs > 0 {
		at = time.UnixMilli(answerTsMs)
	} else if t, ok := c.d.Calls.AnswerTime(callID); ok {
		at = t
	}
	if at.IsZero() {
		return 0
	}
	if d := int(time.Since(at).Seconds()); d > 0 {
		return d
	}
	return 0
}

// End finalizes billing and returns the CDR. ctx drives the
// persistence block (HTTP request ctx / background for the bus face);
// persistence failures log but never block the billing answer.
func (c *CallService) End(ctx context.Context, req CallEndReq) (int, any) {
	seconds := req.DurSecs
	if req.DurMs > 0 {
		// Edge-measured µs-clock duration: ceil to whole seconds so
		// billing never undercounts the partial second (the 60+6
		// first step absorbs it anyway; this keeps second-grid
		// semantics while escaping the $TS truncation).
		seconds = (req.DurMs + 999) / 1000
	}
	if seconds <= 0 {
		// No usable duration arrived (a negative duration_ms from an
		// NTP step or a $TS/$TV mix lands here too). Only a call known
		// to be ANSWERED may be timed off the wall clock, since its
		// answer. An unanswered call bills nothing: deriving since the
		// INVITE — the old rule — charged ring time on calls that never
		// connected, and a 400 here would only NAK the consumer for a
		// payload that will never get better.
		seconds = c.AnsweredSeconds(req.CallID, req.AnswerTsMs)
	}
	cdr, err := c.d.Calls.End(req.CallID, seconds)
	if err != nil {
		return 404, map[string]ErrorEnvelope{"error": {Code: "NOT_FOUND", Message: err.Error()}}
	}
	c.FinishCDR(ctx, cdr, req)
	return 200, cdr
}

// FinishCDR is everything after the balance move: package refund,
// fraud reconcile, breaker sample, ring, bus, and PG. The zombie
// sweeper and the orphan-ledger sweeper call it too — End alone
// updates Redis and then used to drop the CDR on the floor.
func (c *CallService) FinishCDR(ctx context.Context, cdr *callcore.CDR, req CallEndReq) {
	if req.GatewayID != "" {
		cdr.GatewayID = req.GatewayID
	}
	// Subscription package: free allowance first, then discount on the
	// billable remainder. End() already charged list price — refund the
	// gap so Redis/memory authority matches the CDR/ledger amount.
	listCost := cdr.Cost
	pr := c.d.Packages.Apply(cdr.AccountID, cdr.BilledSecs, cdr.Cost)
	if pr.ExhaustedNow {
		// The allowance crossed its cap on this call. (The old
		// FreeSecs==0 && BillableSecs==0 test fired on unrelated
		// no-charge shapes; ExhaustedNow is the crossing itself.)
		c.d.Hooks.Emit(events.SubjectPackageExhausted, map[string]string{
			"account_id": cdr.AccountID, "call_id": cdr.CallID,
		})
		if pkg, ok := c.d.Packages.PackageOf(cdr.AccountID); ok {
			c.d.Hooks.PublishPackageExhausted(cdr.AccountID, pkg.ID, pkg.FreeMinutes)
		}
	}
	if pr.BillableSecs < float64(cdr.BilledSecs) || pr.Discount != 1 {
		if float64(cdr.BilledSecs) > 0 {
			// Ratio math stays float (proportion); the product returns
			// to fixed point, ceil'd (never undercharge).
			ratio := pr.BillableSecs / float64(cdr.BilledSecs) * pr.Discount
			cdr.Cost = money.Amount(int64(math.Ceil(float64(cdr.Cost) * ratio)))
			cdr.FreeSecs = int(pr.FreeSecs)
			if refund := listCost.Sub(cdr.Cost); refund > 0 {
				if err := c.d.Calls.Refund(cdr.AccountID, refund); err != nil {
					log.Printf("package refund failed (call %s): %v", cdr.CallID, err)
				}
			}
		}
	}

	// Fraud engine settlement: reconcile the daily cost accumulation
	// with the actual CDR cost (EstCost is the same 60s lock basis
	// reserved at CheckCall/Start) — against the START day's bucket:
	// a call admitted before midnight and settled after it must not
	// leave the estimate stranded on the start day and an adjustment
	// on a day it never used.
	c.d.Risk.SettleCostOn(cdr.AccountID, cdr.StartTime, cdr.EstCost, cdr.Cost)
	// Low-balance watch (best-effort, deduped): settlement is where
	// balances dip below thresholds.
	c.d.Hooks.PublishLowBalance(cdr.AccountID)
	// Media plane: close the call's stream (subscribers drop, final
	// stats reported for the RTT budget audit).
	if req.CallID == "" {
		req.CallID = cdr.CallID
	}
	if st, ok := c.d.Media.Close(req.CallID); ok && st.UplinkChunks+st.DownlinkChunks > 0 {
		log.Printf("MEDIA call=%s up=%d down=%d maxRTT=%dms", req.CallID,
			st.UplinkChunks, st.DownlinkChunks, st.MaxRTTMs)
	}
	if req.PDDMs > 0 {
		cdr.PDDMs = req.PDDMs
	}
	if req.AnswerTsMs > 0 {
		cdr.AnswerTime = time.UnixMilli(req.AnswerTsMs)
	}
	if req.SIPCode > 0 {
		cdr.SIPCode = req.SIPCode
	}
	// The edge's BYE path can only say "normal" (answered) or
	// "no-answer" (not) — that is its whole vocabulary. A release
	// reason core recorded itself (balance-exhausted, zombie-timeout,
	// undercollected, remote-settle) is WHY THE PLATFORM ended the
	// call and is the audit trail: the edge's generic label must not
	// mask it. The edge fills the reason only when core recorded none.
	if req.Release != "" && !callcore.IsCoreRelease(cdr.Release) {
		cdr.Release = req.Release
	}
	if req.QoS != "" {
		cdr.Mos, cdr.JitterMs, cdr.PacketLoss = callcore.ParseRTPStat(req.QoS)
	}
	c.ObserveBreaker(cdr)
	c.d.Hooks.StoreCDR(cdr)
	// Non-blocking enqueue. A full pump used to stall the billing
	// answer for 5s and then drop the event — with asyncCdr that drop
	// was the only PG write. Direct persist is idempotent with the
	// consumer (uq_cdr_call).
	queued := c.d.Hooks.EnqueueCDR(cdr)
	if c.d.PG != nil && (!c.d.Hooks.AsyncCDR() || !queued) {
		if err := c.d.Hooks.PersistSettlement(ctx, cdr); err != nil {
			log.Printf("settlement persist failed (call %s): %v", cdr.CallID, err)
		}
	}
	c.d.Hooks.NotifyEnded(req.CallID, cdr.Release)
	mCallsEnded.Inc(1)
}

// ObserveBreaker feeds one settled outcome into the gateway breaker.
// The edge labels EVERY call that never connected "no-answer", a
// carrier that rejects each INVITE with 503 included, so the label
// cannot be the filter it used to be: gateway failures on unanswered
// calls never reached the breaker, and a dead carrier kept its route
// priority forever. What decides is the SIP code — callee- and
// caller-side outcomes are not the carrier's doing, and 408 is
// indistinguishable here between a callee ringing out and a gateway
// that never answered (fr_inv vs fr timeout both surface as 408).
// A lost BYE (zombie sweep) says nothing about the carrier either.
// The breaker itself announces state changes (its transition callback).
func (c *CallService) ObserveBreaker(cdr *callcore.CDR) {
	if c.d.Breaker == nil || cdr == nil || cdr.GatewayID == "" {
		return
	}
	answered := cdr.Duration > 0 || !cdr.AnswerTime.IsZero()
	if !answered && (gateway.CalleeSide(cdr.SIPCode) || cdr.SIPCode == 408) {
		return
	}
	if cdr.Release == "zombie-timeout" {
		return
	}
	c.d.Breaker.Observe(cdr.GatewayID, cdr.SIPCode, answered, cdr.Release)
}
