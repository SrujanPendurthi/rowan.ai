# Rowan core

Rowan core is the agent-facing service behind `rowan.ai`. It resolves company records from public and commercial sources into canonical entities (auto-merge at score `>= 0.85`, review queue at `0.55–0.84`), evaluates them against a buy box with cited facts (`MET`, `NOT_MET`, or `UNVERIFIED_LOW_CONFIDENCE` for anything not backed by a `verified_filing`), meters enrichment through a transactional credit ledger, and exports policy-gated CSVs. Output is thesis match plus cited facts, not advice.

## Prerequisites

Go (see `go.mod`), Docker with Compose (or local PostgreSQL 17), `curl`.

## Run

```sh
make db-up        # Postgres on :54329
make test         # full suite, -race, needs the DB
make test-short   # no DB

export DATABASE_URL='postgres://rowan:rowan@localhost:54329/rowan?sslmode=disable'
ROWAN_PROVIDER=fake ROWAN_ARTIFACT_DIR=./artifacts go run ./services/core/cmd/core   # :8080, or set PORT
```

The server migrates the database on start. `ROWAN_PROVIDER=fake` returns zero hits for every lookup. `ROWAN_PROVIDER=registry` answers lookups from loaded public-record data (see Data sources).

### Without Docker

`make test` works with any PostgreSQL 17 instance on `localhost:54329` that has role `rowan`, password `rowan`, database `rowan`, and server timezone `UTC` (ledger tests fail on `timestamptz::date` comparisons otherwise).

Homebrew example:

```sh
pg_ctl -D /opt/homebrew/var/postgresql@17 -o "-p 54329 -c timezone=UTC" start
psql -h localhost -p 54329 -d postgres -c "CREATE ROLE rowan WITH LOGIN PASSWORD 'rowan' CREATEDB;"
createdb -h localhost -p 54329 -O rowan rowan
```

### CI

`.github/workflows/ci.yml` runs `make test` and the `apps/web` production build (`npm run build`) against PostgreSQL 17 on pushes and pull requests.

## Seed

`rowanctl` reads `DATABASE_URL`. Each command prints the IDs it created.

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

Each command prints its load stats as one JSON line. Re-loading a file is idempotent. Changes between loads become dated signals that feed each company's `proxy_summary`. `rowanctl load sunbiz-events FILE` reports `Unmapped` and `TopUnmapped` (up to 20 descriptions sorted by count, including unusable event dates and IDs) in its JSON output.

- A personal SAM.gov key allows 10 requests/day. Use one `fetch sam` per month; the key is never stored or printed.
- Registry data is shared public data (global tables). `source_records`, companies, and credits stay per workspace.
- Fetched files are cited by source name (DBPR URL file name; SAM `SAM_PUBLIC_MONTHLY_V2_YYYYMM.zip` built from `--month`), like `load`.
- Schedule `fetch dbpr` weekly and `fetch sam` monthly from cron; there is no in-process scheduler.

## Pilot

These commands run against an already migrated database and write summary counts to `stderr`. File outputs refuse to overwrite an existing file.

```sh
go run ./services/core/cmd/rowanctl pilot merge-sample --n 200 [--seed N] --out sample.csv
go run ./services/core/cmd/rowanctl pilot name-recall --in names.csv [--state FL] [--misses misses.csv]
go run ./services/core/cmd/rowanctl load sunbiz-events corevent.txt
```

- `pilot merge-sample`: samples active auto-merges (`score >= 0.85`). It uses the matched record stored on each auto-merge (migration `0015`); links created before `0015`, or whose matched record was moved or split out, are skipped and counted as `unresolved` on `stderr`, and restricted records are skipped and counted as `restricted`. At least half the sample (rounded up) is reserved for scores under `0.90` when available, filling remaining slots from the other band. CSV columns: `matched_source`, `matched_source_id`, `matched_legal_name`, `matched_principal`, `matched_city`, `matched_state`, `merged_source`, `merged_source_id`, `merged_legal_name`, `merged_principal`, `merged_city`, `merged_state`, `score`, `match_reasons`, `label`, `notes`.
- `pilot name-recall`: reads an input CSV with one `name` column, normalizes names, and checks indexed `registry_entities` names (optionally restricted to a two-letter `--state`). It writes missed input rows as CSV to `--misses` (or `stdout` by default) and prints `hits`, `total`, and `recall` to `stderr`.
- `load sunbiz-events FILE`: prints JSON with `Unmapped` and `TopUnmapped` (up to 20 `"DESC (n)"` entries by count) to guide keyword-rule tuning.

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

Quote (`POST /v1/enrichment/quote`) and reservation (`POST /v1/enrichment/run`) are a maximum of one credit per uncached distinct lookup. A canonical company is charged once per cache window (30 days by default in `services/core/cmd/core/main.go`), even if it is found in several sources. Paid coverage is stored per source record in `enrichment_charges` (migration `0016`) and checked across each returned company's active `entity_merge_links`: coverage follows the paid source record through review merges and splits, and free or cached lookups never extend it. Unused credits—including zero-hit, failed, unprocessed, and already-covered company lookups—are refunded on settlement.

Other routes: `/v1/buy-boxes`, `/v1/discovery/candidates`, `/v1/discovery/license-types`, `/v1/discovery/search`, `/v1/companies/{id}`, `/v1/companies/names`, `/v1/companies/{id}/split`, `/v1/review-queue`, `/v1/exports`.

### Registry discovery

`POST /v1/discovery/candidates` searches the loaded registries against a Buy-Box. It costs 0 credits. Results show name, city, state, license code, source, `individual_licensee`, quality status, criterion statuses and a post-sale proxy flag. Principals, agents, addresses, filing numbers and citations come after enrichment.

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

`individual_licensee` is returned on `POST /v1/discovery/candidates`, `GET /v1/buy-boxes/{id}/evaluations`, and `POST /v1/discovery/search`. A `fl_dbpr` record is tagged `true` when `DBA` is empty, `LegalName` equals `Principal` (set from `licensee_name` when DBPR has no DBA), and `LegalName` has no recognized legal suffix (`inc`, `incorporated`, `llc` / `l l c`, `corp`, `corporation`, `co`, `company`, `ltd`, `limited`, `lp`, `llp`, `pllc`). Because any DBPR record without a DBA or recognized suffix matches this rule, a business without a DBA or recognized suffix can be tagged. On canonical companies (`GET /v1/buy-boxes/{id}/evaluations` and `POST /v1/discovery/search`), `individual_licensee` is `true` only when the company has active source records and every active source record satisfies this rule.

```sh
curl -X POST localhost:8080/v1/discovery/candidates -H "Authorization: Bearer $KEY" \
  -d '{"buy_box_id":"'$BOX'","city":"Tampa"}'

# Run with the registry_id of a result. The id decides which company is looked up.
BODY='{"buy_box_id":"'$BOX'","candidates":[{"ref":"a","legal_name":"Acme HVAC LLC","state":"FL","ids":{"registry_id":"'$REG_ID'"}}]}'
curl -X POST localhost:8080/v1/enrichment/run -H "Authorization: Bearer $KEY" -H 'Idempotency-Key: discover-001' -d "$BODY"
```

Only one enrichment run per workspace executes at a time. A second run gets `409 enrichment_busy` and charges nothing; retry it with the same key and body.

### Companies, review, and exports

- `POST /v1/companies/names`: accepts `{"ids":[...]}` with 1–500 company UUIDs, scoped to the caller's workspace. Returns `{"names":{...}}` with `display_name` redacted (`"[REDACTED]"`) according to tier `export_policy`; foreign or unknown IDs are omitted.
- `GET /v1/review-queue`: each pending candidate includes `source_record` (the incoming record) and `target_records` (the target company's active source records), with fields redacted according to tier `export_policy`.
- `POST /v1/exports`: writes a CSV with `canonical_company_id`, `display_name`, `fit`, and each requested column plus `<col>__data_quality_status` and `<col>__source`. CSV export no longer includes `overall_score`; rows stay ordered by `overall_score` descending (then `canonical_company_id` ascending), and the JSON API (`GET /v1/buy-boxes/{id}/evaluations`, `POST /v1/discovery/search`) still returns `overall_score`.

### Idempotency and limits

- The `Idempotency-Key` namespace is per workspace: keys are shared across all API keys in a workspace.
- Stored responses replay for the same key and body. A different body under the same key returns `409`.
- Operators can prune finished idempotency records with `rowanctl retention idempotency --older-than 168h --apply`. A pruned Buy-Box, export, split or review key can execute again. Run and reservation keys are never pruned.
- Responses not stored under an idempotency key are: `402`, `403 spend_cap_exceeded`, `409 request_in_progress`, and `409 idempotency_key_reuse`; all other 4xx are stored. After fixing a stored 4xx (for example `400`), send a new key with the changed request.
- `402` and `403 spend_cap_exceeded` are not stored, so the same key and body succeeds after a top-up or a raised cap, and is charged once.
- A run takes at most 500 distinct candidate refs (`400 invalid_request` above that). Candidates sharing one identity are looked up once and charged at most once.
- A run that stops early (timeout or provider rate-limit error) returns HTTP `200` once persisted, with `"status": "partial"` and an `"unprocessed"` count; credits for unprocessed candidates are refunded. The same key and body replay the stored response.
- JSON responses apply the same tier `export_policy` gating as CSV exports: gated `field_value`, criterion `observed`, and `display_name` are `"[REDACTED]"`.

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

The React app requires Node >=24. It uses the BFF on the same browser origin; Vite proxies `/api` during development. Review cards show the incoming record beside the target company's active records, enrichment results resolve and link company names via `POST /v1/companies/names`, Buy-Box lead lists link to `Find companies` and hide `overall_score`, and discovery and lead-list rows badge `individual_licensee` entries as `Individual licensee`.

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
