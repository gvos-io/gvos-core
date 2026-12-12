package gateway

import "testing"

// TestBreakerDoesNotTripOnCalleeAndCallerOutcomes: the breaker exists
// to spot a bad CARRIER. A call nobody picked up (480), a caller that
// hung up first (487), a phone that was busy everywhere (600) or a
// callee that declined (603) say nothing about the gateway. They used
// to count as failures, and five of them in a row — routine in any
// outbound campaign with a modest answer rate — took a healthy gateway
// out of the route set.
func TestBreakerDoesNotTripOnCalleeAndCallerOutcomes(t *testing.T) {
	for _, code := range []int{480, 487, 600, 603, 404, 486} {
		b := NewBreaker(BreakerConfig{ConsecutiveFailures: 5, WindowSeconds: 120, WindowMinCalls: 10, FailureRate: 0.5, CooldownS: 300, CooldownMaxS: 3600}, nil)
		for i := 0; i < 20; i++ {
			b.Observe("gw-a", code, false, "")
		}
		if v := b.View("gw-a"); v.State != BreakerHealthy {
			t.Errorf("20 calls ending in %d put the gateway %s (consecutive=%d window=%d/%d)",
				code, v.State, v.Consecutive, v.WindowFail, v.WindowTotal)
		}
	}
}

// TestBreakerTripsOnCarrierFailures: the outcomes that ARE the
// carrier's doing still trip it — a gateway-side rejection, a server
// error, and no response at all.
func TestBreakerTripsOnCarrierFailures(t *testing.T) {
	for _, code := range []int{403, 429, 500, 502, 503, 504, 0} {
		b := NewBreaker(BreakerConfig{ConsecutiveFailures: 5, WindowSeconds: 120, WindowMinCalls: 10, FailureRate: 0.5, CooldownS: 300, CooldownMaxS: 3600}, nil)
		var changed bool
		for i := 0; i < 5; i++ {
			_, _, changed = b.Observe("gw-a", code, false, "")
		}
		if !changed || b.View("gw-a").State != BreakerTripped {
			t.Errorf("5 calls ending in %d left the gateway %s, want tripped", code, b.View("gw-a").State)
		}
	}
}

// TestBreakerStreakNotBrokenByIgnoredOutcomes: an ignored outcome is
// not evidence of health either — it must not reset a failure streak.
func TestBreakerStreakNotBrokenByIgnoredOutcomes(t *testing.T) {
	b := NewBreaker(BreakerConfig{ConsecutiveFailures: 3, WindowSeconds: 120, WindowMinCalls: 10, FailureRate: 0.5, CooldownS: 300, CooldownMaxS: 3600}, nil)
	b.Observe("gw-a", 503, false, "")
	b.Observe("gw-a", 487, false, "") // caller hung up: no evidence
	b.Observe("gw-a", 503, false, "")
	b.Observe("gw-a", 480, false, "") // callee did not pick up: no evidence
	if v := b.View("gw-a"); v.Consecutive != 2 || v.WindowTotal != 2 {
		t.Errorf("ignored outcomes were sampled: consecutive=%d window=%d/%d, want 2 and 2",
			v.Consecutive, v.WindowTotal, v.WindowFail)
	}
	if _, _, changed := b.Observe("gw-a", 503, false, ""); !changed {
		t.Error("third carrier failure in a row (ignoring the two no-evidence calls) did not trip")
	}
}
