// Cancelling an origination (DELETE /v1/calls/{id}).
package api

import (
	"encoding/json"
	"testing"

	"github.com/gvos-io/gvos-core/internal/shared/acl"
	"github.com/gvos-io/gvos-core/internal/shared/events"
)

// originateOps returns the op of every gvos.call.originate instruction
// published for callID.
func originateOps(s *Server, cap *capturePoster, callID string) []string {
	flush(s)
	subjects, bodies := cap.snapshot()
	var ops []string
	for i, subject := range subjects {
		if subject == events.SubjectCallOriginate && bodies[i]["call_id"] == callID {
			op, _ := bodies[i]["op"].(string)
			ops = append(ops, op)
		}
	}
	return ops
}

// TestCallCancelInstructsTheDialer: cancelling a call that is still
// ringing has to reach the dialler. Nothing is established, so the
// teardown subject has nothing to bring down; the dialler only stops on
// gvos.call.originate {op: cancel} — an instruction core never sent. A
// cancelled call kept ringing, and was bridged and billed if the
// caller picked up, with its row already reading "cancelled".
func TestCallCancelInstructsTheDialer(t *testing.T) {
	s := NewServer()
	cap := &capturePoster{}
	s.evgw.events = events.NewWithPoster(cap)
	h := MuxFor(s)
	key := issueKey(s, acl.RoleTenant, "agent1")

	rec := doKey(t, h, key, "POST", "/v1/calls", map[string]any{
		"caller": "13800001234", "callee": "13900005678", "account_id": "1000",
	})
	if rec.Code != 202 {
		t.Fatalf("create = %d body=%s", rec.Code, rec.Body.String())
	}
	var created struct {
		CallID string `json:"call_id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	if rec := doKey(t, h, key, "DELETE", "/v1/calls/"+created.CallID, nil); rec.Code != 200 {
		t.Fatalf("cancel = %d body=%s", rec.Code, rec.Body.String())
	}
	ops := originateOps(s, cap, created.CallID)
	if len(ops) != 2 || ops[0] != "dial" || ops[1] != "cancel" {
		t.Fatalf("originate instructions for the cancelled call = %v, want [dial cancel]", ops)
	}
	// Nothing was bridged: no teardown for a call without an established leg.
	subjects, bodies := cap.snapshot()
	for i, subject := range subjects {
		if subject == events.SubjectCallTeardown && bodies[i]["call_id"] == created.CallID {
			t.Error("teardown published for a call that was never bridged")
		}
	}
}

// TestCallCancelAnsweredUsesTeardown: once bridged, the legs come down
// through the normal teardown path and the dialler needs no instruction.
func TestCallCancelAnsweredUsesTeardown(t *testing.T) {
	s := NewServer()
	cap := &capturePoster{}
	s.evgw.events = events.NewWithPoster(cap)
	h := MuxFor(s)
	key := issueKey(s, acl.RoleTenant, "agent1")

	rec := doKey(t, h, key, "POST", "/v1/calls", map[string]any{
		"caller": "13800001234", "callee": "13900005679", "account_id": "1000",
	})
	if rec.Code != 202 {
		t.Fatalf("create = %d body=%s", rec.Code, rec.Body.String())
	}
	var created struct {
		CallID string `json:"call_id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	if code, body := s.callStart(callStartReq{CallID: created.CallID, From: "1000", To: "13800001234"}); code != 200 {
		t.Fatalf("start = %d %v", code, body)
	}
	if code, _ := s.callAnswer(created.CallID); code != 200 {
		t.Fatalf("answer = %d", code)
	}
	if rec := doKey(t, h, key, "DELETE", "/v1/calls/"+created.CallID, nil); rec.Code != 200 {
		t.Fatalf("cancel answered = %d body=%s", rec.Code, rec.Body.String())
	}
	if ops := originateOps(s, cap, created.CallID); len(ops) != 1 || ops[0] != "dial" {
		t.Errorf("originate instructions for a bridged call = %v, want [dial] only", ops)
	}
	subjects, bodies := cap.snapshot()
	torn := false
	for i, subject := range subjects {
		if subject == events.SubjectCallTeardown && bodies[i]["call_id"] == created.CallID {
			torn = true
		}
	}
	if !torn {
		t.Error("no teardown published for the bridged call")
	}
}
