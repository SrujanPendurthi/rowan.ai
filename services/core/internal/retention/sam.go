package retention

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"rowan.ai/rowan/services/core/internal/db"
	"rowan.ai/rowan/services/core/internal/evaluate"
	"rowan.ai/rowan/services/core/internal/proxy"
	"rowan.ai/rowan/services/core/internal/resolver"
)

type RestrictedResult struct {
	SourceRecords int64 `json:"source_records"`
	Citations     int64 `json:"citations"`
	Signals       int64 `json:"signals"`
	CacheEntries  int64 `json:"cache_entries"`
	ExportAudits  int64 `json:"export_audits"`
	ExportReplays int64 `json:"export_replays"`
	OrphanExports int64 `json:"orphan_exports"`
}

const scrubbedPayload = `{"restricted_sam":true,"facts":{},"raw":null,"block_keys":[]}`

const dirtySource = `t.source_system = 'sam'
	AND EXISTS (SELECT 1 FROM registry_suppressions x WHERE (x.source_system, x.external_ref) = (t.source_system, t.external_ref))
	AND (t.payload <> '` + scrubbedPayload + `'::jsonb OR t.snapshot_ref IS NOT NULL)`

// A registry citation normally identifies its row with row_key and the file with source_ref.
const restrictedCitation = `(
	(t.source_system = 'sam' AND EXISTS (SELECT 1 FROM registry_suppressions x
		WHERE x.source_system = 'sam' AND x.external_ref IN (t.row_key, t.source_ref)))
	OR EXISTS (SELECT 1 FROM source_records r JOIN registry_suppressions x USING (source_system, external_ref)
		WHERE r.id = t.source_record_id AND r.source_system = 'sam')
)`

const restrictedCache = `EXISTS (
	SELECT 1
	FROM jsonb_array_elements(CASE WHEN jsonb_typeof(t.payload) = 'array' THEN t.payload ELSE '[]'::jsonb END) AS entries(item)
	WHERE EXISTS (SELECT 1 FROM registry_suppressions x
		WHERE (x.source_system, x.external_ref) = (item->>'SourceSystem', item->>'ExternalRef'))
	OR EXISTS (
		SELECT 1 FROM jsonb_array_elements(CASE WHEN jsonb_typeof(item->'Citations') = 'array'
			THEN item->'Citations' ELSE '[]'::jsonb END) AS citations(citation)
		JOIN registry_suppressions x ON citation->>'source_system' = x.source_system
			AND x.external_ref IN (citation->>'row_key', citation->>'source_ref')
	)
)`

// RestrictedSAM scrubs persisted copies of suppressed SAM records. Apply requires
// offline Core and the same local artifact directory that Core uses.
func RestrictedSAM(ctx context.Context, pool *pgxpool.Pool, apply bool) (RestrictedResult, error) {
	artifactDir := os.Getenv("ROWAN_ARTIFACT_DIR")
	if artifactDir == "" {
		artifactDir = "artifacts"
	}
	return restrictedSAM(ctx, pool, artifactDir, apply)
}

func restrictedSAM(ctx context.Context, pool *pgxpool.Pool, artifactDir string, apply bool) (result RestrictedResult, err error) {
	acquired, err := pool.Acquire(ctx)
	if err != nil {
		return result, err
	}
	conn := acquired.Conn()
	if apply {
		// Never put a connection with a session lock back in the pool.
		conn = acquired.Hijack()
		defer func() {
			closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			err = errors.Join(err, conn.Close(closeCtx))
		}()
		if err := db.LockSAMMaintenance(ctx, conn, true); err != nil {
			return result, err
		}
	} else {
		defer acquired.Release()
	}

	// Revoke historical exports before erasing the provenance that identifies their workspace.
	now := time.Now().UTC()
	if err := scrubExports(ctx, conn, artifactDir, apply, now, &result); err != nil {
		return result, wrap("restricted SAM exports", err)
	}
	if apply {
		if err := refreshHistoricalCompanies(ctx, conn, now); err != nil {
			return result, wrap("restricted SAM historical companies", err)
		}
	}
	result.Citations, err = scrubCompanyCopies(ctx, conn, apply, now, "field_citations", restrictedCitation,
		"DELETE FROM field_citations t USING target WHERE t.id = target.id",
		"t.canonical_company_id")
	if err != nil {
		return result, wrap("restricted SAM citations", err)
	}
	hash := sha256.Sum256([]byte(scrubbedPayload))
	result.SourceRecords, err = scrubCompanyCopies(ctx, conn, apply, now, "source_records", dirtySource,
		"UPDATE source_records t SET payload=$1::jsonb, content_hash=$2, snapshot_ref=NULL FROM target WHERE t.id = target.id",
		"(SELECT canonical_company_id FROM entity_merge_links WHERE source_record_id=t.id)", scrubbedPayload, hash[:])
	if err != nil {
		return result, wrap("restricted SAM sources", err)
	}

	for _, step := range []struct {
		total *int64
		spec  deletion
	}{
		{&result.CacheEntries, deletion{table: "source_fetch_cache", keys: "provider, cache_key", order: "t.provider, t.cache_key",
			match: "(t.provider,t.cache_key) = (target.provider,target.cache_key)", where: restrictedCache}},
		{&result.Signals, deletion{table: "registry_signals", keys: "t.id", order: "t.id", match: "t.id = target.id",
			where: "EXISTS (SELECT 1 FROM registry_signals s WHERE s.id = t.id AND " + db.RestrictedSignal + ")"}},
	} {
		query := step.spec.query(apply)
		if apply {
			*step.total, err = batches(func() (int64, error) { return count(ctx, conn, query) })
		} else {
			*step.total, err = count(ctx, conn, query)
		}
		if err != nil {
			return result, wrap(step.spec.table, err)
		}
	}
	if apply {
		_, err = batches(func() (int64, error) {
			return count(ctx, conn, `WITH target AS (
				SELECT source_system, external_ref FROM registry_suppressions WHERE purged_at IS NULL
				ORDER BY source_system, external_ref LIMIT 500
			), marked AS (
				UPDATE registry_suppressions s SET purged_at=$1 FROM target t
				WHERE (s.source_system,s.external_ref)=(t.source_system,t.external_ref) RETURNING 1
			) SELECT count(*) FROM marked`, now)
		})
	}
	return result, wrap("registry_suppressions", err)
}

func scrubCompanyCopies(ctx context.Context, conn *pgx.Conn, apply bool, now time.Time, table, predicate, mutation, company string, args ...any) (int64, error) {
	from := " FROM " + table + " t WHERE " + predicate
	if !apply {
		return count(ctx, conn, "SELECT count(*)"+from)
	}
	query := "WITH target AS MATERIALIZED (SELECT t.id, " + company + " AS company" + from +
		fmt.Sprintf(" ORDER BY t.id LIMIT %d FOR UPDATE OF t), changed AS (", batchSize) + mutation +
		" RETURNING COALESCE(target.company::text,'')) SELECT * FROM changed"
	return batches(func() (int64, error) {
		var ids []string
		err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			rows, err := tx.Query(ctx, query, args...)
			if err != nil {
				return err
			}
			ids, err = pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				return err
			}
			companies := slices.Clone(ids)
			slices.Sort(companies)
			for _, id := range slices.Compact(companies) {
				if id == "" {
					continue
				}
				if err := refreshCompany(ctx, tx, id, now); err != nil {
					return err
				}
			}
			return nil
		})
		return int64(len(ids)), err
	})
}

func refreshCompany(ctx context.Context, tx pgx.Tx, id string, now time.Time) error {
	if err := resolver.RefreshDisplayName(ctx, tx, id, now); err != nil {
		return err
	}
	if _, err := proxy.Recompute(ctx, tx, id, now); err != nil {
		return err
	}
	return evaluate.ReevaluateCompany(ctx, tx, id, now)
}

// A manual merge can leave a display name from a now-detached source. Refresh
// matching names before discarding the name evidence. Also rebuild companies
// whose proxies cite restricted signals before the signal rows are deleted.
func refreshHistoricalCompanies(ctx context.Context, conn *pgx.Conn, now time.Time) error {
	var after string
	_, err := batches(func() (int64, error) {
		var ids []string
		err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			rows, err := tx.Query(ctx, `SELECT c.id::text FROM canonical_companies c
				WHERE (NULLIF($1,'') IS NULL OR c.id > NULLIF($1,'')::uuid) AND (
					EXISTS (SELECT 1 FROM source_records t WHERE t.workspace_id=c.workspace_id AND `+dirtySource+`
						AND c.display_name IN (t.payload #>> '{facts,LegalName}', t.payload #>> '{facts,DBA}'))
					OR EXISTS (SELECT 1 FROM field_citations t JOIN canonical_companies owner ON owner.id=t.canonical_company_id
						WHERE owner.workspace_id=c.workspace_id AND t.field_name IN ('legal_name','dba')
						AND t.field_value=to_jsonb(c.display_name) AND `+restrictedCitation+`)
					OR EXISTS (SELECT 1 FROM entity_merge_links l JOIN source_records r ON r.id=l.source_record_id
						JOIN registry_signals s USING (source_system, external_ref)
						WHERE l.canonical_company_id=c.id AND l.status='active' AND `+db.RestrictedSignal+`)
				) ORDER BY c.id LIMIT $2`, after, batchSize)
			if err != nil {
				return err
			}
			ids, err = pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				return err
			}
			for _, id := range ids {
				if err := refreshCompany(ctx, tx, id, now); err != nil {
					return err
				}
				after = id
			}
			return nil
		})
		return int64(len(ids)), err
	})
	return err
}
