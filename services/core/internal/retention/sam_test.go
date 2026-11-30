package retention

import (
	"testing"

	"rowan.ai/rowan/services/core/internal/testdb"
)

func TestRestrictedSAMReportsPersistedCopies(t *testing.T) {
	pool := testdb.New(t)
	ws, cacheOnly := workspace(t, pool), workspace(t, pool)
	citationOnly, unrelated := workspace(t, pool), workspace(t, pool)
	exec(t, pool, `INSERT INTO registry_suppressions(source_system,external_ref,suppressed_at)
		VALUES ('sam','restricted',now()), ('sam','no-copies',now())`)
	source := scalar[string](t, pool, `INSERT INTO source_records(workspace_id,source_system,external_ref,payload,content_hash,fetched_at)
		VALUES ($1,'sam','restricted','{"name":"Restricted LLC"}','hash',now()) RETURNING id::text`, ws)
	otherSource := scalar[string](t, pool, `INSERT INTO source_records(workspace_id,source_system,external_ref,payload,content_hash,fetched_at)
		VALUES ($1,'fl_sunbiz','restricted','{}','hash',now()) RETURNING id::text`, citationOnly)
	company := scalar[string](t, pool, `INSERT INTO canonical_companies(workspace_id,display_name)
		VALUES ($1,'Restricted LLC') RETURNING id::text`, ws)
	otherCompany := scalar[string](t, pool, `INSERT INTO canonical_companies(workspace_id,display_name)
		VALUES ($1,'Public LLC') RETURNING id::text`, citationOnly)
	exec(t, pool, `INSERT INTO field_citations(canonical_company_id,source_record_id,field_name,field_value,
		origin_type,data_quality_status,export_policy,source_system,source_ref,row_key,retrieved_at)
		VALUES ($1,$2,'state','"FL"','raw_source','verified_filing','allow','sam','sam.dat','restricted',now()),
			($1,$2,'zip','"33101"','raw_source','verified_filing','allow','sam','sam.dat',NULL,now()),
			($3,$4,'state','"TX"','raw_source','verified_filing','allow','fl_sunbiz','filing.dat','restricted',now()),
			($3,$4,'name','"Restricted LLC"','raw_source','verified_filing','allow','sam','restricted',NULL,now())`,
		company, source, otherCompany, otherSource)
	exec(t, pool, `INSERT INTO registry_signals(source_system,external_ref,signal_type,observed_at,citation,dedupe_key)
		VALUES ('sam','restricted','domain_shift',now(),'{"source_system":"sam","row_key":"restricted"}','direct'),
			('fl_sunbiz','other','domain_shift',now(),'{"source_system":"sam","source_ref":"restricted"}','copied'),
			('fl_sunbiz','restricted','domain_shift',now(),'{"source_system":"fl_sunbiz","row_key":"restricted"}','unrelated')`)
	exec(t, pool, `INSERT INTO source_fetch_cache(provider,cache_key,content_hash,payload,zero_hit,fetched_at)
		VALUES ('registry',$1,'hash','[{"SourceSystem":"sam","ExternalRef":"restricted"}]',false,now()),
			('another',$1,'hash','[{"SourceSystem":"fl_sunbiz","Citations":[{"source_system":"sam","row_key":"restricted"}]}]',false,now()),
			('registry',$2,'hash','[{"SourceSystem":"fl_sunbiz","ExternalRef":"restricted"}]',false,now()),
			('registry',$3,'hash',NULL,true,now())`, cacheOnly+":match", unrelated+":public", unrelated+":zero")
	exec(t, pool, `INSERT INTO export_audits(workspace_id,user_or_key_id,row_count,requested_columns,redacted_fields,artifact_ref)
		VALUES ($1,'test',1,'{}','{}','source'), ($1,'test',0,'{}','{}','empty'),
			($2,'test',1,'{}','{}','cache'), ($3,'test',1,'{}','{}','citation'),
			($4,'test',1,'{}','{}','unrelated')`, ws, cacheOnly, citationOnly, unrelated)

	want := RestrictedResult{SourceRecords: 1, Citations: 3, Signals: 2, CacheEntries: 2, ExportAudits: 3}
	for range 2 {
		got, err := RestrictedSAM(t.Context(), pool)
		if err != nil || got != want {
			t.Fatalf("report: got %+v want %+v err=%v", got, want, err)
		}
	}
	if got := scalar[string](t, pool, `SELECT payload->>'name' FROM source_records WHERE id=$1`, source); got != "Restricted LLC" {
		t.Fatalf("report changed source payload: %q", got)
	}
	if got := scalar[int64](t, pool, `SELECT count(*) FROM export_audits`); got != 5 {
		t.Fatalf("report left %d export audits", got)
	}
}
