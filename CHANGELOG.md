# Changelog

All notable changes to gvos-core follow this file. Format: Keep a Changelog; versioning follows the repo tags.

## [Unreleased]

### Security — bootstrap admin token is env-gated; media egress verifies TLS (2026-12-15)
- The Phase A constant `dev-admin-token` is gone from the source tree. The no-key fallback now requires an explicit server-side `GVOS_BOOTSTRAP_ADMIN_TOKEN` (unset = disabled); package tests enable it via TestMain.
- `deploy/.env.example` now ships a format-valid demo `GVOS_ADMIN_TOKEN` (`gvos_admin_<32 hex>`, the BootstrapKey contract) and compose passes it through. Before, compose never forwarded the var: a fresh stack minted a random key that only surfaced in `docker logs`, while the docs pointed at a legacy constant that could never authenticate (BootstrapKey always registers a key, so the Count()==0 fallback was dead).
- `mediastream.DialWS` no longer sets `InsecureSkipVerify` unconditionally on wss:// egress (AI voice media was MITM-able). Chain verification is on by default; `GVOS_MEDIA_TLS_INSECURE=1` opts out for self-signed lab endpoints.

### Fixed — build/CI/deploy reproducibility (2026-12-15)
- CI gofmt still checked the removed `pkg/` dir → `gofmt` exit 2 failed every run since the cleanup commit.
- `gv-core.Dockerfile` copied the removed `pkg/` and an uncommitted `vendor/` — a fresh clone could not build the image. It now downloads modules (`ARG GOPROXY`, default goproxy.cn).
- `deploy/k8s/01-pg.yaml` mounted ConfigMap `pg-migrations` that nothing in the repo defined (PG pod stuck ContainerCreating). New `deploy/k8s/create-pg-migrations.sh` creates/refreshes it from `migrations/`.
- Live-DB test gate unified on `GVOS_TEST_DSN`; the `GVOs_TEST_DSN` misspelling (case-tolerant helper + CI double-set) is removed.
- CI adds coverage profile + summary and `govulncheck`.

### Docs — contract drift corrections (2026-12-15)
- Money precision wording aligned with the implementation (1e-4 fixed point, >4-decimal input rejected): README said "4 位小数第 5 位进一", CONTRIBUTING said "7 位小数第 8 位进一", `money.FromYuan`'s own comment said 7 decimals.
- Go version badges/text 1.21 → 1.26 (README, CONTRIBUTING, docs/02-architecture.md); stale `internal/store/pg_test.go` path → `internal/shared/store/pg_test.go`; CONTRIBUTING typo 永进总线 → 永不进总线.

### Changed — recording format is WAV only
- Early-stage recording drops MP3. `rtpengine-recording` uses `--output-format=wav` (compose profile and `recording.Dockerfile`). recpipe ingests `.wav` only, object keys and the play response are `audio/wav`.

### Changed — recording object store: MinIO → RustFS
- Compose `recording` profile now runs `rustfs/rustfs` (S3-compatible) instead of the archived MinIO community image; env keys are `RUSTFS_*` / `GVOS_RUSTFS_*` plus existing `GVOS_RECORDING_S3_*`.
- `recpipe` archive backend renamed `MinIO` → `S3` (`NewS3`); still uses the minio-go S3 SDK. Live check: `go run ./deploy/verify-rustfs`.
- Docs/site quick-start and ops manual updated (no MinIO server dependency in the demo stack).

### Fixed — audit closeout + scale follow-through (2026-11-30)
- **CDR dest index** (`migrations/019_cdr_dest_index.sql`): the 62.8M-row bench's dest filter was a parallel seq scan (125s). 62.8M rows is the accepted dataset; the report no longer asks for a 100M reload.
- **Recording reads are tenant-scoped** (P1-3): admin/operator still see every call; a tenant/agent key sees a call only when it sits in their account tree, and a miss is 404. Delete stays admin-only. Recording and `/v1/calls` join the caller rate limit.
- **Tenant webhook PATCH** (P1-4): `PATCH /v1/tenant/webhooks/{id}` updates url/events/active. The secret stays immutable. A foreign id is 404.
- **Existence hiding** (P1-5): a tenant CDR filter on someone else's account, and a tenant media subscribe to someone else's call, answer 404.
- **Retired body verbs** (P1-6): `remove` / `remove_id` on blocklist, ipallow and gateways answer 400 and point at DELETE.
- **Blocklist list** (P1-7): the integer count key is `total`. `rules` is no longer an integer on that face.
- **Media SLO**: `gvos_media_streams` gauge, `gvos_media_rtt_over_budget_total` counter, Grafana panels, alert `GvosMediaRTTOverBudget`. Kamailio rejects an rtpengine offer failure with 503 (request route) or drops the branch (branch route) instead of forwarding a call with no media.
- Operations manual: PostgreSQL memory baseline and the large-database warmup curls.

### Fixed — API audit + HTTP bench (2026-11-29): seven real bugs
- **Limiter off-switch never worked** (bench #1): envInt's `v != 0` guard swallowed GVOS_RATE_BURST=0 back to the default — disable was impossible. Unset/invalid now falls back; zero passes through.
- **Legacy admin token revival on full revocation** (audit P0-1): requireAdmin's fallback keyed on Count()==0 — the compromise-response playbook (revoke all keys) re-armed the constant backdoor on the live process. keysEverLoaded sentinel: after ANY key has existed, empty set = 503 fail-closed. Regression-tested.
- **Account create → bus self-apply wiped enabled** (bench #4): the create path's cfg.reload payload lacked the enabled key; the publishing replica also subscribes, so every PG+bus create applied Enabled=false over the just-written true mirror — originate 403s immediately (writes face 0% success until found). Payload carries enabled now (admin + tenant faces).
- **Concurrent map panic, process-killing** (bench #6): scopedAccountFor read userIndex without cfgMu while create writes it under Lock — maps.fatal under the mixed bench. All 5 genuinely-bare readers locked (15 audited); concurrent create/read regression test added.
- **CDR keyset queries had no index** (bench #3): ORDER BY (start_time, id) DESC ran a 46ms 4.6k-buffer top-N sort per page; the 32-conn pool ceilinged at ~700qps and 800rps drove p95 to the 10s client timeout. Migration 018 idx_cdr_keyset: 46ms → 0.23ms (200x). reads face: 4000rps 100% success, p50 0.6ms.
- **Account list O(N) per request** (bench #7): full Store.List() deep-copy + sort at 20k accounts = 465% CPU, 4.5GB RSS, p50 at timeout under 2k rps. sortedAccounts cached snapshot with invalidation on create/delete/bus-apply.
- **Webhook event enum drift** (audit P1-1): openapi listed 5 events, code ships 6, conventions documented 2 — the closed-enum single-authority promise was three-way broken. Enum now derives from ContractSubjects() with a drift-guard test.
- Also: admin topup resolves usernames like its sibling routes (P1-2); /v1/stats topology gates behind internal token/admin key with a public liveness subset (P1-8); webhook creates wrap idempotency (P1-9); loadgen grew reads/writes/mixed faces with stage-level failure breakdown and a pooled HTTP client.
- Full audit (P0×1/P1×9/P2×23, maturity 7/10) archived: docs/api-audit-2026-11-29.md; bench evidence: docs/bench/api-audit-bench-2026-11-29.md.

### Added — MCP-2/3 (2026-11-28)
- **stdio transport**: `-stdio` flag on gvos-mcp — line-delimited JSON-RPC over stdin/stdout (the local-agent spawn model; stdout stays protocol-clean, logs on stderr). HTTP and stdio share one serveRPC dispatcher (no behavior drift between transports). E2e: three-request pipeline (initialize/tools-list/get_balance) over a piped stdin.
- **Money tool behind a confirmation flow (design §4, the deferred risk)**: `allocate_credit` (tenant-to-child transfer, same semantics as the HTTP tenant face). Two-phase: the first call answers with a preview + `confirm_token` (10-minute TTL, single-use, bound to the exact account/delta); only a repeat call carrying the token executes — and phase 2 derives its Idempotency-Key from the token, so an agent retrying the confirmation cannot double-transfer. Prompt-injection gets a preview string, not a transfer. Admin topup stays HTTP-only (an ops-console action with no agent in the loop). E2e: preview→confirm→execute, token-reuse rejected, bogus-token rejected, mismatched-replay rejected.
- Key-passthrough protocol documented in the design doc (§2/§3): the agent host passes the gvos Bearer key per tool call in `_meta.gvos_key`; the MCP process holds no credentials.

### Added — DTLS-SRTP (U5, 2026-11-28)
- GVOS_SRTP_DTLS compose switch: kamailio renders DTLS=passive in all three rtpengine offer sites when set (default stays the historical SDES flags — both modes verified live on the same stack, dual-mode handshake both ways). The entry-point substitution caught a classic en route: a | separator typo in the sed block (unterminated expression, restart-loop) — found by container-level bisect.
- test/srtp/run-pjsua-dtls.sh: e2e with a hard evidence chain — pjsua --srtp-keying=1 fingerprint offer, real playback audio (PCM16 tone.wav; pjsua rejects 8-bit WAV), tcpdump in rtpengine's network namespace (bridge unicast is invisible to side containers), dominant-packet-size assertion (SRTP PCMU+tag = 230B; plaintext = 182B; DTLS records vary). Both SDES and DTLS keyings PASS on the default and the DTLS-enabled stack.

### Added — media production readiness (B-line closeout, 2026-11-28)
- B-line three baselines re-verified on the new-code stack (17 commits past v0.5.0): SRTP e2e PASS, G722↔PCMU transcode PASS, recording pcap spool PASS (50,818 files) — zero media-plane regression across the API-surface work.
- `docs/media-production-readiness.md`: the production checklist — kernel-form gaps (xt_RTPENGINE, daemon MP3, kernel-throughput bench) vs userspace gaps (real-media capacity ladder, Opus, DTLS-SRTP, recording lifecycle, media observability panel) vs cross-cutting (multi-rtpengine load sharing, SLO alerts, port-pool-exhaustion drill), each with precondition and pass criterion. Closes handoff item #7 (capacity-ladder media caveat now points here).

### Added — MCP-1 shipped (2026-11-28)
- `internal/mcp` + `cmd/gvos-mcp`: the AI-agent face is real. JSON-RPC 2.0 over HTTP POST (streamable-HTTP shape, hand-rolled — zero SDK dependency, the churn-isolation was the design's stated reason for the separate process), 9 tools: the 6 read tools (balance/accounts/cdrs/usage/quote/route-preview), `originate_call` with FORCED `Idempotency-Key: mcp-<n>` (agent retries cannot double-dial), `call_status`, `cancel_call`. Auth passes through per call (`_meta.gvos_key`) — the process holds no credentials; tool errors surface as isError content, not protocol errors. E2e-tested against a real in-process core: initialize handshake, tools/list, read round trip, originate→cancel lifecycle, error-envelope semantics.

### Added — Go SDK surface + MCP design (Phase E, 2026-11-28)
- **sdk (Go) grown from the 4-method tenant stub to the real surface**: typed error envelope (`*APIError` with the stable codes + `IsCode`), all verbs via one `do`, tenant write plane (`ProvisionChild` with the one-time SIP credential, `Allocate` transfer), origination (`Originate` with Idempotency-Key, `CallStatus`, `CancelCall`), and a generic `Pager[T]` cursor walker for every list face. E2e-tested against a real in-process server (provision→allocate→originate→status→cancel→error-envelope round trip, incl. the INVALID_STATE 409).
- `docs/mcp-interface-design.md`: MCP face for AI agents — 8-tool first batch (read-heavy + originate/cancel with forced idempotency keys), independent `gvos-mcp` process (SSE + stdio), auth passes through to the existing ACL (zero new auth model), schemas generated from the openapi registry, money-touching tools deferred behind a confirmation-flow design. Slices MCP-1/2/3.

### Added — account disable (M6 remainder, 2026-11-28)
- `PATCH /v1/admin/accounts/{id} {enabled: false}`: admission (call start + origination) rejects disabled accounts with **403 DISABLED** — the row, balance and ledger stay untouched, re-enable is instant. Migration 017 adds the `enabled` column (default true, partial index on disabled). The bus snapshot carries the flag so replicas enforce it too. Memory-mode constructors (admin create, tenant provisioning, demo seed, test fixtures) default true.

### Added — depth closeout: capability endpoints, recording retention, tunables (2026-11-28)
- **Capability endpoints** (gap B-series, machinery that existed with no reader): `GET /v1/admin/accounts/{id}/tree` (charging chain via Store.Chain), `GET .../live` (live calls vs the account's caps), `GET /v1/admin/media/stats` (global stream count or per-call RTT/budget health), `POST /v1/admin/routes/preview` (LCR dry-run with cost-per-min and breaker states — routes nothing), risk counters join `GET /v1/admin/risk-rules`.
- **Recording delete + retention**: `DELETE /v1/recording/{call_id}/{track}` (row + storage object via the new recpipe.Deleter face) and the opt-in hourly retention purge (`GVOS_RECORDING_TTL_DAYS`, storage objects first, then rows).
- **Webhook retry policy is tunable**: `GET/PUT /v1/admin/webhooks/retry-policy` (minute steps, validated ascending; the Backoff schedule swaps live under a mutex — every reader goes through the accessor; persisted in the webhook_retry settings key).
- **Blocklist feed sources managed**: `PUT/DELETE /v1/admin/blocklist-sources` — spec validated, persisted (boot prefers it over GVOS_BLOCKLIST_SOURCES), the feed loop restarts hot.
- **Breaker config face**: `GET/PUT /v1/admin/gateways-breaker/config` (validated knobs, settings-persisted, applied live; the boot replay already read this key).
- Dead code removed: the unregistered Go-1.21 verb dispatchers (routeAccounts/Rates/Gateways/RatesLegacy/RiskLegacy/KeysLegacy, handleBlocklistLegacy) — audit-identified stragglers, unrouted for months.

### Added — gateway circuit breaker design (M12 ruling artifact, 2026-11-28)
- `docs/gateway-circuit-breaker-design.md`: the online gateway directory has no failure counting today (locked_until exists only in the dead legacy-bootstrap path). Design: CDR-settlement hook counters (no synchronous writes on the call path), per-gateway state machine with minimum-sample windows and exponential-backoff cooldowns, 404/486 explicitly not counted (callee problems are not gateway problems), route exclusion via the existing cfg.reload broadcast, breaker observation fields + unlock API (the original M12 ask, meaningful only once the breaker exists), boot replay from the CDR window.

### Added — tenant administration + settings inspection (remaining-list item, 2026-11-28)
- **Tenant CRUD**: `GET/POST/PATCH/DELETE /v1/admin/tenants` — the tenants table existed since migration 001 with one seeded row and no API (multi-tenancy was schema-only). Provision/rename/soft-delete with live-account guards (409 IN_USE), duplicate live names 409 (migration 016 adds the partial unique index), per-tenant currency. Memory mode: demo tenant read-only, writes 503.
- **Settings inspection**: `GET /v1/admin/settings` — the six runtime settings keys with their values, read-only by design (every mutable setting has a dedicated owning API; a generic write face would fork that authority). Memory mode 503.
- Route-rules tables decision recorded: activation deferred (LCR on gateways covers current routing; a route engine touches the edge) — the tables stay, the gap doc carries the ruling.

### Added — per-account pricing (rate groups end-to-end, 2026-11-28)
- **rate_group is no longer decorative**: accounts price calls against their own rate group, falling back to the default demo table. Before this, every account priced from the single demo table regardless of the rate_group column — per-account pricing existed in schema only. Admission (signaling + origination faces) picks the account's table; rebuildRates rebuilds all groups.
- Rate group CRUD: `GET/POST /v1/admin/rate-groups`, `DELETE /{name}` (refused 409 while live rates or account references remain; the demo group is protected as the pricing fallback); memory mode keeps its single implicit demo group (create answers 503 with the reason, like audit/ledger).
- `PUT /v1/admin/rates` takes an optional `group` (validated — unknown groups 400, the name/id split through ResolveRateGroup); `GET /v1/admin/rates` optionally filters by group and every row now carries its group name; `DELETE .../{prefix}` optionally scopes to a group.
- Account create/PATCH validate rate_group against the group table (400 on unknown — previously a typo silently priced from demo).
- **Rate quote**: `POST /v1/admin/rates/quote {dest, seconds, account_id?|group?}` — the list-price estimate with the per-minute/init/step breakdown (package allowance applies only at settlement, stated in the spec).
- Reports: `GET /v1/admin/reports?from=&to=` range reads across usage_daily (the single-day form stays).

### Added — M11 F1 origination core (click-to-call / AI outbound, 2026-11-28)
- **Customer origination face** (`POST/GET/DELETE /v1/calls`, API-key auth — the internal token is deliberately rejected): `POST` admits (blacklist both parties, rate presence, fraud engine, 60s-basis balance precheck, 5s same-pair anti-storm) then persists a pending row (migration 015 `calls`) and publishes `gvos.call.originate` for the outboard UAC dialer, which issues the INVITE with call_id = calls.id; 202 + call_id, lifecycle strictly asynchronous.
- **State machine driven by the existing signaling flow**: the UAC's INVITE lands as a normal /v1/call/start (advanceOrigination hooks on start/answer/end — originated calls only, terminal-guard idempotent); pending → dialing → answered → ended (release reason preserved); DELETE cancels (answered calls also get the teardown dispatch). The full billing lock/settle still rides the normal path — the calls row never bills.
- **`call.state` webhook contract event** (additive v1 key) on every transition, tenant-scoped via callOwners; event catalog updated (`gvos.call.originate` + call.state in api-conventions §7); OpenAPI documents the four routes.
- Multi-replica: peers track live originations via the bus subject; boot loads non-terminal rows so a restart never orphans a mid-flight lifecycle. PG-verified: create → start → answer → restart(re-tracked) → end → terminal, list filters by state.
- What ships later: the UAC dialer binary itself (edge-side consumer of the originate instruction — design doc §2 option B), display-number allowlist, F2 media_agent bridge, F3 campaigns.

### Changed — robustness closeout (remaining-list item 2, 2026-11-28)
- **Tenant CDR stream protocol maturity**: client pings are now answered with pongs (they used to be swallowed — well-behaved clients timed out); a 30s server heartbeat keeps LBs from reaping idle streams; slow consumers no longer lose frames silently — the drop count follows the next drained frame or heartbeat as a `{"ctrl":"dropped","n":N}` frame; and `?since=RFC3339` replays the disconnect window (PG history pages in PG mode, the ring in memory mode) before attaching live, acknowledged by a `{"ctrl":"resume"}` frame. (gvos-console portal patched alongside to skip ctrl frames.)
- **Media stream per-call scoping**: tenant/agent keys are now admitted with a scope check (the call must belong to their subtree — unknown calls deny without existence leak) instead of being locked out entirely; previously ANY operator key could listen to ANY call's audio, which pushed integrations toward key sharing. Internal token (edge) and admin/operator keep full access. Fail-closed behavior unchanged.
- **Webhook delivery-log retention**: the hourly purge now trims `webhook_deliveries` to 7 days (`GVOS_DELIVERY_TTL_DAYS` overrides) — the table used to grow without bound.
- **Accounts list pagination**: stable username order, `limit/cursor` + `total`/"next_cursor" (the last list face still dumping unbounded).
- Memory-mode account IDs switch to UnixNano suffixes (the HHMMSS form collided on same-second creates); recording playback refuses locators outside the configured archive root (defense in depth: the locator rides in a DB column nothing else vouches for).

### Added — contract alignment pack (gap analysis remaining-list item 1, 2026-11-28)
- OpenAPI spec caught up with the shipped surface: 51 paths now document every public route — single-account GET/PATCH/DELETE, ledger, audit, rate DELETE, webhook PATCH, tenant account provisioning/topup, tenant webhook DELETE, blocklist white-form DELETE — plus query-parameter schemas for the paginated/filtered faces (CDR filters account_id/dest/call_id/from/to, audit entity/tenant_id, paging pairs) and the closed webhook event enum in the description.
- Spec↔route consistency regression test: every endpoint the registry promises is probed against the live mux; a router-level 404 (plaintext) fails the test while handler-level 404s (JSON envelope) pass — this is the net that catches spec-promised/never-implemented interfaces (the recording-GET-405 class and a silently missed route registration).

### Added — M10 tenant write plane (authorization ruling: tenant funds+provisions, agent read-only, 2026-11-28)
- **Tenant-plane transfer semantics**: `POST /v1/tenant/accounts/{id}/topup` moves credit from the tenant root DOWN to a child (positive delta only — clawback is an admin action; both sides journaled as transfer-out/transfer-in in one PG transaction with the affordability check under row lock). A reseller cannot conjure credit; the ledger conservation invariant holds.
- **Tenant child provisioning**: `POST /v1/tenant/accounts` — username/name/rate_group (defaults to the tenant's own book)/initial_credit (allocated via the same transfer primitive, never from nothing); one-time SIP password response mirrors the admin create; agent role is read-only (403); subtree escape attempts answer a bare 404.
- `store.TransferCredit` (PG, single tx: row-locked debit, credit, dual ledger rows) and the idempotency face covers both new routes.

### Added — M11 design (approved for planning, 2026-11-28)
- `docs/click-to-call-design.md`: origination API design (F1 two-way callback → F2 AI outbound via the reserved media_agent destination → F3 campaigns); `POST /v1/calls` resource model, call state machine + call.state contract event, originate control-plane instruction with an outboard UAC microservice option, display-number allowlist and per-account origination CPS compliance guards.

### Added — P1 (gap analysis M6/M7/M8/M9, 2026-11-28)
- **Account lifecycle**: `PATCH /v1/admin/accounts/{id}` (name, rate_group, postpaid, max_debt, max_concurrent, max_cps, low_balance — credit deliberately excluded: balance moves only through topup/settlement so the ledger stays the single money story) and `DELETE /v1/admin/accounts/{id}` (soft delete via `deleted_at`; refused 409 HAS_CHILDREN while live children exist). Peer replicas apply the bus snapshot incl. an op=delete branch. Disabling an account remains future work — the schema/admission path has no enabled flag yet.
- **Audit-trail read**: `GET /v1/admin/audit?entity=&entity_id=&tenant_id=&limit=&cursor=` — the audit_log table had been written on every mutation since migration 001 with no reader. Keyset pagination on id; PG-mode only (memory mode answers 503 UNAVAILABLE rather than a silent empty trail).
- **Ledger read**: `GET /v1/admin/accounts/{id}/ledger` — balance_ledger movements (delta, post-movement balance, reason) with the same pagination contract. PG-mode only.
- **Webhook events 4/4** (roadmap Phase D's planned set is now complete): `account.low_balance` (threshold is a new account field `low_balance`, PATCH-able; fires at most once per hour per account, re-armed by topup; migration 014 adds the column), `risk.blocked` (fraud-engine block at call admission), `package.exhausted` (allowance crossing detected exactly via the new `RateResult.ExhaustedNow` — the old `FreeSecs==0 && BillableSecs==0` test fired on unrelated no-charge shapes). The subscribable-enum validation now lives in one place (`webhook.ContractSubjects`) instead of two drifting copies.
- **Webhook PATCH** `PATCH /v1/admin/webhooks/{id}` (url/events/active; the secret is deliberately immutable — delete + re-create is the rotation path) and **tenant webhook DELETE** `DELETE /v1/tenant/webhooks/{id}` (ownership enforced in the SQL WHERE / mem-sub tenant field; foreign endpoints 404).
- **Package unassign**: `PUT /v1/admin/packages {"unassign_account":...}` (same username-resolution rule as assign; bus op=unassign applied by replicas) and usage endpoint accepts the SIP username.
- **Rate delete**: `DELETE /v1/admin/rates/{prefix}` — PG retires rows via `ended_at` (history kept); memory mode drops from the list; broadcast entity=rate.

### Changed — P1 hardening
- Gateway full-set PUT/DELETE are serialized under a mutex — concurrent writers used to lose updates.
- Registrations and DID lists gained `?limit=&cursor=` server-side paging with stable ordering (Entries/List were unordered map walks) and a `total` field.
- Webhook delivery log gained keyset pagination (`next_cursor` on id) — previously clamped to the first page with no way forward.
- Tenant account-set resolution (the O(N×depth) tree walk on every request across six tenant routes) is cached for 5s, invalidated on account create/delete.
- Tenant stats: `today_spend`/`today_cdrs` read the `usage_daily` rollup in PG mode (the 10k ring silently truncated before; source is reported via `spend_source`), and the memory-mode scan snapshots the ring under the write lock and computes outside it — the full-ring walk under `cdrsMu` used to block `storeCdr`, the billing write path.

### Fixed — P1
- `UpdateAccountPatch` dropped its argument slice at the Exec call site (statements referenced $1..$N while pgx received none — caught by the PG-gated lifecycle test).
- `TestResetRuntimeState` (PG test helper) orders ledger deletion before test-account deletion (FK balance_ledger→accounts) so the PG suite passes on consecutive runs against one throwaway schema.

### Added
- `docs/api-gap-analysis.md`: five-pass API gap analysis (data-model × API, capability × API, per-route audit, roadmap/competitor commitments, cross-cutting conventions) with P0/P1/P2 missing-API and refactoring lists, all with file:line evidence, plus core/console ownership rulings per ADR-0002/0006.
- **CDR history query (PG authority)**: `GET /v1/admin/cdrs` and `GET /v1/tenant/cdrs` now read full history in PG mode via keyset pagination on `(start_time, call_id)` — the 10k memory ring stays the recent view in memory mode. Both faces gained server-side filters `account_id`/`dest`/`call_id`/`from`/`to` (previously parsed nowhere; console filters worked only against its mock). Tenant face rejects an out-of-scope `account_id` with 403. Cursors on PG are opaque base64; both faces share `items` + `next_cursor`.
- **Unified list envelope**: every admin/tenant list response now carries `items` + `count` (keys, risk-rules, registrations, gateways, dids, webhooks, axb-bindings, blocklist entries, tenant accounts/webhooks/usage/reports; tenant CDRs add `next_cursor` alongside the legacy `cursor`/`has_more`). The console read `items` everywhere — three classes of blank pages under the real core are fixed by this alone.
- **Single-account read**: `GET /v1/admin/accounts/{id}` (id or username; 404 envelope) — the console detail page used to pull the whole list and match client-side.
- **Stats counts**: `GET /v1/stats` now reports `counts:{accounts, gateways, registrations, tenants}` for the ops dashboard.
- **Blocklist listing**: `GET /v1/admin/blocklist-entries` returns the real entries (it used to return only a count) and `DELETE .../{id}` accepts `[black|white:]<src|dest>:<pattern>` so whitelist entries can finally be lifted (kind was hardcoded `black`).
- `migrations/014_api_keys_idempotency.sql`: `api_keys` (roadmap Phase B DDL), `idempotency_keys` (key + stored first response + TTL), `axb_bindings.ref` (stable binding ids across restarts).
- **API keys persist (migration 014)**: create/revoke write through to PG; boot loads the table into the in-memory acl store (hot path stays zero-IO); replicas converge via cfg.reload `keys` (re-pull, no key material on the bus); bootstrap mint is idempotent. Before this, a restart invalidated every issued key and replicas disagreed about auth.
- **AXB bindings persist (migration 010 table)**: bind/revoke write through, boot restores live bindings, cfg.reload `axb` snapshot converges replicas, hourly purge drops dead rows. A restart used to drop every binding and X-number dials 404'd until re-created.
- **Idempotency hardening**: registry keys are namespaced `"<METHOD> <path>|<client key>"` (the flat namespace cross-replayed responses across routes); PG mode stores reservations + responses in `idempotency_keys` with an hourly 24h purge, so replay survives restarts and works across replicas; memory-mode replays now carry the original content type; `PUT /v1/admin/packages` and `POST /v1/admin/keys` join the idempotent face.

### Changed
- **Rate limiter only guards the admin/tenant planes** (`/v1/admin/*`, `/v1/tenant/*`): it used to wrap the whole mux, clamping the signaling plane to ~20 rps/IP and shadowing the billing gate's own 429s. Bucket keying now hashes the bearer token from the header directly (the acl identity is injected only inside handlers, after the middleware runs — the per-key buckets were dead code before).
- `pg.LoadRates` split into `LoadRateRows` + table wrapper; `NewPGServer` backfills `rateList` so `GET /v1/admin/rates` shows the real price book in PG mode (it was permanently empty there) and `rebuildRates` no longer rebuilds from nil.
- DID PUT: omitted `enabled` now defaults to true — a DID registered without it used to land disabled (zero value) and silently never routed. Explicit `enabled:false` unchanged.
- Memory-mode webhook subscriptions now actually live in the dispatcher (create returned 201 while the subscription evaporated: list empty, nothing ever delivered); memory-mode webhook delete 404s on unknown ids instead of silently 200ing.

### Fixed
- `GET /v1/admin/recording` returns the toggle state (the OpenAPI-promised query half used to fall through to `requirePOST` and always 405); the toggle writes under `cfgMu`.
- `DELETE /v1/admin/gateways/{id}` persists via the `gateways` settings key — deleted gateways used to resurrect on restart/replica reload; the PUT-branch 401/405 double-write is fixed alongside.
- AXB `ttl_hours` NaN no longer slips past the default (NaN comparisons) into `ExpireAt`.

### Removed
- `/ui` deprecated spike admin console deleted (ADR-0006): routes `/ui`, `/ui/`, handler and the embedded `internal/api/ui.go` HTML (243 lines) are gone. Human-facing UI lives exclusively in gvos-console; core now serves only the JSON API, `/v1/stream/`, `/openapi.json`, `/healthz` and `/metrics`.
- `GET /v1/stats` no longer reports `caller_bal` (hardcoded demo account "1000"; dead in PG mode, consumed by nobody).
- **`/ui` deprecated spike admin console deleted** (ADR-0006): routes `/ui`, `/ui/`, handler and the embedded `internal/api/ui.go` HTML (243 lines) are gone. Human-facing UI lives exclusively in gvos-console; core now serves only the JSON API, `/v1/stream/`, `/openapi.json`, `/healthz` and `/metrics`.

## [0.5.0] — 2026-11-26

### Capacity (docs/bench/capacity-ladder-2026-11-26.md)
- **Single-node 20,000 concurrent calls, full stack, verified**: seven-step hold60 ladder 1k→2k→5k→9k→13k→17k→20k on one dev-machine compose stack; every step CDR=ledger exact to the cent (80,468 rows this session); PDD p99 65ms at 20k; Kamailio SHM peak 51MB/64MB. Matches the VOS5000 single-machine nominal (2万线) for signaling+billing; media-flow saturation remains B-line.
- `test/sipp/ladder2.sh`: concurrency-ladder runner with bench100-style quality gates.

### Added — DID inbound termination (callee-billed) (docs/did-inbound-design.md)
- `migrations/013_did.sql`: `dids` registry (number → owner account/destination type/destination) + `cdr.direction` ('in'/'out') + backfilled `gateway_id` write.
- Control plane: inbound bill-lock locks the **DID-owning account** (pipecat O1 resolved: callee-billed); inbound tariff = the owner's own rate group (zero rate schema change); src-scope screening of the carrier caller-ID; `media_agent` destination type is the reserved AI voice-agent seam (answered 501 — never bills what it cannot route).
- Admin API `POST/GET/DELETE /v1/admin/dids` + snapshot `GET /v1/internal/did-snapshot`; cfg.reload broadcast entity "did" (60s rebroadcast + 5s edge poll).
- Edge: `did` htable + `DID_INBOUND` branch (trunk INVITEs skip Digest — CIDR admission already gated), BILL_LOCK body carries `direction:inbound`; reply handling terminates `user` destinations via `lookup("location")` and `external` second legs via the control-plane pre-picked `gw_id`.
- E2E verified: carrier INVITE (no credentials) → registered user rings, answers, callee billed; CDR `direction='in'`; 3/3 calls, ledger parity exact.

### Fixed — media plane (B-line SRTP / transcode / recording, 2026-11-26)
- **`GVOS_MEDIA_OFF` empty string silently disabled media** (`#!trydefenv` defines on existence): entrypoint now `unset`s empty values. Evidence: rtpengine offer/answer=0 since bench10.
- **`generate SDES` / `replace-session-connection` are not valid rtpengine mr26 flags** (unknown→ignored). Offer/answer use `replace-origin` + `DTLS=off` (+ egress PCMU policy below).
- **`rtpengine_manage` after `t_continue()` runs as FAILURE_ROUTE** (module docs): treated as delete / skipped body rewrite. Offer moved to `branch_route[RTP_OFFER]`; answer hooked in `onreply_route`.
- SRTP e2e **PASS**: pjsua → 200 `RTP/SAVP` + `a=crypto` at rtpengine, `SRTP status: Active`.
- **Transcode baseline PASS (G722↔PCMU)**: offer flags `codec-mask-all codec-transcode-PCMU` (egress PCMU); answer restores offerer codec. Stock `gvos-pjsua` lacks runtime Opus (Dockerfile now pulls `libopus-dev` for rebuild); iLBC is not in rtpengine's transcoder set. Script: `test/srtp/run-pjsua-transcode.sh`.
- **Recording spool PASS (userspace)**: settings `recording.enabled=true` → `start_recording()` → eth pcap under `/recording/pcaps` + closed metadata under `/recording/metadata` (finalize via media `--timeout`; BYE-path `rtpengine_delete` only when `meta=>rec` is set). Keep `--recording-method pcap` — `proc` needs `xt_RTPENGINE` ("kernel table not open" in-container).
- **Recording daemon MP3**: compose `--profile recording` builds/runs; consumes `/proc/rtpengine/...` so **blocked without kernel module**. LocalFS/recpipe still watches `/output` for when host has kernel offload. Do not put `#` comments between entrypoint `\` continuations (they ate `--recording-*` flags).
- `test/srtp/run-pjsua-srtp.sh` corrected (reg-first stdin, realm/password/ports/DID pitfalls).

### Fixed — production hardening
- **F-7**: gv-core no longer Fatal-exits when PostgreSQL is unreachable at boot — capped-backoff retry (3s→30s, 20 attempts); the pool itself reconnected post-New all along.
- **Edge NATS authentication was broken end-to-end** (silent): compose never passed `GVOS_NATS_USER/PASSWORD` to kamailio, and the entrypoint rendered a `nats_user` modparam that this nats module build does not have (startup-fatal). Credentials now ride the URL userinfo (`nats://user:pass@host`, libnats-native).
- **AXB `rewrite_dest` was parked, never applied** (the "已接" claim in the AXB design doc): BILL_LOCK_REPLY now substitutes `$rU` for real — AXB and inbound-DID routing both depend on it.
- **Bill-lock reply envelope was never un-nested**: edge jansson paths addressed `{code, body:{...}}` as flat — `direction`/`rewrite_dest`/`gw_id`/`record` regexes missed or misread. Envelope flattened once (`blr_body`), regexes tolerate JSON spacing.
- **In-dialog ACK/BYE for user-terminated inbound calls** relayed to the outbound gateway (or self-looped on the DID R-URI): GW_CONTACT now rewrites the R-URI to the registered username and relays to the contact; 481 when offline.
- `deploy/kamailio-entrypoint.sh`: CRLF line endings made the entrypoint unexecutable after a Windows checkout (`exec: no such file or directory`).
- `deploy/k8s/05-kamailio.yaml`: `GVOS_CORE_HOST`/`GVOS_INTERNAL_TOKEN` were missing — the HTTP pollers fail-looped on `http://:8080/...` (observed on the live dev stack); `03-gv-core.yaml` DSN now takes `gvos-secrets/db-dsn` with an explicit dev fallback env.

### Added — security/ops
- **Admin/tenant API rate limiting** (`internal/api/ratelimit.go`): per-key-or-IP token bucket (default 100 burst / 20 rps; `GVOS_RATE_BURST`/`GVOS_RATE_RPS`, 0 disables), 429 + Retry-After; signaling/internal planes deliberately unlimited. Pentest leftover 1 closed.
- **Dev-credential telemetry**: `gvos_dev_credentials_total` counts authentications via `dev-internal-token` (signaling face) and the legacy admin constant; Prometheus alert `GvosDevCredentialsInUse` (critical) fires on any use.
- gvos-console: CI workflow (api: vet+test+build; web: npm ci + vue-tsc+vite build) — commands verified green locally.
- Dialog hash_size 16384 slots (20k-dialog benchmark headroom).

### Docs
- `docs/did-inbound-design.md` (new); `docs/02-architecture.md` F4 row corrected to ✅ (code had shipped `requireInternal` — the doc was stale); capacity ladder report under `docs/bench/`.
