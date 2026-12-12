// Packet-level behaviour of the dialer's two-leg flow and its cancel
// path, against the mock SIP server over real UDP.
//
// The original defects:
//   - leg A's ACK carried leg B's To-tag. A UAS matches an ACK to its
//     own 2xx by that tag: the ACK did not match, and the dialog the
//     client registered for leg A held the wrong remote tag, so a later
//     BYE on leg A did not match either.
//   - a cancel that overtook its own dial (consumer workers run the
//     instructions concurrently) found nothing live and did nothing;
//     the dial then went out and rang on.
//   - tearing down "A answered, B ringing" sent leg B a BYE — no
//     dialog exists for a pending INVITE, so nothing went out and B
//     kept ringing — and sent the answered leg A a CANCEL. When B
//     finally answered, the dial goroutine bridged it anyway: leg B
//     was established and billed under a call the API had cancelled.
package originate

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func ackTag(ack string) string {
	i := strings.Index(ack, "To: <")
	if i < 0 {
		return ""
	}
	line := ack[i:]
	if j := strings.Index(line, "\n"); j >= 0 {
		line = line[:j]
	}
	if k := strings.Index(line, "tag="); k >= 0 {
		return strings.TrimRight(line[k+4:], ">")
	}
	return ""
}

func TestDialerTwoLegsAckEachLegWithItsOwnTag(t *testing.T) {
	m := newMock(t, func(raw string) []string {
		if !strings.HasPrefix(raw, "INVITE ") {
			return nil
		}
		if strings.Contains(raw, "v=0") { // leg B carries leg A's offer
			return []string{ok200("two-2-b", "peerb", "v=0\r\nm=audio 6000 RTP/AVP 0")}
		}
		return []string{ok200("two-2", "peera", "v=0\r\nm=audio 5000 RTP/AVP 0")}
	})
	d := &dialer{c: newClient(t, m), live: map[string]*liveCall{}}
	d.handle(instr("two-2", "13800001234", "13900005678", ""))

	waitUntil(t, func() bool { return len(m.ForCall("ACK ", "two-2")) >= 1 && len(m.ForCall("ACK ", "two-2-b")) >= 1 }, "both ACKs")
	if acks := m.ForCall("ACK ", "two-2"); len(acks) != 1 || ackTag(acks[0]) != "peera" {
		t.Errorf("leg A's ACK carries tag %q, want leg A's own tag \"peera\"", ackTag(acks[0]))
	}
	if acks := m.ForCall("ACK ", "two-2-b"); len(acks) != 1 || ackTag(acks[0]) != "peerb" {
		t.Errorf("leg B's ACK carries tag %q, want \"peerb\"", ackTag(acks[0]))
	}
	// With the right remote tag on record, the BYE on leg A matches the
	// dialog the UAS created.
	d.hangup("two-2")
	waitUntil(t, func() bool { return len(m.ForCall("BYE ", "two-2")) >= 1 }, "BYE on leg A")
	bye := m.ForCall("BYE ", "two-2")[0]
	if !strings.Contains(bye, "tag=peera") {
		t.Errorf("leg A's BYE carries the wrong remote tag:\n%s", bye)
	}
}

// TestDialerCancelOvertakingItsDial: the consumer runs instructions on
// several workers, so a cancel can be picked up before (or while) its
// own dial is. The call must not go out.
func TestDialerCancelOvertakingItsDial(t *testing.T) {
	m := newMock(t, func(raw string) []string { return nil }) // ring forever
	d := &dialer{c: newClient(t, m), live: map[string]*liveCall{}}
	d.handle([]byte(`{"op":"cancel","call_id":"early-1"}`))
	d.handle(instr("early-1", "13800001234", "13900005678", ""))
	time.Sleep(300 * time.Millisecond)
	if n := m.Seen("INVITE "); n != 0 {
		t.Errorf("%d INVITEs went out for a call whose cancel was picked up first", n)
	}
	d.mu.Lock()
	live := len(d.live)
	d.mu.Unlock()
	if live != 0 {
		t.Errorf("%d live calls left behind by a cancelled dial", live)
	}
}

func TestDialerCancelWhileSecondLegRingsReleasesBothLegs(t *testing.T) {
	var answerB atomic.Bool
	m := newMock(t, func(raw string) []string {
		switch {
		case strings.HasPrefix(raw, "INVITE "):
			if strings.Contains(raw, "v=0") { // leg B
				if answerB.Load() {
					return []string{ok200("ring-1-b", "peerb", "v=0\r\nm=audio 6000 RTP/AVP 0")}
				}
				return nil // rings until the test lets it answer
			}
			// Leg A answers at once.
			return []string{ok200("ring-1", "peera", "v=0\r\nm=audio 5000 RTP/AVP 0")}
		case strings.HasPrefix(raw, "CANCEL "):
			return nil // B's INVITE stays pending: a late 2xx can still land
		}
		return nil
	})
	d := &dialer{c: newClient(t, m), live: map[string]*liveCall{}}
	d.handle(instr("ring-1", "13800001234", "13900005678", ""))
	waitUntil(t, func() bool { return m.Seen("INVITE ") >= 2 }, "leg B INVITE out")

	d.handle([]byte(`{"op":"cancel","call_id":"ring-1"}`))
	// Leg B is a pending INVITE: CANCEL. Leg A has answered and was
	// never ACKed: confirm the dialog, then release it.
	waitUntil(t, func() bool { return len(m.ForCall("CANCEL ", "ring-1-b")) >= 1 }, "CANCEL on leg B")
	waitUntil(t, func() bool { return len(m.ForCall("BYE ", "ring-1")) >= 1 }, "BYE on leg A")
	if n := len(m.ForCall("CANCEL ", "ring-1")); n != 0 {
		t.Errorf("%d CANCELs on the answered leg A — a 2xx cannot be cancelled this way", n)
	}
	acksA := len(m.ForCall("ACK ", "ring-1"))

	// The cancelled leg answers anyway (a late 2xx): it must be
	// released, not bridged.
	answerB.Store(true)
	waitUntil(t, func() bool { return len(m.ForCall("BYE ", "ring-1-b")) >= 1 }, "BYE on the late-answering leg B")
	time.Sleep(200 * time.Millisecond)
	if n := len(m.ForCall("ACK ", "ring-1")); n != acksA {
		t.Errorf("leg A was ACKed again (%d -> %d): the dial goroutine bridged a cancelled call", acksA, n)
	}
	// No further dialog was opened (retransmissions of leg B's own
	// INVITE are transport, not a new call).
	for _, inv := range m.Invites() {
		if !strings.Contains(inv, "Call-ID: ring-1\n") && !strings.Contains(inv, "Call-ID: ring-1-b\n") {
			t.Errorf("INVITE for a dialog that is not one of the call's legs:\n%s", inv)
		}
	}
}
