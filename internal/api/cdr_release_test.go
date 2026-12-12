// CDR release provenance: the edge's BYE path reports only its own
// two-word vocabulary ("normal" for anything answered, "no-answer"
// for anything not). Core-recorded teardown reasons — why THE PLATFORM
// ended the call — are the audit trail and must survive the edge's
// generic label.
package api

import (
	"context"
	"testing"
	"time"

	"github.com/gvos-io/gvos-core/internal/billingdomain/account"
	"github.com/gvos-io/gvos-core/internal/billingdomain/money"
	"github.com/gvos-io/gvos-core/internal/callcore"
)

// drainMidCall starts an answered call and forces the interim
// deduction to fail, so core tears it down with balance-exhausted.
func drainMidCall(t *testing.T, s *Server, callID, accID string) {
	t.Helper()
	base := time.Unix(1_700_000_000, 0)
	cur := base
	s.calls.SetClock(func() time.Time { return cur })
	s.store.Put(&account.Account{ID: accID, ParentID: "agent1", Credit: money.MustFromYuan(10.06), RateGroup: "demo", Enabled: true})
	if code, body := s.callStart(callStartReq{CallID: callID, From: accID, To: "8613800138000"}); code != 200 {
		t.Fatalf("start = %d %v", code, body)
	}
	if code, _ := s.callAnswer(callID); code != 200 {
		t.Fatalf("answer = %d", code)
	}
	cur = base.Add(60 * time.Second)
	s.store.Reserve(accID, money.MustFromYuan(10)) // leave 0.01 < the 0.05 interim charge
	if alive, err := s.calls.Interim(callID); err != nil || alive {
		t.Fatalf("interim: alive=%v err=%v (teardown expected)", alive, err)
	}
}

func TestEdgeReleaseDoesNotMaskCoreReason(t *testing.T) {
	s := NewServer()
	drainMidCall(t, s, "mask-1", "masker")

	// The edge's BYE for the force-torn-down call: answered, so its
	// script labels the release "normal" with a 200.
	code, body := s.callEnd(context.Background(), callEndReq{
		CallID: "mask-1", DurSecs: 66, SIPCode: 200, Release: "normal",
	})
	if code != 200 {
		t.Fatalf("end = %d %v", code, body)
	}
	cdr := body.(*callcore.CDR)
	if cdr.Release != "balance-exhausted" {
		t.Errorf("cdr release = %q, want balance-exhausted (the edge's \"normal\" masked why core tore the call down)", cdr.Release)
	}
	if cdr.SIPCode != 200 {
		t.Errorf("cdr sip_code = %d, want the edge's 200 (the code itself is still the edge's measurement)", cdr.SIPCode)
	}
}

func TestEdgeReleaseFillsWhenCoreRecordedNone(t *testing.T) {
	s := NewServer()
	s.store.Put(&account.Account{ID: "filler", ParentID: "agent1", Credit: money.MustFromYuan(10), RateGroup: "demo", Enabled: true})
	if code, body := s.callStart(callStartReq{CallID: "fill-1", From: "filler", To: "8613800138000"}); code != 200 {
		t.Fatalf("start = %d %v", code, body)
	}
	if code, _ := s.callAnswer("fill-1"); code != 200 {
		t.Fatalf("answer = %d", code)
	}
	code, body := s.callEnd(context.Background(), callEndReq{
		CallID: "fill-1", DurSecs: 30, SIPCode: 200, Release: "normal",
	})
	if code != 200 {
		t.Fatalf("end = %d %v", code, body)
	}
	if cdr := body.(*callcore.CDR); cdr.Release != "normal" {
		t.Errorf("cdr release = %q, want the edge's \"normal\" (core recorded no reason)", cdr.Release)
	}
}
