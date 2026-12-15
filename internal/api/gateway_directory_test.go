// The gateway broadcast has two kinds of consumer with different needs:
// the signaling edge routes by the LCR-ordered route set (tripped
// gateways left out), while every core replica — the publisher
// included, it subscribes to its own broadcasts — owns the gateway
// CONFIGURATION: the full admin set with the priorities as configured.
// Both used to be handed the route set. So on every broadcast a tripped
// gateway left the directory for good (it could never be probed or
// unlocked: the unlock face could not even find it), and the admin's
// priorities were overwritten by the LCR rank.
package api

import (
	"slices"
	"testing"

	"github.com/gvos-io/gvos-core/internal/customerdomain/gateway"
	"github.com/gvos-io/gvos-core/internal/shared/events"
)

// newestGatewayPayload returns the newest gateway cfg.reload body the
// way a subscriber decodes it. It closes the publisher, so a test that
// still needs to publish installs a fresh one afterwards.
func newestGatewayPayload(t *testing.T, s *Server, cap *capturePoster) map[string]any {
	t.Helper()
	flush(s)
	subjects, bodies := cap.snapshot()
	for i := len(subjects) - 1; i >= 0; i-- {
		if subjects[i] == events.SubjectCfgReload && bodies[i]["entity"] == "gateway" {
			return bodies[i]
		}
	}
	t.Fatal("no gateway broadcast was published")
	return nil
}

func gatewayIDs(v any) []string {
	list, _ := v.([]any)
	var out []string
	for _, g := range list {
		if m, ok := g.(map[string]any); ok {
			if id, ok := m["id"].(string); ok {
				out = append(out, id)
			}
		}
	}
	return out
}

func directoryGateway(s *Server, id string) *gateway.Gateway {
	for _, g := range s.gws.Gateways() {
		if g.ID == id {
			gw := g
			return &gw
		}
	}
	return nil
}

func TestGatewayBroadcastKeepsTheDirectory(t *testing.T) {
	s := NewServer()
	cap := &capturePoster{}
	s.evgw.events = events.NewWithPoster(cap)
	s.gws.Reload([]gateway.Gateway{
		{ID: "gw-dead", Name: "dead", SipAddr: "dead:5060", Protocol: "udp", Priority: 1, Weight: 100, Enabled: true},
		{ID: "gw-live", Name: "live", SipAddr: "live:5060", Protocol: "udp", Priority: 7, Weight: 100, Enabled: true},
	})

	// gw-dead trips: the transition rebroadcasts the route set.
	for i := 0; i < 5; i++ {
		s.gwBreaker.Observe("gw-dead", 503, false, "")
	}
	payload := newestGatewayPayload(t, s, cap)

	// The edge's view: the tripped gateway is out of the route set.
	route := gatewayIDs(payload["gateways"])
	if slices.Contains(route, "gw-dead") || !slices.Contains(route, "gw-live") {
		t.Fatalf("route set = %v, want gw-live only", route)
	}
	// Every core replica applies the same payload.
	if err := s.gatewayApply(payload); err != nil {
		t.Fatal(err)
	}
	// The directory still owns both gateways, priorities as configured.
	for _, want := range []gateway.Gateway{{ID: "gw-dead", Priority: 1}, {ID: "gw-live", Priority: 7}} {
		got := directoryGateway(s, want.ID)
		if got == nil {
			t.Fatalf("gateway %s left the directory on a route-set broadcast (route set %v)", want.ID, route)
		}
		if got.Priority != want.Priority {
			t.Errorf("gateway %s priority = %d in the directory, want the configured %d (the LCR rank overwrote it)", want.ID, got.Priority, want.Priority)
		}
	}

	// …so the gateway can still be found and unlocked, and comes back.
	cap2 := &capturePoster{}
	s.evgw.events = events.NewWithPoster(cap2)
	if _, _, changed := s.gwBreaker.Unlock("gw-dead"); !changed {
		t.Fatal("precondition: gw-dead is not tripped")
	}
	s.emitGatewaySet()
	payload = newestGatewayPayload(t, s, cap2)
	if err := s.gatewayApply(payload); err != nil {
		t.Fatal(err)
	}
	if route := gatewayIDs(payload["gateways"]); !slices.Contains(route, "gw-dead") {
		t.Errorf("unlocked gateway did not return to the route set: %v", route)
	}
	if n := s.gws.Count(); n != 2 {
		t.Errorf("directory holds %d gateways after a trip/unlock cycle, want 2", n)
	}
}

// TestGatewayApplyWithoutDirectoryFallsBack: a payload from an older
// publisher carries only "gateways"; it is applied as before.
func TestGatewayApplyWithoutDirectoryFallsBack(t *testing.T) {
	s := NewServer()
	if err := s.gatewayApply(map[string]any{
		"entity": "gateway",
		"gateways": []map[string]any{
			{"id": "z", "name": "z", "sip_addr": "z:5060"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if s.gws.Count() != 1 {
		t.Fatalf("apply left count=%d", s.gws.Count())
	}
}
