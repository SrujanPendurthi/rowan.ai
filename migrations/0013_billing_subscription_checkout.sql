-- Keep the last subscription checkout and any unresolved Stripe create key.
-- A short lease serializes remote work without holding a database lock.
CREATE TABLE billing_subscription_checkouts (
    workspace_id uuid PRIMARY KEY REFERENCES workspaces(id),
    lease_until timestamptz NOT NULL,
    stripe_key text,
    price_id text,
    requested_at timestamptz,
    session_id text
);
