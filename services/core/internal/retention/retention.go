// Package retention implements operator-run data cleanup and reporting.
package retention

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"rowan.ai/rowan/services/core/internal/db"
)

const batchSize = 500

// Sessions counts or removes expired/revoked sessions with no retained attribution.
func Sessions(ctx context.Context, pool *pgxpool.Pool, olderThan time.Duration, apply bool) (int64, error) {
	if olderThan <= 0 {
		return 0, errors.New("session retention requires a positive age")
	}
	// PostgreSQL LEAST ignores NULL revoked_at, so unrevoked sessions use expires_at.
	return aged(ctx, pool, apply, time.Now().Add(-olderThan), deletion{
		table: "api_keys", keys: "id", order: "LEAST(t.expires_at, t.revoked_at), t.id",
		match: "t.id = target.id",
		where: `t.kind = 'session' AND LEAST(t.expires_at, t.revoked_at) < $1
			AND NOT EXISTS (SELECT 1 FROM credit_reservations r WHERE r.api_key_id = t.id)
			AND NOT EXISTS (SELECT 1 FROM export_audits a WHERE a.user_or_key_id IN (t.id::text, 'api_key:' || t.id::text))
			AND NOT EXISTS (SELECT 1 FROM possible_match_candidates p WHERE p.resolved_by IN (t.id::text, 'api_key:' || t.id::text))
			AND NOT EXISTS (SELECT 1 FROM do_not_merge_pairs p WHERE p.created_by IN (t.id::text, 'api_key:' || t.id::text))`,
		// These text attributions lack FKs. Stabilize them for each batch.
		lock: "LOCK TABLE export_audits, possible_match_candidates, do_not_merge_pairs IN SHARE MODE",
	})
}

// IdempotencyRecords counts or removes old responses that back no enrichment or credit reservation.
func IdempotencyRecords(ctx context.Context, pool *pgxpool.Pool, olderThan time.Duration, apply bool) (int64, error) {
	if olderThan < 168*time.Hour {
		return 0, errors.New("idempotency retention requires an age of at least 168h")
	}
	return aged(ctx, pool, apply, time.Now().Add(-olderThan), deletion{
		table: "idempotency_records", keys: "workspace_id, key", order: "t.created_at, t.workspace_id, t.key",
		match: "t.workspace_id = target.workspace_id AND t.key = target.key",
		where: `t.state = 'done' AND t.created_at < $1
			AND NOT EXISTS (SELECT 1 FROM enrichment_runs r WHERE (r.workspace_id, r.idempotency_key) = (t.workspace_id, t.key))
			AND NOT EXISTS (SELECT 1 FROM credit_reservations r WHERE (r.workspace_id, r.idempotency_key) = (t.workspace_id, t.key))`,
	})
}

type deletion struct {
	table, keys, order, match, where, lock string
}

type queryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// query uses the same predicate for dry runs and the exact set deleted by each batch.
func (d deletion) query(apply bool) string {
	from := " FROM " + d.table + " t WHERE " + d.where
	if !apply {
		return "SELECT count(*)" + from
	}
	return "WITH target AS MATERIALIZED (SELECT " + d.keys + from + " ORDER BY " + d.order +
		fmt.Sprintf(" LIMIT %d FOR UPDATE OF t), ", batchSize) +
		"deleted AS (DELETE FROM " + d.table + " t USING target WHERE " + d.match + " RETURNING 1) " +
		"SELECT count(*) FROM deleted"
}

func aged(ctx context.Context, pool *pgxpool.Pool, apply bool, cutoff time.Time, d deletion) (int64, error) {
	query := d.query(apply)
	if !apply {
		n, err := count(ctx, pool, query, cutoff)
		return n, wrap(d.table, err)
	}
	n, err := batches(func() (int64, error) {
		var n int64
		err := db.InTx(ctx, pool, func(tx pgx.Tx) error {
			if d.lock != "" {
				if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '5s'"); err != nil {
					return fmt.Errorf("set session retention lock timeout: %w", err)
				}
				if _, err := tx.Exec(ctx, d.lock); err != nil {
					return err
				}
			}
			var err error
			n, err = count(ctx, tx, query, cutoff)
			return err
		})
		return n, err
	})
	var pgErr *pgconn.PgError
	if d.lock != "" && errors.As(err, &pgErr) && pgErr.Code == "55P03" {
		err = fmt.Errorf("session retention lock timed out after 5s; retry off-peak: %w", err)
	}
	return n, wrap(d.table, err)
}

func batches(step func() (int64, error)) (int64, error) {
	var total int64
	for {
		n, err := step()
		if err != nil {
			return total, err
		}
		total += n
		if n < batchSize {
			return total, nil
		}
	}
}

func count(ctx context.Context, q queryer, sql string, args ...any) (int64, error) {
	var n int64
	err := q.QueryRow(ctx, sql, args...).Scan(&n)
	return n, err
}

func wrap(table string, err error) error {
	if err != nil {
		return fmt.Errorf("retention %s: %w", table, err)
	}
	return nil
}
