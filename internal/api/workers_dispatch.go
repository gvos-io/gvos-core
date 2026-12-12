// Dispatch components that ride the NATS bus: async persistence
// workers (CDR writer, audit writer), the teardown executor, the
// webhook work-queue consumer, config-reload broadcast subscriber,
// and the call/stats service endpoints. Each is optional at runtime
// (bus off / URL unset / core-mode degradation) and none of them may
// block or fail the billing path — the bus is observability and async
// plumbing, not authority.
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/gvos-io/gvos-core/internal/billingdomain/account"
	"github.com/gvos-io/gvos-core/internal/billingdomain/money"
	"github.com/gvos-io/gvos-core/internal/billingdomain/pkgplan"
	"github.com/gvos-io/gvos-core/internal/callcore"
	"github.com/gvos-io/gvos-core/internal/customerdomain/axb"
	"github.com/gvos-io/gvos-core/internal/customerdomain/blocklist"
	"github.com/gvos-io/gvos-core/internal/customerdomain/did"
	"github.com/gvos-io/gvos-core/internal/customerdomain/gateway"
	"github.com/gvos-io/gvos-core/internal/customerdomain/ipallow"
	"github.com/gvos-io/gvos-core/internal/customerdomain/riskctrl"
	"github.com/gvos-io/gvos-core/internal/shared/events"
	"github.com/gvos-io/gvos-core/internal/shared/rds"
)

// startAsyncWorkers launches the durable write/exec workers. Each
// flips its Server flag so the sync paths stand down (asyncCdr /
// asyncAudit) and records itself for /v1/stats. Consumers compete
// across replicas (shared durable names) and NAK-redeliver failures,
// so a crashed worker's backlog drains on restart.
func StartAsyncWorkers(s *Server) {
	// Persistence workers need PG: memory mode publishes events but
	// keeps no durable state, so the handlers must not run there.
	if s.pg == nil {
		log.Printf("async persistence workers skipped (memory mode: CDR/audit are bus-events only)")
	} else {
		// Worker counts are env-tunable (GVOS_WORKERS env): the 20k-
		// concurrent ladder pinned PG as the first saturated component
		// (139% CPU at 2 CDRW workers; docs/bench/capacity-ladder-
		// 2026-11-26.md §4). Defaults stay conservative.
		cdrwWorkers := envInt("GVOS_CDRW_WORKERS", 2)
		// CDR persistence: at-least-once writes with exactly-once effects
		// (uq_cdr_call collapses redeliveries).
		if c, err := s.events.NewDurableConsumer("CDRW", events.SubjectCDRCompleted,
			func(data []byte) error { return s.cdrPersistHandler(data) }, cdrwWorkers); err != nil {
			log.Printf("CDR writer disabled (sync fallback stays): %v", err)
		} else {
			s.asyncCdr = true
			s.workers = append(s.workers, c)
			s.workerNames = append(s.workerNames, "cdrw")
			log.Printf("CDRW consumer started workers=%d (GVOS_CDRW_WORKERS)", cdrwWorkers)
		}

		// Audit trail: the admin.changed feed IS the audit record.
		if c, err := s.events.NewDurableConsumer("AUDIT", events.SubjectAdminChanged,
			func(data []byte) error { return s.auditWriterHandler(data) }, 1); err != nil {
			log.Printf("audit writer disabled (sync fallback stays): %v", err)
		} else {
			s.asyncAudit = true
			s.workers = append(s.workers, c)
			s.workerNames = append(s.workerNames, "audit")
		}
	}

	// Teardown executor: consumes the teardown event itself. If the
	// executor is down, instructions persist in the stream and drain
	// on restart — no req/reply timeout to lose.
	if c, err := s.events.NewDurableConsumer("TEARDOWN", events.SubjectCallTeardown,
		func(data []byte) error { return s.teardownDispatchHandler(data) }, 1); err != nil {
		// Core mode (no JetStream): broadcast fallback — acceptable in
		// the degraded single-node shape; duplicate CANCELs are
		// harmless against unknown calls.
		if err2 := s.events.Subscribe(events.SubjectCallTeardown, func(data []byte) {
			_ = s.teardownDispatchHandler(data)
		}); err2 != nil {
			log.Printf("teardown executor disabled (direct-call fallback stays): %v / %v", err, err2)
			return
		}
		s.workerNames = append(s.workerNames, "teardown(broadcast)")
		log.Printf("teardown executor running in broadcast mode (no JetStream)")
	} else {
		s.workers = append(s.workers, c)
		s.workerNames = append(s.workerNames, "teardown")
	}
}

// teardownTarget is the Kamailio signaling-plane API the teardown
// executor drives: JSON-RPC (jsonrpcs module, ctl/http transports).
// The URL is the environment seam (GVOS_KAMAILIO_RPC, e.g.
// "http://kamailio:5060/RPC"); empty = executor logs only.
var teardownTarget = os.Getenv("GVOS_KAMAILIO_RPC")

// dispatchTeardown is the teardown executor: terminates the call on
// the Kamailio node that holds the dialog. Primary path is the bus —
// the teardown event itself IS the instruction (every Kamailio node
// subscribes; the one holding the dialog terminates it, others
// no-op), and the TEARDOWN durable consumer persists retries while
// the executor is down. This function is the offline seam: a direct
// JSON-RPC dlg.terminate_dlg for the no-bus / NATS-down shape, so the
// <1s forced-release budget has a second road to the edge.
// Shared HTTP clients for the dispatch seams. A per-call &http.Client{}
// builds (and throws away) a fresh Transport — no connection reuse, a
// full TCP handshake per teardown on the forced-release hot path, and
// sockets lingering in TIME_WAIT under load.
var (
	teardownRPCClient = &http.Client{Timeout: 2 * time.Second}
	webhookPostClient = &http.Client{Timeout: 5 * time.Second}
)

// drainBody reads (bounded) and closes a response body so the
// keep-alive connection returns to the pool.
func drainBody(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
}

func dispatchTeardown(callID, reason string) {
	if teardownTarget == "" {
		log.Printf("TEARDOWN dispatch call=%s reason=%s (no GVOS_KAMAILIO_RPC: bus path only)", callID, reason)
		return
	}
	// dlg.terminate_dlg takes positional params (Kamailio jsonrpcs).
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "method": "dlg.terminate_dlg",
		"params": []any{callID}, "id": 1,
	})
	req, err := http.NewRequest(http.MethodPost, teardownTarget, bytes.NewReader(body))
	if err != nil {
		log.Printf("TEARDOWN rpc build failed for %s: %v", callID, err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := teardownRPCClient.Do(req)
	if err != nil {
		// Bus path remains: the durable consumer redelivers, and the
		// Kamailio subscription may already have handled it.
		log.Printf("TEARDOWN rpc failed for %s (bus path unaffected): %v", callID, err)
		return
	}
	defer drainBody(resp)
	if resp.StatusCode >= 300 {
		log.Printf("TEARDOWN rpc rejected for %s: status %d", callID, resp.StatusCode)
	}
}

func (s *Server) teardownDispatchHandler(data []byte) error {
	var p struct {
		CallID string `json:"call_id"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(data, &p); err != nil || p.CallID == "" {
		return fmt.Errorf("bad teardown payload: %w", err)
	}
	dispatchTeardown(p.CallID, p.Reason)
	return nil
}

// persistSettlement writes the CDR with its settlement ledger row, and
// keeps accounts.credit in step with the authority that actually moved
// the money. Without Redis the in-memory balance is the authority, so
// the cost comes off accounts.credit in the same transaction: that
// column used to be touched by top-ups only, and a restart (or the
// next top-up) handed back everything the account had spent. With
// Redis the balance is Redis's, mirrored to PG by the hourly snapshot.
func (s *Server) persistSettlement(ctx context.Context, cdr *callcore.CDR) error {
	// The ledger row's balance snapshot reads the AUTHORITY (Redis when
	// wired; the memory map lags under a multi-replica topology).
	var bal money.Amount
	if s.bal != nil {
		bal, _ = s.bal.Get(context.Background(), cdr.AccountID)
	} else if b, err := account.Balance(s.store, cdr.AccountID); err == nil {
		bal = b
	}
	inserted, err := s.pg.InsertCDRWithSettle(ctx, cdr, bal, s.bal == nil)
	if err != nil {
		return err
	}
	if inserted {
		return nil
	}
	// CDR already present (redelivery). A row written before the
	// transactional settle may have landed without its ledger row —
	// still ensure the settle row exists rather than skip it forever.
	has, err := s.pg.HasLedgerForCall(ctx, cdr.CallID)
	if err != nil {
		return err
	}
	if has {
		return nil
	}
	return s.pg.AppendLedger(ctx, cdr.AccountID, -cdr.Cost, bal, "call-settle", cdr.CallID)
}

// cdrPersistHandler is the CDRW worker body: parse the CDR event and
// persist it plus the settlement ledger row. Idempotent via
// uq_cdr_call — a redelivery finds inserted=false and skips the
// ledger, so at-least-once delivery never double-writes. The ledger
// balance snapshot is taken at consume time: the delta is exact, the
// balance column is a best-effort view of a live number.
func (s *Server) cdrPersistHandler(data []byte) error {
	var cdr callcore.CDR
	if err := json.Unmarshal(data, &cdr); err != nil {
		return fmt.Errorf("bad CDR payload: %w", err)
	}
	ctx, cancel := contextWithTimeoutDuration(context.Background(), 10*time.Second)
	defer cancel()
	return s.persistSettlement(ctx, &cdr)
}

// auditWriterHandler is the AUDIT worker body: the admin.changed feed
// carries the exact AppendAudit fields (rollup events have no
// before/after — they arrive as nulls).
func (s *Server) auditWriterHandler(data []byte) error {
	var p struct {
		Action   string          `json:"action"`
		Entity   string          `json:"entity"`
		EntityID string          `json:"entity_id"`
		Operator string          `json:"operator"`
		TenantID string          `json:"tenant_id"`
		Before   json.RawMessage `json:"before"`
		After    json.RawMessage `json:"after"`
	}
	if err := json.Unmarshal(data, &p); err != nil {
		return fmt.Errorf("bad audit payload: %w", err)
	}
	if p.Action == "" || p.Entity == "" {
		return errors.New("audit payload missing action/entity")
	}
	ctx, cancel := contextWithTimeoutDuration(context.Background(), 10*time.Second)
	defer cancel()
	var before, after any = p.Before, p.After
	if len(p.Before) == 0 || string(p.Before) == "null" {
		before = nil
	}
	if len(p.After) == 0 || string(p.After) == "null" {
		after = nil
	}
	tenant, operator := p.TenantID, p.Operator
	if tenant == "" {
		tenant = demoTenant
	}
	if operator == "" {
		operator = "admin" // legacy events without the operator field
	}
	return s.pg.AppendAudit(ctx, tenant, operator, p.Action, p.Entity, p.EntityID, before, after)
}

// startWebhookDispatcher consumes gvos.cdr.completed from the shared
// WEBHOOKS durable: competing replicas load-balance deliveries, a
// failed POST NAKs with a 1s redelivery delay (at-least-once), and
// MaxDeliver=5 quarantines poison payloads for operations.
func StartWebhookDispatcher(s *Server) *events.Consumer {
	consumer, err := s.events.NewDurableConsumer("WEBHOOKS", events.SubjectCDRCompleted,
		func(data []byte) error { return postWebhook(s.webhookURL, data) }, 2)
	if err != nil {
		log.Printf("webhook dispatcher disabled: %v", err)
		return nil
	}
	return consumer
}

// postWebhook delivers one event. 2xx = done; anything else (network,
// timeout, 5xx, 4xx) is a redelivery-worthy failure.
func postWebhook(url string, payload []byte) error {
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GVOS-Event", events.SubjectCDRCompleted)
	resp, err := webhookPostClient.Do(req)
	if err != nil {
		return err
	}
	defer drainBody(resp)
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &webhookStatusError{code: resp.StatusCode}
	}
	return nil
}

type webhookStatusError struct{ code int }

func (e *webhookStatusError) Error() string {
	return "webhook endpoint returned status " + http.StatusText(e.code)
}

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

// startRegConsumer mirrors the signaling nodes' registration events
// (gvos.reg.event) into the reg table and feeds the risk engine's
// reg_freq rules. An alert hit rides the existing risk.alert subject
// so the Kamailio banned htable (and any webhook) sees it exactly
// like a call-path alert. Plain subscribe: every replica maintains a
// full mirror; the table is observability, not work distribution.
func StartRegConsumer(s *Server) {
	if err := s.events.Subscribe(events.SubjectRegEvent, func(data []byte) {
		var ev struct {
			User    string `json:"user"`
			Op      string `json:"op"` // "reg" | "expire"
			Expires int64  `json:"expires"`
			SrcIP   string `json:"src_ip"`
		}
		if err := json.Unmarshal(data, &ev); err != nil || ev.User == "" {
			log.Printf("REG bad payload: %v", err)
			return
		}
		s.regs.Apply(ev.User, ev.Op, ev.Expires, ev.SrcIP, time.Now())
		if ev.Op == "reg" {
			if h := s.risk.CheckReg(ev.User); h.Alerted {
				log.Printf("RISK-ALERT reg user=%s rule=%s: %s", ev.User, h.RuleID, h.Reason)
				s.emit(events.SubjectRiskAlert, map[string]string{
					"user": ev.User, "username": ev.User, "rule_id": h.RuleID, "reason": h.Reason, "src_ip": ev.SrcIP,
				})
			}
		}
	}); err != nil {
		log.Printf("registration mirror disabled: %v", err)
	}
}

// cdrRawHandler is the CDRR consumer body: finalizes billing from
// the signaling edge's raw call-end events (gvos.cdr.raw — Kamailio
// nats_publish instead of the /v1/call/end HTTP call). Payload is the
// callEndReq shape; callEnd is the same pure function the HTTP face
// uses, so the two transports cannot diverge.
func cdrRawHandler(s *Server) func(data []byte) error {
	return func(data []byte) error {
		var req callEndReq
		if err := json.Unmarshal(data, &req); err != nil || req.CallID == "" {
			return fmt.Errorf("bad cdr.raw payload: %w", err)
		}
		code, body := s.callEnd(context.Background(), req)
		if code >= 400 {
			// 404 NOT_FOUND = the call already finalized (a BYE
			// retransmission re-published cdr.raw after End deleted the
			// call, or a duplicated delivery). That is an idempotent
			// terminal state, not a retryable failure: ack instead of
			// NAK so the poison redelivery loop (measured 7381
			// redeliveries at 40CPS) cannot monopolize the CDRR
			// workers. 400 BAD_DURATION was the same class (edge
			// clock) until callEnd started clamping — still ack any
			// remaining 4xx client errors so a stale payload cannot
			// retry-storm. 5xx stays retryable.
			if code == 404 || (code >= 400 && code < 500) {
				mCDRDupAcked.Inc(1)
				log.Printf("CDRR terminal %d acked call=%s body=%v", code, req.CallID, body)
				return nil
			}
			return fmt.Errorf("callEnd rejected call=%s: %v", req.CallID, body)
		}
		return nil
	}
}

// startCdrRawConsumer runs the cdr.raw finalizer: durable
// (at-least-once) in JetStream mode — uq_cdr_call collapses
// redeliveries; plain subscribe in core mode (degraded single-node
// shape, same as the teardown fallback).
func StartCdrRawConsumer(s *Server) {
	handler := cdrRawHandler(s)
	// Competing workers (GVOS_CDRR_WORKERS, default 4): a single CDRR
	// goroutine capped end-call throughput under BYE storms (settle-
	// ment is Redis+package+emit).
	if c, err := s.events.NewDurableConsumer("CDRR", events.SubjectCDRRaw, handler, envInt("GVOS_CDRR_WORKERS", 4)); err != nil {
		if err2 := s.events.Subscribe(events.SubjectCDRRaw, func(data []byte) {
			_ = handler(data)
		}); err2 != nil {
			log.Printf("cdr.raw consumer disabled: %v / %v", err, err2)
			return
		}
		log.Printf("cdr.raw consumer running in broadcast mode (no JetStream)")
		return
	} else {
		s.workers = append(s.workers, c)
	}
	s.workerNames = append(s.workerNames, "cdrr")
}

// startCfgRebroadcaster re-publishes the edge-facing snapshots
// (gateway, ip_allowlist, blocklist) every 60s. The Kamailio nats
// subscriptions are core NATS (at-most-once): a node that was down or
// reconnecting when a change landed never sees that message, and the
// nats module has no JetStream replay. A periodic full-array replay
// heals the gap — at most one minute of drift on the edge. All
// payloads are full-array and idempotent, so replicas and the edge
// can apply them any number of times.
//
// The first emit runs immediately (not after the first 60s tick): a
// Kamailio that comes up just after core boot otherwise sits with an
// empty gw htable until the ticker fires (bench N-3: full 503 window).
func StartCfgRebroadcaster(s *Server) {
	emitEdgeSnapshots := func() {
		if s.redisLocks {
			// Single-runner: one replica replays the snapshots
			// (idempotent either way; this dedups the bus noise).
			ctx, cancel := context.WithTimeout(context.Background(), rds.CallTimeout)
			ok, err := s.rds.Acquire(ctx, "lock:rebroadcast", 55*time.Second)
			cancel()
			if err != nil || !ok {
				return
			}
		}
		s.emitGatewaySet()
		// ip_allowlist: pre-joined CIDR lists (ipAllowPayload) —
		// the edge cannot rebuild them from the rules array.
		s.emit(events.SubjectCfgReload, ipAllowPayload(s.ipallow.Rules()))
		// Inbound DID registry: full-array replay, idempotent apply.
		s.emit(events.SubjectCfgReload, didPayload(s.dids.List()))
		// Blocklist: full replay from the live compiled set (the
		// per-op broadcasts carry single entries only). add-ops are
		// idempotent on every consumer.
		for _, e := range s.blocklist.Snapshot() {
			// Lowercase keys: the Kamailio BL_APPLY route parses
			// kind/scope/pattern (the Go struct field names would
			// serialize capitalized and never match).
			s.emit(events.SubjectCfgReload, map[string]any{
				"entity": "blocklist", "op": "add",
				"entry": map[string]any{
					"kind": e.Kind, "scope": e.Scope, "pattern": e.Pattern,
				},
			})
		}
	}
	go func() {
		emitEdgeSnapshots()
		t := time.NewTicker(60 * time.Second)
		defer t.Stop()
		for range t.C {
			emitEdgeSnapshots()
		}
	}()
}

// lockReply wraps the start answer with the suspend coordinates the
// Kamailio edge needs (tindex/tlabel are opaque pass-throughs; call_id
// rides along for log correlation on the resume side). The reply
// envelope {code, body} carries the HTTP status so bus clients see
// identical semantics. The shape is contract-tested in
// rpc_envelope_test.go (U8).
func lockReply(code int, body any, req []byte) []byte {
	var suspend struct {
		CallID string `json:"call_id"`
		TIndex int64  `json:"tindex"`
		TLabel int64  `json:"tlabel"`
	}
	_ = json.Unmarshal(req, &suspend)
	if suspend.TIndex == 0 && suspend.TLabel == 0 {
		return callReply(code, body) // plain bus client: no suspend to resume
	}
	b, _ := json.Marshal(map[string]any{
		"code": code, "body": body,
		"call_id": suspend.CallID, "tindex": suspend.TIndex, "tlabel": suspend.TLabel,
	})
	// Bill-lock observability point: every RPC reply (including
	// rejects) is one line. Gap between "suspended" (edge log) and
	// this line = bus transit + admission time; a missing line with
	// the edge showing suspended = the silent-drop signature.
	log.Printf("SVC-CALL-START call=%s tx=%d:%d code=%d", suspend.CallID, suspend.TIndex, suspend.TLabel, code)
	return b
}

// callReply builds the plain {code, body} envelope.
func callReply(code int, body any) []byte {
	b, _ := json.Marshal(map[string]any{"code": code, "body": body})
	return b
}

// StartCallSvc serves the call-lifecycle endpoints over NATS
// request/reply — the same core logic as the HTTP face
// (callStart/callAnswer/callEnd) for bus-native clients and the
// Kamailio async bill-lock (WITH_NATS_RPC: the request carries
// tindex/tlabel; the reply envelope echoes them plus the call_id so
// the signaling node can t_continue the suspended INVITE from its
// node-unique reply subject).
func StartCallSvc(s *Server) {
	for subject, serve := range map[string]func(req []byte) []byte{
		events.SubjectCallStart: func(req []byte) []byte {
			var r callStartReq
			if err := json.Unmarshal(req, &r); err != nil || r.CallID == "" || r.To == "" {
				// Malformed/short request: the reply still goes through
				// lockReply (suspend coordinates echoed from the request
				// when parseable) — a bare callReply envelope has no
				// tindex/tlabel, the edge reply route classifies it as a
				// plain ack, and the suspended INVITE then hangs until
				// the janitor. A 400 the edge can act on (403 to the
				// caller) beats a silent drop.
				return lockReply(400, map[string]string{"error": "call_id and to_user required"}, req)
			}
			code, body := s.callStart(r)
			return lockReply(code, body, req)
		},
		events.SubjectCallAnswer: func(req []byte) []byte {
			var r struct {
				CallID string `json:"call_id"`
			}
			if err := json.Unmarshal(req, &r); err != nil || r.CallID == "" {
				return callReply(400, map[string]string{"error": "call_id required"})
			}
			code, body := s.callAnswer(r.CallID)
			return callReply(code, body)
		},
		events.SubjectCallEnd: func(req []byte) []byte {
			var r callEndReq
			if err := json.Unmarshal(req, &r); err != nil || r.CallID == "" {
				return callReply(400, map[string]string{"error": "call_id required"})
			}
			code, body := s.callEnd(context.Background(), r)
			return callReply(code, body)
		},
	} {
		if err := s.events.Respond(subject, serve); err != nil {
			log.Printf("call service %s disabled: %v", subject, err)
		}
	}
	log.Printf("NATS call service ready (gvos.svc.call.start|answer|end)")
}

// startStatsSvc serves /v1/stats-equivalent snapshots over req/reply
// for ops tooling that lives on the bus.
func StartStatsSvc(s *Server) {
	if err := s.events.Respond(events.SubjectStats, func(req []byte) []byte {
		b, _ := json.Marshal(s.statsBody())
		return b
	}); err != nil {
		log.Printf("stats service disabled: %v", err)
	}
}

// startCfgReloadSubscriber turns the broadcast channel into snapshot
// rebuilds: on gvos.cfg.reload every replica (including the sender —
// rebuilds are idempotent and cheap) reloads from PostgreSQL, which is
// the authoritative source. Memory-mode peers can only honor rate
// rebuilds from their own list; blocklist reloads require PG.
func StartCfgReloadSubscriber(s *Server) {
	if err := s.events.Subscribe(events.SubjectCfgReload, func(data []byte) {
		s.applyCfgReload(data)
	}); err != nil {
		log.Printf("cfg-reload subscriber disabled: %v", err)
	}
}

// applyCfgReload is the body of the gvos.cfg.reload subscriber, on its
// own so every apply path can be driven directly in tests — each one
// runs on every replica, the publisher included.
func (s *Server) applyCfgReload(data []byte) {
	{
		var r struct {
			Entity string `json:"entity"`
		}
		if err := json.Unmarshal(data, &r); err != nil {
			log.Printf("CFG-RELOAD bad payload: %v", err)
			return
		}
		switch r.Entity {
		case "rate":
			s.rebuildRates()
			log.Printf("CFG-RELOAD rate snapshot rebuilt via bus")
		case "did":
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
		case "axb":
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
		case "keys":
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
		case "gateway":
			if err := s.gatewayApply(payloadOf(data)); err != nil {
				log.Printf("CFG-RELOAD gateway apply failed: %v", err)
			}
		case "blocklist":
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
		case "account":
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
				if s.userIndex != nil {
					s.cfgMu.Lock()
					for u, mapped := range s.userIndex {
						if mapped == op.Account.ID {
							delete(s.userIndex, u)
						}
					}
					s.cfgMu.Unlock()
				}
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
				s.cfgMu.Lock()
				if s.userIndex != nil {
					s.userIndex[a.Username] = a.ID
				}
				s.cfgMu.Unlock()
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
			if s.userIndex != nil {
				s.cfgMu.Lock()
				s.userIndex[op.Account.Username] = op.Account.ID
				s.cfgMu.Unlock()
			}
			log.Printf("CFG-RELOAD account applied via bus (%s %s)", op.Account.ID, op.Account.Username)
		case "credit":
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
		case "recording":
			var op struct {
				Enabled bool `json:"enabled"`
			}
			if err := json.Unmarshal(data, &op); err != nil {
				log.Printf("CFG-RELOAD recording bad payload: %v", err)
				return
			}
			s.recordEnabled = op.Enabled
			log.Printf("CFG-RELOAD recording toggle applied via bus (enabled=%v)", op.Enabled)
		case "risk":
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
		case "ip_allowlist":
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
		case "package":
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
		default:
			log.Printf("CFG-RELOAD unknown entity %q ignored", r.Entity)
		}
	}
}

// handleIPAllowSnapshot serves the allowlist to the Kamailio edge on
// GET /v1/internal/ipallow-snapshot. Auth is a lightweight shared
// secret (X-GVOS-Internal header, GVOS_INTERNAL_TOKEN env) — this is
// the machine-to-machine control plane, not the admin API; it must
// stay token-free of the bearer admin surface so the SIP edge can
// poll it with a plain http_connect. Version is a content hash: the
// poller skips the full body unless the version changed.
func (s *Server) handleIPAllowSnapshot(w http.ResponseWriter, r *http.Request) {
	if os.Getenv("GVOS_INTERNAL_TOKEN") == "" {
		// No token configured: internal endpoint disabled rather than
		// open — the SIP edge falls back to its last-known ruleset.
		httpError(w, 503, "internal snapshot disabled (GVOS_INTERNAL_TOKEN unset)")
		return
	}
	if !internalTokenOK(r) {
		httpError(w, 401, "bad internal token")
		return
	}
	if r.Method != http.MethodGet {
		httpError(w, 405, "GET required")
		return
	}
	rules := s.ipallow.Rules()
	// Stable version: hash of the (id, cidr, action) set.
	h := fnv.New64a()
	// Pre-joined CIDR lists: the Kamailio poller feeds them straight
	// into is_in_subnet (its jansson path notation cannot index arrays
	// with dynamic variables, so the edge cannot rebuild the lists
	// itself — hand it the finished strings).
	var allows, denies string
	for _, ru := range rules {
		fmt.Fprintf(h, "%s|%s|%s\n", ru.ID, ru.CIDR, ru.Action)
		if ru.Action == ipallow.Deny {
			denies += ru.CIDR + ","
		} else {
			allows += ru.CIDR + ","
		}
	}
	writeJSON(w, 200, map[string]any{
		"version":     fmt.Sprintf("%016x", h.Sum64()),
		"count":       len(rules),
		"rules":       rules,
		"allow_cidrs": allows,
		"deny_cidrs":  denies,
	})
}

// handleGatewaySnapshot serves the LCR-ordered gateway directory to
// the Kamailio edge on GET /v1/internal/gateway-snapshot. Same
// internal-token gate as ipallow-snapshot. Kamailio polls this on a
// short timer so a restart does not wait for the next NATS
// rebroadcast (bench N-3 empty-gw 503 window).
func (s *Server) handleGatewaySnapshot(w http.ResponseWriter, r *http.Request) {
	if os.Getenv("GVOS_INTERNAL_TOKEN") == "" {
		httpError(w, 503, "internal snapshot disabled (GVOS_INTERNAL_TOKEN unset)")
		return
	}
	if !internalTokenOK(r) {
		httpError(w, 401, "bad internal token")
		return
	}
	if r.Method != http.MethodGet {
		httpError(w, 405, "GET required")
		return
	}
	gws := s.lcrGateways()
	h := fnv.New64a()
	for _, g := range gws {
		fmt.Fprintf(h, "%s|%s|%d|%v\n", g.ID, g.SipAddr, g.Priority, g.Enabled)
	}
	writeJSON(w, 200, map[string]any{
		"version":  fmt.Sprintf("%016x", h.Sum64()),
		"count":    len(gws),
		"gateways": gws,
	})
}

// handleRegLookup serves GET /v1/internal/reg-lookup?user= — the
// ADR-0002 fallback: after a signaling node loses its local usrloc
// (restart/drift), it asks here before 404-ing the caller. Local
// mirror first, the Redis persistence bridges a restarted control
// plane. Guarded like the snapshot endpoint (internal token).
func (s *Server) handleRegLookup(w http.ResponseWriter, r *http.Request) {
	if os.Getenv("GVOS_INTERNAL_TOKEN") == "" {
		httpError(w, 503, "internal endpoints disabled (GVOS_INTERNAL_TOKEN unset)")
		return
	}
	if !internalTokenOK(r) {
		httpError(w, 401, "bad internal token")
		return
	}
	user := r.URL.Query().Get("user")
	if user == "" {
		httpError(w, 400, "user required")
		return
	}
	e, ok := s.regs.LookupUser(r.Context(), user)
	if !ok {
		httpError(w, 404, "no registration for "+user)
		return
	}
	writeJSON(w, 200, e)
}
