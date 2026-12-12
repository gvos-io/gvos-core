package api

// The cfg.reload "keys" path on a replica (GVOS_TEST_DSN-gated).
//
// Boot and mint armed keysEverLoaded (P0-1: once real keys have
// existed, the legacy constant token can never come back — revoking
// every key is the compromise response). The BUS path did not: a
// replica that learned keys via cfg.reload and then saw a revoke-all
// reload fell back to bootstrap mode and accepted the legacy token
// again, on exactly the replica an attacker would probe.

import (
	"context"
	"net/http"
	"testing"

	"github.com/gvos-io/gvos-core/internal/shared/acl"
)

func TestCfgReloadKeysArmsLegacyRetirement(t *testing.T) {
	dsn := pgDSN(t)
	ctx := context.Background()

	// A replica booting in bootstrap mode: no keys in the table.
	s, err := NewPGServer(ctx, dsn)
	if err != nil {
		t.Fatalf("NewPGServer: %v", err)
	}
	if err := s.pg.TestResetRuntimeState(ctx); err != nil {
		t.Fatal(err)
	}
	s.acl.Reset(nil)
	s.keysEverLoaded = false
	t.Cleanup(func() {
		s.calls.StopBackground()
		if err := s.pg.TestResetRuntimeState(context.Background()); err != nil {
			t.Logf("runtime state cleanup: %v", err)
		}
		s.pg.Close()
	})
	h := MuxFor(s)

	// Bootstrap mode: the legacy constant token is accepted (that is
	// the documented no-keys demo behaviour).
	if rec := doAdmin(t, h, "GET", "/v1/admin/tenants", nil); rec.Code != http.StatusOK {
		t.Fatalf("legacy token in bootstrap mode = %d, want 200", rec.Code)
	}

	// A peer mints a key; the replica hears about it on the bus.
	_, prefix, hash := acl.GenerateKey(acl.RoleOperator)
	if err := s.pg.CreateAPIKey(ctx, acl.Key{
		ID: prefix, TenantID: demoTenant, Role: acl.RoleOperator, Prefix: prefix, Hash: hash,
	}); err != nil {
		t.Fatal(err)
	}
	s.applyCfgReload([]byte(`{"entity":"keys"}`))
	if !s.keysEverLoaded {
		t.Error("keysEverLoaded not armed by the bus reload: a later revoke-all would revive the legacy token")
	}
	if n := s.acl.Count(); n != 1 {
		t.Fatalf("acl holds %d keys after the reload, want 1", n)
	}

	// Compromise response: revoke everything, reload again.
	if n, err := s.pg.RevokeAPIKeyByPrefix(ctx, prefix); err != nil || n != 1 {
		t.Fatalf("revoke = %d, %v", n, err)
	}
	s.applyCfgReload([]byte(`{"entity":"keys"}`))
	if n := s.acl.Count(); n != 0 {
		t.Fatalf("acl holds %d keys after revoke-all reload, want 0", n)
	}
	// The legacy token must be refused fail-closed — this is the exact
	// downgrade the flag exists to prevent.
	if rec := doAdmin(t, h, "GET", "/v1/admin/tenants", nil); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("legacy token after revoke-all = %d body=%s, want 503 NO_LIVE_KEYS", rec.Code, rec.Body.String())
	}
}
