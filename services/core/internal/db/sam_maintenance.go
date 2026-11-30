package db

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// LockSAMMaintenance keeps Core and restricted-SAM apply from running together.
// It belongs to the database session. Close the connection to release it.
func LockSAMMaintenance(ctx context.Context, conn *pgx.Conn, exclusive bool) error {
	query := "SELECT pg_try_advisory_lock_shared(726692413002)"
	if exclusive {
		query = "SELECT pg_try_advisory_lock(726692413002)"
	}
	var locked bool
	if err := conn.QueryRow(ctx, query).Scan(&locked); err != nil {
		return fmt.Errorf("lock SAM maintenance: %w", err)
	}
	if !locked {
		return errors.New("SAM maintenance lock is busy; stop Core and finish registry loads before applying retention")
	}
	return nil
}

// LockRegistryLoad blocks registry writes during restricted-SAM apply.
func LockRegistryLoad(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock_shared(726692413002)")
	return err
}

// RestrictedSignal matches both SAM-owned signals and SAM provenance on another source's signal.
// The query must alias registry_signals as s.
const RestrictedSignal = `EXISTS (
	SELECT 1 FROM registry_suppressions x
	WHERE (s.source_system = x.source_system AND s.external_ref = x.external_ref)
		OR (s.citation->>'source_system' = x.source_system
			AND x.external_ref IN (s.citation->>'row_key', s.citation->>'source_ref'))
)`
