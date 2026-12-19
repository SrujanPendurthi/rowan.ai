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
| 3 | Web app | `2026-11-21-rowan-web-v1.md` | Built and tested on `feat/web-v1`; browser click-through done 2026-12-04; merge approved 2026-12-18 and pending |
| 6 | Registry discovery and enrichment overlap guard | `2026-11-30-rowan-discovery-v1.md` | Built and tested on `feat/discovery-v1`; full-size load not tried |
| 7 | Deployment and account recovery | `2026-11-30-rowan-ops-v1.md` (account-free part) | Built on `feat/ops-v1`; CI workflow written, not yet run; images and backup scripts not run; hosting and email wait on decisions |
| Pilot | Real Florida data with real users | None | Not started |
| 5 | Stripe billing | `2026-11-30-rowan-billing-v1.md` | Built on separate unmerged branches (`feat/billing-v1`, `feat/billing-test-mode`), waiting on a Stripe test account |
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

### Stage 1: Finish Plan 3

Done when:

- Hydrogen's review of the last fix commit leaves no blocker or important finding.
- `make test` and the web production build pass.
- Opus accepts the task diff and the user approves the merge. (Approved 2026-12-18, merge pending.)
- Someone has clicked through the sourcing loop once in a real browser. Automated browser tests come in Plan 7. (Click-through done 2026-12-04.)

### Stage 2: Plan 6, registry discovery

**Why first:** `POST /v1/discovery/search` returns only companies already enriched in the workspace (`services/core/internal/api/handlers_buybox.go`). The loaded registry is read only by the per-candidate lookup in `registry/provider.go`. Users must therefore bring their own candidate list as CSV. Finding companies from a Buy-Box is the product's core promise and PRD §3 step 2, and a pilot without it would test the wrong thing.

Scope:

- Search `registry_entities` by the Buy-Box criteria the registry can answer, such as state, location and license type. Criteria it cannot answer stay unverified; they never exclude or include a company silently.
- Return candidates the user can select, quote and enrich. Search and quote cost 0 credits.
- Before enrichment is paid for, show name, city, license type and whether a post-sale proxy flag exists. Principals, contacts and citations come after.
- Post-sale signals as a filter or sort, always labeled as a proxy.
- Stop overlapping enrichment runs in one workspace from charging twice for the same lookup, including runs sent with different keys. This closes the limits left by Plan 3.
- The same endpoint for agent API keys.

Done when:

- From an empty workspace and no CSV, a user goes from Buy-Box to candidates to quote to enrichment to export.
- Two concurrent runs that share candidates charge each shared lookup once, proven by a test.
- Search against a full-size Florida load meets a response-time target set in the plan.

### Stage 3: Plan 7, deployment and account recovery

Scope:

- Hosting for core, BFF, web and PostgreSQL. Container builds.
- CI that runs `make test` and the web build on every push.
- Automated browser tests of the sourcing loop.
- Secrets, TLS, backups with a tested restore, error reporting and uptime alerts.
- Object storage for export artifacts and raw snapshots. Both use local disk today.
- Scheduled registry loads: DBPR weekly, SAM.gov monthly. Sunbiz files are fetched by hand because the state blocks automation.
- Email delivery, password reset and email verification.
- Retention jobs: expired and revoked sessions, and SAM records the source no longer allows to be shown, including workspace copies.
- Formatter for `apps/web` **(proposed)**.

One instance of each service is enough for the pilot. The rate limiters and login limiter are per-process and must move to shared storage before a second instance.

Done when:

- A new user can sign up, verify an email, reset a password and run the sourcing loop on the deployed site.
- A restore from backup has been performed and checked.
- A failing test blocks a merge.

### Stage 4: Florida pilot

Scope:

- First full Florida load. Tune the Sunbiz event keyword rules from the unmapped-event report.
- Check merge quality on a hand-labeled sample. Records that share only legal name, principal and state score 0.88 (`resolver/score.go`) against the 0.85 auto-merge threshold, so give that rule extra attention.
- Check exact-name recall, and decide whether fuzzy matching is needed.
- Pilot measurement commands exist (`rowanctl pilot merge-sample`, `rowanctl pilot name-recall`, and `TopUnmapped` from `rowanctl load sunbiz-events`).
- One or two searchers or small firms use it on a real thesis. Credits are granted by hand with `rowanctl`.

Done when these are measured and written down, with targets **(proposed)**:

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

## Decisions needed

| Decision | Needed by |
|---|---|
| Hosting provider and monthly budget | Stage 3 |
| Email provider and sending domain | Stage 3 |
| Reverse proxy in front of the BFF, so a trusted-proxy setting can give real client addresses to rate limits before email is turned on | Stage 3 |
| Retention period for restricted SAM records and old sessions | Stage 3 |
| How restricted SAM data is removed from workspaces, past exports and backups (`rowanctl retention restricted-sam` only reports today) | Stage 3 |
| Pilot users, and pilot targets | Stage 4 |
| Exact prices per tier, and Stripe account owner | Stage 5 |
| Commercial vendor, and whether to buy Florida UCC data | Stage 6 |

Terms of service, privacy policy and source-license review need a lawyer before outside users sign up in Stage 4.
