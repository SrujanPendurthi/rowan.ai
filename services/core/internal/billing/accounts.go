package billing

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"rowan.ai/rowan/services/core/internal/ledger"
)

type billingAccount struct {
	workspace, tier, status string
	subscriptionCreated     int64
	subscriptionRank        int
	periodStart, periodEnd  *time.Time
	canceledAt              *time.Time
	retired                 bool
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
	if _, err := tx.Exec(ctx, `INSERT INTO billing_accounts(workspace_id, customer_id, subscription_id)
		VALUES ($1,$2,NULLIF($3,'')) ON CONFLICT DO NOTHING`, a.workspace, customer, subscription); err != nil {
		return a, err
	}
	var storedCustomer, storedSubscription string
	err = tx.QueryRow(ctx, `SELECT customer_id, COALESCE(subscription_id,''), COALESCE(tier,''),
		COALESCE(subscription_status,''), subscription_event_created, subscription_event_rank, period_start, period_end, canceled_at
		FROM billing_accounts WHERE workspace_id=$1`, a.workspace).Scan(&storedCustomer, &storedSubscription, &a.tier,
		&a.status, &a.subscriptionCreated, &a.subscriptionRank, &a.periodStart, &a.periodEnd, &a.canceledAt)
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
		return a, issueLinkMismatch
	}
	// Only a fresh subscription snapshot can replace a canceled subscription.
	// Preserve the old identity and cutoff for invoices delayed across replacement.
	if replaceAt == 0 {
		return a, issueMissingLink
	}
	if replaceAt <= a.subscriptionCreated || time.Unix(replaceAt, 0).Before(*a.canceledAt) {
		return a, issueLinkMismatch
	}
	if _, err := tx.Exec(ctx, `INSERT INTO billing_retired_subscriptions (subscription_id, workspace_id, canceled_at)
		VALUES ($1,$2,$3)`, storedSubscription, a.workspace, a.canceledAt); err != nil {
		return a, err
	}
	_, err = tx.Exec(ctx, `UPDATE billing_accounts SET subscription_id=$2, subscription_status=NULL, status=NULL, tier=NULL,
		period_start=NULL, period_end=NULL, canceled_at=NULL, subscription_event_created=0, subscription_event_rank=0,
		payment_event_created=0, payment_event_paid=false, payment_period_start=NULL WHERE workspace_id=$1`, a.workspace, subscription)
	return billingAccount{workspace: a.workspace}, err
}

func (p *stripeProcessor) subscription(ctx context.Context, tx pgx.Tx, env stripeEvent, typ string) error {
	var sub stripeSubscription
	if err := json.Unmarshal(env.Data.Object, &sub); err != nil || !validStripeID(sub.ID, "sub_") {
		return issueMalformed
	}
	rank := 2
	switch typ {
	case "customer.subscription.created":
		rank = 1
	case "customer.subscription.deleted":
		sub.Status, rank = "canceled", 3
	}
	switch sub.Status {
	case "canceled", "incomplete", "incomplete_expired", "trialing", "active", "past_due", "unpaid", "paused":
	default:
		return issueMalformed
	}
	if sub.Items.HasMore || len(sub.Items.Data) != 1 {
		return issueMalformed
	}
	item := sub.Items.Data[0]
	if !validPeriod(item.PeriodStart, item.PeriodEnd) {
		return issueMalformed
	}
	purchased, known := p.config.prices[item.Price.ID]
	if (!known || purchased.tier == "") && sub.Status != "canceled" {
		return issueUnknownPrice
	}

	a, err := linkAccount(ctx, tx, sub.Customer, sub.ID, sub.Metadata.Workspace, env.Created)
	if err != nil || a.retired || env.Created < a.subscriptionCreated ||
		(env.Created == a.subscriptionCreated && rank < a.subscriptionRank) ||
		(a.canceledAt != nil && sub.Status != "canceled") {
		return err
	}
	start := time.Unix(item.PeriodStart, 0).UTC()
	end := time.Unix(item.PeriodEnd, 0).UTC()
	// Events do not have sub-second ordering. Prefer deletion over update over
	// creation. Conflicting snapshots of the same rank and second need review.
	if env.Created == a.subscriptionCreated && rank == a.subscriptionRank {
		if a.status == sub.Status && a.periodStart != nil && a.periodStart.Equal(start) && a.periodEnd != nil && a.periodEnd.Equal(end) &&
			(a.tier == string(purchased.tier) || (sub.Status == "canceled" && a.tier == string(ledger.Solo))) {
			return nil
		}
		return issueAmbiguousState
	}
	var canceledAt *time.Time
	var effectiveTier ledger.Tier
	if sub.Status == "canceled" {
		ended := time.Unix(env.Created, 0).UTC()
		if validStripeTime(sub.EndedAt) {
			ended = time.Unix(sub.EndedAt, 0).UTC()
		}
		if a.canceledAt != nil && a.canceledAt.Before(ended) {
			ended = *a.canceledAt
		}
		canceledAt = &ended
		if !p.now().Before(end) {
			effectiveTier = ledger.Solo
		}
	} else {
		effectiveTier = purchased.tier
	}
	_, err = tx.Exec(ctx, `UPDATE billing_accounts SET
		subscription_status=$2,
		status=CASE WHEN $2='canceled' OR payment_period_start IS NULL OR payment_period_start < $5
				OR payment_event_created <= $3 THEN $2
			WHEN NOT payment_event_paid THEN 'past_due' ELSE $2 END,
		tier=COALESCE(NULLIF($4,''), tier, (SELECT tier FROM workspaces WHERE id=$1)),
		period_start=$5, period_end=$6, canceled_at=$7, subscription_event_created=$3,
		subscription_event_rank=$8, updated_at=clock_timestamp() WHERE workspace_id=$1`,
		a.workspace, sub.Status, env.Created, effectiveTier, start, end, canceledAt, rank)
	if err != nil {
		return err
	}
	if effectiveTier != "" {
		if _, err := tx.Exec(ctx, `UPDATE workspaces SET tier=$2 WHERE id=$1`, a.workspace, effectiveTier); err != nil {
			return err
		}
	}
	if !known || purchased.tier == "" {
		return issueUnknownPrice
	}
	return nil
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
