// Bus worker assembly: the Start* functions that attach durable
// consumers (CDR writer, audit writer, teardown executor, cdr.raw
// finalizer, webhook dispatcher), broadcast subscribers (registration
// mirror), the periodic edge rebroadcaster, and the NATS req/reply
// service faces (call lifecycle, stats). Each is optional at runtime
// (bus off / URL unset / core-mode degradation). Consumer callback
// bodies live in worker_handlers.go, the cfg.reload apply machinery in
// cfg_reload.go, and the /v1/internal edge endpoints in internalapi.go.
//
// Why these assemblies hang off Server and not EventGateway: every
// Start* either mutates Server-owned worker lifecycle state (workers /
// workerNames drained by api.Shutdown, asyncCdr / asyncAudit read by
// the sync fallback paths), gates on Server-owned infrastructure (pg,
// redisLocks/rds, webhookURL), or registers callbacks that call Server
// business methods (callStart/callEnd, statsBody, regs/risk,
// applyCfgReload). EventGateway is the outbound emit plane; these are
// inbound consumers and services whose lifecycle and degradation
// semantics belong to the Server that owns the state they touch, so
// moving them would only add forwarding without moving ownership.
package api

import (
	"context"
	"encoding/json"
	"log"
	"time"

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
		if c, err := s.evgw.events.NewDurableConsumer("CDRW", events.SubjectCDRCompleted,
			func(data []byte) error { return s.cdrPersistHandler(data) }, cdrwWorkers); err != nil {
			log.Printf("CDR writer disabled (sync fallback stays): %v", err)
		} else {
			s.asyncCdr = true
			s.workers = append(s.workers, c)
			s.workerNames = append(s.workerNames, "cdrw")
			log.Printf("CDRW consumer started workers=%d (GVOS_CDRW_WORKERS)", cdrwWorkers)
		}

		// Audit trail: the admin.changed feed IS the audit record.
		if c, err := s.evgw.events.NewDurableConsumer("AUDIT", events.SubjectAdminChanged,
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
	if c, err := s.evgw.events.NewDurableConsumer("TEARDOWN", events.SubjectCallTeardown,
		func(data []byte) error { return s.teardownDispatchHandler(data) }, 1); err != nil {
		// Core mode (no JetStream): broadcast fallback — acceptable in
		// the degraded single-node shape; duplicate CANCELs are
		// harmless against unknown calls.
		if err2 := s.evgw.events.Subscribe(events.SubjectCallTeardown, func(data []byte) {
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

// startWebhookDispatcher consumes gvos.cdr.completed from the shared
// WEBHOOKS durable: competing replicas load-balance deliveries, a
// failed POST NAKs with a 1s redelivery delay (at-least-once), and
// MaxDeliver=5 quarantines poison payloads for operations.
func StartWebhookDispatcher(s *Server) *events.Consumer {
	consumer, err := s.evgw.events.NewDurableConsumer("WEBHOOKS", events.SubjectCDRCompleted,
		func(data []byte) error { return postWebhook(s.webhookURL, data) }, 2)
	if err != nil {
		log.Printf("webhook dispatcher disabled: %v", err)
		return nil
	}
	return consumer
}

// startRegConsumer mirrors the signaling nodes' registration events
// (gvos.reg.event) into the reg table and feeds the risk engine's
// reg_freq rules. An alert hit rides the existing risk.alert subject
// so the Kamailio banned htable (and any webhook) sees it exactly
// like a call-path alert. Plain subscribe: every replica maintains a
// full mirror; the table is observability, not work distribution.
func StartRegConsumer(s *Server) {
	if err := s.evgw.events.Subscribe(events.SubjectRegEvent, func(data []byte) {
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

// startCdrRawConsumer runs the cdr.raw finalizer: durable
// (at-least-once) in JetStream mode — uq_cdr_call collapses
// redeliveries; plain subscribe in core mode (degraded single-node
// shape, same as the teardown fallback).
func StartCdrRawConsumer(s *Server) {
	handler := cdrRawHandler(s)
	// Competing workers (GVOS_CDRR_WORKERS, default 4): a single CDRR
	// goroutine capped end-call throughput under BYE storms (settle-
	// ment is Redis+package+emit).
	if c, err := s.evgw.events.NewDurableConsumer("CDRR", events.SubjectCDRRaw, handler, envInt("GVOS_CDRR_WORKERS", 4)); err != nil {
		if err2 := s.evgw.events.Subscribe(events.SubjectCDRRaw, func(data []byte) {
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
		if err := s.evgw.events.Respond(subject, serve); err != nil {
			log.Printf("call service %s disabled: %v", subject, err)
		}
	}
	log.Printf("NATS call service ready (gvos.svc.call.start|answer|end)")
}

// startStatsSvc serves /v1/stats-equivalent snapshots over req/reply
// for ops tooling that lives on the bus.
func StartStatsSvc(s *Server) {
	if err := s.evgw.events.Respond(events.SubjectStats, func(req []byte) []byte {
		b, _ := json.Marshal(s.statsBody())
		return b
	}); err != nil {
		log.Printf("stats service disabled: %v", err)
	}
}
