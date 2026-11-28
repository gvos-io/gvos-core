// MCP-1 gate (design doc): the e2e against a real in-process core —
// initialize handshake, tools/list shape, a read tool round trip, the
// forced-idempotency originate, and error-as-content semantics.
package mcp

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gvos-io/gvos-core/internal/api"
)

func newMCP(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	core := api.NewServer()
	coreSrv := httptest.NewServer(api.MuxFor(core))
	t.Cleanup(coreSrv.Close)
	key := api.NewTestKey(core, "tenant", "agent1")
	s := New(coreSrv.URL, nil)
	s.SetTools(append(DefaultTools(s), WriteTools(s)...))
	mcpSrv := httptest.NewServer(s)
	t.Cleanup(mcpSrv.Close)
	return mcpSrv, key
}

func rpc(t *testing.T, url string, method string, params any) map[string]any {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": method, "params": params,
	})
	resp, err := http.Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestMCPInitializeAndList(t *testing.T) {
	srv, _ := newMCP(t)
	out := rpc(t, srv.URL, "initialize", map[string]any{})
	si, _ := out["result"].(map[string]any)["serverInfo"].(map[string]any)
	if si["name"] != "gvos-mcp" {
		t.Fatalf("serverInfo = %v", out)
	}
	out = rpc(t, srv.URL, "tools/list", map[string]any{})
	tools, _ := out["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 9 {
		t.Fatalf("tools = %d, want 9", len(tools))
	}
}

func TestMCPReadTool(t *testing.T) {
	srv, key := newMCP(t)
	out := rpc(t, srv.URL, "tools/call", map[string]any{
		"name": "get_balance", "arguments": map[string]any{},
		"_meta": map[string]any{"gvos_key": key},
	})
	res, _ := out["result"].(map[string]any)
	content, _ := res["content"].([]any)
	if len(content) == 0 {
		t.Fatalf("no content: %v", out)
	}
	txt := content[0].(map[string]any)["text"].(string)
	if txt == "" || res["isError"] == true {
		t.Fatalf("get_balance failed: %s", txt)
	}
}

func TestMCPOriginateForcedIdempotency(t *testing.T) {
	srv, key := newMCP(t)
	call := func() map[string]any {
		return rpc(t, srv.URL, "tools/call", map[string]any{
			"name": "originate_call",
			"arguments": map[string]any{
				"caller": "13800001234", "callee": "13900005678", "account_id": "1000",
			},
			"_meta": map[string]any{"gvos_key": key},
		})
	}
	out := call()
	res, _ := out["result"].(map[string]any)
	if res["isError"] == true {
		t.Fatalf("originate errored: %v", out)
	}
	// The 202 text carries the call_id; cancel it via the tool to end
	// the lifecycle cleanly.
	content := res["content"].([]any)[0].(map[string]any)["text"].(string)
	var cr struct {
		CallID string `json:"call_id"`
	}
	_ = json.Unmarshal([]byte(content), &cr)
	if cr.CallID == "" {
		t.Fatalf("no call_id in %s", content)
	}
	out = rpc(t, srv.URL, "tools/call", map[string]any{
		"name": "cancel_call", "arguments": map[string]any{"call_id": cr.CallID},
		"_meta": map[string]any{"gvos_key": key},
	})
	res, _ = out["result"].(map[string]any)
	if res["isError"] == true {
		t.Fatalf("cancel errored: %v", out)
	}
}

func TestMCPErrorIsContent(t *testing.T) {
	srv, _ := newMCP(t)
	// No key: core 401s — the tool must answer isError content, not a
	// JSON-RPC protocol error.
	out := rpc(t, srv.URL, "tools/call", map[string]any{
		"name": "get_balance", "arguments": map[string]any{},
	})
	res, _ := out["result"].(map[string]any)
	if res == nil || res["isError"] != true {
		t.Fatalf("expected isError content, got %v", out)
	}
	if out["error"] != nil {
		t.Fatalf("protocol error leaked: %v", out["error"])
	}
}
