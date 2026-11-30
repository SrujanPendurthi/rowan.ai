package retention

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"rowan.ai/rowan/services/core/internal/db"
	"rowan.ai/rowan/services/core/internal/enrich"
	"rowan.ai/rowan/services/core/internal/evaluate"
	"rowan.ai/rowan/services/core/internal/export"
	"rowan.ai/rowan/services/core/internal/proxy"
	"rowan.ai/rowan/services/core/internal/quality"
	"rowan.ai/rowan/services/core/internal/registry"
	"rowan.ai/rowan/services/core/internal/resolver"
	"rowan.ai/rowan/services/core/internal/testdb"
)

func TestRestrictedSAMScrubsCopiesAndKeepsHistory(t *testing.T) {
	pool := testdb.New(t)
	ctx := t.Context()
	ws, other := workspace(t, pool), workspace(t, pool)
	dir, now := t.TempDir(), time.Now().UTC()
	const ref = "ABCDEF123456"
	const restrictedName = "Restricted Example LLC"
	const publicName = "Public Filing LLC"
	box := scalar[string](t, pool, `INSERT INTO buy_boxes(workspace_id,name,criteria)
		VALUES ($1,'box','{"states_in":["FL"]}') RETURNING id::text`, ws)
	otherBox := scalar[string](t, pool, `INSERT INTO buy_boxes(workspace_id,name,criteria)
		VALUES ($1,'box','{"states_in":["TX"]}') RETURNING id::text`, other)

	entity := registry.Entity{SourceSystem: "sam", ExternalRef: ref,
		Facts: resolver.RecordFacts{LegalName: restrictedName, State: "FL", IDs: map[string]string{"uei": ref}}}
	load := func(e registry.Entity) {
		t.Helper()
		next := func() (registry.Entity, bool, error) {
			value := e
			e = registry.Entity{}
			return value, value.SourceSystem != "", nil
		}
		if _, err := registry.Load(ctx, pool, registry.LoadMeta{SourceSystem: "sam", FileName: "sam.dat", LoadedAt: now}, next, nil); err != nil {
			t.Fatal(err)
		}
	}
	search := func(want int) {
		t.Helper()
		page, err := registry.Search(ctx, pool, registry.SearchParams{WorkspaceID: ws, BuyBoxID: box, Sources: []string{"sam"}})
		if err != nil || len(page.Candidates) != want {
			t.Fatalf("SAM search: got %d, want %d, err=%v", len(page.Candidates), want, err)
		}
	}
	load(entity)
	search(1)
	provider := &registry.Provider{Pool: pool}
	candidate := enrich.Candidate{Ref: ref, IDs: map[string]string{"uei": ref}}
	hits, err := provider.Lookup(ctx, candidate)
	if err != nil || len(hits) != 1 {
		t.Fatalf("lookup: got %d, err=%v", len(hits), err)
	}
	input := hits[0]
	input.WorkspaceID = ws
	resolve := func(in resolver.SourceRecordInput) resolver.ResolveResult {
		t.Helper()
		var res resolver.ResolveResult
		if err := db.InTx(ctx, pool, func(tx pgx.Tx) error {
			var err error
			res, err = resolver.Resolve(ctx, tx, in, now)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return res
	}
	sam := resolve(input)
	publicInput := resolver.SourceRecordInput{WorkspaceID: ws, SourceSystem: "fl_sunbiz", ExternalRef: ref,
		Facts: resolver.RecordFacts{LegalName: publicName, State: "TX"}, FetchedAt: now}
	public := resolve(publicInput)
	publicInput.WorkspaceID = other
	unrelated := resolve(publicInput)

	// An independent filing keeps its link and low-confidence evidence. Also
	// attach a copied SAM citation with another record as the physical owner.
	exec(t, pool, "UPDATE entity_merge_links SET canonical_company_id=$1 WHERE source_record_id=$2", sam.CanonicalID, public.SourceRecordID)
	exec(t, pool, `UPDATE canonical_companies SET display_name=$1 WHERE id=$2`, restrictedName, public.CanonicalID)
	exec(t, pool, `INSERT INTO field_citations(canonical_company_id,source_record_id,field_name,field_value,
		origin_type,data_quality_status,export_policy,source_system,source_ref,row_key,retrieved_at)
		VALUES ($1,$2,'state','"TX"','derived_enrichment','commercial_estimate','allow','fl_sunbiz','filing.dat','public',now()),
			($3,$2,'state','"FL"','derived_enrichment','verified_filing','allow','sam','sam.dat',$4,now())`,
		sam.CanonicalID, public.SourceRecordID, public.CanonicalID, ref)
	exec(t, pool, "UPDATE source_records SET snapshot_ref='snapshot' WHERE id=$1", sam.SourceRecordID)
	signal := quality.Citation{FieldName: "domain", Value: json.RawMessage(`"restricted.example"`),
		Origin: quality.RawSource, Status: quality.VerifiedFiling, ExportPolicy: quality.Allow,
		SourceSystem: "sam", SourceRef: "sam.dat", RowKey: ref, RetrievedAt: now}
	exec(t, pool, `INSERT INTO registry_signals(source_system,external_ref,signal_type,observed_at,citation,dedupe_key)
		VALUES ('sam',$1,'domain_shift',$2,$3,'restricted')`, ref, now.AddDate(0, -7, 0), signal)
	if err := db.InTx(ctx, pool, func(tx pgx.Tx) error {
		if _, err := proxy.Recompute(ctx, tx, sam.CanonicalID, now); err != nil {
			return err
		}
		return evaluate.ReevaluateCompany(ctx, tx, unrelated.CanonicalID, now)
	}); err != nil {
		t.Fatal(err)
	}
	exec(t, pool, `INSERT INTO source_fetch_cache(provider,cache_key,content_hash,payload,zero_hit,fetched_at)
		VALUES ('registry',$1,'hash',$2,false,now()), ('another',$3,'hash',$4,false,now()),
			('registry',$5,'hash',$6,false,now())`,
		ws+":mixed", []resolver.SourceRecordInput{input, publicInput},
		ws+":copied", []resolver.SourceRecordInput{{SourceSystem: "fl_sunbiz", ExternalRef: ref, Citations: []quality.Citation{signal}}},
		other+":public", []resolver.SourceRecordInput{publicInput})
	exec(t, pool, `INSERT INTO enrichment_runs(workspace_id,idempotency_key,status,result)
		VALUES ($1,'finished','completed',jsonb_build_object('companies',jsonb_build_array($2::text)))`, ws, sam.CanonicalID)

	writeExport := func(ws, box string) export.Result {
		t.Helper()
		res, err := export.Export(ctx, pool, dir, export.Request{WorkspaceID: ws, BuyBoxID: box, ActorID: "test", Columns: []string{"legal_name"}}, now)
		if err != nil {
			t.Fatal(err)
		}
		exec(t, pool, `INSERT INTO idempotency_records(workspace_id,key,request_hash,state,status_code,response_body,response_headers)
			VALUES ($1,'export','hash','done',200,$2,'{"Content-Type":"text/csv; charset=utf-8"}')`, ws, res.CSV)
		return res
	}
	oldExport, keepExport := writeExport(ws, box), writeExport(other, otherBox)
	if !strings.Contains(string(oldExport.CSV), restrictedName) {
		t.Fatal("fixture export lacks the restricted value")
	}
	orphan := append([]byte(nil), oldExport.CSV...)
	orphan = append(orphan, '\n')
	orphanPath := filepath.Join(dir, fmt.Sprintf("%x.csv", sha256.Sum256(orphan)))
	if err := os.WriteFile(orphanPath, orphan, 0600); err != nil {
		t.Fatal(err)
	}
	tempPath := filepath.Join(dir, ".export-123.tmp")
	if err := os.WriteFile(tempPath, orphan, 0600); err != nil {
		t.Fatal(err)
	}
	keepPath := filepath.Join(dir, strings.Repeat("a", 64)+".csv")
	if err := os.WriteFile(keepPath, []byte("unrelated,CSV"), 0600); err != nil {
		t.Fatal(err)
	}

	load(registry.Entity{SourceSystem: "sam", ExternalRef: ref, Tombstone: true})
	load(registry.Entity{SourceSystem: "sam", ExternalRef: "NEVERPUBLIC1", Tombstone: true})
	search(0)
	if hits, err := provider.Lookup(ctx, candidate); err != nil || len(hits) != 0 {
		t.Fatalf("suppressed lookup: got %d, err=%v", len(hits), err)
	}
	if n := scalar[int](t, pool, "SELECT count(*) FROM registry_suppressions"); n != 2 {
		t.Fatalf("suppression count = %d", n)
	}

	want := RestrictedResult{SourceRecords: 1, Citations: int64(len(input.Citations) + 1), Signals: 1,
		CacheEntries: 2, ExportAudits: 1, ExportReplays: 1, OrphanExports: 2}
	if got, err := restrictedSAM(ctx, pool, dir, false); err != nil || got != want {
		t.Fatalf("dry run: got %+v want %+v err=%v", got, want, err)
	}
	oldPath := filepath.Join(dir, oldExport.ArtifactRef)
	if _, err := os.Stat(oldPath); err != nil {
		t.Fatal(err)
	}
	if payload := scalar[string](t, pool, "SELECT payload::text FROM source_records WHERE id=$1", sam.SourceRecordID); !strings.Contains(payload, restrictedName) {
		t.Fatalf("dry run changed payload: %s", payload)
	}
	if got, err := restrictedSAM(ctx, pool, dir, true); err != nil || got != want {
		t.Fatalf("apply: got %+v want %+v err=%v", got, want, err)
	}
	for _, filename := range []string{oldPath, orphanPath, tempPath} {
		if _, err := os.Stat(filename); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("expected artifact removal: %s: %v", filename, err)
		}
	}
	for _, filename := range []string{filepath.Join(dir, keepExport.ArtifactRef), keepPath} {
		if _, err := os.Stat(filename); err != nil {
			t.Fatal(err)
		}
	}
	if n := scalar[int](t, pool, `SELECT count(*) FROM export_audits WHERE artifact_revoked_at IS NOT NULL AND id=$1`, oldExport.AuditID); n != 1 {
		t.Fatal("export revocation lost audit history")
	}
	if replay := scalar[string](t, pool, "SELECT convert_from(response_body,'UTF8') FROM idempotency_records WHERE workspace_id=$1 AND status_code=410", ws); strings.Contains(replay, restrictedName) {
		t.Fatal("export replay still holds restricted data")
	}
	if n := scalar[int](t, pool, "SELECT count(*) FROM idempotency_records WHERE workspace_id=$1 AND status_code=200", other); n != 1 {
		t.Fatal("unrelated workspace replay changed")
	}
	for id, wantName := range map[string]string{sam.CanonicalID: publicName, public.CanonicalID: "", unrelated.CanonicalID: publicName} {
		if name := scalar[string](t, pool, "SELECT display_name FROM canonical_companies WHERE id=$1", id); name != wantName {
			t.Fatalf("company %s: name=%q want %q", id, name, wantName)
		}
	}
	if n := scalar[int](t, pool, `SELECT count(*) FROM source_records WHERE id=$1 AND payload=$2::jsonb AND snapshot_ref IS NULL`, sam.SourceRecordID, scrubbedPayload); n != 1 {
		t.Fatal("restricted source history missing or unsanitized")
	}
	if n := scalar[int](t, pool, `SELECT count(*) FROM entity_merge_links WHERE canonical_company_id=$1 AND status='active'`, sam.CanonicalID); n != 2 {
		t.Fatal("merge links changed")
	}
	if n := scalar[int](t, pool, `SELECT count(*) FROM source_fetch_cache WHERE cache_key=$1`, other+":public"); n != 1 {
		t.Fatal("unrelated cache entry changed")
	}
	if n := scalar[int](t, pool, `SELECT count(*) FROM enrichment_runs WHERE workspace_id=$1 AND result->'companies' ? $2`, ws, sam.CanonicalID); n != 1 {
		t.Fatal("run replay history changed")
	}
	if n := scalar[int](t, pool, `SELECT (proxy_summary->>'signal_count')::int FROM canonical_companies WHERE id=$1`, sam.CanonicalID); n != 0 {
		t.Fatal("proxy summary retained a restricted signal")
	}
	raw := scalar[[]byte](t, pool, "SELECT criteria_breakdown FROM buy_box_evaluations WHERE buy_box_id=$1 AND canonical_company_id=$2", box, sam.CanonicalID)
	var criteria []evaluate.CriterionResult
	if err := json.Unmarshal(raw, &criteria); err != nil || len(criteria) != 1 ||
		criteria[0].Status != evaluate.StatusUnverified || criteria[0].DataQualityStatus != quality.CommercialEstimate ||
		criteria[0].Citation == nil || criteria[0].Citation.SourceRecordID != public.SourceRecordID {
		t.Fatalf("criteria=%s, err=%v", raw, err)
	}

	var splitID string
	if err := db.InTx(ctx, pool, func(tx pgx.Tx) error {
		var err error
		splitID, err = resolver.Split(ctx, tx, sam.CanonicalID, []string{sam.SourceRecordID}, "actor", "test", now)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if name := scalar[string](t, pool, "SELECT display_name FROM canonical_companies WHERE id=$1", splitID); name != "Restricted SAM record" {
		t.Fatalf("split display name = %q", name)
	}
	if got, err := restrictedSAM(ctx, pool, dir, true); err != nil || got != (RestrictedResult{}) {
		t.Fatalf("second apply: %+v %v", got, err)
	}
	load(entity)
	search(1)
	if n := scalar[int](t, pool, "SELECT count(*) FROM registry_suppressions WHERE external_ref=$1", ref); n != 0 {
		t.Fatal("public reload did not clear suppression")
	}
	if res := resolve(input); res.CanonicalID != splitID || res.SourceRecordID != sam.SourceRecordID {
		t.Fatal("public reload lost merge and split history")
	}
	if name := scalar[string](t, pool, "SELECT display_name FROM canonical_companies WHERE id=$1", splitID); name != restrictedName {
		t.Fatalf("public reload display name = %q", name)
	}
}

func TestRestrictedSAMApplyRefusesLiveCore(t *testing.T) {
	pool := testdb.New(t)
	ctx := t.Context()
	conn, err := pgx.ConnectConfig(ctx, pool.Config().ConnConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	if err := db.LockSAMMaintenance(ctx, conn, false); err != nil {
		t.Fatal(err)
	}
	if _, err := restrictedSAM(ctx, pool, t.TempDir(), true); err == nil || !strings.Contains(err.Error(), "maintenance lock is busy") {
		t.Fatalf("apply during live Core: %v", err)
	}
}

func TestRestrictedSAMRollsBackCitationBatchWhenEvaluationFails(t *testing.T) {
	pool := testdb.New(t)
	ws := workspace(t, pool)
	company := scalar[string](t, pool, "INSERT INTO canonical_companies(workspace_id,display_name) VALUES ($1,'Old label') RETURNING id::text", ws)
	record := scalar[string](t, pool, `INSERT INTO source_records(workspace_id,source_system,external_ref,payload,content_hash,fetched_at)
		VALUES ($1,'sam','restricted','{"facts":{"LegalName":"Private"}}','hash',now()) RETURNING id::text`, ws)
	exec(t, pool, `INSERT INTO entity_merge_links(canonical_company_id,source_record_id,merge_confidence_score,match_reasons,merge_mode,status)
		VALUES ($1,$2,1,'{}','seed','active')`, company, record)
	exec(t, pool, `INSERT INTO field_citations(canonical_company_id,source_record_id,field_name,field_value,origin_type,data_quality_status,
		export_policy,source_system,source_ref,retrieved_at)
		VALUES ($1,$2,'state','"FL"','raw_source','verified_filing','allow','sam','file',now())`, company, record)
	exec(t, pool, `INSERT INTO buy_boxes(workspace_id,name,criteria) VALUES ($1,'invalid','[]')`, ws)
	exec(t, pool, `INSERT INTO registry_suppressions(source_system,external_ref,suppressed_at) VALUES ('sam','restricted',now())`)
	if _, err := restrictedSAM(t.Context(), pool, t.TempDir(), true); err == nil || !strings.Contains(err.Error(), "retention restricted SAM citations") {
		t.Fatalf("expected invalid buy-box criteria to abort the citation batch: %v", err)
	}
	if n := scalar[int](t, pool, "SELECT count(*) FROM field_citations WHERE source_record_id=$1", record); n != 1 {
		t.Fatal("failed evaluation discarded the citation")
	}
}
