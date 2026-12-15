// Outbound webhook administration (Phase D): register/list/delete
// customer endpoints. The HMAC secret is returned exactly once at
// creation (same discipline as API keys / SIP passwords).
//
// This face and the tenant self-service face (tenant.go) share one
// CRUD implementation: webhookScope carries the only differences
// (tenant binding, audit resource, 404 wording, and the admin
// delete's historical store-error tolerance). The route handlers on
// both faces are thin auth shells around it.
package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"time"

	"github.com/gvos-io/gvos-core/internal/shared/store"
	"github.com/gvos-io/gvos-core/internal/webhook"
)

// PG webhook subscription storage face (store.PG implements; memory
// mode keeps subscriptions process-local and non-persistent).
type WebhookStore interface {
	CreateWebhook(ctx context.Context, url, secret string, events []string) (string, error)
	CreateWebhookTenant(ctx context.Context, url, secret string, events []string, tenantID string) (string, error)
	ListWebhooks(ctx context.Context) ([]store.WebhookRow, error)
	DeleteWebhook(ctx context.Context, id string) (int, error)
	DeleteWebhookTenant(ctx context.Context, id, tenantID string) (int, error)
	UpdateWebhookScoped(ctx context.Context, id, tenant string, scoped bool, url *string, events []string, active *bool) (int, error)
}

// webhookScope parameterizes the shared CRUD implementation behind
// the two HTTP faces. scoped is the tenant plane: every match (the PG
// WHERE clause, the memory-mode filter) carries the caller's tenant
// binding, so a tenant never sees, patches or deletes an operator
// subscription or another tenant's. The admin plane has no filter.
type webhookScope struct {
	tenant   string // the caller's tenant binding (scoped face only)
	scoped   bool   // true on the tenant face
	auditRes string // audit resource name
	notFound string // 404 wording
}

func adminWebhookScope() webhookScope {
	return webhookScope{auditRes: "webhook", notFound: "no webhook with that id"}
}

func tenantWebhookScope(tenantID string) webhookScope {
	return webhookScope{tenant: tenantID, scoped: true, auditRes: "tenant_webhook", notFound: "no such webhook"}
}

// matches applies the scope's visibility rule to one subscription's
// tenant binding.
func (sc webhookScope) matches(rowTenant string) bool {
	return !sc.scoped || rowTenant == sc.tenant
}

func genWebhookSecret() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return "whsec_" + hex.EncodeToString(b)
}

// handleWebhookCreate serves POST /v1/admin/webhooks {url, events[]}.
func (s *Server) handleWebhookCreate(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	s.webhookCreate(w, r, adminWebhookScope())
}

// handleWebhookList serves GET /v1/admin/webhooks.
func (s *Server) handleWebhookList(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	s.webhookList(w, r, adminWebhookScope())
}

// handleWebhookDelete serves DELETE /v1/admin/webhooks/{id}.
func (s *Server) handleWebhookDelete(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	s.webhookDelete(w, r, adminWebhookScope())
}

// handleWebhookPatch serves PATCH /v1/admin/webhooks/{id}
// {url?, events?, active?}.
func (s *Server) handleWebhookPatch(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) || !requirePATCH(w, r) {
		return
	}
	s.webhookPatch(w, r, adminWebhookScope())
}

// webhookCreate is the shared POST implementation of both faces.
// Update without deleting is webhookPatch; the secret is deliberately
// immutable (rotating it would break the customer's signature
// verification; delete + re-create is the deliberate rotation path).
func (s *Server) webhookCreate(w http.ResponseWriter, r *http.Request, sc webhookScope) {
	var req struct {
		URL    string   `json:"url"`
		Events []string `json:"events"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.URL == "" || len(req.Events) == 0 {
		httpErrorC(w, 400, "BAD_REQUEST", "url and events[] required")
		return
	}
	// SSRF gate (contract §security): the deliverer POSTs from inside
	// the cluster, so customer URLs must be https + public. Validated
	// at create AND update; delivery-time DNS check is the second
	// layer (webhook.ValidateSubscription).
	if err := webhook.ValidateSubscription(req.URL); err != nil {
		httpErrorC(w, 400, "BAD_REQUEST", "webhook url rejected: "+err.Error())
		return
	}
	// Contract events ride the v1 envelope (contract.go): the enum is
	// closed and lives in one place (webhook.ContractSubjects). Every
	// member carries the "gvos." prefix, so the separate prefix check
	// the admin face used to run first is subsumed by this one.
	for _, e := range req.Events {
		if !webhook.ContractSubjects()[e] {
			httpErrorC(w, 400, "BAD_REQUEST", "unknown contract event "+e)
			return
		}
	}
	secret := genWebhookSecret()
	var id string
	if s.whStore != nil {
		var err error
		if sc.scoped {
			id, err = s.whStore.CreateWebhookTenant(r.Context(), req.URL, secret, req.Events, sc.tenant)
		} else {
			id, err = s.whStore.CreateWebhook(r.Context(), req.URL, secret, req.Events)
		}
		if err != nil {
			httpError(w, 500, err.Error())
			return
		}
	} else {
		id = "wh-" + secret[6:14]
		s.memAddWebhookSub(webhook.Subscription{ID: id, URL: req.URL, Secret: secret, Events: req.Events, Active: true, Tenant: sc.tenant})
	}
	s.refreshWebhookDispatcher()
	detail := map[string]any{"url": req.URL, "events": req.Events}
	if sc.scoped {
		detail["tenant_id"] = sc.tenant
	}
	s.audit(r, "create", sc.auditRes, id, nil, detail)
	writeJSON(w, 201, map[string]any{
		"id": id, "secret": secret, // one-time display
		"url": req.URL, "events": req.Events,
		"note": "store this secret now; it is not retrievable later",
	})
}

// webhookList is the shared GET implementation: the tenant face sees
// only its own subscriptions (scope matches on the row's tenant
// binding, PG 012); the admin face sees all.
func (s *Server) webhookList(w http.ResponseWriter, r *http.Request, sc webhookScope) {
	out := []map[string]any{}
	if s.whStore != nil {
		rows, err := s.whStore.ListWebhooks(r.Context())
		if err != nil {
			httpError(w, 500, err.Error())
			return
		}
		for _, rw := range rows {
			if !sc.matches(rw.TenantID) {
				continue
			}
			out = append(out, map[string]any{"id": rw.ID, "url": rw.URL, "events": rw.Events, "active": rw.Active})
		}
	} else {
		for _, sub := range s.memWebhookSubs() {
			if !sc.matches(sub.Tenant) {
				continue
			}
			out = append(out, map[string]any{"id": sub.ID, "url": sub.URL, "events": sub.Events, "active": sub.Active})
		}
	}
	writeJSON(w, 200, map[string]any{"webhooks": out, "items": out, "count": len(out)})
}

// webhookDelete is the shared DELETE implementation. Ownership rides
// the WHERE clause (PG) or the mem-sub tenant field (memory mode); on
// the tenant face a foreign id is a 404, not an error message leaking
// existence.
func (s *Server) webhookDelete(w http.ResponseWriter, r *http.Request, sc webhookScope) {
	wid := r.PathValue("id")
	if s.whStore != nil {
		var n int
		if sc.scoped {
			var err error
			if n, err = s.whStore.DeleteWebhookTenant(r.Context(), wid, sc.tenant); err != nil {
				httpError(w, 500, err.Error())
				return
			}
		} else {
			// The admin face historically reads a store error as "no
			// such row" (404), never a 500.
			n, _ = s.whStore.DeleteWebhook(r.Context(), wid)
		}
		if n == 0 {
			httpErrorC(w, 404, "NOT_FOUND", sc.notFound)
			return
		}
	} else if !s.memRemoveWebhookSub(wid, sc) {
		httpErrorC(w, 404, "NOT_FOUND", sc.notFound)
		return
	}
	s.refreshWebhookDispatcher()
	s.audit(r, "delete", sc.auditRes, wid, nil, nil)
	writeJSON(w, 200, map[string]any{"deleted": wid})
}

// webhookPatch is the shared PATCH implementation {url?, events?,
// active?}: update without deleting — the secret is deliberately
// immutable (rotating it would break the customer's signature
// verification; delete + re-create is the deliberate rotation path).
func (s *Server) webhookPatch(w http.ResponseWriter, r *http.Request, sc webhookScope) {
	wid := r.PathValue("id")
	var req struct {
		URL    *string  `json:"url"`
		Events []string `json:"events"`
		Active *bool    `json:"active"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpErrorC(w, 400, "BAD_REQUEST", "body required")
		return
	}
	if req.URL != nil {
		if err := webhook.ValidateSubscription(*req.URL); err != nil {
			httpErrorC(w, 400, "BAD_REQUEST", "webhook url rejected: "+err.Error())
			return
		}
	}
	if req.Events != nil {
		if len(req.Events) == 0 {
			httpErrorC(w, 400, "BAD_REQUEST", "events[] must be non-empty")
			return
		}
		for _, e := range req.Events {
			if !webhook.ContractSubjects()[e] {
				httpErrorC(w, 400, "BAD_REQUEST", "unknown contract event "+e)
				return
			}
		}
	}
	if s.whStore != nil {
		n, err := s.whStore.UpdateWebhookScoped(r.Context(), wid, sc.tenant, sc.scoped, req.URL, req.Events, req.Active)
		if err != nil {
			httpError(w, 500, err.Error())
			return
		}
		if n == 0 {
			httpErrorC(w, 404, "NOT_FOUND", sc.notFound)
			return
		}
	} else if !s.memPatchWebhookSub(wid, sc, req.URL, req.Events, req.Active) {
		httpErrorC(w, 404, "NOT_FOUND", sc.notFound)
		return
	}
	s.refreshWebhookDispatcher()
	s.audit(r, "update", sc.auditRes, wid, nil, req)
	writeJSON(w, 200, map[string]any{"updated": wid})
}

// memAddWebhookSub/memRemoveWebhookSub/memWebhookSubs manage the
// process-local subscription set used when there is no PG webhook
// store (memory mode). Secrets ride along for signing but are never
// listed back (one-time display, same as keys/SIP passwords).
func (s *Server) memWebhookSubs() []webhook.Subscription {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return append([]webhook.Subscription(nil), s.whMemSubs...)
}

func (s *Server) memAddWebhookSub(sub webhook.Subscription) {
	s.cfgMu.Lock()
	s.whMemSubs = append(s.whMemSubs, sub)
	s.cfgMu.Unlock()
	s.refreshWebhookDispatcher()
}

// memPatchWebhookSub applies the PATCH fields to the process-local
// subscription set (memory mode); false when no row matches. Under a
// tenant scope the tenant binding is part of the match: a tenant
// cannot patch an operator subscription or another tenant's.
func (s *Server) memPatchWebhookSub(id string, sc webhookScope, url *string, events []string, active *bool) bool {
	s.cfgMu.Lock()
	found := false
	for i := range s.whMemSubs {
		if s.whMemSubs[i].ID == id && sc.matches(s.whMemSubs[i].Tenant) {
			found = true
			if url != nil {
				s.whMemSubs[i].URL = *url
			}
			if events != nil {
				s.whMemSubs[i].Events = events
			}
			if active != nil {
				s.whMemSubs[i].Active = *active
			}
		}
	}
	s.cfgMu.Unlock()
	return found
}

// memRemoveWebhookSub drops the matching subscription (memory-mode
// delete); the tenant binding is part of the match under a tenant
// scope.
func (s *Server) memRemoveWebhookSub(id string, sc webhookScope) bool {
	s.cfgMu.Lock()
	found := false
	kept := s.whMemSubs[:0]
	for _, sub := range s.whMemSubs {
		if sub.ID == id && sc.matches(sub.Tenant) {
			found = true
			continue
		}
		kept = append(kept, sub)
	}
	s.whMemSubs = kept
	s.cfgMu.Unlock()
	return found
}

// refreshWebhookDispatcher reloads the active subscription set into
// the dispatcher: PG mode lists the store, memory mode applies the
// process-local set (before the mem-store fix, memory-mode creates
// returned 201 while the subscription evaporated — list empty,
// nothing ever delivered).
func (s *Server) refreshWebhookDispatcher() {
	if s.whDispatch == nil {
		return
	}
	if s.whStore == nil {
		s.whDispatch.SetSubscriptions(s.memWebhookSubs())
		return
	}
	rows, err := s.whStore.ListWebhooks(context.Background())
	if err != nil {
		log.Printf("webhook dispatcher refresh: %v", err)
		return
	}
	subs := make([]webhook.Subscription, 0, len(rows))
	for _, rw := range rows {
		subs = append(subs, webhook.Subscription{ID: rw.ID, URL: rw.URL, Secret: rw.Secret, Events: rw.Events, Active: rw.Active, Tenant: rw.TenantID})
	}
	s.whDispatch.SetSubscriptions(subs)
}

// GET/PUT /v1/admin/webhooks/retry-policy: the delivery retry
// schedule in minutes (1..10 ascending steps, dead-letter after the
// last). Persisted in the webhook_retry settings key; SetBackoff
// applies it live.
func (s *Server) handleWebhookRetryPolicy(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	cur := webhook.CurrentBackoffMinutes()
	if r.Method == http.MethodGet {
		writeJSON(w, 200, map[string]any{"schedule_minutes": cur, "dead_letter_after": len(cur)})
		return
	}
	if !requirePUT(w, r) {
		return
	}
	var req struct {
		Minutes []int `json:"schedule_minutes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Minutes) == 0 {
		httpErrorC(w, 400, "BAD_REQUEST", "schedule_minutes required")
		return
	}
	sched := make([]time.Duration, 0, len(req.Minutes))
	for _, m := range req.Minutes {
		if m <= 0 || m > 1440 {
			httpErrorC(w, 400, "BAD_REQUEST", "steps must be 1..1440 minutes")
			return
		}
		sched = append(sched, time.Duration(m)*time.Minute)
	}
	if err := webhook.SetBackoff(sched); err != nil {
		httpErrorC(w, 400, "BAD_REQUEST", err.Error())
		return
	}
	if s.pg != nil {
		mins, _ := json.Marshal(req.Minutes)
		if err := s.pg.PutSetting(r.Context(), "webhook_retry", json.RawMessage(mins)); err != nil {
			httpError(w, 500, err.Error())
			return
		}
	}
	s.audit(r, "update", "webhook_retry", "", nil, req)
	writeJSON(w, 200, map[string]any{"schedule_minutes": req.Minutes})
}
