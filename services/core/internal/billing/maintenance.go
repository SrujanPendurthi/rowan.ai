package billing

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"rowan.ai/rowan/services/core/internal/db"
)

const maintenanceBatch = 16

// RunMaintenance retries linked deliveries and refreshes effective tiers at
// startup and every minute. It uses only stored, signature-verified snapshots.
func (i *Intake) RunMaintenance(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for ctx.Err() == nil {
		i.maintain(ctx, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (i *Intake) maintain(ctx context.Context, now time.Time) {
	if err := i.sweepEntitlements(ctx, now); err != nil && ctx.Err() == nil {
		slog.Error("billing entitlement sweep failed")
	}
	if len(i.secrets) > 0 && i.processor != nil {
		if err := i.retryLinked(ctx); err != nil && ctx.Err() == nil {
			slog.Error("billing linkage retry failed", "err", err)
		}
	}
}

// Once a customer link exists, retry even after Stripe ends delivery. Rotate
// attempts so one failing event cannot starve subsequent events.
func (i *Intake) retryLinked(ctx context.Context) error {
	readCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	rows, err := i.pool.Query(readCtx, `WITH due AS (
		SELECT e.event_id FROM billing_events e
		JOIN billing_accounts a ON a.customer_id=(e.payload #>> '{data,object,customer}')
		WHERE e.processed_at IS NULL AND e.error='missing_workspace_link' AND e.link_retry_at <= clock_timestamp()
		ORDER BY e.link_retry_at, e.received_at, e.event_id LIMIT $1 FOR UPDATE OF e SKIP LOCKED
	)
	UPDATE billing_events e SET link_retry_at=clock_timestamp()+interval '5 minutes'
	FROM due WHERE e.event_id=due.event_id RETURNING e.event_id`, maintenanceBatch)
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
		if err != nil && err != issueMissingLink && ctx.Err() == nil {
			slog.Error("stored billing event retry failed", "err", err)
		}
	}
	return ctx.Err()
}

func (i *Intake) sweepEntitlements(ctx context.Context, now time.Time) error {
	var cursor string
	for {
		batch, cancel := context.WithTimeout(ctx, 10*time.Second)
		var ids []string
		err := db.InTx(batch, i.pool, func(tx pgx.Tx) error {
			rows, err := tx.Query(batch, `SELECT w.id::text FROM workspaces w
				JOIN billing_accounts a ON a.workspace_id=w.id
				WHERE $1::text='' OR w.id>NULLIF($1,'')::uuid
				ORDER BY w.id LIMIT $2 FOR NO KEY UPDATE OF w SKIP LOCKED`, cursor, maintenanceBatch)
			if err != nil {
				return err
			}
			ids, err = pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil || len(ids) == 0 {
				return err
			}
			return refreshEntitlement(batch, tx, ids, now)
		})
		cancel()
		if err != nil || len(ids) < maintenanceBatch {
			return err
		}
		cursor = ids[len(ids)-1]
	}
}
