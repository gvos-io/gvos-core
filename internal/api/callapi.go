// Call-lifecycle face: thin delegates to the application service
// (internal/appsvc, ADR-0007) plus the Server-owned in-memory CDR
// ring. The orchestration itself — the INVITE lock, answer
// acknowledgement, and BYE settlement shared by both transports (the
// HTTP surface, Kamailio http_connect, and the NATS service endpoints
// gvos.svc.call.start|answer|end) — lives in appsvc, so the two
// faces cannot diverge. HTTP wrappers stay thin: parse, call core,
// write response. Status codes are HTTP codes; the NATS responder
// carries them in the reply envelope.
package api

import (
	"context"

	"github.com/gvos-io/gvos-core/internal/appsvc"
	"github.com/gvos-io/gvos-core/internal/callcore"
)

// Request shapes live in appsvc (one shape, two transports); the
// aliases keep every api construction site — handlers, workers,
// tests — unchanged.
type (
	callStartReq = appsvc.CallStartReq
	callEndReq   = appsvc.CallEndReq
)

// callStart is the pre-answer lock: screen, resolve the caller, check
// risk, rate, and reserve. Status: 200 locked, 403 blocked/broke,
// 404 unratable/unknown, 429 limits (Retry-After on the HTTP face).
// Delegate — the orchestration lives in appsvc.CallService.Start.
func (s *Server) callStart(req callStartReq) (int, any) { return s.callsvc.Start(req) }

// callAnswer records the 200 OK: the billing clock starts here.
// Delegate — appsvc.CallService.Answer.
func (s *Server) callAnswer(callID string) (int, any) { return s.callsvc.Answer(callID) }

// callEnd finalizes billing and returns the CDR. ctx drives the
// persistence block (HTTP request ctx / background for the bus face).
// Delegate — appsvc.CallService.End.
func (s *Server) callEnd(ctx context.Context, req callEndReq) (int, any) {
	return s.callsvc.End(ctx, req)
}

// finishCDR is everything after the balance move: package refund,
// fraud reconcile, breaker sample, ring, bus, and PG. The zombie
// sweeper and the orphan-ledger sweeper call it too. Delegate —
// appsvc.CallService.FinishCDR.
func (s *Server) finishCDR(ctx context.Context, cdr *callcore.CDR, req callEndReq) {
	s.callsvc.FinishCDR(ctx, cdr, req)
}

// observeBreaker feeds one settled outcome into the gateway breaker.
// Delegate — appsvc.CallService.ObserveBreaker.
func (s *Server) observeBreaker(cdr *callcore.CDR) { s.callsvc.ObserveBreaker(cdr) }

// storeCdr appends into the bounded, lock-guarded ring — a thin
// delegate over cdrRing.storeCdr (round-5 split), kept because the
// appsvc StoreCDR hook and the tests bind to it. The ring, its mutex
// and the tap fan-out live in cdr_ring.go.
func (s *Server) storeCdr(cdr *callcore.CDR) { s.cdrRing.storeCdr(cdr) }
