// gvos-mcp: the MCP face for AI agents (MCP-1/2, docs/mcp-interface-design.md).
// JSON-RPC over HTTP POST (streamable-HTTP transport, default) or line-
// delimited JSON-RPC over stdin/stdout (-stdio, the local-agent transport:
// a host process spawns us and pipes lines). The agent host passes the
// gvos Bearer key per tool call in _meta.gvos_key — this process holds NO
// credentials and NO business logic (every tool is a thin projection onto
// the core API).
//
//	GVOS_MCP_LISTEN   :8090
//	GVOS_CORE_URL     http://127.0.0.1:8080 (the core HTTP face)
package main

import (
	"flag"
	"log"
	"net/http"
	"os"

	"github.com/gvos-io/gvos-core/internal/mcp"
)

func main() {
	stdio := flag.Bool("stdio", false, "serve line-delimited JSON-RPC on stdin/stdout instead of HTTP")
	flag.Parse()

	listen := os.Getenv("GVOS_MCP_LISTEN")
	if listen == "" {
		listen = ":8090"
	}
	coreURL := os.Getenv("GVOS_CORE_URL")
	if coreURL == "" {
		coreURL = "http://127.0.0.1:8080"
	}
	s := mcp.New(coreURL, nil)
	s.SetTools(append(append(mcp.DefaultTools(s), mcp.WriteTools(s)...), mcp.MoneyTools(s)...))

	if *stdio {
		log.SetOutput(os.Stderr) // stdout stays protocol-clean
		s.ServeStdio(os.Stdin, os.Stdout)
		return
	}
	log.Printf("gvos-mcp listening on %s (core=%s)", listen, coreURL)
	log.Fatal(http.ListenAndServe(listen, s))
}
