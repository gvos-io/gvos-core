// What the settlement hook feeds the gateway breaker.
//
// The edge labels EVERY call that never connected "no-answer" — a
// carrier that rejects each INVITE with 503 included. The hook used to
// skip that label wholesale, so gateway failures on unanswered calls
// never reached the breaker: a dead carrier kept its route priority
// forever, which is exactly what the breaker exists to prevent.
package api

import (
	"fmt"
	"testing"

	"github.com/gvos-io/gvos-core/internal/callcore"
)

func TestBreakerSeesCarrierFailuresOnUnansweredCalls(t *testing.T) {
	for _, code := range []int{403, 429, 500, 502, 503, 504, 0} {
		s := NewServer()
		for i := 0; i < 5; i++ {
			s.observeBreaker(&callcore.CDR{CallID: fmt.Sprintf("c%d", i), GatewayID: "gw-dead", SIPCode: code, Release: "no-answer"})
		}
		if !s.gwBreaker.TrippedOut("gw-dead") {
			t.Errorf("a gateway whose INVITEs end in %d is still routed: 5 in a row did not trip it", code)
		}
	}
}

// TestBreakerIgnoresNoAnswerOnAHealthyGateway: the common shape of an
// outbound campaign. None of it is the carrier's doing.
func TestBreakerIgnoresNoAnswerOnAHealthyGateway(t *testing.T) {
	s := NewServer()
	for i := 0; i < 20; i++ {
		s.observeBreaker(&callcore.CDR{CallID: fmt.Sprintf("a%d", i), GatewayID: "gw-ok", SIPCode: 487, Release: "no-answer"}) // caller hung up
		s.observeBreaker(&callcore.CDR{CallID: fmt.Sprintf("b%d", i), GatewayID: "gw-ok", SIPCode: 408, Release: "no-answer"}) // rang out
		s.observeBreaker(&callcore.CDR{CallID: fmt.Sprintf("c%d", i), GatewayID: "gw-ok", SIPCode: 480, Release: "no-answer"}) // unavailable
		s.observeBreaker(&callcore.CDR{CallID: fmt.Sprintf("d%d", i), GatewayID: "gw-ok", SIPCode: 486, Release: "no-answer"}) // busy
		s.observeBreaker(&callcore.CDR{CallID: fmt.Sprintf("e%d", i), GatewayID: "gw-ok", SIPCode: 200, Release: "normal", Duration: 30})
	}
	if s.gwBreaker.TrippedOut("gw-ok") {
		t.Fatal("a gateway carrying a healthy traffic mix was tripped by no-answer outcomes")
	}
	// Core-side endings of live calls are not carrier failures either.
	for i := 0; i < 5; i++ {
		s.observeBreaker(&callcore.CDR{CallID: fmt.Sprintf("z%d", i), GatewayID: "gw-ok", SIPCode: 200, Duration: 600, Release: "zombie-timeout"})
	}
	if s.gwBreaker.TrippedOut("gw-ok") {
		t.Fatal("lost-BYE sweeps tripped the gateway")
	}
}
