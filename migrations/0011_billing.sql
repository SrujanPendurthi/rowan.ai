ALTER TABLE workspaces ADD COLUMN base_tier text CHECK (base_tier IN ('solo', 'deal_team', 'fund'));
UPDATE workspaces SET base_tier = tier;
ALTER TABLE workspaces ALTER COLUMN base_tier SET NOT NULL;

CREATE TABLE billing_events (
    event_id text PRIMARY KEY,
    type text NOT NULL,
    payload jsonb NOT NULL,
    -- JSONB normalizes the input. Keep the exact bytes covered by the signature as well.
    raw_payload bytea NOT NULL,
    received_at timestamptz NOT NULL DEFAULT now(),
    processed_at timestamptz,
    error text,
    link_retry_at timestamptz
);

CREATE INDEX billing_events_link_retry_idx ON billing_events (link_retry_at, received_at, event_id)
    WHERE processed_at IS NULL AND error = 'missing_workspace_link';

CREATE TABLE billing_accounts (
    workspace_id uuid PRIMARY KEY REFERENCES workspaces(id),
    customer_id text NOT NULL UNIQUE,
    status text,
    renewal_at timestamptz
);

CREATE TABLE billing_grants (
    source_id text PRIMARY KEY,
    workspace_id uuid NOT NULL REFERENCES workspaces(id),
    kind text NOT NULL,
    credits bigint NOT NULL CHECK (credits > 0),
    granted_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE billing_paid_periods (
    invoice_id text PRIMARY KEY,
    workspace_id uuid NOT NULL REFERENCES billing_accounts(workspace_id),
    subscription_id text NOT NULL,
    period_start timestamptz NOT NULL,
    period_end timestamptz NOT NULL CHECK (period_end > period_start),
    tier text NOT NULL CHECK (tier IN ('solo', 'deal_team', 'fund'))
);

CREATE INDEX billing_paid_periods_workspace_idx ON billing_paid_periods (workspace_id, period_end);
CREATE INDEX billing_paid_periods_subscription_idx ON billing_paid_periods (subscription_id, period_end);

ALTER TABLE credit_buckets ADD COLUMN stripe_period_end timestamptz;
