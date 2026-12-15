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

// maxInMemoryCDRs caps the recent-CDR ring: the CDR list API is a
// "what just happened" view, PG is the history authority. The cap
// bounds the memory a long-lived replica burns (the U1 drill
// accumulated 19k rows in-memory for nothing).
const maxInMemoryCDRs = 10000

// storeCdr appends into the bounded, lock-guarded ring. Callers run
// on both the HTTP face and the 16 NATS responder workers — the
// lock is what keeps handleCDRList/statsBody racing them safe.
// Interface-layer state on purpose (ADR-0007): the ring and its
// mutex are shared with the CDR-list/stats/tenant-scan readers that
// live here; appsvc calls in through the StoreCDR hook.
func (s *Server) storeCdr(cdr *callcore.CDR) {
	s.cdrsMu.Lock()
	if len(s.cdrs) >= maxInMemoryCDRs {
		// Drop from the head: copy the newest max-1 forward, then
		// overwrite the last slot. Steady-state cost is one memmove,
		// not a realloc.
		copy(s.cdrs, s.cdrs[1:])
		s.cdrs[len(s.cdrs)-1] = cdr
		s.cdrsMu.Unlock()
		s.tapAndPublish(cdr)
		return
	}
	s.cdrs = append(s.cdrs, cdr)
	s.cdrsMu.Unlock()
	s.tapAndPublish(cdr)
}
