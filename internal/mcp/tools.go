// The 8-tool first batch (design doc §1): read-heavy tenant face,
// admin quote/preview, and the two controlled writes (originate with
// FORCED idempotency keys — an agent retry cannot double-dial).
package mcp

import (
	"fmt"
	"strings"
)

func strArg(args map[string]any, name string) string {
	if v, ok := args[name].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func numArg(args map[string]any, name string) float64 {
	if v, ok := args[name].(float64); ok {
		return v
	}
	return 0
}

func objSchema(required []string, props map[string]any) map[string]any {
	return map[string]any{"type": "object", "properties": props, "required": required}
}

func prop(desc, typ string) map[string]any {
	return map[string]any{"type": typ, "description": desc}
}

// DefaultTools builds the first-batch toolset against core.
func DefaultTools(s *Server) []Tool {
	return []Tool{
		{
			Name:        "get_balance",
			Description: "The caller key's tenant: balance, limits, currency, live child count.",
			InputSchema: objSchema(nil, nil),
			Call: func(key string, _ map[string]any) ([]map[string]any, error) {
				return s.coreDo(key, "GET", "/v1/tenant/me", nil)
			},
		},
		{
			Name:        "list_accounts",
			Description: "Child accounts of the tenant (id, username, credit, caps).",
			InputSchema: objSchema(nil, map[string]any{"limit": prop("page size (default 50)", "integer")}),
			Call: func(key string, args map[string]any) ([]map[string]any, error) {
				path := "/v1/tenant/accounts"
				if l := int(numArg(args, "limit")); l > 0 {
					path = fmt.Sprintf("%s?limit=%d", path, l)
				}
				return s.coreDo(key, "GET", path, nil)
			},
		},
		{
			Name:        "query_cdrs",
			Description: "Call records, newest first. Filter by destination/time window; cursor pages.",
			InputSchema: objSchema(nil, map[string]any{
				"dest":   prop("exact destination number", "string"),
				"from":   prop("window start RFC3339 or YYYY-MM-DD", "string"),
				"to":     prop("window end (exclusive)", "string"),
				"limit":  prop("page size (default 50, max 500)", "integer"),
				"cursor": prop("pagination cursor from the previous page", "string"),
			}),
			Call: func(key string, args map[string]any) ([]map[string]any, error) {
				q := []string{}
				for _, p := range []string{"dest", "from", "to", "cursor"} {
					if v := strArg(args, p); v != "" {
						q = append(q, p+"="+v)
					}
				}
				if l := int(numArg(args, "limit")); l > 0 {
					q = append(q, fmt.Sprintf("limit=%d", l))
				}
				path := "/v1/tenant/cdrs"
				if len(q) > 0 {
					path += "?" + strings.Join(q, "&")
				}
				return s.coreDo(key, "GET", path, nil)
			},
		},
		{
			Name:        "get_usage",
			Description: "Package usage (free seconds, spend, min-spend shortfall) for the tenant.",
			InputSchema: objSchema(nil, nil),
			Call: func(key string, _ map[string]any) ([]map[string]any, error) {
				return s.coreDo(key, "GET", "/v1/tenant/packages/usage", nil)
			},
		},
		{
			Name:        "rate_quote",
			Description: "List-price estimate for a destination (per-minute, init/step, est_cost). account_id prices from the account's own rate group.",
			InputSchema: objSchema([]string{"dest"}, map[string]any{
				"dest":       prop("destination number to price", "string"),
				"seconds":    prop("call duration to estimate (default 60)", "integer"),
				"account_id": prop("price from this account's rate group", "string"),
			}),
			Call: func(key string, args map[string]any) ([]map[string]any, error) {
				secs := int(numArg(args, "seconds"))
				if secs == 0 {
					secs = 60
				}
				body := map[string]any{"dest": strArg(args, "dest"), "seconds": secs}
				if a := strArg(args, "account_id"); a != "" {
					body["account_id"] = a
				}
				return s.coreDo(key, "POST", "/v1/admin/rates/quote", body)
			},
		},
		{
			Name:        "route_preview",
			Description: "LCR dry-run: the gateway order the next call would take, costs and breaker states included. Routes nothing.",
			InputSchema: objSchema([]string{"dest"}, map[string]any{
				"dest":       prop("destination number", "string"),
				"account_id": prop("route from this account's rate group", "string"),
			}),
			Call: func(key string, args map[string]any) ([]map[string]any, error) {
				body := map[string]any{"dest": strArg(args, "dest")}
				if a := strArg(args, "account_id"); a != "" {
					body["account_id"] = a
				}
				return s.coreDo(key, "POST", "/v1/admin/routes/preview", body)
			},
		},
	}
}
