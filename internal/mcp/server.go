// Package mcp is the MCP face (MCP-1, docs/mcp-interface-design.md):
// a JSON-RPC 2.0 endpoint exposing the gvos API as tools for AI
// agents. Deliberately dependency-free (no SDK): the MCP wire format
// we serve — initialize / tools/list / tools/call over HTTP POST
// (streamable-HTTP transport, responses as plain JSON) — is small
// enough that a hand-rolled handler avoids the ecosystem's churn;
// the spec-facing risk was the design doc's stated reason for a
// separate process anyway.
//
// Auth: none at this layer. The caller (agent host) passes the
// gvos Bearer key per tool call; core's ACL decides everything.
package mcp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
)

// Tool is one exposed capability.
type Tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	// Call executes the tool: args in, result content out. The key
	// is the caller-presented Bearer credential (may be empty —
	// core will 401).
	Call func(key string, args map[string]any) ([]map[string]any, error)
}

// Server serves the toolset.
type Server struct {
	tools    map[string]Tool
	coreBase string
	// idemHook: the Idempotency-Key for the next coreDo call (the
	// write tools set it; the deferred clear keeps it single-shot).
	idemHook string
}

// New builds a server over the toolset.
func New(coreBase string, tools []Tool) *Server {
	s := &Server{tools: map[string]Tool{}, coreBase: strings.TrimRight(coreBase, "/")}
	for _, t := range tools {
		s.tools[t.Name] = t
	}
	return s
}

// SetTools (re)binds the toolset — the tools close over the server
// itself, so the constructor pattern is New(nil) then SetTools.
func (s *Server) SetTools(tools []Tool) {
	s.tools = map[string]Tool{}
	for _, t := range tools {
		s.tools[t.Name] = t
	}
}

// jsonRPC is the envelope.
type jsonRPC struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// ServeHTTP answers one JSON-RPC request (MCP streamable-HTTP style).
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	var req jsonRPC
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeRPC(w, nil, nil, &rpcError{Code: -32700, Message: "parse error"})
		return
	}
	s.serveRPC(req, func(r rpcResponse) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(r)
	})
}

func writeRPC(w http.ResponseWriter, id json.RawMessage, result any, rerr *rpcError) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(rpcResponse{JSONRPC: "2.0", ID: id, Result: result, Error: rerr})
}

// TextContent builds one text content block.
func TextContent(text string) map[string]any {
	return map[string]any{"type": "text", "text": text}
}

// CoreGet/CorePost issue the underlying API call with the caller's key.
func (s *Server) coreDo(key, method, path string, body any) ([]map[string]any, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rdr = strings.NewReader(string(b))
	}
	req, err := http.NewRequest(method, s.coreBase+path, rdr)
	if err != nil {
		return nil, err
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if s.idemHook != "" {
		req.Header.Set("Idempotency-Key", s.idemHook)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("core unreachable: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("core %d: %s", resp.StatusCode, string(raw))
	}
	// Pretty JSON as text content — the agent-facing rendering.
	var pretty map[string]any
	if json.Unmarshal(raw, &pretty) == nil {
		if b, err := json.MarshalIndent(pretty, "", "  "); err == nil {
			return []map[string]any{TextContent(string(b))}, nil
		}
	}
	return []map[string]any{TextContent(string(raw))}, nil
}

// ServeStdio runs the same JSON-RPC dispatcher over newline-delimited
// stdin/stdout — the classic local-agent transport (a host process
// spawns gvos-mcp and pipes JSON-RPC lines). One line = one request;
// one line = one response; EOF ends the loop. Errors are logged to
// stderr (stdout stays protocol-clean).
func (s *Server) ServeStdio(in io.Reader, out io.Writer) {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	enc := json.NewEncoder(out)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var req jsonRPC
		if err := json.Unmarshal(line, &req); err != nil {
			_ = enc.Encode(rpcResponse{JSONRPC: "2.0", Error: &rpcError{Code: -32700, Message: "parse error"}})
			continue
		}
		s.serveRPC(req, func(r rpcResponse) {
			_ = enc.Encode(r)
		})
	}
	if err := sc.Err(); err != nil {
		fmt.Fprintf(os.Stderr, "mcp stdio: %v\n", err)
	}
}

// serveRPC dispatches one parsed request and hands the response to
// the transport writer (HTTP writes directly; stdio encodes a line).
func (s *Server) serveRPC(req jsonRPC, write func(rpcResponse)) {
	switch req.Method {
	case "initialize":
		write(rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{
			"protocolVersion": "2025-06-18",
			"serverInfo":      map[string]any{"name": "gvos-mcp", "version": "1.0.0"},
			"capabilities":    map[string]any{"tools": map[string]any{}},
		}})
	case "tools/list":
		tools := make([]map[string]any, 0, len(s.tools))
		for _, t := range s.tools {
			tools = append(tools, map[string]any{
				"name": t.Name, "description": t.Description, "inputSchema": t.InputSchema,
			})
		}
		write(rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{"tools": tools}})
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
			Meta      struct {
				GvosKey string `json:"gvos_key"`
			} `json:"_meta"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			write(rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32602, Message: "bad params"}})
			return
		}
		t, ok := s.tools[p.Name]
		if !ok {
			write(rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32602, Message: "unknown tool " + p.Name}})
			return
		}
		content, err := t.Call(p.Meta.GvosKey, p.Arguments)
		if err != nil {
			write(rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{
				"content": []map[string]any{{"type": "text", "text": err.Error()}},
				"isError": true,
			}})
			return
		}
		write(rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{"content": content}})
	default:
		write(rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32601, Message: "method not found"}})
	}
}
