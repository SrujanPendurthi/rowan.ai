# Rowan core

Rowan core is the agent-facing service behind `rowan.ai`. It resolves company records from public and commercial sources into canonical entities (auto-merge at score `>= 0.85`, review queue at `0.55–0.84`), evaluates them against a buy box with cited facts (`MET`, `NOT_MET`, or `UNVERIFIED_LOW_CONFIDENCE` for anything not backed by a `verified_filing`), meters enrichment through a transactional credit ledger, and exports policy-gated CSVs. Output is thesis match plus cited facts, not advice.

## Prerequisites

Go (see `go.mod`), Docker with Compose, `curl`.

## Run

```sh
make db-up        # Postgres on :54329
make test         # full suite, -race, needs the DB
make test-short   # no DB

export DATABASE_URL='postgres://rowan:rowan@localhost:54329/rowan?sslmode=disable'
ROWAN_PROVIDER=fake ROWAN_ARTIFACT_DIR=./artifacts go run ./services/core/cmd/core   # :8080, or set PORT
```

The server migrates the database on start. `ROWAN_PROVIDER=fake` returns zero hits for every lookup. `ROWAN_PROVIDER=registry` answers lookups from loaded public-record data (see Data sources).

## Seed

`rowanctl` reads `DATABASE_URL`. Workspace and key creation commands print the IDs they create.

```sh
go run ./services/core/cmd/rowanctl workspace create --name acme --tier solo        # prints workspace_id
go run ./services/core/cmd/rowanctl key create --workspace $WS --cap 500 --rate 60  # prints key_id and token
go run ./services/core/cmd/rowanctl credits grant-period --workspace $WS --period 2026-11-01
go run ./services/core/cmd/rowanctl credits topup --workspace $WS --credits 100
```

The token is shown once; only its hash is stored. `--cap` is the key's monthly spend cap in credits, `--rate` is requests per minute.

## Data sources

Three public registries feed `ROWAN_PROVIDER=registry`. All are Florida-scoped in v1. Every citation is `verified_filing`.

| Source | System | How to get the file |
|---|---|---|
| SAM.gov public monthly entity extract | `sam` | `fetch sam` (needs `SAM_API_KEY`), or download the `.zip`/`.dat` yourself |
| Florida Sunbiz corporate + event files | `fl_sunbiz` | Manual, via the state's SFTP (the download page blocks automation) |
| Florida DBPR contractor/electrical licenses | `fl_dbpr` | `fetch dbpr` (weekly public CSVs) |

```sh
export DATABASE_URL=...  ROWAN_SNAPSHOT_DIR=./data/snapshots   # snapshot dir defaults to ./data/snapshots
go run ./services/core/cmd/rowanctl load sam SAM_PUBLIC_MONTHLY_V2_20261101.ZIP
go run ./services/core/cmd/rowanctl load sunbiz-corp cordata.txt
go run ./services/core/cmd/rowanctl load sunbiz-events corevent.txt
go run ./services/core/cmd/rowanctl load dbpr CONSTRUCTIONLICENSE_1.csv
go run ./services/core/cmd/rowanctl fetch dbpr                    # downloads both DBPR files, then loads each
SAM_API_KEY=... go run ./services/core/cmd/rowanctl fetch sam --month 11/2026
```

Each command prints its load stats as one JSON line. Re-loading a file is idempotent. Changes between loads become dated signals that feed each company's `proxy_summary`.

- A personal SAM.gov key allows 10 requests/day. Use one `fetch sam` per month; the key is never stored or printed.
- Registry data is shared public data (global tables). `source_records`, companies, and credits stay per workspace.
- Fetched files are cited by source name (DBPR URL file name; SAM `SAM_PUBLIC_MONTHLY_V2_YYYYMM.zip` built from `--month`), like `load`.
- Schedule `fetch dbpr` weekly and `fetch sam` monthly from cron; there is no in-process scheduler.

## Use

```sh
export KEY=rk_live_...   # token from `key create`

# Quote: free, writes nothing.
curl -X POST localhost:8080/v1/enrichment/quote -H "Authorization: Bearer $KEY" \
  -d '{"candidates":[{"ref":"a","legal_name":"Acme LLC","state":"OH"}]}'

# Run: billable. Idempotency-Key is required; retry with the same key and body to replay, never to double-charge.
curl -X POST localhost:8080/v1/enrichment/run -H "Authorization: Bearer $KEY" -H 'Idempotency-Key: run-001' \
  -d '{"candidates":[{"ref":"a","legal_name":"Acme LLC","state":"OH"}]}'

curl localhost:8080/v1/credits -H "Authorization: Bearer $KEY"
```

One credit per billable lookup; zero-hit and failed lookups are refunded. Other routes: `/v1/buy-boxes`, `/v1/discovery/candidates`, `/v1/discovery/search`, `/v1/companies/{id}`, `/v1/companies/{id}/split`, `/v1/review-queue`, `/v1/exports`.

### Registry discovery

`POST /v1/discovery/candidates` searches the loaded registries against a Buy-Box. It costs 0 credits. Results show name, city, state, license code, source, quality status, criterion statuses and a post-sale proxy flag. Principals, agents, addresses, filing numbers and citations come after enrichment.

| Request field | Default | Notes |
|---|---|---|
| `buy_box_id` | required | Must belong to the key's workspace |
| `sources` | `["fl_dbpr","sam"]` | Also `fl_sunbiz`, which lists every Florida entity |
| `license_types` | `[]` | DBPR occupation codes, at most 50 |
| `city` | `""` | Case-insensitive exact match |
| `proxy_only` | `false` | Only companies with an in-window proxy signal or a same-state name match |
| `limit` | `50` | 1-100 |
| `cursor` | `""` | `next_cursor` from the previous page of the same search |

`filtered_by` lists criteria that excluded verified mismatches. `unverified` lists criteria the registries could not answer; they never exclude a company. `proxy_flag` is `own_record`, `name_match` or `none`; `name_match` is a same-name, same-state record. Neither is a confirmed sale. A search over 5 seconds returns `503 search_timeout`.

```sh
curl -X POST localhost:8080/v1/discovery/candidates -H "Authorization: Bearer $KEY" \
  -d '{"buy_box_id":"'$BOX'","city":"Tampa"}'

# Run with the registry_id of a result. The id decides which company is looked up.
BODY='{"buy_box_id":"'$BOX'","candidates":[{"ref":"a","legal_name":"Acme HVAC LLC","state":"FL","ids":{"registry_id":"'$REG_ID'"}}]}'
curl -X POST localhost:8080/v1/enrichment/run -H "Authorization: Bearer $KEY" -H 'Idempotency-Key: discover-001' -d "$BODY"
```

Only one enrichment run per workspace executes at a time. A second run gets `409 enrichment_busy` and charges nothing; retry it with the same key and body.

### Idempotency and limits

- The `Idempotency-Key` namespace is per workspace: keys are shared across all API keys in a workspace.
- Stored responses replay for the same key and body. A different body under the same key returns `409`.
- Operators can prune finished idempotency records with `rowanctl retention idempotency --older-than 168h --apply`. A pruned Buy-Box, export, split or review key can execute again. Run and reservation keys are never pruned.
- Responses not stored under an idempotency key are: `402`, `403 spend_cap_exceeded`, `409 request_in_progress`, and `409 idempotency_key_reuse`; all other 4xx are stored. After fixing a stored 4xx (for example `400`), send a new key with the changed request.
- `402` and `403 spend_cap_exceeded` are not stored, so the same key and body succeeds after a top-up or a raised cap, and is charged once.
- A run takes at most 500 distinct candidate refs (`400 invalid_request` above that). Candidates sharing one identity are looked up and billed once.
- A run that stops early (timeout or provider rate-limit error) returns HTTP `200` once persisted, with `"status": "partial"` and an `"unprocessed"` count; credits for unprocessed candidates are refunded. The same key and body replay the stored response.
- JSON responses apply the same tier `export_policy` gating as CSV exports: gated `field_value`, criterion `observed`, and `display_name` are `"[REDACTED]"`.

## Billing

Billing defaults to off. The billing page still shows your balances and plan. To enable Stripe test mode, set `ROWAN_BILLING=test` on the core and BFF. The core also requires:

| Variable | Purpose |
|---|---|
| `ROWAN_STRIPE_SECRET_KEY` | Test-mode secret key with the `sk_test_` prefix |
| `ROWAN_STRIPE_WEBHOOK_SECRETS` | Comma-separated webhook signing secrets |
| `ROWAN_STRIPE_PRICES` | Comma-separated `price_id=tier` or `price_id=pack:<credits>` mappings |
| `ROWAN_WEB_ORIGIN` | Public browser origin used for Stripe return URLs |

Use monthly recurring Prices for tiers and one-time Prices for packs. Configure the test webhook endpoint for API version `2026-11-18.endive` and enable the test customer portal before offering billing.

Local fakes can set `ROWAN_STRIPE_API_BASE_URL` on the core to a loopback origin. Use the matching `VITE_ROWAN_STRIPE_API_BASE_URL` in the web dev server for fake browser redirects.

Keep retired price IDs in `ROWAN_STRIPE_PRICES` until no unprocessed event references them. Configured mappings also populate the offer list.

If checkout reports `billing_customer_needs_review`, reconcile the pending customer creation before retrying. Rowan stops reusing an unresolved customer creation key after 23 hours because Stripe can prune keys after 24 hours.

If checkout reports `billing_checkout_needs_review`, reconcile the unresolved subscription checkout in Stripe before starting another one. Rowan stops replaying an unresolved create key after 23 hours. A completed checkout can block replacements while Rowan waits for billing events to confirm the subscription state. Reconcile any outstanding Stripe subscription checkout sessions from before migration `0013` before enabling checkout with the new core.

### Reconcile billing events

Run these commands against the core's migrated database. Retry uses the same `ROWAN_STRIPE_PRICES` mapping as the core, including historical prices referenced by the event.

```sh
rowanctl billing unprocessed --limit 50
rowanctl billing retry --event evt_EXAMPLE
```

`unprocessed` emits one JSON object per event with its ID, type, UTC receipt time, status, and error code. It includes pending and acknowledged-but-flagged events, newest first. The limit defaults to 50 and accepts 1–500.

`retry` applies the stored, verified snapshot through the webhook processor and prints `processed`, `pending`, or `flagged`. Pending and flagged outcomes include the current reason. A completed event with no flag or a source that already granted credits returns an error and leaves billing state intact. Flagged events require an explicit retry. Retry after resolving the cause, since the stored snapshot stays the same.

| Error code | Meaning and operator action |
|---|---|
| Empty | Event is pending with no recorded error. Retry if it stays pending. |
| `processing_failed` | Processing rolled back. Check core and database health, then retry. |
| `missing_workspace_link` | The Stripe customer has no workspace link. Verify ownership and reconcile the link. Maintenance can retry after linkage. |
| `workspace_not_found`, `workspace_link_mismatch` | The workspace is missing or the customer and metadata disagree. Verify customer ownership and reconcile the records before retrying. |
| `foreign_stripe_account`, `unsupported_stripe_version`, `invalid_billing_object` | The account, snapshot version, or object failed validation. Check the direct-account endpoint, API version, and event in Stripe. Have Stripe deliver a valid event. |
| `unknown_billing_price` | The price has no applicable mapping. Confirm its tier or pack, add the historical price to the mapping, then retry. |
| `ambiguous_invoice_lines`, `unsupported_billing_quantity`, `paid_invoice_needs_review` | The invoice or subscription needs manual review. Compare the paid amount, service period, quantity, and recurring line with the expected offer. |
| `period_already_granted` | The Stripe service period overlaps an existing grant or a manual allocation already supplied credits. Compare the ledger and invoice before any adjustment. |
| `invoice_payment_failed` | Payment failed. Check payment status in Stripe and wait for a qualifying paid invoice. |
| `proration_needs_review` | An invoice included proration. Check the plan change and ledger. A qualifying recurring line may already have granted credits. |
| `cancellation_needs_review` | Stripe reported a cancellation. Verify the subscription and paid-through date. Existing credits and paid periods remain in place. |
| `credit_note_needs_review`, `refund_needs_review`, `dispute_needs_review` | Stripe reported a financial adjustment. Reconcile the amount and decide whether a manual adjustment is needed. Rowan does not claw back credits. |
| `unknown_billing_error` | The stored reason is unrecognized. Check core health and investigate using the event ID. |

## BFF

The browser BFF requires Node >=24 and PostgreSQL. Run the core first: the core owns database migrations, and the BFF shares its database.

Configure these environment variables:

| Variable | Purpose |
|---|---|
| `DATABASE_URL` | Same PostgreSQL database used by the core |
| `ROWAN_CORE_URL` | Core HTTP URL, for example `http://localhost:8080` |
| `ROWAN_WEB_ORIGIN` | Exact browser origin allowed for mutating requests, for example `http://localhost:3000` |
| `PORT` | BFF listen port; defaults to `8081` |
| `ROWAN_COOKIE_SECURE` | Defaults to `true`; set `false` only for local HTTP |

```sh
export DATABASE_URL='postgres://rowan:rowan@localhost:54329/rowan?sslmode=disable'
export ROWAN_CORE_URL='http://localhost:8080'
export ROWAN_WEB_ORIGIN='http://localhost:3000'
export ROWAN_COOKIE_SECURE=false
cd apps/bff && npm ci && npm start
```

Browser sessions are core API keys of kind `session` that expire after 14 days. The BFF stores the token in an HttpOnly cookie and forwards authenticated `/api/v1/*` requests to the core. Logout revokes the session key at the core.

Agents call the core directly with `rk_live_` keys created through the authenticated BFF endpoint `POST /api/keys`. New workspaces have zero credits until billing supplies them; seed local credits with `rowanctl`:

```sh
go run ./services/core/cmd/rowanctl credits topup --workspace "$WS" --credits 100
```

From the repository root, `make test` runs Go tests with `-race`, BFF type checking and tests, and web type checking and Vitest tests. Start PostgreSQL on port 54329 with `make db-up` first.

## Web

The React app requires Node >=24. It uses the BFF on the same browser origin; Vite proxies `/api` during development.

Start PostgreSQL and the core from the repository root:

```sh
make db-up
export DATABASE_URL='postgres://rowan:rowan@localhost:54329/rowan?sslmode=disable'
ROWAN_PROVIDER=registry ROWAN_ARTIFACT_DIR=./artifacts go run ./services/core/cmd/core
```

In a second terminal, start the BFF on port 8081:

```sh
export DATABASE_URL='postgres://rowan:rowan@localhost:54329/rowan?sslmode=disable'
export ROWAN_CORE_URL=http://localhost:8080
cd apps/bff && npm ci
ROWAN_WEB_ORIGIN=http://localhost:5173 ROWAN_COOKIE_SECURE=false npm start
```

In a third terminal, start the web app:

```sh
cd apps/web && npm ci && npm run dev
```

Open http://localhost:5173 and sign up. New workspaces start with zero credits. Find the workspace ID in the authenticated `GET /api/me` response and seed credits from the repository root:

```sh
DATABASE_URL='postgres://rowan:rowan@localhost:54329/rowan?sslmode=disable'   go run ./services/core/cmd/rowanctl credits topup --workspace "$WS" --credits 100
```

For production, build the web app, then serve its absolute dist directory through the BFF:

```sh
cd apps/web && npm ci && npm run build
# From the repository root, with DATABASE_URL and ROWAN_CORE_URL configured:
cd apps/bff && npm ci
ROWAN_WEB_DIST=/absolute/path/to/rowan/apps/web/dist   ROWAN_WEB_ORIGIN=https://rowan.ai ROWAN_COOKIE_SECURE=true npm start
```

Set `ROWAN_WEB_ORIGIN` to the exact public origin and terminate HTTPS at the deployment edge. `ROWAN_WEB_DIST` is optional; without it the BFF serves only its API. Built assets use immutable caching; HTML and SPA fallbacks use `no-cache`.

Run `make db-up` then `make test` from the repository root to check Go with `-race`, BFF TypeScript and Node tests, and web TypeScript and Vitest tests. The BFF production static test uses `apps/web/dist` when present and skips when absent.

### Production Compose

Copy `.env.example` to `.env`, set the required values, and restrict the file to your user. From the repository root, run `docker compose -f compose.prod.yml up -d --build --wait`. Point an HTTPS reverse proxy at the BFF on `127.0.0.1:8081`. Compose keeps the database, export artifacts, and registry snapshots in named volumes.

The core and BFF expose `/healthz` for liveness and `/readyz` for readiness. Run administrative commands through the core image, for example `docker compose -f compose.prod.yml exec core rowanctl --help`.

To load a registry file from the host, run `rowanctl load` in a one-off core container with a read-only bind mount. Replace the host path with the absolute path to your file and ensure the container user (UID `10001`) can read it.

```sh
docker compose -f compose.prod.yml run --rm \
  --volume "/absolute/path/to/CONSTRUCTIONLICENSE_1.csv:/tmp/CONSTRUCTIONLICENSE_1.csv:ro" \
  core rowanctl load dbpr /tmp/CONSTRUCTIONLICENSE_1.csv
```
