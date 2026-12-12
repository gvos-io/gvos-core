// Field-level account writes. The account record mixes money (Credit)
// with management fields, and several writers used to replace the WHOLE
// record from a copy: PATCH (Get → modify → Put), the cfg.reload
// account/credit apply paths, and the Redis balance snapshot. Every one
// of them wrote back whatever the other fields held when the copy was
// taken — undoing a settle or top-up that landed in between (real money
// in memory mode), or an admin change made while the copy was in
// flight. Balance and management fields now move independently, under
// the store lock.
package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gvos-io/gvos-core/internal/billingdomain/account"
	"github.com/gvos-io/gvos-core/internal/billingdomain/money"
)

// hookedBody runs hook the moment the handler first reads the request
// body — after it has taken its copy of the account and before it
// writes anything back. That is exactly the window a concurrent settle
// or top-up lands in.
type hookedBody struct {
	io.Reader
	hook func()
	once sync.Once
}

func (b *hookedBody) Read(p []byte) (int, error) {
	b.once.Do(b.hook)
	return b.Reader.Read(p)
}

func patchRaw(h http.Handler, id string, body io.Reader) *httptest.ResponseRecorder {
	req := httptest.NewRequest("PATCH", "/v1/admin/accounts/"+id, body)
	req.Header.Set("Authorization", "Bearer dev-admin-token")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func balanceOf(t *testing.T, s *Server, id string) money.Amount {
	t.Helper()
	b, err := account.Balance(s.store, id)
	if err != nil {
		t.Fatalf("balance %s: %v", id, err)
	}
	return b
}

func TestAccountPatchKeepsConcurrentCredit(t *testing.T) {
	s := NewServer()
	h := MuxFor(s)
	before := balanceOf(t, s, "1000")

	// A top-up lands while the PATCH request is still being read.
	body := &hookedBody{Reader: strings.NewReader(`{"name":"Renamed"}`), hook: func() {
		if _, err := s.store.AddCredit("1000", money.MustFromYuan(100)); err != nil {
			t.Errorf("concurrent top-up: %v", err)
		}
	}}
	rec := patchRaw(h, "1000", body)
	if rec.Code != 200 {
		t.Fatalf("patch = %d body=%s", rec.Code, rec.Body.String())
	}
	if after := balanceOf(t, s, "1000"); after != before.Add(money.MustFromYuan(100)) {
		t.Errorf("credit moved during the PATCH was overwritten: %s -> %s, want %s",
			before, after, before.Add(money.MustFromYuan(100)))
	}
	if acc, _ := s.store.Get("1000"); acc.Name != "Renamed" {
		t.Errorf("patched field not applied: name = %q", acc.Name)
	}
}

// listedAccounts reads GET /v1/admin/accounts the way the console does.
func listedAccounts(t *testing.T, h http.Handler) []account.Account {
	t.Helper()
	rec := doAdmin(t, h, "GET", "/v1/admin/accounts", nil)
	if rec.Code != 200 {
		t.Fatalf("list = %d", rec.Code)
	}
	var page struct {
		Accounts []account.Account `json:"accounts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatalf("list body: %v", err)
	}
	return page.Accounts
}

func findListed(accounts []account.Account, id string) *account.Account {
	for i := range accounts {
		if accounts[i].ID == id {
			return &accounts[i]
		}
	}
	return nil
}

// TestAccountWritesRefreshListCache: PATCH and top-up change fields the
// sorted list cache holds copies of. Neither dropped the cache, so the
// console kept showing the old name / the old balance until something
// else happened to rebuild the list.
func TestAccountWritesRefreshListCache(t *testing.T) {
	s := NewServer()
	h := MuxFor(s)
	// Warm the cache.
	before := findListed(listedAccounts(t, h), "1000")
	if before == nil {
		t.Fatal("demo account not listed")
	}
	if rec := patchRaw(h, "1000", strings.NewReader(`{"name":"Renamed"}`)); rec.Code != 200 {
		t.Fatalf("patch = %d body=%s", rec.Code, rec.Body.String())
	}
	if got := findListed(listedAccounts(t, h), "1000"); got == nil || got.Name != "Renamed" {
		t.Errorf("list still shows the pre-PATCH record: %+v", got)
	}
	if rec := doAdmin(t, h, "POST", "/v1/admin/accounts/1000/topup", map[string]any{"delta": 25}); rec.Code != 200 {
		t.Fatalf("topup = %d body=%s", rec.Code, rec.Body.String())
	}
	want := before.Credit.Add(money.MustFromYuan(25))
	if got := findListed(listedAccounts(t, h), "1000"); got == nil || got.Credit != want {
		t.Errorf("list balance after top-up = %v, want %s", got, want)
	}
}

// TestAccountPatchPostpaidToPrepaidSeedsAuthority: a postpaid account
// locks nothing, so it is never given a Redis balance key. Switching it
// to prepaid left it without one — every call then answered 503
// AUTHORITY_UNAVAILABLE until the next process boot re-seeded.
func TestAccountPatchPostpaidToPrepaidSeedsAuthority(t *testing.T) {
	s, mr, h := newRedisServer(t)
	rec := doAdmin(t, h, "POST", "/v1/admin/accounts", map[string]any{
		"username": "corp", "postpaid": true, "credit": 50, "parent_id": "agent1",
	})
	if rec.Code != 201 {
		t.Fatalf("create = %d body=%s", rec.Code, rec.Body.String())
	}
	var created struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	if v, ok := authKey(mr, created.ID); ok {
		t.Fatalf("precondition broken: a postpaid account already holds an authority key (%q)", v)
	}

	if rec := patchRaw(h, created.ID, strings.NewReader(`{"postpaid":false}`)); rec.Code != 200 {
		t.Fatalf("patch to prepaid = %d body=%s", rec.Code, rec.Body.String())
	}
	if v, ok := authKey(mr, created.ID); !ok || v != "500000" {
		t.Fatalf("prepaid account has no authority balance after the switch (value %q, present %v)", v, ok)
	}
	if code, body := s.callStart(callStartReq{CallID: "corp-call-1", From: created.ID, To: "13900005678"}); code != 200 {
		t.Errorf("call on the switched account = %d body=%v, want 200", code, body)
	}
}

// TestCfgReloadApplyKeepsBalanceAndFields drives the apply path every
// replica runs for gvos.cfg.reload (the publisher included). An account
// payload is a set of management fields; a credit payload is a balance.
// Neither may rewrite the other from a copy taken earlier.
func TestCfgReloadApplyKeepsBalanceAndFields(t *testing.T) {
	s := NewServer()
	const newAcc = `{"entity":"account","op":"create","account":{"id":"acc-new","username":"newkid","name":"New Kid",` +
		`"parent_id":"agent1","rate_group":"demo","postpaid":false,"credit":"3.0000","enabled":true}}`
	// First sight of the account: the full record, balance included.
	s.applyCfgReload([]byte(newAcc))
	if acc, err := s.store.Get("acc-new"); err != nil || acc.Credit != money.MustFromYuan(3) || !acc.Enabled {
		t.Fatalf("first sight of a new account: acc=%+v err=%v", acc, err)
	}

	// A top-up lands, THEN an update payload built before it arrives
	// (the publisher's own balance at build time rides along).
	s.store.AddCredit("acc-new", money.MustFromYuan(7))
	s.applyCfgReload([]byte(`{"entity":"account","op":"update","account":{"id":"acc-new","username":"newkid","name":"Renamed Kid",` +
		`"parent_id":"agent1","rate_group":"demo","postpaid":false,"credit":"3.0000","enabled":true}}`))
	acc, _ := s.store.Get("acc-new")
	if acc.Credit != money.MustFromYuan(10) {
		t.Errorf("account payload stamped its stale balance over a later top-up: credit = %s, want 10.0000", acc.Credit)
	}
	if acc.Name != "Renamed Kid" {
		t.Errorf("management field from the payload not applied: name = %q", acc.Name)
	}

	// A credit payload moves the balance and nothing else.
	s.applyCfgReload([]byte(`{"entity":"credit","account_id":"acc-new","credit":"12.0000"}`))
	acc, _ = s.store.Get("acc-new")
	if acc.Credit != money.MustFromYuan(12) {
		t.Errorf("credit payload not applied: credit = %s, want 12.0000", acc.Credit)
	}
	if acc.Name != "Renamed Kid" || acc.RateGroup != "demo" || !acc.Enabled {
		t.Errorf("credit payload rewrote management fields: %+v", acc)
	}
	// An update on a replica that missed the create still materialises
	// the whole account.
	s.applyCfgReload([]byte(`{"entity":"account","op":"update","account":{"id":"acc-late","username":"latekid",` +
		`"parent_id":"agent1","rate_group":"demo","credit":"1.0000","enabled":true}}`))
	if acc, err := s.store.Get("acc-late"); err != nil || acc.Credit != money.MustFromYuan(1) {
		t.Errorf("update for an unknown account not materialised: acc=%+v err=%v", acc, err)
	}
}

// TestShutdownStopsCallManagerLoops: the call manager runs three
// background loops (zombie sweeper, interim driver, ledger sweeper).
// Shutdown used to leave all of them running while main.go closed the
// Redis client right after — the next tick then dereferenced the
// closed handle, in a goroutine.
func TestShutdownStopsCallManagerLoops(t *testing.T) {
	s := NewServer()
	if n := s.calls.BackgroundLoops(); n == 0 {
		t.Fatal("precondition broken: the call manager runs no background loops")
	}
	Shutdown(s)
	if n := s.calls.BackgroundLoops(); n != 0 {
		t.Errorf("%d call-manager background loops still running after Shutdown", n)
	}
	Shutdown(s) // idempotent
}
