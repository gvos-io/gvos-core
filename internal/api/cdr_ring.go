// cdrRing: the bounded in-memory recent-CDR store (Server god-object
// split, round 5). Encapsulates the ring, its mutex and the tenant
// CDR-stream taps fed from the write path. Every method is a former
// Server critical section moved verbatim — same lock, same order,
// same contents. The fan-out targets (webhook dispatcher, tenant
// owner resolution) are reached through the srv reference injected
// at construction and read at call time.
package api

import (
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/gvos-io/gvos-core/internal/callcore"
	"github.com/gvos-io/gvos-core/internal/webhook"
)

// maxInMemoryCDRs caps the recent-CDR ring: the CDR list API is a
// "what just happened" view, PG is the history authority. The cap
// bounds the memory a long-lived replica burns (the U1 drill
// accumulated 19k rows in-memory for nothing).
const maxInMemoryCDRs = 10000

// cdrRing holds the recent-CDR ring and the tenant CDR stream taps
// (Phase D): per-connection subscribers of /v1/tenant/cdr-stream,
// fed from storeCdr. Non-blocking drops.
type cdrRing struct {
	mu   sync.Mutex // guards rows (NATS responders append concurrently with HTTP reads)
	rows []*callcore.CDR

	tapsMu sync.Mutex
	taps   []*cdrTap

	srv *Server // fan-out targets: evgw (webhook dispatcher + callOwners)
}

func newCDRRing(srv *Server) *cdrRing { return &cdrRing{srv: srv} }

// storeCdr appends into the bounded, lock-guarded ring. Callers run
// on both the HTTP face and the 16 NATS responder workers — the
// lock is what keeps handleCDRList/statsBody racing them safe.
// Interface-layer state on purpose (ADR-0007): the ring is shared
// with the CDR-list/stats/tenant-scan readers; appsvc calls in
// through the StoreCDR hook (Server.storeCdr is a thin delegate).
func (ring *cdrRing) storeCdr(cdr *callcore.CDR) {
	ring.mu.Lock()
	if len(ring.rows) >= maxInMemoryCDRs {
		// Drop from the head: copy the newest max-1 forward, then
		// overwrite the last slot. Steady-state cost is one memmove,
		// not a realloc.
		copy(ring.rows, ring.rows[1:])
		ring.rows[len(ring.rows)-1] = cdr
		ring.mu.Unlock()
		ring.tapAndPublish(cdr)
		return
	}
	ring.rows = append(ring.rows, cdr)
	ring.mu.Unlock()
	ring.tapAndPublish(cdr)
}

// count returns the ring length (stats faces).
func (ring *cdrRing) count() int {
	ring.mu.Lock()
	n := len(ring.rows)
	ring.mu.Unlock()
	return n
}

// snapshot copies the ring oldest→newest. The tenant-stats scan and
// the stream replay window compute OUTSIDE the lock on purpose —
// holding the ring mutex across the scan blocked storeCdr (the
// billing write path) for the whole walk.
func (ring *cdrRing) snapshot() []*callcore.CDR {
	ring.mu.Lock()
	rows := append([]*callcore.CDR(nil), ring.rows...)
	ring.mu.Unlock()
	return rows
}

// page serves the admin CDR list's memory-mode window: cursor = ring
// index one past the last returned row (0 = start from newest). Page
// i returns [len-cursor-limit, len-cursor). badCursor reports an
// out-of-range cursor; the handler owns the 400 (BAD_CURSOR, "cursor
// out of range" — wording unchanged). The former handleCDRList
// critical section verbatim.
func (ring *cdrRing) page(cursorParam string, limit int, f cdrFilter) (out []*callcore.CDR, next string, badCursor bool) {
	ring.mu.Lock()
	n := len(ring.rows)
	cursor := 0
	if cursorParam != "" {
		if v, err := json.Number(cursorParam).Int64(); err == nil && v >= 0 && int(v) <= n {
			cursor = int(v)
		} else {
			ring.mu.Unlock()
			return nil, "", true
		}
	}
	out = make([]*callcore.CDR, 0, limit)
	for i := n - 1 - cursor; i >= 0 && len(out) < limit; i-- {
		if !f.match(ring.rows[i]) {
			continue
		}
		out = append(out, ring.rows[i])
	}
	next = ""
	if cursor+len(out) < n {
		next = json.Number(fmt.Sprintf("%d", cursor+len(out))).String()
	}
	ring.mu.Unlock()
	return out, next, false
}

// pageTenant serves the tenant CDR list's memory-mode window. The
// cursor counts ring rows scanned (newest first), not rows returned:
// other tenants' rows are skipped by the scan too. It used to advance
// by the returned count, so a tenant with few calls among many got
// the same page back forever. The former handleTenantCDRs critical
// section verbatim; the handler owns the 400 on badCursor.
func (ring *cdrRing) pageTenant(cursorParam string, limit int, set map[string]bool) (out []*tenantCDRRow, nextCursor int, hasMore, badCursor bool) {
	ring.mu.Lock()
	n := len(ring.rows)
	cursor := 0
	if cursorParam != "" {
		if v, err := json.Number(cursorParam).Int64(); err == nil && v >= 0 && int(v) <= n {
			cursor = int(v)
		} else {
			ring.mu.Unlock()
			return nil, 0, false, true
		}
	}
	out = make([]*tenantCDRRow, 0, limit)
	i := n - 1 - cursor
	for ; i >= 0 && len(out) < limit; i-- {
		cdr := ring.rows[i]
		if !set[cdr.AccountID] {
			continue
		}
		out = append(out, &tenantCDRRow{
			CallID: cdr.CallID, AccountID: cdr.AccountID, Dest: cdr.Dest,
			StartTime: cdr.StartTime.Format(time.RFC3339), Duration: cdr.Duration,
			BilledSecs: cdr.BilledSecs, Cost: cdr.Cost.String(),
			Currency: "CNY", Release: cdr.Release, SIPCode: cdr.SIPCode,
		})
	}
	// i now points below the last row examined.
	nextCursor, hasMore = 0, false
	if i >= 0 {
		nextCursor, hasMore = n-1-i, true
	}
	ring.mu.Unlock()
	return out, nextCursor, hasMore, false
}

// addTap registers one tenant-plane stream subscriber.
func (ring *cdrRing) addTap(tap *cdrTap) {
	ring.tapsMu.Lock()
	ring.taps = append(ring.taps, tap)
	ring.tapsMu.Unlock()
}

// removeTap unregisters a stream subscriber (connection closed).
func (ring *cdrRing) removeTap(tap *cdrTap) {
	ring.tapsMu.Lock()
	for i, t := range ring.taps {
		if t == tap {
			ring.taps = append(ring.taps[:i], ring.taps[i+1:]...)
			break
		}
	}
	ring.tapsMu.Unlock()
}

// fanCDRTap delivers one contract envelope to every matching tap.
// Called from storeCdr (both HTTP and bus faces) — non-blocking, the
// observability tier never blocks billing (slow taps drop frames).
func (ring *cdrRing) fanCDRTap(env []byte, accountID string) {
	ring.tapsMu.Lock()
	defer ring.tapsMu.Unlock()
	for _, t := range ring.taps {
		if t.set[accountID] {
			select {
			case t.ch <- env:
			default:
				t.dropped.Add(1)
			}
		}
	}
}

// tapAndPublish is the single post-persist seam: fan the contract
// envelope to tenant CDR streams and to the webhook dispatcher
// (which wraps it into the per-subscription envelopes). Non-blocking
// everywhere — the billing path never waits on observability.
func (ring *cdrRing) tapAndPublish(cdr *callcore.CDR) {
	data := contractCDRData(cdr)
	if b, err := json.Marshal(data); err == nil {
		ring.fanCDRTap(b, cdr.AccountID)
	}
	if ring.srv.evgw.whDispatch != nil {
		// Scoped: a tenant-owned subscription receives this call only
		// when its tenant is the caller's account or one of its
		// ancestors. Unscoped, every tenant on the platform was mailed
		// every call.
		ring.srv.evgw.whDispatch.PublishEnvelopeScoped(webhook.EventCDRCompleted, demoTenant, ring.srv.evgw.callOwners(cdr.AccountID), data)
	}
}
