ALTER TABLE billing_accounts
    ADD COLUMN baseline_tier text CHECK (baseline_tier IN ('solo', 'deal_team', 'fund')),
    ADD COLUMN subscription_tier text CHECK (subscription_tier IN ('solo', 'deal_team', 'fund')),
    ADD COLUMN entitlement_end timestamptz,
    ADD COLUMN subscription_quantity_unsupported boolean NOT NULL DEFAULT false;

ALTER TABLE billing_events ADD COLUMN replacement_retry_until timestamptz;

ALTER TABLE credit_buckets ADD COLUMN stripe_subscription_id text;

CREATE TABLE billing_paid_periods (
    subscription_id text NOT NULL,
    period_start timestamptz NOT NULL,
    period_end timestamptz NOT NULL CHECK (period_end > period_start),
    tier text NOT NULL CHECK (tier IN ('solo', 'deal_team', 'fund')),
    PRIMARY KEY (subscription_id, period_start)
);

-- Recover ownership of existing Stripe lots from the invoice that funded each
-- lot. Older grants allowed at most one Stripe lot per workspace and UTC date.
CREATE TEMP TABLE legacy_billing_periods ON COMMIT DROP AS
SELECT DISTINCT ON (b.id) b.id, b.workspace_id, b.granted_at AS period_start, b.stripe_period_end AS period_end,
    e.payload #>> '{data,object,parent,subscription_details,subscription}' AS subscription_id,
    invoice_line.value #>> '{pricing,price_details,price}' AS price_id,
    invoice_line.value->>'quantity' AS quantity, invoice_line.value->>'quantity_decimal' AS quantity_decimal,
    CASE b.granted WHEN 500 THEN 'solo' WHEN 2500 THEN 'deal_team' WHEN 7500 THEN 'fund' END AS tier
FROM credit_buckets b
JOIN billing_grants g ON g.workspace_id=b.workspace_id AND g.kind='period' AND g.credits=b.granted
JOIN billing_events e ON e.type='invoice.paid' AND e.processed_at IS NOT NULL AND e.error IS NULL
    AND e.payload #>> '{data,object,id}'=g.source_id
CROSS JOIN LATERAL jsonb_array_elements(CASE
    WHEN jsonb_typeof(e.payload #> '{data,object,lines,data}')='array'
    THEN e.payload #> '{data,object,lines,data}' ELSE '[]'::jsonb END) invoice_line(value)
WHERE b.stripe_period_end IS NOT NULL
    AND e.payload #>> '{data,object,parent,subscription_details,subscription}' ~ '^sub_[A-Za-z0-9_]+$'
    AND e.payload #>> '{data,object,status}'='paid'
    AND invoice_line.value #>> '{parent,type}'='subscription_item_details'
    AND invoice_line.value #>> '{parent,subscription_item_details,proration}'='false'
    AND invoice_line.value->>'amount' ~ '^[1-9][0-9]*$'
    AND invoice_line.value #>> '{period,start}'=extract(epoch FROM b.granted_at)::bigint::text
    AND invoice_line.value #>> '{period,end}'=extract(epoch FROM b.stripe_period_end)::bigint::text
ORDER BY b.id, e.received_at, e.event_id;

UPDATE credit_buckets b SET stripe_subscription_id=p.subscription_id
FROM legacy_billing_periods p WHERE p.id=b.id;

CREATE UNIQUE INDEX credit_buckets_stripe_period_idx ON credit_buckets (stripe_subscription_id, granted_at)
    WHERE stripe_subscription_id IS NOT NULL;

INSERT INTO billing_paid_periods (subscription_id, period_start, period_end, tier)
SELECT subscription_id, period_start, period_end, tier FROM legacy_billing_periods
WHERE COALESCE(quantity,'1')='1' AND COALESCE(quantity_decimal,'1') ~ '^1(\.0+)?$' AND tier IS NOT NULL
ON CONFLICT DO NOTHING;

-- Earlier subscription snapshots overwrote the workspace's original tier.
-- Keep untouched workspace tiers and use solo where that baseline was lost.
UPDATE billing_accounts a SET
    baseline_tier=CASE WHEN a.subscription_event_created=0 THEN w.tier ELSE 'solo' END,
    subscription_tier=CASE WHEN a.subscription_status='active' THEN a.tier END,
    canceled_at=CASE WHEN a.subscription_status='incomplete_expired'
        THEN COALESCE(a.canceled_at,to_timestamp(a.subscription_event_created)) ELSE a.canceled_at END,
    subscription_event_rank=CASE WHEN a.subscription_status='incomplete_expired' THEN 3 ELSE a.subscription_event_rank END
FROM workspaces w WHERE w.id=a.workspace_id;

WITH paid AS (
    SELECT DISTINCT ON (p.workspace_id) p.workspace_id, p.tier, p.period_end
    FROM legacy_billing_periods p
    WHERE p.period_end > now() AND COALESCE(p.quantity,'1')='1'
        AND COALESCE(p.quantity_decimal,'1') ~ '^1(\.0+)?$' AND p.tier IS NOT NULL
        AND EXISTS (
            SELECT 1 FROM billing_events e
            WHERE e.type IN ('customer.subscription.created', 'customer.subscription.updated')
                AND e.processed_at IS NOT NULL AND e.error IS NULL
                AND e.payload #>> '{data,object,id}'=p.subscription_id
                AND e.payload #>> '{data,object,status}'='active'
                AND e.payload #>> '{data,object,items,data,0,price,id}'=p.price_id
                AND COALESCE(e.payload #>> '{data,object,items,data,0,quantity}','1')='1'
                AND e.payload #>> '{data,object,items,data,0,current_period_start}'=extract(epoch FROM p.period_start)::bigint::text
                AND e.payload #>> '{data,object,items,data,0,current_period_end}'=extract(epoch FROM p.period_end)::bigint::text
        )
    ORDER BY p.workspace_id, p.period_start DESC, p.id DESC
), restored AS (
    UPDATE billing_accounts a SET tier=COALESCE(p.tier,a.baseline_tier), entitlement_end=p.period_end
    FROM billing_accounts linked LEFT JOIN paid p ON p.workspace_id=linked.workspace_id
    WHERE a.workspace_id=linked.workspace_id
    RETURNING a.workspace_id, a.tier
)
UPDATE workspaces w SET tier=r.tier FROM restored r WHERE w.id=r.workspace_id;

ALTER TABLE billing_accounts ALTER COLUMN baseline_tier SET NOT NULL;

DROP INDEX billing_events_link_retry_idx;
CREATE INDEX billing_events_link_retry_idx ON billing_events (link_retry_at, received_at, event_id)
    WHERE processed_at IS NULL AND error IN ('missing_workspace_link', 'subscription_replacement_pending');
