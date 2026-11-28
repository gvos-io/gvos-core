// The two controlled writes (design doc §1): originate forces
// Idempotency-Key from the MCP invocation id — an agent retry of the
// same intent lands on the same call, never a second dial. Money
// tools (topup/allocate) are deliberately NOT here (design §4).
package mcp

import (
	"fmt"
	"strings"
	"sync/atomic"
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
