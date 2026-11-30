-- Retain the first customer creation key through timeouts and process restarts.
CREATE TABLE billing_customer_requests (
    workspace_id uuid PRIMARY KEY REFERENCES workspaces(id),
    stripe_key text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp()
);

CREATE INDEX billing_events_checkout_session_idx ON billing_events ((payload #>> '{data,object,id}'))
    WHERE type IN ('checkout.session.completed', 'checkout.session.async_payment_succeeded') AND processed_at IS NOT NULL;
