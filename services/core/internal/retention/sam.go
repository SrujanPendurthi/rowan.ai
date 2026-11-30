package retention

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
)

type RestrictedResult struct {
	SourceRecords int64 `json:"source_records"`
	Citations     int64 `json:"citations"`
	Signals       int64 `json:"signals"`
	CacheEntries  int64 `json:"cache_entries"`
	ExportAudits  int64 `json:"export_audits"`
}

// RestrictedSAM reports copies of suppressed SAM records from one database snapshot.
// Export audits lack per-record lineage, so the report counts nonempty exports
// in workspaces with affected source records, citations, or cache entries.
func RestrictedSAM(ctx context.Context, pool *pgxpool.Pool) (RestrictedResult, error) {
	var result RestrictedResult
	err := pool.QueryRow(ctx, restrictedSAMQuery).Scan(
		&result.SourceRecords, &result.Citations, &result.Signals, &result.CacheEntries, &result.ExportAudits)
	return result, wrap("restricted SAM report", err)
}

// A SAM citation can be linked by its owning source record or by its provenance.
// The unions count each citation and each workspace once.
const restrictedSAMQuery = `WITH restricted_sources AS (
	SELECT r.id, r.workspace_id
	FROM source_records r JOIN registry_suppressions x USING (source_system, external_ref)
), restricted_citations AS (
	SELECT c.id, c.canonical_company_id
	FROM field_citations c JOIN restricted_sources r ON r.id = c.source_record_id
	UNION
	SELECT c.id, c.canonical_company_id
	FROM field_citations c JOIN registry_suppressions x ON c.source_system = x.source_system AND c.row_key = x.external_ref
	WHERE c.source_system = 'sam'
	UNION
	SELECT c.id, c.canonical_company_id
	FROM field_citations c JOIN registry_suppressions x ON c.source_system = x.source_system AND c.source_ref = x.external_ref
	WHERE c.source_system = 'sam'
), restricted_cache AS (
	SELECT split_part(t.cache_key, ':', 1) AS workspace_ref
	FROM source_fetch_cache t
	WHERE EXISTS (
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
	)
), affected_workspaces AS (
	SELECT workspace_id FROM restricted_sources
	UNION
	SELECT c.workspace_id FROM restricted_citations r JOIN canonical_companies c ON c.id = r.canonical_company_id
	UNION
	SELECT w.id FROM restricted_cache r JOIN workspaces w ON w.id::text = r.workspace_ref
)
SELECT
	(SELECT count(*) FROM restricted_sources),
	(SELECT count(*) FROM restricted_citations),
	(SELECT count(*) FROM registry_signals s WHERE EXISTS (
		SELECT 1 FROM registry_suppressions x
		WHERE (s.source_system, s.external_ref) = (x.source_system, x.external_ref)
			OR (s.citation->>'source_system' = x.source_system
				AND x.external_ref IN (s.citation->>'row_key', s.citation->>'source_ref'))
	)),
	(SELECT count(*) FROM restricted_cache),
	(SELECT count(*) FROM export_audits a JOIN affected_workspaces w ON w.workspace_id = a.workspace_id WHERE a.row_count > 0)`
