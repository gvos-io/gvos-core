// Consumer callback bodies for the bus workers assembled in
// workers_dispatch.go: the teardown executor (Kamailio JSON-RPC
// dispatch seam), CDR/settlement persistence, the audit writer, the
// cdr.raw billing finalizer, and the legacy single-URL webhook POST.
// None of them may block or fail the billing path — the bus is
// observability and async plumbing, not authority.
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/gvos-io/gvos-core/internal/billingdomain/account"
	"github.com/gvos-io/gvos-core/internal/billingdomain/money"
	"github.com/gvos-io/gvos-core/internal/callcore"
	"github.com/gvos-io/gvos-core/internal/shared/events"
)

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
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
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
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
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
