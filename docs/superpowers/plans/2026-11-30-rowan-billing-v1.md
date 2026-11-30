# Rowan Billing v1 (Plan 5) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Subscriptions and credit purchases through Stripe, with every credit grant applied exactly once, built and tested against a local fake with no live account.

**Architecture:** The core owns billing because it owns the ledger. The BFF exposes one raw public webhook route that forwards unchanged bytes to the core, and session-authenticated routes to start checkout and open the customer portal. The core verifies signatures, records each event once, and grants credits in the same transaction that marks the event processed. Billing is off unless configured.

**Tech Stack:** Go standard library (`crypto/hmac`, `net/http`), PostgreSQL 17, React. No Stripe SDK.

**Spec:** `PRD.md` §6, `docs/ROADMAP.md` Stage 5.

## Global Constraints

- `ROWAN_BILLING=off` by default: routes return 503 `billing_unavailable`, screens show balances only, `rowanctl credits` keeps working.
- No live Stripe account, keys, prices or network calls in this plan. Test keys are fake strings. Live mode is refused until the user enables it.
- Every grant goes through `ledger.GrantPeriod` or `ledger.GrantTopup` semantics inside the event's transaction. Replayed, duplicated, concurrent or out-of-order events never grant twice.
- A refund, dispute or failed payment never deletes history and never makes a balance negative.
- Prices are configuration (`price id -> tier` or `price id -> credit pack`). No price is hard-coded; credit amounts come from `ledger.TierSpec`.
- Card data never touches Rowan. Secrets come from the environment and are never logged.
- Before coding, the implementer checks current Stripe documentation for signature format, event shapes and API version, and records the links and version in the code. Field names below are intent, not API fact.

## Review Focus

1. The same event delivered twice concurrently: one grant. Task 1.
2. `invoice.paid` before `checkout.session.completed`: the grant waits for the workspace link, or resolves it from the subscription, and is never lost. Task 2.
3. Plan change mid-period: credits already granted stay; the next period uses the new tier. Task 2.
4. Stripe retries for days after Rowan was down: all grants land once, in order of their own periods. Task 2.
5. A webhook with a valid signature for a workspace that does not exist, or for another account: recorded, not granted, alerted. Task 2.

## Waiting on the user

Exact prices; Stripe account owner; tax handling; what happens to credits after a refund or cancellation; signup credits; whether overage is automatic or bought.

### Task 1: Event intake

**Files:** Migration `0011_billing.sql`; create `services/core/internal/billing/{signature,events}.go`; route `POST /stripe/webhook`; BFF raw forward. Tests beside.

**Interfaces:** `billing.VerifySignature(payload []byte, header string, secrets []string, now time.Time) error` (constant time, 5 minute tolerance, several secrets for rotation). Tables `billing_events(event_id text PRIMARY KEY, type, payload jsonb, received_at, processed_at, error text)`, `billing_accounts(workspace_id uuid PRIMARY KEY, customer_id text UNIQUE, subscription_id text UNIQUE, status text, tier text, period_start, period_end, updated_at)`, `billing_grants(source_id text PRIMARY KEY, workspace_id, kind, credits, granted_at)`.

- [ ] Body limit 256 KiB; raw bytes preserved end to end; no session, API key or Origin check on this one route; unsigned, stale or altered requests are 400 and store nothing.
- [ ] Insert the event, then process; a processed event returns 200 without work; a processing failure leaves it unprocessed and returns 500 so Stripe retries. Unknown types are stored and acknowledged.
- [ ] Commit `feat(core): verified billing event intake`.

### Task 2: Subscription state and grants

**Files:** Create `services/core/internal/billing/apply.go`. Modify `ledger` only to expose transaction-taking variants of the two grant functions.

- [ ] Subscription created, updated, deleted: update account and workspace tier; ignore an event older than the stored state.
- [ ] Paid subscription invoice: `GrantPeriod` for that invoice's period, guarded by `billing_grants(source_id = invoice id)`. A paid credit pack: `GrantTopup`, guarded by its payment id.
- [ ] Failed payment: status only. Canceled: no new grants; existing lots expire normally; tier drops only at period end. Refund or dispute: recorded and flagged for the operator, no automatic credit removal.
- [ ] Tests for every Review Focus line, with `ledger.CheckInvariants` after each.
- [ ] Commit `feat(core): grant credits from paid invoices`.

### Task 3: Checkout and portal

**Files:** Create `services/core/internal/billing/client.go` (base URL configurable; fake server in tests), routes `POST /v1/billing/checkout`, `POST /v1/billing/portal`, `GET /v1/billing`; web page `/settings/billing`.

- [ ] Only browser sessions may start checkout or open the portal, never agent keys. Idempotency-Key required and forwarded. Return URLs come from configuration, not the request. The price must be in the configured list.
- [ ] Page: tier, status, renewal date, balances, buy credits, manage subscription. Works when billing is off.
- [ ] Commit `feat: billing checkout and portal`.

### Task 4: Reconciliation

- [ ] `rowanctl billing unprocessed` lists stuck events; `rowanctl billing retry --event ID` reprocesses one through the same code path.
- [ ] Commit `feat(core): billing operator commands`.
