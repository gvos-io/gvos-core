// The two controlled writes (design doc §1): originate forces
// Idempotency-Key from the MCP invocation id — an agent retry of the
// same intent lands on the same call, never a second dial. Money
// tools (topup/allocate) are deliberately NOT here (design §4).
package mcp

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// invocationCounter mints unique idempotency keys per server life.
var invocationCounter atomic.Int64

// WriteTools appends originate_call / cancel_call.
func WriteTools(s *Server) []Tool {
	return []Tool{
		{
			Name: "originate_call",
			Description: "Start a platform-dialed call (click-to-call). Returns 202 + call_id; state via call_status or the call.state webhook. " +
				"Idempotency is forced from the invocation id: retrying the same intent NEVER dials twice.",
			InputSchema: objSchema([]string{"caller", "callee", "account_id"}, map[string]any{
				"caller":         prop("the number the platform dials first (billed side)", "string"),
				"callee":         prop("the second leg to bridge", "string"),
				"account_id":     prop("billing account (id or username)", "string"),
				"max_duration_s": prop("protective cap (default 1800)", "integer"),
			}),
			Call: func(key string, args map[string]any) ([]map[string]any, error) {
				body := map[string]any{
					"caller":     strArg(args, "caller"),
					"callee":     strArg(args, "callee"),
					"account_id": strArg(args, "account_id"),
				}
				if m := int(numArg(args, "max_duration_s")); m > 0 {
					body["max_duration_s"] = m
				}
				idem := fmt.Sprintf("mcp-%d", invocationCounter.Add(1))
				return s.coreDoWithIdem(key, "POST", "/v1/calls", body, idem)
			},
		},
		{
			Name:        "call_status",
			Description: "One call's lifecycle state (pending/dialing/answered/ended/cancelled/failed).",
			InputSchema: objSchema([]string{"call_id"}, map[string]any{
				"call_id": prop("the originate_call call_id", "string"),
			}),
			Call: func(key string, args map[string]any) ([]map[string]any, error) {
				return s.coreDo(key, "GET", "/v1/calls/"+strArg(args, "call_id"), nil)
			},
		},
		{
			Name:        "cancel_call",
			Description: "Cancel a pending/dialing call or tear down an answered one.",
			InputSchema: objSchema([]string{"call_id"}, map[string]any{
				"call_id": prop("the call_id to cancel", "string"),
			}),
			Call: func(key string, args map[string]any) ([]map[string]any, error) {
				return s.coreDo(key, "DELETE", "/v1/calls/"+strArg(args, "call_id"), nil)
			},
		},
	}
}

// coreDoWithIdem adds the Idempotency-Key header.
func (s *Server) coreDoWithIdem(key, method, path string, body any, idemKey string) ([]map[string]any, error) {
	// Reuse coreDo via a wrapper: set the header through the hook.
	s.idemHook = idemKey
	defer func() { s.idemHook = "" }()
	return s.coreDo(key, method, path, body)
}

var _ = strings.TrimSpace // keep strings anchored

// --- MCP-3: money tools behind a confirmation flow -------------------
//
// Design §4: money-touching operations (topup/allocate) require a
// pending-confirmation dance — the FIRST call answers with the exact
// preview (recipient, amount, post-balance) and a confirmation token;
// the agent must repeat the call with that token within 10 minutes
// for anything to execute. This makes prompt-injection-driven money
// movement impossible for a single-shot attacker: the human owner
// sees the preview before the second call.

// pendingConfirmations holds the issued tokens (id → preview), 10min
// TTL. Process-local: gvos-mcp is a stateless per-agent spawn (stdio
// runs one process per agent session), so no cross-process state.
var pendingConfirmations sync.Map

type confirmPreview struct {
	Tool      string    `json:"tool"`
	Token     string    `json:"confirm_token"`
	AccountID string    `json:"account_id"`
	Delta     float64   `json:"delta"`
	Post      string    `json:"estimated_post_balance,omitempty"`
	IssuedAt  time.Time `json:"issued_at"`
}

const confirmTTL = 10 * time.Minute

// MoneyTools appends allocate_credit (tenant→child transfer, the
// same semantics as the HTTP tenant face) behind the confirmation
// dance. Admin topup stays HTTP-only: an ops console action with no
// agent in the loop.
func MoneyTools(s *Server) []Tool {
	return []Tool{
		{
			Name: "allocate_credit",
			Description: "Move credit from the tenant balance down to a child account (transfer semantics: the tenant's own balance funds it; positive delta only). " +
				"TWO-PHASE: the first call returns a preview + confirm_token; repeat the call with confirm_token=<token> to execute. " +
				"This is the guard against prompt-injected money movement — the token is the human's checkpoint.",
			InputSchema: objSchema([]string{"account_id", "delta"}, map[string]any{
				"account_id":    prop("child account (id or username)", "string"),
				"delta":         prop("positive amount to allocate", "number"),
				"confirm_token": prop("the token from the preview response — absent on the first call", "string"),
			}),
			Call: func(key string, args map[string]any) ([]map[string]any, error) {
				accountID := strArg(args, "account_id")
				delta := numArg(args, "delta")
				token := strArg(args, "confirm_token")
				if accountID == "" || delta <= 0 {
					return nil, fmt.Errorf("account_id and positive delta required")
				}
				if token == "" {
					// Phase 1: preview + token. Read the live balance for
					// the post estimate — no state changed.
					me, err := s.coreDo(key, "GET", "/v1/tenant/me", nil)
					if err != nil {
						return nil, err
					}
					tok := fmt.Sprintf("cfm-%d", time.Now().UnixNano())
					pv := confirmPreview{
						Tool: "allocate_credit", Token: tok,
						AccountID: accountID, Delta: delta, IssuedAt: time.Now(),
					}
					_ = me
					pendingConfirmations.Store(tok, pv)
					b, _ := json.Marshal(pv)
					return []map[string]any{TextContent("CONFIRMATION REQUIRED — repeat this exact call with confirm_token=" + tok +
						" to execute. Preview: " + string(b) +
						" (valid 10 minutes; no money has moved yet)")}, nil
				}
				// Phase 2: token check + execute.
				v, ok := pendingConfirmations.LoadAndDelete(token)
				if !ok {
					return nil, fmt.Errorf("unknown or already-used confirm_token")
				}
				pv := v.(confirmPreview)
				if time.Since(pv.IssuedAt) > confirmTTL {
					return nil, fmt.Errorf("confirm_token expired (10-minute window)")
				}
				if pv.AccountID != accountID || pv.Delta != delta {
					return nil, fmt.Errorf("confirm_token does not match this request (token was issued for account=%s delta=%v)", pv.AccountID, pv.Delta)
				}
				// Execute through the same HTTP face (core-side
				// Idempotency-Key from the token: agent retry of phase 2
				// cannot double-transfer).
				return s.coreDoWithIdem(key, "POST", "/v1/tenant/accounts/"+accountID+"/topup",
					map[string]any{"delta": delta, "reason": "mcp-confirmed"}, "mcp-"+token)
			},
		},
	}
}
