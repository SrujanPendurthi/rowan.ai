package billing

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// linkAccount cross-checks the stored customer link against metadata copied
// from Rowan's checkout. NO KEY UPDATE stays compatible with reservation FKs.
func linkAccount(ctx context.Context, tx pgx.Tx, customer, metadata string) (string, error) {
	if !validStripeID(customer, "cus_") {
		return "", issueMalformed
	}
	var expected string
	if metadata != "" {
		var id pgtype.UUID
		if err := id.Scan(metadata); err != nil || !id.Valid {
			return "", issueMissingWS
		}
		expected = id.String()
	}
	var workspace string
	err := tx.QueryRow(ctx, `SELECT workspace_id::text FROM billing_accounts WHERE customer_id=$1`, customer).Scan(&workspace)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	if workspace != "" && expected != "" && workspace != expected {
		return "", issueLinkMismatch
	}
	if workspace == "" {
		workspace = expected
	}
	if workspace == "" {
		return "", issueMissingLink
	}
	if err := tx.QueryRow(ctx, `SELECT id::text FROM workspaces WHERE id=$1 FOR NO KEY UPDATE`, workspace).Scan(&workspace); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", issueMissingWS
		}
		return "", err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO billing_accounts(workspace_id, customer_id)
		VALUES ($1,$2) ON CONFLICT DO NOTHING`, workspace, customer); err != nil {
		return "", err
	}
	var storedCustomer string
	err = tx.QueryRow(ctx, `SELECT customer_id FROM billing_accounts WHERE workspace_id=$1`, workspace).Scan(&storedCustomer)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && storedCustomer != customer) {
		return "", issueLinkMismatch
	}
	return workspace, err
}

func (p *stripeProcessor) subscription(ctx context.Context, tx pgx.Tx, env stripeEvent, typ string) error {
	var sub stripeSubscription
	if err := json.Unmarshal(env.Data.Object, &sub); err != nil || !validStripeID(sub.ID, "sub_") {
		return issueMalformed
	}
	if typ == "customer.subscription.deleted" && sub.Status != "incomplete_expired" {
		sub.Status = "canceled"
	}
	switch sub.Status {
	case "active", "incomplete", "incomplete_expired", "trialing", "past_due", "unpaid", "paused", "canceled":
	default:
		return issueMalformed
	}

	var renewal *time.Time
	var issue eventIssue
	if sub.Items.HasMore || len(sub.Items.Data) != 1 || !validPeriod(sub.Items.Data[0].PeriodStart, sub.Items.Data[0].PeriodEnd) {
		issue = issueMalformed
	} else {
		item := sub.Items.Data[0]
		end := time.Unix(item.PeriodEnd, 0).UTC()
		renewal = &end
		switch {
		case item.Quantity != 1:
			issue = issueQuantity
		case p.config.prices[item.Price.ID].tier == "":
			issue = issueUnknownPrice
		}
	}
	if sub.Status == "canceled" || sub.Status == "incomplete_expired" {
		renewal = nil
	}
	if sub.Status == "canceled" || typ == "customer.subscription.deleted" || sub.CancelAtPeriodEnd || validStripeTime(sub.CancelAt) {
		issue = issueCancellation
	}

	workspace, err := linkAccount(ctx, tx, sub.Customer, sub.Metadata.Workspace)
	if err != nil {
		return err
	}
	// Display follows delivery order. Paid invoices alone supply entitlement.
	if _, err := tx.Exec(ctx, `UPDATE billing_accounts SET status=$2, renewal_at=$3 WHERE workspace_id=$1`, workspace, sub.Status, renewal); err != nil {
		return err
	}
	if issue != "" {
		return issue
	}
	return nil
}

// refreshEntitlement runs with every selected workspace already locked.
func refreshEntitlement(ctx context.Context, tx pgx.Tx, workspaces []string, now time.Time) error {
	_, err := tx.Exec(ctx, `WITH effective AS (
		SELECT w.id, best.tier FROM workspaces w
		CROSS JOIN LATERAL (
			SELECT tier FROM (
				SELECT w.base_tier AS tier
				UNION ALL
				SELECT p.tier FROM billing_paid_periods p WHERE p.workspace_id=w.id
				  AND p.period_start <= $2 AND p.period_end > $2::timestamptz - interval '72 hours'
			) tiers ORDER BY array_position(ARRAY['solo','deal_team','fund'], tier) DESC LIMIT 1
		) best WHERE w.id=ANY($1::text[]::uuid[])
	)
	UPDATE workspaces w SET tier=e.tier FROM effective e WHERE w.id=e.id AND w.tier<>e.tier`, workspaces, now)
	return err
}
