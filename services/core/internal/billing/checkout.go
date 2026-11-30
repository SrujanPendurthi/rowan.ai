package billing

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"rowan.ai/rowan/services/core/internal/db"
	"rowan.ai/rowan/services/core/internal/ledger"
)

var (
	ErrInvalidSessionID = errors.New("invalid checkout session ID")
	ErrUnknownPrice     = errors.New("unknown billing price")
	ErrLiveSubscription = errors.New("workspace already has a live subscription")
	ErrNoCustomer       = errors.New("workspace has no billing customer")
	ErrCustomerRecovery = errors.New("billing customer must be reconciled before retrying")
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

func (c *Client) Checkout(ctx context.Context, pool *pgxpool.Pool, cfg ProcessorConfig, workspace, key, priceID string) (string, error) {
	price, ok := cfg.prices[priceID]
	if !ok {
		return "", ErrUnknownPrice
	}
	customer, status, err := account(ctx, pool, workspace)
	if err != nil {
		return "", err
	}
	isSubscription := price.tier != ""
	if customer == "" {
		customer, status, err = c.ensureCustomer(ctx, pool, workspace, key)
		if err != nil {
			return "", err
		}
	}
	if isSubscription && liveSubscription(status) {
		return "", ErrLiveSubscription
	}
	return c.createCheckout(ctx, workspace, customer, key, priceID, isSubscription)
}

func (c *Client) Portal(ctx context.Context, pool *pgxpool.Pool, workspace, key string) (string, error) {
	customer, _, err := account(ctx, pool, workspace)
	if err != nil {
		return "", err
	}
	if customer == "" {
		return "", ErrNoCustomer
	}
	return c.createPortal(ctx, workspace, customer, key)
}

type accountReader interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func account(ctx context.Context, q accountReader, workspace string) (customer, status string, err error) {
	err = q.QueryRow(ctx, `SELECT customer_id, COALESCE(status,'') FROM billing_accounts WHERE workspace_id=$1`,
		workspace).Scan(&customer, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	return
}

func (c *Client) ensureCustomer(ctx context.Context, pool *pgxpool.Pool, workspace, callerKey string) (customer, status string, err error) {
	// Commit the first caller's derived key before making a remote request.
	// Any later caller must reuse it if the original result is unknown.
	if _, err := pool.Exec(ctx, `INSERT INTO billing_customer_requests(workspace_id,stripe_key) VALUES ($1,$2)
		ON CONFLICT DO NOTHING`, workspace, stripeKey("customer", workspace, callerKey)); err != nil {
		return "", "", err
	}
	err = db.InTx(ctx, pool, func(tx pgx.Tx) error {
		// Use the same workspace lock as webhook linkage across core instances.
		var locked string
		if err := tx.QueryRow(ctx, `SELECT id::text FROM workspaces WHERE id=$1 FOR NO KEY UPDATE`, workspace).Scan(&locked); err != nil {
			return err
		}
		customer, status, err = account(ctx, tx, workspace)
		if err != nil || customer != "" {
			return err
		}
		var providerKey string
		var expired bool
		if err := tx.QueryRow(ctx, `SELECT stripe_key, created_at < clock_timestamp()-interval '23 hours'
			FROM billing_customer_requests WHERE workspace_id=$1`, workspace).Scan(&providerKey, &expired); err != nil {
			return err
		}
		// Stripe can prune a key after 24 hours. An unresolved attempt needs
		// manual reconciliation before Rowan risks creating another customer.
		// https://docs.stripe.com/api/idempotent_requests
		if expired {
			return ErrCustomerRecovery
		}
		customer, err = c.createCustomer(ctx, workspace, providerKey)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO billing_accounts(workspace_id,customer_id) VALUES ($1,$2)`, workspace, customer)
		return err
	})
	return customer, status, err
}
