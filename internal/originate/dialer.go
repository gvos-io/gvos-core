// Package originate is the outboard UAC dialer (M11 F1 edge side,
// design option B): consumes gvos.call.originate and issues the SIP
// signaling the edge (Kamailio) routes and bills through the normal
// faces. The dialer is pure SIP signaling — it never talks to core's
// HTTP plane, and billing/settlement ride the INVITEs the edge sees.
//
// Two flows:
//   - single leg (to_agent set, AI outbound): INVITE the dialed party;
//     media routes to the media agent at the edge (destination type
//     media_agent, did-inbound-design.md).
//   - two legs (RFC 3725 flow I): INVITE caller (no SDP) → 200
//     (offer) → INVITE callee (offer) → 200 (answer) → ACK callee →
//     ACK caller (answer) — media flows caller↔callee anchored at
//     rtpengine; the controller shuttles opaque SDP blobs only.
package originate

import (
	"encoding/json"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/gvos-io/gvos-core/internal/shared/events"
	"github.com/gvos-io/gvos-core/internal/sipuac"
)

// Options configures one dialer.
type Options struct {
	NATSURL      string // GVOS_ORIG_NATS_URL
	SIPAddr      string // edge (Kamailio) host:port — GVOS_ORIG_SIP_ADDR
	SIPLocalHost string // announced Via/Contact host — GVOS_ORIG_SIP_HOST
	SIPLocalPort int    // GVOS_ORIG_SIP_PORT
	Realm        string // SIP domain — GVOS_ORIG_REALM
}

// dialer tracks live calls keyed by the origination resource id, which
// is the SIP Call-ID of leg A; leg B uses the same id with a "-b"
// suffix, so the edge bills it as its own call.
type dialer struct {
	opts Options
	c    *sipuac.Client

	mu   sync.Mutex
	live map[string]*liveCall
	// cancelled remembers a cancel for a call that is not live: either
	// it overtook its own dial (still queued behind it), or it is stale.
	cancelled map[string]time.Time
}

// leg is one INVITE and how far it got.
type leg struct {
	h     *sipuac.InviteHandle
	resp  sipuac.Response // the 2xx, once received
	acked bool
	done  bool // released by the cancel path — never released there twice
}

type liveCall struct {
	callID    string
	maxDur    time.Duration
	deadline  *time.Timer
	a, b      leg
	cancelled bool
}

// Start wires the NATS subscriptions and returns a stop func.
func Start(opts Options) (stop func(), err error) {
	if opts.SIPAddr == "" {
		return nil, fmt.Errorf("originate: GVOS_ORIG_SIP_ADDR required")
	}
	c, err := sipuac.NewClient(sipuac.Options{
		LocalHost: opts.SIPLocalHost, LocalPort: opts.SIPLocalPort,
		RemoteAddr: opts.SIPAddr, Realm: opts.Realm,
	})
	if err != nil {
		return nil, err
	}
	d := &dialer{opts: opts, c: c, live: map[string]*liveCall{}}

	nc, err := events.New(opts.NATSURL)
	if err != nil {
		c.Close()
		return nil, fmt.Errorf("originate: nats connect: %w", err)
	}
	// Durable queue: multiple dialer instances share the workload and
	// a down dialer holds instructions in the stream instead of
	// dropping them.
	cons, err := nc.NewDurableConsumer("originate", events.SubjectCallOriginate, func(data []byte) error {
		d.handle(data)
		return nil
	}, 4)
	if err != nil {
		c.Close()
		return nil, fmt.Errorf("originate: consumer: %w", err)
	}
	// Core teardown (admin DELETE on an answered call) must reach the
	// legs even when the edge event is missed — broadcast fan-out.
	_ = nc.Subscribe(events.SubjectCallTeardown, func(data []byte) {
		var t struct {
			CallID string `json:"call_id"`
		}
		if json.Unmarshal(data, &t) == nil && t.CallID != "" {
			d.hangup(t.CallID)
		}
	})
	log.Printf("originate dialer up: sip=%s nats=%s", opts.SIPAddr, opts.NATSURL)
	return func() {
		cons.Stop()
		c.Close()
		nc.Close()
	}, nil
}

// instruction is one gvos.call.originate payload.
type instruction struct {
	Op           string `json:"op"`
	CallID       string `json:"call_id"`
	Caller       string `json:"caller"`
	Callee       string `json:"callee"`
	ToAgent      string `json:"to_agent"`
	AccountID    string `json:"account_id"`
	MaxDurationS int    `json:"max_duration_s"`
}

func (d *dialer) handle(msg []byte) {
	var in instruction
	if err := json.Unmarshal(msg, &in); err != nil || in.CallID == "" {
		log.Printf("originate: bad payload: %v", err)
		return
	}
	if in.Op == "cancel" {
		d.hangup(in.CallID)
		return
	}
	// The call is live BEFORE any packet goes out, and in the same
	// critical section as the look for a cancel that got here first.
	// The consumer runs instructions on several workers, so a cancel
	// can overtake its own dial: that one is honoured here, and every
	// later one finds the call live.
	d.mu.Lock()
	if d.live == nil {
		d.live = map[string]*liveCall{}
	}
	if d.cancelled == nil {
		d.cancelled = map[string]time.Time{}
	}
	if _, gone := d.cancelled[in.CallID]; gone {
		delete(d.cancelled, in.CallID)
		d.mu.Unlock()
		log.Printf("originate %s: cancelled before it was dialled", in.CallID)
		return
	}
	lc := &liveCall{callID: in.CallID, maxDur: time.Duration(in.MaxDurationS) * time.Second}
	d.live[in.CallID] = lc
	d.mu.Unlock()

	if in.ToAgent != "" && in.Callee == "" {
		go d.singleLeg(lc, in)
		return
	}
	go d.twoLegs(lc, in)
}

// legUp records a handle the moment its INVITE is out and reports
// whether the call is still wanted. A cancel that landed while the
// INVITE was being sent found no handle to release; it catches up here.
func (d *dialer) legUp(lc *liveCall, lg *leg, h *sipuac.InviteHandle) bool {
	d.mu.Lock()
	lg.h = h
	d.armDeadline(lc)
	cancelled := lc.cancelled
	d.mu.Unlock()
	if cancelled {
		d.releaseLive(lc)
		return false
	}
	return true
}

// armDeadline starts the max-duration timer. Caller holds d.mu.
func (d *dialer) armDeadline(lc *liveCall) {
	if lc.maxDur > 0 && lc.deadline == nil {
		lc.deadline = time.AfterFunc(lc.maxDur, func() { d.hangup(lc.callID) })
	}
}

// retire forgets a call whose INVITE could not even be sent.
func (d *dialer) retire(callID string) {
	d.mu.Lock()
	delete(d.live, callID)
	d.mu.Unlock()
}

// releaseLive tears a cancelled call's legs down, each one exactly
// once on this path — whichever side gets there first, the cancel
// path or the dial goroutine noticing the cancel between two of its
// own steps.
func (d *dialer) releaseLive(lc *liveCall) {
	d.mu.Lock()
	var a, b *sipuac.InviteHandle
	var aResp, bResp sipuac.Response
	if !lc.a.done && lc.a.h != nil {
		lc.a.done = true
		a, aResp = lc.a.h, lc.a.resp
	}
	if !lc.b.done && lc.b.h != nil {
		lc.b.done = true
		b, bResp = lc.b.h, lc.b.resp
	}
	aAcked, bAcked := lc.a.acked, lc.b.acked
	d.mu.Unlock()
	if a != nil {
		switch {
		case aAcked:
			_ = d.c.Bye(lc.callID)
		case aResp.Code >= 200:
			// Answered, never ACKed: confirm the dialog, then release it.
			// A CANCEL cannot take back a 2xx.
			_ = a.Ack(aResp, "")
			_ = d.c.Bye(lc.callID)
		default:
			_ = a.Cancel()
		}
	}
	if b != nil {
		switch {
		case bAcked:
			_ = d.c.Bye(lc.callID + "-b")
		case bResp.Code >= 200:
			_ = b.Ack(bResp, "")
			_ = d.c.Bye(lc.callID + "-b")
		default:
			_ = b.Cancel() // a pending INVITE takes a CANCEL, not a BYE
		}
	}
}

// hangup cancels pending INVITEs and BYEs established legs.
func (d *dialer) hangup(callID string) {
	d.mu.Lock()
	if d.live == nil {
		d.live = map[string]*liveCall{}
	}
	if d.cancelled == nil {
		d.cancelled = map[string]time.Time{}
	}
	lc, ok := d.live[callID]
	if !ok {
		d.cancelled[callID] = time.Now()
		d.pruneCancelledLocked()
		d.mu.Unlock()
		return
	}
	delete(d.live, callID)
	lc.cancelled = true
	if lc.deadline != nil {
		lc.deadline.Stop()
	}
	d.mu.Unlock()
	d.releaseLive(lc)
}

// cancelledMemory bounds how long a cancel for a call that is not live
// is remembered: long enough for the dial it overtook to arrive.
const (
	cancelledMemory     = time.Minute
	cancelledPruneAbove = 256
)

// pruneCancelledLocked drops expired cancels once the map grows.
// Caller holds d.mu.
func (d *dialer) pruneCancelledLocked() {
	if len(d.cancelled) < cancelledPruneAbove {
		return
	}
	cutoff := time.Now().Add(-cancelledMemory)
	for id, at := range d.cancelled {
		if at.Before(cutoff) {
			delete(d.cancelled, id)
		}
	}
}

// lateAnswer releases a leg whose INVITE was cancelled but answered
// anyway: the dialog exists on the far side, so it is confirmed and
// closed rather than left to time out there.
func (d *dialer) lateAnswer(h *sipuac.InviteHandle, r sipuac.Response, callID string) {
	_ = h.Ack(r, "")
	_ = d.c.Bye(callID)
}

// singleLeg dials one party (AI outbound): INVITE → 200 → ACK. The
// edge hooks the normal start/answer faces; max_duration tears down.
func (d *dialer) singleLeg(lc *liveCall, in instruction) {
	h, err := d.c.Invite(in.CallID, in.AccountID, in.Caller, "", 70)
	if err != nil {
		log.Printf("originate %s: invite: %v", in.CallID, err)
		d.retire(lc.callID)
		return
	}
	if !d.legUp(lc, &lc.a, h) {
		return
	}
	for {
		r, err := h.Response()
		if err != nil {
			d.hangup(lc.callID)
			return
		}
		if r.Code >= 200 && r.Code < 300 {
			d.mu.Lock()
			lc.a.resp = r
			cancelled, claimed := lc.cancelled, lc.a.done
			d.mu.Unlock()
			if cancelled {
				if claimed {
					d.lateAnswer(h, r, lc.callID)
				} else {
					d.releaseLive(lc)
				}
				return
			}
			_ = h.Ack(r, "")
			d.mu.Lock()
			lc.a.acked = true
			cancelled = lc.cancelled
			d.mu.Unlock()
			if cancelled {
				// The cancel path could not know this leg was about
				// to be confirmed.
				_ = d.c.Bye(lc.callID)
			}
			return // dialog established; teardown rides the edge
		}
		if r.Code >= 400 {
			d.hangup(lc.callID)
			return
		}
	}
}

// twoLegs runs RFC 3725 flow I.
func (d *dialer) twoLegs(lc *liveCall, in instruction) {
	// Leg A: INVITE with no SDP — the answer carries the offer.
	ha, err := d.c.Invite(in.CallID, in.AccountID, in.Caller, "", 70)
	if err != nil {
		log.Printf("originate %s: invite a: %v", in.CallID, err)
		d.retire(lc.callID)
		return
	}
	if !d.legUp(lc, &lc.a, ha) {
		return
	}
	var offer string
	for {
		r, rerr := ha.Response()
		if rerr != nil {
			d.hangup(lc.callID)
			return
		}
		if r.Code >= 200 && r.Code < 300 {
			d.mu.Lock()
			lc.a.resp = r
			cancelled, claimed := lc.cancelled, lc.a.done
			d.mu.Unlock()
			if cancelled {
				if claimed {
					d.lateAnswer(ha, r, lc.callID)
				} else {
					d.releaseLive(lc)
				}
				return
			}
			offer = r.Body
			break // A answered; ACK deferred until B's answer (flow I)
		}
		if r.Code >= 400 {
			log.Printf("originate %s: leg a failed: %d %s", in.CallID, r.Code, r.Reason)
			d.hangup(lc.callID)
			return
		}
		// provisional: keep waiting
	}

	// Leg B: INVITE with A's offer as the offer.
	hb, err := d.c.Invite(in.CallID+"-b", in.AccountID, in.Callee, offer, 70)
	if err != nil {
		log.Printf("originate %s: invite b: %v", in.CallID, err)
		d.hangup(lc.callID)
		return
	}
	if !d.legUp(lc, &lc.b, hb) {
		return
	}
	for {
		r, rerr := hb.Response()
		if rerr != nil {
			d.hangup(lc.callID)
			return
		}
		if r.Code >= 200 && r.Code < 300 {
			d.mu.Lock()
			lc.b.resp = r
			cancelled, claimed := lc.cancelled, lc.b.done
			d.mu.Unlock()
			if cancelled {
				// Answered after the cancel. Releasing it is not
				// bridging it: leg A is already down.
				if claimed {
					d.lateAnswer(hb, r, lc.callID+"-b")
				} else {
					d.releaseLive(lc)
				}
				return
			}
			// Answer received: ACK B (no SDP — B's 200 answered our
			// offer), then ACK A carrying B's answer (flow I steps 5/6).
			// Each ACK carries its OWN leg's To-tag: a UAS matches an
			// ACK to its 2xx by it, and so does the BYE that follows.
			_ = hb.Ack(r, "")
			d.mu.Lock()
			lc.b.acked = true
			cancelled = lc.cancelled
			aResp := lc.a.resp
			d.mu.Unlock()
			if cancelled {
				d.releaseLive(lc)
				return
			}
			_ = ha.Ack(aResp, r.Body)
			d.mu.Lock()
			lc.a.acked = true
			cancelled = lc.cancelled
			d.mu.Unlock()
			if cancelled {
				d.releaseLive(lc)
			}
			return // bridged; teardown rides the edge / max duration
		}
		if r.Code >= 400 {
			log.Printf("originate %s: leg b failed: %d %s — hanging up a", in.CallID, r.Code, r.Reason)
			d.hangup(lc.callID)
			return
		}
	}
}
