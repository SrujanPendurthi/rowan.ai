ALTER TABLE billing_accounts
    ADD COLUMN subscription_event_created bigint NOT NULL DEFAULT 0,
    ADD COLUMN subscription_event_rank integer NOT NULL DEFAULT 0,
    ADD COLUMN subscription_status text,
    ADD COLUMN payment_event_created bigint NOT NULL DEFAULT 0,
    ADD COLUMN payment_event_paid boolean NOT NULL DEFAULT false,
    ADD COLUMN payment_period_start timestamptz,
    ADD COLUMN canceled_at timestamptz;

ALTER TABLE billing_events ADD COLUMN link_retry_at timestamptz;

CREATE INDEX billing_events_link_retry_idx ON billing_events (link_retry_at, received_at, event_id)
    WHERE processed_at IS NULL AND error = 'missing_workspace_link';

CREATE TABLE billing_retired_subscriptions (
    subscription_id text PRIMARY KEY,
    workspace_id uuid NOT NULL REFERENCES billing_accounts(workspace_id),
    canceled_at timestamptz NOT NULL
);

ALTER TABLE credit_buckets ADD COLUMN stripe_period_end timestamptz;
