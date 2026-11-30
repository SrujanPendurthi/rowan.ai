package billing

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"rowan.ai/rowan/services/core/internal/db"
)

// RunMaintenance retries linked deliveries and applies scheduled downgrades at
// startup and every minute. It uses only stored, signature-verified snapshots.
func (i *Intake) RunMaintenance(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := i.retryLinked(ctx); err != nil && ctx.Err() == nil {
			slog.Error("billing linkage retry failed", "err", err)
		}
		if err := i.downgradeCanceled(ctx, time.Now()); err != nil && ctx.Err() == nil {
			slog.Error("billing entitlement sweep failed")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Stripe gets a retryable error until linkage resolves. Once a customer binding
// exists, the worker also retries even after Stripe ends delivery. Rotate
// attempts so a failure cannot starve subsequent events. Intake stops retrying
// a competing subscription after seven days if the current one stays live.
func (i *Intake) retryLinked(ctx context.Context) error {
	readCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	rows, err := i.pool.Query(readCtx, `WITH due AS (
		SELECT e.event_id FROM billing_events e
		JOIN billing_accounts a ON a.customer_id=(e.payload #>> '{data,object,customer}')
		WHERE e.processed_at IS NULL AND e.error IN ('missing_workspace_link','subscription_replacement_pending') AND e.link_retry_at <= clock_timestamp()
		ORDER BY e.link_retry_at, e.received_at, e.event_id LIMIT 16 FOR UPDATE OF e SKIP LOCKED
	)
	UPDATE billing_events e SET link_retry_at=clock_timestamp()+interval '5 minutes'
	FROM due WHERE e.event_id=due.event_id RETURNING e.event_id`)
	if err != nil {
		return errEventTransaction
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return errEventTransaction
	}
	for _, id := range ids {
		attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := i.process(attempt, id)
		cancel()
		if issue, ok := err.(eventIssue); ok && retryableBillingIssue(issue) {
			continue
		}
		if err != nil && ctx.Err() == nil {
			slog.Error("stored billing event retry failed", "err", err)
		}
	}
	return ctx.Err()
}

// Expire paid access at the paid period's end, even if a later snapshot
// describes an unpaid renewal or never arrives.
func (i *Intake) downgradeCanceled(ctx context.Context, now time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return db.InTx(ctx, i.pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT w.id FROM workspaces w JOIN billing_accounts a ON a.workspace_id=w.id
			WHERE a.entitlement_end <= $1
			ORDER BY w.id LIMIT 16 FOR NO KEY UPDATE OF w SKIP LOCKED`, now)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[pgtype.UUID])
		if err != nil {
			return err
		}
		// Recheck current account state in a fresh snapshot with workspace
		// locks held. A concurrent resubscription cannot be downgraded.
		_, err = tx.Exec(ctx, `WITH downgraded AS (
			UPDATE billing_accounts SET tier=baseline_tier, entitlement_end=NULL, updated_at=clock_timestamp()
			WHERE workspace_id=ANY($1::uuid[]) AND entitlement_end <= $2
			RETURNING workspace_id, tier
		)
		UPDATE workspaces w SET tier=d.tier FROM downgraded d WHERE w.id=d.workspace_id AND w.tier<>d.tier`, ids, now)
		return err
	})
}
