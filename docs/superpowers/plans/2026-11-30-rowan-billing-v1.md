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

### Task 2: Grants and entitlement from paid invoices (redesigned 2026-11-30)

Two reviews showed that deriving entitlement from subscription snapshots fails when events are late, repeated or out of order. Money received is the only input that matters.

**Files:** `services/core/internal/billing/*`, `ledger`, migrations folded into one unreleased `0011_billing.sql`.

**Rules:**
1. A workspace links to one Stripe customer. It is not bound to a subscription. The link comes from stored customer id or our own checkout metadata; a conflict is flagged, never granted.
2. A qualifying paid invoice (status paid, total above 0, reason create or cycle, exactly one recurring non-proration line with positive amount and quantity 1, known tier price) records one paid period and grants once, keyed by invoice id. Payment from customer balance qualifies. Anything else paid is flagged for the operator.
3. Effective tier = the higher of the workspace base tier and the best tier among paid periods covering now, each extended by a grace of 72 hours so a renewal can settle. Nothing else changes the tier. It is recomputed by one function, in the event transaction and by the sweep.
4. `workspaces.base_tier` is the tier set by an operator or signup. Billing never writes it.
5. Subscription events update display fields only (status, renewal date). Order errors there cannot affect credits or tier.
6. The same subscription may not grant two overlapping periods; the second is flagged. Different subscriptions may both grant: both were paid. Manual and Stripe overlap keeps the existing rule.
7. Missing link: stay unprocessed and retry without an expiry; visible to the operator.
8. Refund, dispute, credit note, proration and cancellation never remove credits or tier automatically; they are flagged. A cancelled subscription's paid period runs to its end.

- [ ] Tests for every rule and for each event sequence in the two reviews, in every delivery order that differs, with `ledger.CheckInvariants`. One property test applies a fixed set of events in shuffled, duplicated order and expects the same credits and the same tier.
- [ ] Commit `refactor(core): derive billing entitlement from paid invoices`.

**Product calls for the user:** the 72-hour grace; mid-period upgrades take effect at the next paid cycle (the proration payment is flagged); refunds do not claw back credits.

### Task 3: Checkout and portal

**Files:** Create `services/core/internal/billing/client.go` (base URL configurable; fake server in tests), routes `POST /v1/billing/checkout`, `POST /v1/billing/portal`, `GET /v1/billing`; web page `/settings/billing`.

- [ ] Only browser sessions may start checkout or open the portal, never agent keys. Idempotency-Key required and forwarded. Return URLs come from configuration, not the request. The price must be in the configured list.
- [ ] Page: tier, status, renewal date, balances, buy credits, manage subscription. Works when billing is off.
- [ ] Commit `feat: billing checkout and portal`.

### Task 4: Reconciliation

- [ ] `rowanctl billing unprocessed` lists stuck events; `rowanctl billing retry --event ID` reprocesses one through the same code path.
- [ ] Commit `feat(core): billing operator commands`.

## Before enabling test mode

Review of `a751770` (2026-11-30). None of these are reachable while `ROWAN_BILLING=off`.

- [ ] A replayed idempotency key can return the URL of a checkout session that a newer request already expired; an old key whose record is gone can expire the newer session.
- [ ] A customer who cancelled immediately and still has paid days cannot resubscribe, while the page still offers it. Decide: block with a clear end date, or allow. The check also ignores the 72-hour grace.
- [ ] A definite Stripe 4xx on session creation leaves the pending request stuck: retried for 23 hours, then "needs review" with no operator command to clear it.
- [ ] On browsers without the Navigation API, buttons unlock after 5 seconds; page restore does not reload status.
- [ ] `compose.prod.yml` does not pass `ROWAN_STRIPE_SECRET_KEY` or `ROWAN_WEB_ORIGIN` to core.
- [ ] Tests for the paths above, and concurrent webhook delivery against `rowanctl billing retry`.

## Before live mode

Resolve "Waiting on the user", remove the test-only gates deliberately, and run the flow in a real Stripe test account end to end.
