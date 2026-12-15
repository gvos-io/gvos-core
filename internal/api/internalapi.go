// The /v1/internal machine-to-machine edge plane: the snapshot
// endpoints the Kamailio poller reads (IP allowlist, LCR gateway
// directory) and the ADR-0002 registration-lookup fallback. Auth is
// the shared internal token (GVOS_INTERNAL_TOKEN) — deliberately not
// the bearer admin surface, so the SIP edge can poll it with a plain
// http_connect.
package api

import (
	"fmt"
	"hash/fnv"
	"net/http"
	"os"

	"github.com/gvos-io/gvos-core/internal/customerdomain/ipallow"
)

// handleIPAllowSnapshot serves the allowlist to the Kamailio edge on
// GET /v1/internal/ipallow-snapshot. Auth is a lightweight shared
// secret (X-GVOS-Internal header, GVOS_INTERNAL_TOKEN env) — this is
// the machine-to-machine control plane, not the admin API; it must
// stay token-free of the bearer admin surface so the SIP edge can
// poll it with a plain http_connect. Version is a content hash: the
// poller skips the full body unless the version changed.
func (s *Server) handleIPAllowSnapshot(w http.ResponseWriter, r *http.Request) {
	if os.Getenv("GVOS_INTERNAL_TOKEN") == "" {
		// No token configured: internal endpoint disabled rather than
		// open — the SIP edge falls back to its last-known ruleset.
		httpError(w, 503, "internal snapshot disabled (GVOS_INTERNAL_TOKEN unset)")
		return
	}
	if !internalTokenOK(r) {
		httpError(w, 401, "bad internal token")
		return
	}
	if r.Method != http.MethodGet {
		httpError(w, 405, "GET required")
		return
	}
	rules := s.ipallow.Rules()
	// Stable version: hash of the (id, cidr, action) set.
	h := fnv.New64a()
	// Pre-joined CIDR lists: the Kamailio poller feeds them straight
	// into is_in_subnet (its jansson path notation cannot index arrays
	// with dynamic variables, so the edge cannot rebuild the lists
	// itself — hand it the finished strings).
	var allows, denies string
	for _, ru := range rules {
		fmt.Fprintf(h, "%s|%s|%s\n", ru.ID, ru.CIDR, ru.Action)
		if ru.Action == ipallow.Deny {
			denies += ru.CIDR + ","
		} else {
			allows += ru.CIDR + ","
		}
	}
	writeJSON(w, 200, map[string]any{
		"version":     fmt.Sprintf("%016x", h.Sum64()),
		"count":       len(rules),
		"rules":       rules,
		"allow_cidrs": allows,
		"deny_cidrs":  denies,
	})
}

// handleGatewaySnapshot serves the LCR-ordered gateway directory to
// the Kamailio edge on GET /v1/internal/gateway-snapshot. Same
// internal-token gate as ipallow-snapshot. Kamailio polls this on a
// short timer so a restart does not wait for the next NATS
// rebroadcast (bench N-3 empty-gw 503 window).
func (s *Server) handleGatewaySnapshot(w http.ResponseWriter, r *http.Request) {
	if os.Getenv("GVOS_INTERNAL_TOKEN") == "" {
		httpError(w, 503, "internal snapshot disabled (GVOS_INTERNAL_TOKEN unset)")
		return
	}
	if !internalTokenOK(r) {
		httpError(w, 401, "bad internal token")
		return
	}
	if r.Method != http.MethodGet {
		httpError(w, 405, "GET required")
		return
	}
	gws := s.lcrGateways()
	h := fnv.New64a()
	for _, g := range gws {
		fmt.Fprintf(h, "%s|%s|%d|%v\n", g.ID, g.SipAddr, g.Priority, g.Enabled)
	}
	writeJSON(w, 200, map[string]any{
		"version":  fmt.Sprintf("%016x", h.Sum64()),
		"count":    len(gws),
		"gateways": gws,
	})
}

// handleRegLookup serves GET /v1/internal/reg-lookup?user= — the
// ADR-0002 fallback: after a signaling node loses its local usrloc
// (restart/drift), it asks here before 404-ing the caller. Local
// mirror first, the Redis persistence bridges a restarted control
// plane. Guarded like the snapshot endpoint (internal token).
func (s *Server) handleRegLookup(w http.ResponseWriter, r *http.Request) {
	if os.Getenv("GVOS_INTERNAL_TOKEN") == "" {
		httpError(w, 503, "internal endpoints disabled (GVOS_INTERNAL_TOKEN unset)")
		return
	}
	if !internalTokenOK(r) {
		httpError(w, 401, "bad internal token")
		return
	}
	user := r.URL.Query().Get("user")
	if user == "" {
		httpError(w, 400, "user required")
		return
	}
	e, ok := s.regs.LookupUser(r.Context(), user)
	if !ok {
		httpError(w, 404, "no registration for "+user)
		return
	}
	writeJSON(w, 200, e)
}
