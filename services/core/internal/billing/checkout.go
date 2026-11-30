package billing

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"rowan.ai/rowan/services/core/internal/ledger"
)

var (
	ErrInvalidSessionID = errors.New("invalid checkout session ID")
	ErrUnknownPrice     = errors.New("unknown billing price")
	ErrLiveSubscription = errors.New("workspace already has a live subscription")
	ErrNoCustomer       = errors.New("workspace has no billing customer")
	ErrCustomerRecovery = errors.New("billing customer must be reconciled before retrying")
	ErrCustomerMismatch = errors.New("Stripe customer differs from saved billing customer")
)

type Overview struct {
	Enabled           bool        `json:"enabled"`
	Tier              ledger.Tier `json:"tier"`
	BaseTier          ledger.Tier `json:"base_tier"`
	Status            *string     `json:"status"`
	RenewalAt         *time.Time  `json:"renewal_at"`
	PaidThrough       *time.Time  `json:"paid_through"`
	HasCustomer       bool        `json:"has_customer"`
	SubscriptionLive  bool        `json:"subscription_live"`
	CheckoutConfirmed bool        `json:"checkout_confirmed"`
	Offers            []Offer     `json:"offers"`
}

func ReadOverview(ctx context.Context, pool *pgxpool.Pool, cfg ProcessorConfig, enabled bool, workspace, session string) (Overview, error) {
	out := Overview{Enabled: enabled, Offers: cfg.Offers()}
	if session != "" && !validStripeID(session, "cs_") {
		return out, ErrInvalidSessionID
	}
	err := pool.QueryRow(ctx, `SELECT w.tier, w.base_tier, a.status, a.renewal_at, a.customer_id IS NOT NULL,
		(SELECT max(period_end) FROM billing_paid_periods p WHERE p.workspace_id=w.id),
		$2 <> '' AND EXISTS (
			SELECT 1 FROM billing_events e
			WHERE e.type IN ('checkout.session.completed', 'checkout.session.async_payment_succeeded')
			  AND e.processed_at IS NOT NULL AND e.error IS NULL
			  AND e.payload #>> '{data,object,id}' = $2
			  AND e.payload #>> '{data,object,customer}' = a.customer_id
			  AND e.payload #>> '{data,object,metadata,rowan_workspace_id}' = w.id::text
			  AND e.payload #>> '{data,object,status}' = 'complete'
			  AND (
				(e.payload #>> '{data,object,mode}' = 'payment'
				 AND e.payload #>> '{data,object,payment_status}' = 'paid'
				 AND EXISTS (SELECT 1 FROM billing_grants g WHERE g.workspace_id=w.id AND g.kind='topup'
					AND g.source_id=e.payload #>> '{data,object,payment_intent}'))
				OR
				(e.payload #>> '{data,object,mode}' = 'subscription' AND EXISTS (
					SELECT 1 FROM billing_paid_periods p WHERE p.workspace_id=w.id
					  AND p.subscription_id=e.payload #>> '{data,object,subscription}'))
			  )
		)
		FROM workspaces w LEFT JOIN billing_accounts a ON a.workspace_id=w.id WHERE w.id=$1`,
		workspace, session).Scan(&out.Tier, &out.BaseTier, &out.Status, &out.RenewalAt, &out.HasCustomer, &out.PaidThrough, &out.CheckoutConfirmed)
	out.SubscriptionLive = out.Status != nil && liveSubscription(*out.Status)
	return out, err
}

// Incomplete subscriptions can still be activated and paused subscriptions can
// resume. Only canceled and incomplete_expired are terminal.
// https://docs.stripe.com/api/subscriptions/object
func liveSubscription(status string) bool {
	switch status {
	case "active", "trialing", "past_due", "unpaid", "paused", "incomplete":
		return true
	default:
		return false
	}
}

func (c *Client) Checkout(ctx context.Context, pool *pgxpool.Pool, cfg ProcessorConfig, workspace, key, priceID string, now func() time.Time) (string, error) {
	price, ok := cfg.prices[priceID]
	if !ok {
		return "", ErrUnknownPrice
	}
	if price.tier != "" {
		return c.subscriptionCheckout(ctx, pool, workspace, key, priceID, now)
	}
	customer, err := c.checkoutCustomer(ctx, pool, workspace, key)
	if err != nil {
		return "", err
	}
	session, err := c.createCheckout(ctx, workspace, customer, stripeKey("checkout", workspace, key), priceID, false)
	if err != nil {
		return "", err
	}
	return c.sessionURL(session.URL, "checkout.stripe.com")
}

func (c *Client) Portal(ctx context.Context, pool *pgxpool.Pool, workspace, key string) (string, error) {
	customer, err := accountCustomer(ctx, pool, workspace)
	if err != nil {
		return "", err
	}
	if customer == "" {
		return "", ErrNoCustomer
	}
	return c.createPortal(ctx, workspace, customer, key)
}

func accountCustomer(ctx context.Context, pool *pgxpool.Pool, workspace string) (customer string, err error) {
	err = pool.QueryRow(ctx, `SELECT customer_id FROM billing_accounts WHERE workspace_id=$1`, workspace).Scan(&customer)
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	return
}

func (c *Client) checkoutCustomer(ctx context.Context, pool *pgxpool.Pool, workspace, callerKey string) (string, error) {
	customer, err := accountCustomer(ctx, pool, workspace)
	if err != nil || customer != "" {
		return customer, err
	}
	// Commit the first caller's derived key before the remote request. Later
	// callers reuse it if the original result is unknown.
	if _, err := pool.Exec(ctx, `INSERT INTO billing_customer_requests(workspace_id,stripe_key) VALUES ($1,$2)
		ON CONFLICT DO NOTHING`, workspace, stripeKey("customer", workspace, callerKey)); err != nil {
		return "", err
	}
	var providerKey string
	var expired bool
	if err := pool.QueryRow(ctx, `SELECT stripe_key, created_at < clock_timestamp()-interval '23 hours'
		FROM billing_customer_requests WHERE workspace_id=$1`, workspace).Scan(&providerKey, &expired); err != nil {
		return "", err
	}
	customer, err = accountCustomer(ctx, pool, workspace)
	if err != nil || customer != "" {
		return customer, err
	}
	// Stripe can prune keys after 24 hours. Reconcile an unresolved attempt
	// before Rowan risks creating another customer.
	// https://docs.stripe.com/api/idempotent_requests
	if expired {
		return "", ErrCustomerRecovery
	}
	customer, err = c.createCustomer(ctx, workspace, providerKey)
	if err != nil {
		return "", err
	}
	if _, err := pool.Exec(ctx, `INSERT INTO billing_accounts(workspace_id,customer_id) VALUES ($1,$2)
		ON CONFLICT DO NOTHING`, workspace, customer); err != nil {
		return "", err
	}
	stored, err := accountCustomer(ctx, pool, workspace)
	if err != nil {
		return "", err
	}
	if stored != customer {
		return "", ErrCustomerMismatch
	}
	return stored, nil
}
