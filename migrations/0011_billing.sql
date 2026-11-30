CREATE TABLE billing_events (
    event_id text PRIMARY KEY,
    type text NOT NULL,
    payload jsonb NOT NULL,
    -- JSONB normalizes the input. Keep the exact bytes covered by the signature as well.
    raw_payload bytea NOT NULL,
    received_at timestamptz NOT NULL DEFAULT now(),
    processed_at timestamptz,
    error text
);

CREATE TABLE billing_accounts (
    workspace_id uuid PRIMARY KEY REFERENCES workspaces(id),
    customer_id text NOT NULL UNIQUE,
    subscription_id text UNIQUE,
    status text,
    tier text CHECK (tier IN ('solo', 'deal_team', 'fund')),
    period_start timestamptz,
    period_end timestamptz,
    updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE billing_grants (
    source_id text PRIMARY KEY,
    workspace_id uuid NOT NULL REFERENCES workspaces(id),
    kind text NOT NULL,
    credits bigint NOT NULL CHECK (credits > 0),
    granted_at timestamptz NOT NULL DEFAULT now()
);
