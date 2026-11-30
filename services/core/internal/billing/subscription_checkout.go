package billing

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrCheckoutInProgress = errors.New("subscription checkout in progress")
	ErrCheckoutCompleted  = errors.New("previous subscription checkout completed")
	ErrCheckoutExpired    = errors.New("subscription checkout expired")
	ErrCheckoutRecovery   = errors.New("subscription checkout must be reconciled before retrying")
)

func checkSubscription(ctx context.Context, pool *pgxpool.Pool, workspace string, now time.Time) error {
	var status string
	var paid bool
	err := pool.QueryRow(ctx, `SELECT COALESCE(a.status, ''), EXISTS (
		SELECT 1 FROM billing_paid_periods p WHERE p.workspace_id=w.id
		AND p.period_start <= $2 AND p.period_end > $2
	) FROM workspaces w LEFT JOIN billing_accounts a ON a.workspace_id=w.id WHERE w.id=$1`,
		workspace, now).Scan(&status, &paid)
	if err == nil && (paid || liveSubscription(status)) {
		return ErrLiveSubscription
	}
	return err
}

func (c *Client) subscriptionCheckout(ctx context.Context, pool *pgxpool.Pool, workspace, key, priceID string, now func() time.Time) (string, error) {
	// Bound all work below the lease lifetime. The lease timestamp also fences
	// writes if an abandoned request is taken over.
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	if err := checkSubscription(ctx, pool, workspace, now()); err != nil {
		return "", err
	}
	var lease time.Time
	var pendingKey, pendingPrice, sessionID string
	var tooOld bool
	err := pool.QueryRow(ctx, `INSERT INTO billing_subscription_checkouts(workspace_id,lease_until)
		VALUES ($1,clock_timestamp()+interval '1 minute')
		ON CONFLICT (workspace_id) DO UPDATE SET lease_until=EXCLUDED.lease_until
		WHERE billing_subscription_checkouts.lease_until <= clock_timestamp()
		RETURNING lease_until, COALESCE(stripe_key,''), COALESCE(price_id,''), COALESCE(session_id,''),
		          COALESCE(requested_at < clock_timestamp()-interval '23 hours',false)`, workspace).
		Scan(&lease, &pendingKey, &pendingPrice, &sessionID, &tooOld)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrCheckoutInProgress
	}
	if err != nil {
		return "", err
	}
	defer func() {
		release, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_, _ = pool.Exec(release, `UPDATE billing_subscription_checkouts SET lease_until=clock_timestamp()
			WHERE workspace_id=$1 AND lease_until=$2`, workspace, lease)
	}()

	customer, err := c.checkoutCustomer(ctx, pool, workspace, key)
	if err != nil {
		return "", err
	}
	providerKey := stripeKey("checkout", workspace, key)
	if pendingKey != "" && sessionID == "" {
		// A failed request may already have created a session. Resolve it with
		// the committed key and original price before accepting another create.
		if tooOld {
			return "", ErrCheckoutRecovery
		}
		session, err := c.createSubscriptionSession(ctx, pool, workspace, lease, customer, pendingKey, pendingPrice)
		if err != nil {
			return "", err
		}
		sessionID = session.ID
	}
	if sessionID != "" && pendingKey == providerKey {
		if pendingPrice != priceID {
			return "", ErrCheckoutRecovery
		}
		session, err := c.retrieveCheckout(ctx, sessionID)
		if err != nil {
			return "", err
		}
		switch session.Status {
		case "expired":
			return "", ErrCheckoutExpired
		case "complete":
			return "", ErrCheckoutCompleted
		default:
			return c.sessionURL(session.URL, "checkout.stripe.com")
		}
	}
	if sessionID != "" {
		session, err := c.expireCheckout(ctx, sessionID)
		if err != nil {
			return "", err
		}
		if session.Status == "complete" {
			// Once the matching subscription is terminal, paid periods and
			// display status decide whether a new checkout can start.
			ended, err := subscriptionEnded(ctx, pool, customer, session.Subscription)
			if err != nil {
				return "", err
			}
			if !ended {
				return "", ErrCheckoutCompleted
			}
		}
	}
	if err := checkSubscription(ctx, pool, workspace, now()); err != nil {
		return "", err
	}
	tag, err := pool.Exec(ctx, `UPDATE billing_subscription_checkouts SET
		stripe_key=$3, price_id=$4, requested_at=clock_timestamp(), session_id=NULL
		WHERE workspace_id=$1 AND lease_until=$2 AND lease_until>clock_timestamp()`, workspace, lease, providerKey, priceID)
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() != 1 {
		return "", ErrCheckoutInProgress
	}
	session, err := c.createSubscriptionSession(ctx, pool, workspace, lease, customer, providerKey, priceID)
	if err != nil {
		return "", err
	}
	return c.sessionURL(session.URL, "checkout.stripe.com")
}

func (c *Client) createSubscriptionSession(ctx context.Context, pool *pgxpool.Pool, workspace string, lease time.Time, customer, key, price string) (stripeResponse, error) {
	session, err := c.createCheckout(ctx, workspace, customer, key, price, true)
	if err != nil {
		return stripeResponse{}, err
	}
	tag, err := pool.Exec(ctx, `UPDATE billing_subscription_checkouts SET session_id=$3
		WHERE workspace_id=$1 AND lease_until=$2 AND lease_until>clock_timestamp()`, workspace, lease, session.ID)
	if err != nil {
		return stripeResponse{}, err
	}
	if tag.RowsAffected() != 1 {
		return stripeResponse{}, ErrCheckoutInProgress
	}
	return session, nil
}

func subscriptionEnded(ctx context.Context, pool *pgxpool.Pool, customer, subscription string) (bool, error) {
	if !validStripeID(subscription, "sub_") {
		return false, nil
	}
	var ended bool
	err := pool.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM billing_events WHERE processed_at IS NOT NULL
		  AND type IN ('customer.subscription.deleted','customer.subscription.updated','customer.subscription.created')
		  AND (error IS NULL OR error='cancellation_needs_review')
		  AND payload #>> '{data,object,id}'=$1 AND payload #>> '{data,object,customer}'=$2
		  AND (type='customer.subscription.deleted' OR payload #>> '{data,object,status}' IN ('canceled','incomplete_expired'))
	)`, subscription, customer).Scan(&ended)
	return ended, err
}
