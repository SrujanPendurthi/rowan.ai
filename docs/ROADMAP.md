# Rowan Roadmap

Updated 2026-12-18. Scope comes from `PRD.md` and `Architecture.md`. Roles and review come from `docs/agent-workflow.md`.

This file orders the work and says when each stage is done. Each stage gets its own detailed plan in `docs/superpowers/plans/` when it starts, not before. Update this file when a stage starts or finishes.

Items marked **(proposed)** are the author's calls and have not been confirmed by the product owner.

## Where things stand

| Plan | Scope | Detailed plan | Status |
|---|---|---|---|
| 1 | Go core: ledger, resolver, evaluator, enrichment, export, agent API | `2026-11-20-rowan-core-v1.md` | Merged |
| 4 | Connectors: SAM.gov, Florida Sunbiz, Florida DBPR | `2026-11-20-rowan-connectors-v1.md` | Merged |
| 2 | BFF: accounts, sessions, API keys, proxy | `2026-11-21-rowan-bff-v1.md` | Merged |
| 3 | Web app | `2026-11-21-rowan-web-v1.md` | Merged to `main` on 2026-12-18 (with click-through fixes); browser click-through done 2026-12-04 |
| 6 | Registry discovery and enrichment overlap guard | `2026-11-30-rowan-discovery-v1.md` | Merged to `main` on 2026-12-18; synthetic full-size search-speed check passed (real-file timing stays in Pilot) |
| 7 | Deployment and account recovery | `2026-11-30-rowan-ops-v1.md` (account-free part) | Account-free ops part merged to `main` on 2026-12-18; local restore rehearsal passed (must repeat on deployed server); account recovery and live deployment wait on decisions |
| Pilot | Real Florida data with real users | None | Not started (pilot-prep fixes on `feat/pilot-prep-v1`; waiting on pilot users, lawyer, and Sunbiz files) |
| 5 | Stripe billing | `2026-11-30-rowan-billing-v1.md` | Built on separate unmerged branches (`feat/billing-v1`, `feat/billing-test-mode`), not merged to `main`; waiting on Stripe account owner and exact prices |
| 4b | More post-sale signals and commercial data | None | Not started |
| 8 | Teams | None | Not started |
| 9 | More states | None | Not started |

Plan numbers are labels, not order. Plans 1–5 and 4b keep the numbers used in existing documents.

## Order

```text
Plan 3 -> Plan 6 -> Plan 7 -> Pilot -> Plan 5 -> Plan 4b -> Plan 8 -> Plan 9
```

The pilot comes before billing (decided 2026-11-30): it tests whether the leads are worth paying for before payment code is built. If customers are already waiting to pay, do Plan 5 before the pilot. Plan 4b, 8 and 9 may be reordered by what the pilot shows.

## Stages

### Stage 1: Finish Plan 3 (Finished 2026-12-18)

Done when:

- Hydrogen's review of the last fix commit leaves no blocker or important finding. (Done.)
- `make test` and the web production build pass. (Done.)
- Opus accepts the task diff and the user approves the merge. (Approved and merged to `main` on 2026-12-18, with click-through fixes.)
- Someone has clicked through the sourcing loop once in a real browser. Automated browser tests come in Plan 7. (Click-through done 2026-12-04.)

### Stage 2: Plan 6, registry discovery

Plan 6 merged to `main` on 2026-12-18; the end-to-end sourcing loop, concurrent-run overlap tests, and synthetic full-size search-speed check pass. Real-file timing stays a Stage 4 pilot item.

**Why first:** Previously `POST /v1/discovery/search` returned only companies already enriched in the workspace (`services/core/internal/api/handlers_buybox.go`), while the loaded registry was read only by the per-candidate lookup in `registry/provider.go`—forcing users to bring their own candidate list as CSV. Finding companies from a Buy-Box is the product's core promise and PRD §3 step 2, and a pilot without it would test the wrong thing.

Scope:

- Search `registry_entities` by the Buy-Box criteria the registry can answer, such as state, location and license type. Criteria it cannot answer stay unverified; they never exclude or include a company silently.
- Return candidates the user can select, quote and enrich. Search and quote cost 0 credits.
- Before enrichment is paid for, show name, city, license type and whether a post-sale proxy flag exists. Principals, contacts and citations come after.
- Post-sale signals as a filter or sort, always labeled as a proxy.
- Stop overlapping enrichment runs in one workspace from charging twice for the same lookup, including runs sent with different keys. This closes the limits left by Plan 3.
- The same endpoint for agent API keys.

Done when:

- From an empty workspace and no CSV, a user goes from Buy-Box to candidates to quote to enrichment to export. (Implemented and tested.)
- Two concurrent runs that share candidates charge each shared lookup once, proven by a test. (Implemented and tested.)
- Search against a full-size Florida load meets a response-time target set in the plan. (Done on synthetic data: 1.66M registry rows — 1.4M Sunbiz, 160k DBPR, 100k SAM — and 139k signals in a 3.8 GB native PostgreSQL 17 database on Mac on 2026-12-18. API medians with the city index against a 5 s search timeout: 1–5 ms for state, NAICS, city, license, and paging; 22 ms for license plus a large city; ~385 ms for post-sale only, 1.8 s on the first uncached call; 150 ms for the license-type list. Production hardware and real Florida files will differ; real-file timing stays a pilot item.)

### Stage 3: Plan 7, deployment and account recovery

The account-free ops part (production Compose, Dockerfiles, CI workflow, backup/restore scripts, and session, idempotency, and restricted-SAM reporting commands) merged to `main` on 2026-12-18. Local backup/restore rehearsal passed; live deployment, deployed-server restore verification, automated browser tests, object storage, scheduled loads, restricted-SAM removal, and email-backed account recovery remain.

Scope:

- Hosting for core, BFF, web and PostgreSQL on one small server running production Compose behind an HTTPS reverse proxy. Container builds.
- CI that runs `make test` and the web build on every push.
- Automated browser tests of the sourcing loop.
- Secrets, TLS, backups with a tested restore, error reporting and uptime alerts.
- Object storage for export artifacts and raw snapshots. Both use local disk today.
- Scheduled registry loads: DBPR weekly, SAM.gov monthly. Sunbiz files are fetched by hand because the state blocks automation.
- Transactional email delivery, password reset and email verification.
- Retention jobs: delete sessions 30 days after expiry (`rowanctl retention sessions`), and remove restricted SAM records from live workspaces promptly while letting backups age out (`rowanctl retention restricted-sam` only reports today; removal and past-export handling await lawyer confirmation).
- Formatter for `apps/web` **(proposed)**.

One instance of each service is enough for the pilot. The rate limiters and login limiter are per-process and must move to shared storage before a second instance.

Done when:

- A new user can sign up, verify an email, reset a password and run the sourcing loop on the deployed site.
- A restore from backup has been performed and checked. (Exercised locally on 2026-12-18 on Mac with native PostgreSQL 17 and the 3.8 GB synthetic dataset — `scripts/test-restore.sh` passed, and full-size backup/restore took 12 s for a 241 MB bundle and 73 s into an empty database with matching row counts, content hashes, indexes, and constraints; must be repeated on the deployed server.)
- A failing test blocks a merge.

### Stage 4: Florida pilot

Scope:

- First full Florida load. Tune the Sunbiz event keyword rules from the unmapped-event report.
- Re-time discovery search on real Florida files (synthetic Stage 2 benchmarks may differ from production hardware and real data).
- Check merge quality on a hand-labeled sample. Records that share only legal name, principal and state score 0.88 (`resolver/score.go`) against the 0.85 auto-merge threshold, so give that rule extra attention.
- Check exact-name recall, and decide whether fuzzy matching is needed.
- Pilot measurement commands exist (`rowanctl pilot merge-sample`, `rowanctl pilot name-recall`, and `TopUnmapped` from `rowanctl load sunbiz-events`).
- One or two searchers or small firms use it on a real thesis. Credits are granted by hand with `rowanctl`.

Done when these are measured and written down, with targets:

| Measure | Target |
|---|---|
| Wrong auto-merges in a hand-labeled sample of 200 | 2 or fewer |
| Pilot user says a lead is worth contacting, out of 50 reviewed | 10 or more |
| Post-sale proxy flags that a user agrees are plausible, out of 20 | 10 or more |
| Pilot users who would pay the Solo price | At least 1 |

The output is a short report that decides the order of Plans 4b, 8 and 9. If the targets are missed, fix data coverage before building billing.

### Stage 5: Plan 5, billing

Scope:

- Stripe subscriptions for the three tiers. PRD §6 gives price ranges for two tiers and a floor for the third, so exact prices are needed.
- Automatic monthly credit grants, replacing `rowanctl credits grant-period`. Overage purchase at the tier rate.
- Signup credits, plan changes, cancellation, failed payments and refunds.
- Billing screens. Signup abuse controls.

Done when:

- A customer can subscribe, receive credits, buy more, change plan and cancel without operator help.
- Replayed or out-of-order Stripe events never grant credits twice, proven by tests.

### Stage 6: Plan 4b, more signals and commercial data

PRD v1 lists these sources; only registry changes exist today.

- UCC filings. Florida's data is paid.
- Broker-listing removals, and domain and leadership changes. These need a web crawler on the existing polite fetcher.
- New-holdco detection across Sunbiz officers.
- A commercial enrichment vendor, with its export terms enforced by `export_policy` and its values marked `commercial_estimate`.

Done when: each new source has cited facts, correct quality status, terms checked and recorded, and a measured gain on the pilot's lead-quality table.

### Stage 7: Plan 8, teams

Scope: invites, roles, several users in one workspace, shared review, "log out everywhere", and an audit of who merged, split and exported. Buy-Box edit and delete, company search, and export history.

Done when: two users in one workspace can share a review queue, and a removed user loses access at once.

### Stage 8: Plan 9, more states

One registry and licensing loader per state. Choose states by pilot demand. `README.md` describes all three current sources as Florida-scoped; confirm what the SAM.gov loader filters before widening it.

Done when: a second state meets the pilot's merge-quality target.

## v1 is done when

PRD §7 holds on the deployed product with real data: the end-to-end sourcing loop, ledger integrity, and agent API parity. This needs Stages 1–6. Teams support the PRD's second persona, and more states are growth, so neither blocks v1 **(proposed)**.

## Out of scope: v2

From PRD §2: outbound email, SMS and call sequencing; CRM reply tracking; CIM and financial parsing; add-back audits; SBA and debt modeling; valuation and underwriting memos.

## Decided

- **2026-11-30:** Run the Florida pilot before building/merging Stripe billing (`Plan 5`).
- **2026-12-18:** Deploy on one small server running production Compose (`compose.prod.yml`) behind an HTTPS reverse proxy.
- **2026-12-18:** Use a transactional email service.
- **2026-12-18:** Delete sessions 30 days after expiry.
- **2026-12-18:** Remove restricted SAM records from live workspaces promptly and let backups age out, with a lawyer to confirm this and past exports.
- **2026-12-18:** Accept the Stage 4 pilot targets.
- **2026-12-18:** Charge one credit per company per cache window.
- **2026-12-18:** Hide `overall_score` in the UI and CSV exports until it can be explained.
- **2026-12-18:** Tag `fl_dbpr` records without a DBA or recognized business suffix as `individual_licensee`.

## Decisions needed

| Decision | Needed by |
|---|---|
| Hosting provider and monthly budget | Stage 3 |
| Domain (`rowan.ai` is not owned) and email provider | Stage 3 |
| Lawyer (terms of service, privacy policy, source-license review, and confirming restricted SAM retention and past exports) | Stage 4 |
| Pilot users, and Florida Sunbiz files (manual SFTP) | Stage 4 |
| Exact prices per tier, and Stripe account owner | Stage 5 |
| Commercial data vendor, and whether to buy Florida UCC data | Stage 6 |
