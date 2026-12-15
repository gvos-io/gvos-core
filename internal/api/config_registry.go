// ConfigRegistry: the cfgMu-guarded configuration state in one type
// (Server god-object split, round 5). One RWMutex guards the rate
// books, the username index, the list/scope caches, the memory-mode
// webhook subscriptions, the feed spec and the recording toggle —
// exactly the fields Server.cfgMu used to guard. Every method is one
// former critical section, moved verbatim: same lock, same order,
// same contents. Lock ordering is unchanged (registry mu → store;
// the feed loop's stop still runs OUTSIDE this mutex — see
// restartFeeds).
package api

import (
	"strings"
	"sync"
	"time"

	"github.com/gvos-io/gvos-core/internal/billingdomain/account"
	"github.com/gvos-io/gvos-core/internal/billingdomain/rate"
	"github.com/gvos-io/gvos-core/internal/webhook"
)

// ConfigRegistry owns the runtime-editable configuration snapshot.
// Constructed with the account store because one read path
// (rateTableForAccount) resolves an account INSIDE the RLock — the
// pre-split code called store.Get under cfgMu and that lock order
// (cfgMu → store) is preserved byte for byte.
type ConfigRegistry struct {
	mu    sync.RWMutex // guards everything below (the former Server.cfgMu)
	store *account.Store

	rates          *rate.Table
	rateList       []rate.Rate // memory-mode source of truth for the table
	rateTables     map[string]*rate.Table
	userIndex      map[string]string         // SIP username -> account ID (PG mode)
	accountIndex   []*account.Account        // sorted account snapshot cache (bench bug #7)
	tenantSetCache map[string]tenantSetEntry // tenant→account-set cache (5s TTL)
	feedsSpec      string                    // blocklist feed spec (admin face or boot env)
	whMemSubs      []webhook.Subscription    // memory-mode subscriptions (whStore==nil)
	recordEnabled  bool                      // global recording opt-in (admin toggle)
}

func newConfigRegistry(store *account.Store) *ConfigRegistry {
	return &ConfigRegistry{store: store, userIndex: map[string]string{}}
}

// --- rate books -------------------------------------------------------

// rateListSnapshot copies the memory-mode rate list under the read
// lock (the former lcrRater/handleRateList critical sections).
func (c *ConfigRegistry) rateListSnapshot() []rate.Rate {
	c.mu.RLock()
	list := append([]rate.Rate(nil), c.rateList...)
	c.mu.RUnlock()
	return list
}

// rateListLen reads the live list length. Unlocked on purpose: the
// former call site (handleRateGroupList) read len(s.rateList) without
// cfgMu and this keeps that exact (racy, display-only) semantics.
func (c *ConfigRegistry) rateListLen() int { return len(c.rateList) }

// initMemoryRates seeds the demo book (NewServer, boot time).
func (c *ConfigRegistry) initMemoryRates(list []rate.Rate) {
	c.mu.Lock()
	c.rateList = list
	c.rates = rate.NewTable(c.rateList)
	c.mu.Unlock()
}

// initRates installs the PG-loaded books (NewPGServer). The former
// critical section verbatim.
func (c *ConfigRegistry) initRates(rows []rate.Rate, tables map[string]*rate.Table) {
	c.mu.Lock()
	c.rateList = rows
	c.rates = tables["demo"]
	c.rateTables = tables
	c.mu.Unlock()
}

// setRateTables swaps in freshly loaded per-group tables and points
// the default book at the demo group when present (rebuildRates, PG
// branch). The former critical section verbatim.
func (c *ConfigRegistry) setRateTables(tables map[string]*rate.Table) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rateTables = tables
	if tbl, ok := tables["demo"]; ok {
		c.rates = tbl
	}
}

// rebuildDemoTable recomputes the default book from the in-memory
// list (rebuildRates, memory/fallback branch).
func (c *ConfigRegistry) rebuildDemoTable() {
	c.mu.Lock()
	defer c.mu.Unlock()
	// DB reload failed (or memory mode): rebuild the demo table from
	// the in-memory list.
	c.rates = rate.NewTable(c.rateList)
}

// upsertMemoryRate replaces or appends one entry in the memory-mode
// list (handleRateUpsert). The former critical section verbatim.
func (c *ConfigRegistry) upsertMemoryRate(rr rate.Rate) {
	c.mu.Lock()
	replaced := false
	for i, cur := range c.rateList {
		if cur.Prefix == rr.Prefix {
			c.rateList[i] = rr
			replaced = true
			break
		}
	}
	if !replaced {
		c.rateList = append(c.rateList, rr)
	}
	c.mu.Unlock()
}

// deleteMemoryRate drops the prefix from the memory-mode list and
// rebuilds the default book (handleRateDelete). The former critical
// section verbatim; reports whether a live rate was found.
func (c *ConfigRegistry) deleteMemoryRate(prefix string) (found bool) {
	c.mu.Lock()
	kept := c.rateList[:0]
	for _, rr := range c.rateList {
		if rr.Prefix == prefix {
			found = true
			continue
		}
		kept = append(kept, rr)
	}
	c.rateList = kept
	c.rates = rate.NewTable(c.rateList)
	c.mu.Unlock()
	return found
}

// rateTableForGroup resolves the pricing book for a rate group:
// the group's own table when defined, else the default book
// (handleRateQuote and the origination precheck).
func (c *ConfigRegistry) rateTableForGroup(group string) *rate.Table {
	c.mu.RLock()
	tbl := c.rates
	if c.rateTables != nil {
		if t := c.rateTables[group]; t != nil {
			tbl = t
		}
	}
	c.mu.RUnlock()
	return tbl
}

// rateTableForAccount is the appsvc RateTableFor hook body verbatim:
// the account's own rate group under the read lock, falling back to
// the default table (rate_group used to be decorative). The store.Get
// runs INSIDE the RLock exactly as before — mu → store lock order.
func (c *ConfigRegistry) rateTableForAccount(accID string) *rate.Table {
	c.mu.RLock()
	rates := c.rates
	if acc, aerr := c.store.Get(accID); aerr == nil && c.rateTables != nil {
		// Per-account pricing: the account's own rate group, falling
		// back to the default table (rate_group used to be decorative).
		if tbl := c.rateTables[acc.RateGroup]; tbl != nil {
			rates = tbl
		}
	}
	c.mu.RUnlock()
	return rates
}

// rateGroupAvailable is the memory-mode half of tenantMayUseRateGroup:
// an unknown name must be refused at provision time because at call
// time it would be silently priced off the default book.
func (c *ConfigRegistry) rateGroupAvailable(name string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if tbl, ok := c.rateTables[name]; ok && tbl != nil {
		return true
	}
	return name == "demo" && c.rates != nil
}

// --- username index ---------------------------------------------------

// userIndexLookup maps a SIP username to its account id (the appsvc
// UserIndexLookup hook body and every resolveAccountRef-style read).
func (c *ConfigRegistry) userIndexLookup(username string) (string, bool) {
	c.mu.RLock()
	id, ok := c.userIndex[username]
	c.mu.RUnlock()
	return id, ok
}

// putUserIndex records one username→id mapping. The nil guard the
// former call sites applied (some outside the lock, some inside) now
// lives inside the lock; userIndex is non-nil from construction on,
// so the guard never fires either way.
func (c *ConfigRegistry) putUserIndex(username, id string) {
	c.mu.Lock()
	if c.userIndex != nil {
		c.userIndex[username] = id
	}
	c.mu.Unlock()
}

// dropUserIndexFor removes every username mapping pointing at a
// deleted account (admin delete + the cfg.reload bus apply).
func (c *ConfigRegistry) dropUserIndexFor(id string) {
	c.mu.Lock()
	for u, mapped := range c.userIndex {
		if mapped == id {
			delete(c.userIndex, u)
		}
	}
	c.mu.Unlock()
}

// claimUsername reserves username for id under the index lock. False
// when a concurrent create claimed it first (memory mode has no unique
// constraint to arbitrate). The former critical section verbatim.
func (c *ConfigRegistry) claimUsername(username, id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.userIndex != nil {
		if _, taken := c.userIndex[username]; taken {
			return false
		}
		c.userIndex[username] = id
	}
	return true
}

// unclaimUsername releases a reservation whose provisioning was
// undone (undoProvision). The former critical section verbatim.
func (c *ConfigRegistry) unclaimUsername(username, childID string) {
	c.mu.Lock()
	if c.userIndex != nil && c.userIndex[username] == childID {
		delete(c.userIndex, username)
	}
	c.mu.Unlock()
}

// resetUserIndex rebuilds the whole index from an account snapshot
// (NewPGServer boot).
func (c *ConfigRegistry) resetUserIndex(accounts []*account.Account) {
	c.mu.Lock()
	c.userIndex = map[string]string{}
	for _, a := range accounts {
		c.userIndex[a.Username] = a.ID
	}
	c.mu.Unlock()
}

// --- account list cache (bench bug #7) --------------------------------

// accountIndexSnapshot returns the cached sorted snapshot, or nil
// when the cache is cold (sortedAccounts fast path).
func (c *ConfigRegistry) accountIndexSnapshot() []*account.Account {
	c.mu.RLock()
	if c.accountIndex != nil {
		out := c.accountIndex
		c.mu.RUnlock()
		return out
	}
	c.mu.RUnlock()
	return nil
}

// setAccountIndex stores a freshly sorted snapshot.
func (c *ConfigRegistry) setAccountIndex(all []*account.Account) {
	c.mu.Lock()
	c.accountIndex = all
	c.mu.Unlock()
}

// dropAccountIndex invalidates the snapshot wherever the account set
// changes (create/delete/bus apply).
func (c *ConfigRegistry) dropAccountIndex() {
	c.mu.Lock()
	c.accountIndex = nil
	c.mu.Unlock()
}

// --- tenant account-set cache (5s TTL) --------------------------------

// tenantSet returns a tenant's cached account set when fresh
// (tenantAccountsCached fast path).
func (c *ConfigRegistry) tenantSet(tenantID string) (map[string]bool, bool) {
	c.mu.RLock()
	if e, ok := c.tenantSetCache[tenantID]; ok && time.Since(e.at) < tenantSetCacheTTL {
		c.mu.RUnlock()
		return e.set, true
	}
	c.mu.RUnlock()
	return nil, false
}

// putTenantSet records a freshly computed account set.
func (c *ConfigRegistry) putTenantSet(tenantID string, set map[string]bool) {
	c.mu.Lock()
	if c.tenantSetCache == nil {
		c.tenantSetCache = map[string]tenantSetEntry{}
	}
	c.tenantSetCache[tenantID] = tenantSetEntry{set: set, at: time.Now()}
	c.mu.Unlock()
}

// dropTenantSet invalidates the cached sets after an account
// create/delete (membership changed).
func (c *ConfigRegistry) dropTenantSet() {
	c.mu.Lock()
	c.tenantSetCache = nil
	c.mu.Unlock()
}

// --- blocklist feed spec ----------------------------------------------

// setFeedsSpec stores the live feed spec (admin face or boot env).
func (c *ConfigRegistry) setFeedsSpec(spec string) {
	c.mu.Lock()
	c.feedsSpec = spec
	c.mu.Unlock()
}

// takeFeedsSpecTrimmed normalizes the stored spec in place and
// returns it (restartFeeds). The former critical section verbatim —
// and it must stay SHORT: the feed loop's stop runs outside this
// mutex on purpose (see restartFeeds).
func (c *ConfigRegistry) takeFeedsSpecTrimmed() string {
	c.mu.Lock()
	c.feedsSpec = strings.TrimSpace(c.feedsSpec)
	spec := c.feedsSpec
	c.mu.Unlock()
	return spec
}

// --- memory-mode webhook subscriptions --------------------------------

// memWebhookSubs copies the process-local subscription set.
func (c *ConfigRegistry) memWebhookSubs() []webhook.Subscription {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return append([]webhook.Subscription(nil), c.whMemSubs...)
}

// addMemWebhookSub appends one subscription (memory-mode create).
func (c *ConfigRegistry) addMemWebhookSub(sub webhook.Subscription) {
	c.mu.Lock()
	c.whMemSubs = append(c.whMemSubs, sub)
	c.mu.Unlock()
}

// patchMemWebhookSub applies the PATCH fields to the process-local
// subscription set (memory mode); false when no row matches. Under a
// tenant scope the tenant binding is part of the match: a tenant
// cannot patch an operator subscription or another tenant's. The
// former critical section verbatim.
func (c *ConfigRegistry) patchMemWebhookSub(id string, sc webhookScope, url *string, events []string, active *bool) bool {
	c.mu.Lock()
	found := false
	for i := range c.whMemSubs {
		if c.whMemSubs[i].ID == id && sc.matches(c.whMemSubs[i].Tenant) {
			found = true
			if url != nil {
				c.whMemSubs[i].URL = *url
			}
			if events != nil {
				c.whMemSubs[i].Events = events
			}
			if active != nil {
				c.whMemSubs[i].Active = *active
			}
		}
	}
	c.mu.Unlock()
	return found
}

// removeMemWebhookSub drops the matching subscription (memory-mode
// delete); the tenant binding is part of the match under a tenant
// scope. The former critical section verbatim.
func (c *ConfigRegistry) removeMemWebhookSub(id string, sc webhookScope) bool {
	c.mu.Lock()
	found := false
	kept := c.whMemSubs[:0]
	for _, sub := range c.whMemSubs {
		if sub.ID == id && sc.matches(sub.Tenant) {
			found = true
			continue
		}
		kept = append(kept, sub)
	}
	c.whMemSubs = kept
	c.mu.Unlock()
	return found
}

// --- recording toggle --------------------------------------------------

// recordingEnabled reports the global opt-in (handleRecordGet).
func (c *ConfigRegistry) recordingEnabled() bool {
	c.mu.RLock()
	enabled := c.recordEnabled
	c.mu.RUnlock()
	return enabled
}

// setRecordingEnabled flips the global opt-in and returns the prior
// value for the audit record (handleRecordToggle). The former critical
// section verbatim. NOTE: exactly as before the split, the boot
// restore, the cfg.reload bus apply and the appsvc RecordEnabled hook
// read/write the field WITHOUT the lock — same (racy, best-effort)
// semantics, now via c.recordEnabled directly.
func (c *ConfigRegistry) setRecordingEnabled(v bool) (before bool) {
	c.mu.Lock()
	before = c.recordEnabled
	c.recordEnabled = v
	c.mu.Unlock()
	return before
}
