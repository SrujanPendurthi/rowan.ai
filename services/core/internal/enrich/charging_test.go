package enrich

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"rowan.ai/rowan/services/core/internal/db"
	"rowan.ai/rowan/services/core/internal/ledger"
	"rowan.ai/rowan/services/core/internal/resolver"
	"rowan.ai/rowan/services/core/internal/testdb"
)

func sameCompanySources() ([]Candidate, *FakeProvider) {
	cs := []Candidate{
		{Ref: "sam", LegalName: "Acme LLC", State: "FL", IDs: map[string]string{"uei": "acme"}},
		{Ref: "dbpr", LegalName: "Acme LLC", State: "FL", IDs: map[string]string{"license": "acme"}},
		{Ref: "sunbiz", LegalName: "Acme LLC", State: "FL", IDs: map[string]string{"doc_number": "acme"}},
	}
	p := hitProvider(cs, nil, nil)
	for _, c := range cs {
		p.Results[c.Ref][0].SourceSystem = c.Ref
		p.Results[c.Ref][0].Facts.IDs = map[string]string{"uei": "acme"}
	}
	return cs, p
}

func assertCharge(t *testing.T, pool *pgxpool.Pool, ws string, res RunResult, committed, refunded int64, ids []string) {
	t.Helper()
	assertInvariants(t, pool, ws)
	if res.CreditsCommitted != committed || res.CreditsRefunded != refunded {
		t.Fatalf("want committed=%d and refunded=%d, got %+v", committed, refunded, res)
	}
	if res.ReservationID != "" {
		var amount, used int64
		err := pool.QueryRow(t.Context(), `SELECT amount, committed_amount FROM credit_reservations WHERE id=$1`,
			res.ReservationID).Scan(&amount, &used)
		if err != nil || used != committed || amount-used != refunded {
			t.Fatalf("ledger committed=%d and refunded=%d, want %d and %d: %v", used, amount-used, committed, refunded, err)
		}
	}
	stored := scalar[[]string](t, pool, `SELECT ARRAY(SELECT jsonb_array_elements_text(result->'charged_companies'))
		FROM enrichment_runs WHERE id=$1 AND jsonb_typeof(result->'charged_companies')='array'`, res.RunID)
	if !reflect.DeepEqual(stored, ids) || !reflect.DeepEqual(res.ChargedCompanies, ids) {
		t.Fatalf("charged companies returned = %v, stored = %v, want %v", res.ChargedCompanies, stored, ids)
	}
}

func TestRunChargesSameCompanyOnceAcrossSources(t *testing.T) {
	pool := testdb.New(t)
	ws := seedWorkspace(t, pool, ledger.Solo)
	fund(t, pool, ws, 10)
	cs, p := sameCompanySources()
	s := newService(pool, p)
	quote, err := s.Quote(t.Context(), ws, cs[:2])
	if err != nil || quote.Billable != 2 || quote.CreditsRequired != 2 {
		t.Fatalf("quote = %+v, %v", quote, err)
	}
	first := mustRun(t, s, ws, "two-sources", "", cs[:2])
	if first.Hits != 2 || len(first.Companies) != 1 {
		t.Fatalf("expected two hits on one canonical company: %+v", first)
	}
	assertCharge(t, pool, ws, first, 1, 1, first.Companies)
	before := snapshot(t, pool)
	replay := mustRun(t, s, ws, "two-sources", "", cs[:2])
	if !reflect.DeepEqual(first, replay) || p.Calls.Load() != 2 || snapshot(t, pool) != before {
		t.Fatalf("replay altered result, provider calls, or ledger: %+v", replay)
	}
	assertInvariants(t, pool, ws)
}

func TestRunCompanyCoverageExpiresFromCharge(t *testing.T) {
	pool := testdb.New(t)
	ws := seedWorkspace(t, pool, ledger.Solo)
	fund(t, pool, ws, 10)
	cs, p := sameCompanySources()
	s := newService(pool, p)
	now := testNow
	s.Now = func() time.Time { return now }
	first := mustRun(t, s, ws, "first", "", cs[:1])
	assertCharge(t, pool, ws, first, 1, 0, first.Companies)

	now = testNow.Add(s.CacheTTL - 2*time.Hour)
	second := mustRun(t, s, ws, "second-source", "", cs[1:2])
	if second.Hits != 1 || !reflect.DeepEqual(second.Companies, first.Companies) {
		t.Fatalf("second source = %+v, first = %+v", second, first)
	}
	assertCharge(t, pool, ws, second, 0, 1, []string{})

	now = testNow.Add(s.CacheTTL - time.Hour)
	cached := mustRun(t, s, ws, "cached", "", cs[:1])
	if cached.Cached != 1 || !reflect.DeepEqual(cached.Companies, first.Companies) {
		t.Fatalf("cached run = %+v, first = %+v", cached, first)
	}
	assertCharge(t, pool, ws, cached, 0, 0, []string{})

	now = testNow.Add(s.CacheTTL)
	expired := mustRun(t, s, ws, "expired", "", cs[2:])
	if expired.Hits != 1 || !reflect.DeepEqual(expired.Companies, first.Companies) {
		t.Fatalf("expired coverage run = %+v, first = %+v", expired, first)
	}
	assertCharge(t, pool, ws, expired, 1, 0, first.Companies)
}

// A free lookup stays cached past the paid window. It must not make a later refresh free,
// or alternating two sources would keep a company fresh without paying again.
func TestRunFreeCachedHitDoesNotExtendCoverage(t *testing.T) {
	pool := testdb.New(t)
	ws := seedWorkspace(t, pool, ledger.Solo)
	fund(t, pool, ws, 10)
	cs, p := sameCompanySources()
	s := newService(pool, p)
	now := testNow
	s.Now = func() time.Time { return now }
	paid := mustRun(t, s, ws, "paid", "", cs[:1])
	assertCharge(t, pool, ws, paid, 1, 0, paid.Companies)

	now = testNow.Add(s.CacheTTL - time.Hour)
	free := mustRun(t, s, ws, "free", "", cs[1:2])
	assertCharge(t, pool, ws, free, 0, 1, []string{})

	now = testNow.Add(s.CacheTTL + time.Hour)
	refresh := mustRun(t, s, ws, "refresh", "", cs[:2])
	if refresh.Cached != 1 || refresh.Hits != 1 || !reflect.DeepEqual(refresh.Companies, paid.Companies) {
		t.Fatalf("refresh = %+v, paid = %+v", refresh, paid)
	}
	assertCharge(t, pool, ws, refresh, 1, 0, paid.Companies)
}

func TestRunChargedLookupCoversEveryReturnedCompany(t *testing.T) {
	pool := testdb.New(t)
	ws := seedWorkspace(t, pool, ledger.Solo)
	fund(t, pool, ws, 10)
	cs, p := sameCompanySources()
	other := cands(1)[0]
	p.Results[cs[0].Ref] = append(p.Results[cs[0].Ref], record(other))
	p.Results[other.Ref] = []resolver.SourceRecordInput{record(other)}
	s := newService(pool, p)
	res := mustRun(t, s, ws, "multi-company", "", []Candidate{cs[0], cs[1], other})
	if res.Hits != 3 || len(res.Companies) != 2 {
		t.Fatalf("multi-company lookup = %+v", res)
	}
	assertCharge(t, pool, ws, res, 1, 2, res.Companies)
}

func TestRunChargeSurvivesReviewMergeAndSplit(t *testing.T) {
	pool := testdb.New(t)
	ws := seedWorkspace(t, pool, ledger.Solo)
	fund(t, pool, ws, 10)
	cs := []Candidate{{Ref: "acme", LegalName: "Acme LLC", State: "TX"}, {Ref: "other", LegalName: "Other Corp", State: "TX"}}
	p := hitProvider(cs, nil, nil)
	p.Results["other"][0].Facts.DBA = "Acme"
	s := newService(pool, p)
	res := mustRun(t, s, ws, "review", "", cs)
	if res.Hits != 2 || len(res.Companies) != 2 {
		t.Fatalf("expected two companies before review: %+v", res)
	}
	assertCharge(t, pool, ws, res, 2, 0, res.Companies)
	ctx := t.Context()
	pending := scalar[string](t, pool, `SELECT id::text FROM possible_match_candidates WHERE status='pending'`)
	before := snapshot(t, pool)
	if err := db.InTx(ctx, pool, func(tx pgx.Tx) error {
		return resolver.ResolveReview(ctx, tx, pending, "merge", "tester", testNow.Add(time.Hour))
	}); err != nil {
		t.Fatal(err)
	}
	assertCharge(t, pool, ws, res, 2, 0, res.Companies)
	target := scalar[string](t, pool, `SELECT canonical_company_id::text FROM possible_match_candidates WHERE id=$1`, pending)
	source := scalar[string](t, pool, `SELECT source_record_id::text FROM possible_match_candidates WHERE id=$1`, pending)
	if err := db.InTx(ctx, pool, func(tx pgx.Tx) error {
		_, err := resolver.Split(ctx, tx, target, []string{source}, "tester", "", testNow.Add(2*time.Hour))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if replay := mustRun(t, s, ws, "review", "", cs); !reflect.DeepEqual(replay, res) || snapshot(t, pool) != before {
		t.Fatalf("merge or split altered the result or ledger: %+v", replay)
	}
	assertCharge(t, pool, ws, res, 2, 0, res.Companies)
}

func TestRunSettlementRollsBackIfResultWriteFails(t *testing.T) {
	pool := testdb.New(t)
	ws := seedWorkspace(t, pool, ledger.Solo)
	fund(t, pool, ws, 10)
	cs, p := sameCompanySources()
	s := newService(pool, p)
	if _, err := pool.Exec(t.Context(), `
		CREATE FUNCTION reject_run_result() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			RAISE EXCEPTION 'reject enrichment result';
		END;
		$$;
		CREATE TRIGGER reject_run_result BEFORE UPDATE OF result ON enrichment_runs
			FOR EACH ROW EXECUTE FUNCTION reject_run_result();
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Run(t.Context(), ws, "", "write-fails", "", cs[:1]); err == nil {
		t.Fatal("expected result write failure")
	}
	if status := scalar[string](t, pool, `SELECT status FROM credit_reservations WHERE workspace_id=$1`, ws); status != "reserved" {
		t.Fatalf("reservation status = %s, want reserved", status)
	}
	assertInvariants(t, pool, ws)
}

func TestRunLegacyResultDoesNotSupplyChargeCoverage(t *testing.T) {
	pool := testdb.New(t)
	ws := seedWorkspace(t, pool, ledger.Solo)
	fund(t, pool, ws, 10)
	cs, p := sameCompanySources()
	s := newService(pool, p)
	first := mustRun(t, s, ws, "legacy", "", cs[:1])
	assertCharge(t, pool, ws, first, 1, 0, first.Companies)
	if _, err := pool.Exec(t.Context(), `UPDATE enrichment_runs SET result=result-'charged_companies' WHERE id=$1`, first.RunID); err != nil {
		t.Fatal(err)
	}
	first.ChargedCompanies = []string{}
	replay := mustRun(t, s, ws, "legacy", "", cs[:1])
	if !reflect.DeepEqual(replay, first) || p.Calls.Load() != 1 {
		t.Fatalf("legacy replay = %+v, want %+v", replay, first)
	}
	assertInvariants(t, pool, ws)
	next := mustRun(t, s, ws, "next", "", cs[1:2])
	assertCharge(t, pool, ws, next, 1, 0, first.Companies)
}

func TestRunExpiredLeaseOwnerCannotChargeAfterTakeover(t *testing.T) {
	pool := testdb.New(t)
	ws := seedWorkspace(t, pool, ledger.Solo)
	fund(t, pool, ws, 10)
	cs, p := sameCompanySources()
	s := newService(pool, p)
	p.OnLookup = func(ctx context.Context, c Candidate) {
		if c.Ref != cs[0].Ref {
			return
		}
		// Simulate a stalled worker while a new owner enriches the same company.
		if _, err := pool.Exec(ctx, `UPDATE enrichment_leases SET expires_at=now()-interval '1 second' WHERE workspace_id=$1`, ws); err != nil {
			t.Fatal(err)
		}
		newOwner := mustRun(t, s, ws, "new", "", cs[1:2])
		assertCharge(t, pool, ws, newOwner, 1, 0, newOwner.Companies)
	}
	if _, err := s.Run(t.Context(), ws, "", "old", "", cs[:1]); !errors.Is(err, ErrWorkspaceBusy) {
		t.Fatalf("former lease owner returned %v, want ErrWorkspaceBusy", err)
	}
	assertInvariants(t, pool, ws)
	if _, err := pool.Exec(t.Context(), `UPDATE enrichment_runs SET created_at=now()-interval '20 minutes'
		WHERE workspace_id=$1 AND idempotency_key='old'`, ws); err != nil {
		t.Fatal(err)
	}
	old := mustRun(t, s, ws, "old", "", cs[:1])
	if old.Status != "failed" {
		t.Fatalf("abandoned run = %+v", old)
	}
	assertCharge(t, pool, ws, old, 0, 1, []string{})
}
