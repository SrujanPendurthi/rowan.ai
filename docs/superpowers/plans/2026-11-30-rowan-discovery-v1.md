# Rowan Discovery v1 (Plan 6) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A user with an empty workspace finds companies from a Buy-Box in the loaded registry, quotes and enriches them without a CSV, and overlapping runs never charge twice for the same lookup.

**Architecture:** A read-only `registry.Search` queries `registry_entities` and returns a redacted candidate with an opaque `public_id`. The same candidate, sent to quote or run with `ids.registry_id`, resolves to that registry row. A lease row lets one enrichment run per workspace execute at a time.

**Tech Stack:** Go 1.26, PostgreSQL 17, existing BFF proxy, React 19, zod. No new dependencies.

**Spec:** `docs/ROADMAP.md` Stage 2, `PRD.md` §3, `AGENTS.md`.

## Global Constraints

- Search and quote cost 0 credits and never write `credit_buckets` or `credit_ledger_entries`.
- Before enrichment the API shows only: name, city, state, license type, proxy flag, source system, `data_quality_status`, criterion statuses, `already_enriched`, and an opaque id. Never principals, agents, addresses, filing or license numbers, or citations.
- A criterion the registry cannot answer is `UNVERIFIED_LOW_CONFIDENCE`. It never excludes a company.
- A proxy flag is always labeled a post-sale proxy. A name-based link is labeled `name_match`, not `own_record`.
- Schema changes only in `migrations/`. Compute limits in `docs/agent-workflow.md` and the brief apply.

## Review Focus

1. Company in two sources (DBPR and SAM): shown twice, enriched once each; the second run must not double-charge the same `registry_id`. Test in Task 3.
2. Buy-Box with only revenue or headcount criteria: every state is eligible, all results unverified, response is bounded. Test in Task 2.
3. Registry row deleted (tombstone) between search and enrichment: zero-hit, refunded. Test in Task 3.
4. Cursor reused with different filters: 400, not wrong rows. Test in Task 2.
5. Run crashes holding the lease: the next run starts after the lease expires. Test in Task 1.

## Decisions made overnight

- One run per workspace at a time. Simpler than per-lookup claims; a parallel caller gets `409 enrichment_busy` and retries.
- Sunbiz is not searched by default: it lists every Florida entity, with no industry code. Users may select it.
- A DBPR row without a DBA shows the licensee name as its name, because that is the business name on file.
- No mapping from license codes to NAICS: it would be an inference presented as a filing.

### Task 1: One enrichment run per workspace

**Files:** Create `migrations/0007_enrichment_leases.sql`. Modify `services/core/internal/enrich/enrich.go`, `services/core/internal/api/server.go`. Test `services/core/internal/enrich/lease_test.go`, `services/core/internal/api/*_test.go`.

**Interfaces:**
- Produces: table `enrichment_leases(workspace_id uuid PRIMARY KEY REFERENCES workspaces(id), run_id uuid NOT NULL, expires_at timestamptz NOT NULL)`; `enrich.ErrWorkspaceBusy`; HTTP 409 code `enrichment_busy`, transient, with `Retry-After: 5`.

- [ ] Test `TestConcurrentRunsShareLookupsChargeOnce`: two `Run` calls, different keys, same candidates, a provider that blocks. The second returns `ErrWorkspaceBusy` and leaves no run row, no reservation and no ledger entry. After the first finishes, retrying the second key succeeds with `Cached` hits and `CreditsCommitted == 0`.
- [ ] Test `TestLeaseExpires`: a lease with `expires_at` in the past is taken over. `TestLeaseReleasedOnFailure`: released after provider failure, insufficient credits and panic. `TestReplayIgnoresLease`: a finished key replays while another run holds the lease. `TestOtherWorkspaceUnaffected`.
- [ ] Test at the API: 409 `enrichment_busy`, not stored, same key later succeeds.
- [ ] Implement: acquire after `claimRun` returns a new run and before `freshCache`; `INSERT ... ON CONFLICT (workspace_id) DO UPDATE ... WHERE enrichment_leases.expires_at < $now RETURNING`; TTL `abandonedAfter`. Busy drops the run row. Release with `DELETE ... WHERE workspace_id AND run_id` on a non-cancelled context in a defer. Do not hold a database connection for the run. Confirm the TTL exceeds `runTimeout` plus settle time.
- [ ] Commit `feat(core): serialize enrichment runs per workspace`.

### Task 2: Registry search

**Files:** Create `migrations/0008_registry_search.sql`, `services/core/internal/registry/search.go`, `services/core/internal/api/handlers_discovery.go`. Modify `server.go` routes, `provider.go` citations. Tests beside each.

**Interfaces:**
- Migration adds to `registry_entities`: `public_id uuid NOT NULL DEFAULT gen_random_uuid() UNIQUE`; stored generated `naics text`, `city text`, `license_type text` (from `entity`); index `(state, legal_name, public_id)`; and an index on `registry_signals(observed_at)`. `public_id` survives reloads (the upsert must not change it).
- Produces: `registry.Search(ctx, pool, SearchParams) (SearchPage, error)`; `POST /v1/discovery/candidates` `{buy_box_id, sources?: ("sam"|"fl_dbpr"|"fl_sunbiz")[], license_types?: string[], city?: string, proxy_only?: bool, limit?: 1..100 default 50, cursor?: string}` returning `{buy_box_id, filtered_by: string[], unverified: string[], candidates: [{registry_id, name, city, state, source_system, license_type, data_quality_status, proxy_flag: "own_record"|"name_match"|"none", proxy_label: "post_sale_proxy"|"none", already_enriched, fit, criteria: [{criterion,status,data_quality_status}]}], next_cursor: string|null}`.

- [ ] Fix `provider.go`: cite SAM's `primary_naics` as field `naics` too, because `evaluate` reads `naics`; test that a SAM row makes `naics_in` `MET`. Keep the `primary_naics` citation.
- [ ] Tests: state and NAICS include/exclude; SAM row with non-matching NAICS excluded; DBPR row with no NAICS kept as unverified; exclusion lists; source default and selection; city and license filters; paging without gaps or repeats across equal names; cursor bound to a hash of buy box, filters and workspace (mismatch or garbage is 400); another workspace's Buy-Box is 404; response JSON contains no principal, agent, address, external ref or citation; zero rows written to credit tables; `proxy_flag` own record, name match and none, inclusive 6-9 month window same as `proxy.Analyze`; `proxy_only`.
- [ ] Implement with parameterized SQL and keyset paging on `(legal_name, public_id)`. Build `criteria` with `evaluate.Evaluate` on the same citations enrichment would produce, then strip observed values and citations. Verified `NOT_MET` rows are excluded and the criterion is listed in `filtered_by`. Compute name-match flags only for the returned page, plus the `proxy_only` path from in-window signals.
- [ ] Statement timeout 5 s for the search, mapped to 503 `search_timeout`.
- [ ] Commit `feat(core): search the registry from a Buy-Box`.

### Task 3: Enrich a discovered company

**Files:** Modify `registry/provider.go`, `enrich` request handling if needed. Tests beside.

**Interfaces:** Consumes `registry_id`. `Provider.Lookup` accepts `IDs["registry_id"]`.

- [ ] Tests: `registry_id` returns that row first plus same-name same-state rows from other sources within `MaxPerSource`; unknown or tombstoned id is a zero-hit and refunds; malformed uuid is a zero-hit, not a 500; quoting then running through the API works; two registry rows of one company do not double-charge the same id; cache key includes `registry_id`; a supplied name that disagrees with the id is ignored in favor of the row.
- [ ] Implement in `Lookup` before other IDs. `NormID` uppercases values: compare UUIDs case-insensitively.
- [ ] Commit `feat(core): enrich registry search results`.

### Task 4: Web discovery page

**Files:** Create `apps/web/src/discovery/DiscoverPage.tsx`, `apps/web/test/discover.test.tsx`. Modify `App.tsx`, `BuyBoxDetailPage.tsx`, `EnrichPage.tsx`, `apps/bff/src/core/schemas.ts`.

**Interfaces:** Consumes Task 2 and 3 JSON. Route `/buy-boxes/:id/discover`. Reuses the existing quote/run flow; extract it from `EnrichPage` into a shared component so both pages keep one idempotency implementation.

- [ ] Tests: results render name, city, license type, quality badge, and "Post-sale proxy (possible name match)" wording; select rows across pages, max 500; quote and run send `{ref, legal_name, state, ids:{registry_id}}`; already-enriched rows are marked; stale responses ignored on filter change; load-more appends; unverified criteria named in plain words; 409 `enrichment_busy` shows "Another run is in progress" and keeps the selection; empty state explains what was filtered.
- [ ] Implement; link "Find companies" from the Buy-Box page before "Add candidates".
- [ ] Commit `feat(web): find companies from a Buy-Box`.

### Task 5: End-to-end and docs

- [ ] Go e2e: load small SAM, DBPR and Sunbiz fixtures, create a Buy-Box, search, quote, run, export with no CSV, through HTTP with an agent key. BFF e2e: the same path through `/api/v1`.
- [ ] README: discovery endpoint and an agent example. Hydrogen drafts.
- [ ] `EXPLAIN` the search on a generated set large enough to prove the index is used; record the plan and time. Full-size Florida timing is a pilot item.
- [ ] Commit `test: cover registry discovery end to end`.
