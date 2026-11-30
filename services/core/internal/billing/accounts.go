package billing

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

type billingAccount struct {
	workspace, subscriptionTier, status string
	subscriptionCreated                 int64
	subscriptionRank                    int
	periodStart, periodEnd              *time.Time
	canceledAt                          *time.Time
	retired, quantityUnsupported        bool
}

// linkAccount prefers the existing customer binding and cross-checks trusted
// metadata when present. A workspace lock precedes account writes and ledger
// bucket locks. NO KEY UPDATE stays compatible with reservation FK checks.
func linkAccount(ctx context.Context, tx pgx.Tx, customer, subscription, metadata string, replaceAt int64) (billingAccount, error) {
	var a billingAccount
	if !validStripeID(customer, "cus_") {
		return a, issueMalformed
	}
	var expected string
	if metadata != "" {
		var id pgtype.UUID
		if err := id.Scan(metadata); err != nil || !id.Valid {
			return a, issueMissingWS
		}
		expected = id.String()
	}
	if subscription != "" {
		// Serialize claims of the same subscription across competing workspaces.
		// Take this lock before acquiring the one workspace lock.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 67231))`, subscription); err != nil {
			return a, err
		}
	}
	err := tx.QueryRow(ctx, `SELECT workspace_id::text FROM billing_accounts WHERE customer_id=$1`, customer).Scan(&a.workspace)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return a, err
	}
	if a.workspace != "" && expected != "" && a.workspace != expected {
		return a, issueLinkMismatch
	}
	var owner string
	if subscription != "" {
		err = tx.QueryRow(ctx, `SELECT workspace_id::text FROM billing_accounts WHERE subscription_id=$1
			UNION ALL SELECT workspace_id::text FROM billing_retired_subscriptions WHERE subscription_id=$1`, subscription).Scan(&owner)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return a, err
		}
		if owner != "" && owner != a.workspace {
			return a, issueLinkMismatch
		}
	}
	if a.workspace == "" {
		a.workspace = expected
	}
	if a.workspace == "" {
		return a, issueMissingLink
	}
	if err := tx.QueryRow(ctx, `SELECT id::text FROM workspaces WHERE id=$1 FOR NO KEY UPDATE`, a.workspace).Scan(&a.workspace); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return a, issueMissingWS
		}
		return a, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO billing_accounts(workspace_id, customer_id, subscription_id, baseline_tier, tier)
		SELECT id,$2,NULLIF($3,''),tier,tier FROM workspaces WHERE id=$1 ON CONFLICT DO NOTHING`, a.workspace, customer, subscription); err != nil {
		return a, err
	}
	var storedCustomer, storedSubscription string
	err = tx.QueryRow(ctx, `SELECT customer_id, COALESCE(subscription_id,''), COALESCE(subscription_tier,''),
		COALESCE(subscription_status,''), subscription_event_created, subscription_event_rank, period_start, period_end, canceled_at, subscription_quantity_unsupported
		FROM billing_accounts WHERE workspace_id=$1`, a.workspace).Scan(&storedCustomer, &storedSubscription, &a.subscriptionTier,
		&a.status, &a.subscriptionCreated, &a.subscriptionRank, &a.periodStart, &a.periodEnd, &a.canceledAt, &a.quantityUnsupported)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && storedCustomer != customer) {
		return a, issueLinkMismatch
	}
	if err != nil || subscription == "" || storedSubscription == subscription {
		return a, err
	}
	if storedSubscription == "" {
		_, err = tx.Exec(ctx, `UPDATE billing_accounts SET subscription_id=$2, updated_at=clock_timestamp() WHERE workspace_id=$1`, a.workspace, subscription)
		return a, err
	}
	var retiredAt time.Time
	err = tx.QueryRow(ctx, `SELECT canceled_at FROM billing_retired_subscriptions WHERE subscription_id=$1 AND workspace_id=$2`,
		subscription, a.workspace).Scan(&retiredAt)
	if err == nil {
		a.retired, a.canceledAt = true, &retiredAt
		return a, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return a, err
	}
	if a.canceledAt == nil {
		return a, issueReplacementPending
	}
	// Only a subscription snapshot can replace the terminal binding. Use the
	// subscription's immutable creation time, not the delivery or update time.
	// Equality is valid because Stripe timestamps have second precision.
	if replaceAt == 0 {
		return a, issueMissingLink
	}
	if time.Unix(replaceAt, 0).Before(*a.canceledAt) {
		return a, issueConcurrentSubscription
	}
	if _, err := tx.Exec(ctx, `INSERT INTO billing_retired_subscriptions (subscription_id, workspace_id, canceled_at)
		VALUES ($1,$2,$3)`, storedSubscription, a.workspace, a.canceledAt); err != nil {
		return a, err
	}
	_, err = tx.Exec(ctx, `UPDATE billing_accounts SET subscription_id=$2, subscription_status=NULL, status=NULL, subscription_tier=NULL, subscription_quantity_unsupported=false,
		period_start=NULL, period_end=NULL, canceled_at=NULL, subscription_event_created=0, subscription_event_rank=0,
		payment_event_created=0, payment_event_paid=false, payment_period_start=NULL WHERE workspace_id=$1`, a.workspace, subscription)
	return billingAccount{workspace: a.workspace}, err
}

func (p *stripeProcessor) subscription(ctx context.Context, tx pgx.Tx, env stripeEvent, typ string) error {
	var sub stripeSubscription
	if err := json.Unmarshal(env.Data.Object, &sub); err != nil || !validStripeID(sub.ID, "sub_") ||
		!validStripeTime(sub.Created) || sub.Created > env.Created {
		return issueMalformed
	}
	rank := 2
	switch typ {
	case "customer.subscription.created":
		rank = 1
	case "customer.subscription.deleted":
		if sub.Status != "incomplete_expired" {
			sub.Status = "canceled"
		}
	}
	// Only active is eligible to extend entitlement. Even active can have
	// outstanding invoices, so a matching paid period is also required.
	// https://docs.stripe.com/billing/subscriptions/overview#subscription-statuses
	var terminal bool
	switch sub.Status {
	case "canceled", "incomplete_expired":
		terminal, rank = true, 3
	case "active", "incomplete", "trialing", "past_due", "unpaid", "paused":
	default:
		return issueMalformed
	}

	var start, end, canceledAt *time.Time
	var subscriptionTier string
	var issue eventIssue
	if sub.Items.HasMore || len(sub.Items.Data) != 1 || !validPeriod(sub.Items.Data[0].PeriodStart, sub.Items.Data[0].PeriodEnd) {
		issue = issueMalformed
	} else {
		item := sub.Items.Data[0]
		from, to := time.Unix(item.PeriodStart, 0).UTC(), time.Unix(item.PeriodEnd, 0).UTC()
		start, end = &from, &to
		purchased := p.config.prices[item.Price.ID]
		switch {
		case item.Quantity != 1:
			issue = issueQuantity
		case purchased.tier == "":
			issue = issueUnknownPrice
		default:
			subscriptionTier = string(purchased.tier)
		}
	}

	a, err := linkAccount(ctx, tx, sub.Customer, sub.ID, sub.Metadata.Workspace, sub.Created)
	if err != nil || a.retired || a.canceledAt != nil {
		return err
	}
	if !terminal {
		if env.Created < a.subscriptionCreated || (env.Created == a.subscriptionCreated && rank < a.subscriptionRank) {
			return nil
		}
		// Conflicting snapshots of the same rank and second need review.
		if env.Created == a.subscriptionCreated && rank == a.subscriptionRank {
			if a.status == sub.Status && sameTimestamp(a.periodStart, start) && sameTimestamp(a.periodEnd, end) &&
				a.subscriptionTier == subscriptionTier && a.quantityUnsupported == (issue == issueQuantity) {
				if issue != "" {
					return issue
				}
				return nil
			}
			return issueAmbiguousState
		}
	} else {
		ended := time.Unix(env.Created, 0).UTC()
		if validStripeTime(sub.EndedAt) {
			ended = time.Unix(sub.EndedAt, 0).UTC()
		}
		canceledAt = &ended
	}
	_, err = tx.Exec(ctx, `UPDATE billing_accounts SET
		subscription_status=$2,
		status=CASE WHEN $7::timestamptz IS NOT NULL OR payment_period_start IS NULL OR payment_period_start < $5
				OR payment_event_created <= $3 THEN $2
			WHEN NOT payment_event_paid THEN 'past_due' ELSE $2 END,
		subscription_tier=NULLIF($4,''), period_start=$5, period_end=$6, canceled_at=$7, subscription_event_created=$3,
		subscription_event_rank=$8, subscription_quantity_unsupported=$9, updated_at=clock_timestamp() WHERE workspace_id=$1`,
		a.workspace, sub.Status, env.Created, subscriptionTier, start, end, canceledAt, rank, issue == issueQuantity)
	if err != nil {
		return err
	}
	if err := refreshEntitlement(ctx, tx, a.workspace, p.now()); err != nil {
		return err
	}
	if issue != "" {
		return issue
	}
	return nil
}

func sameTimestamp(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

// The workspace lock is held by linkAccount. Snapshot and invoice handlers
// both reconcile here so entitlement is independent of delivery order.
func refreshEntitlement(ctx context.Context, tx pgx.Tx, workspace string, now time.Time) error {
	_, err := tx.Exec(ctx, `WITH next AS (
		SELECT a.workspace_id,
			COALESCE(p.tier, CASE WHEN a.entitlement_end > $2 THEN a.tier ELSE a.baseline_tier END) AS tier,
			COALESCE(p.period_end, CASE WHEN a.entitlement_end > $2 THEN a.entitlement_end END) AS entitlement_end
		FROM billing_accounts a LEFT JOIN billing_paid_periods p ON a.subscription_status='active'
			AND p.subscription_id=a.subscription_id AND p.period_start=a.period_start
			AND p.period_end=a.period_end AND p.tier=a.subscription_tier AND p.period_end > $2
		WHERE a.workspace_id=$1
	), changed AS (
		UPDATE billing_accounts a SET tier=n.tier, entitlement_end=n.entitlement_end, updated_at=clock_timestamp()
		FROM next n WHERE a.workspace_id=n.workspace_id
		AND (a.tier,a.entitlement_end) IS DISTINCT FROM (n.tier,n.entitlement_end)
		RETURNING a.workspace_id, a.tier
	)
	UPDATE workspaces w SET tier=c.tier FROM changed c WHERE w.id=c.workspace_id AND w.tier<>c.tier`, workspace, now)
	return err
}

func recordPaymentStatus(ctx context.Context, tx pgx.Tx, workspace string, created int64, paid bool, start time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE billing_accounts SET
		status=CASE WHEN $3 THEN COALESCE(subscription_status,'active') ELSE 'past_due' END,
		payment_event_created=$2, payment_event_paid=$3, payment_period_start=$4, updated_at=clock_timestamp()
		WHERE workspace_id=$1 AND canceled_at IS NULL AND subscription_event_created <= $2
		AND (period_start IS NULL OR period_start <= $4)
		AND (payment_period_start IS NULL OR payment_period_start < $4 OR
			(payment_period_start=$4 AND (payment_event_created < $2 OR
				(payment_event_created=$2 AND NOT payment_event_paid AND $3))))`, workspace, created, paid, start)
	return err
}
