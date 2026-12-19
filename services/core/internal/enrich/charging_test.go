package enrich

import (
	"context"
	"errors"
	"reflect"
	"strings"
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

func assertCharge(t *testing.T, pool *pgxpool.Pool, ws string, res RunResult, committed, refunded int64) {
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
}

func assertChargeRows(t *testing.T, pool *pgxpool.Pool, ws string, want map[string]time.Time) {
	t.Helper()
	rows, err := pool.Query(t.Context(), `SELECT r.external_ref, c.charged_at
		FROM enrichment_charges c JOIN source_records r ON r.id=c.source_record_id
		WHERE c.workspace_id=$1`, ws)
	if err != nil {
		t.Fatal(err)
	}
	type charge struct {
		ref string
		at  time.Time
	}
	charges, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (charge, error) {
		var c charge
		err := row.Scan(&c.ref, &c.at)
		return c, err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(charges) != len(want) {
		t.Fatalf("coverage rows = %v, want %v", charges, want)
	}
	for _, c := range charges {
		if !c.at.Equal(want[c.ref]) {
			t.Fatalf("coverage for %s = %s, want %s", c.ref, c.at, want[c.ref])
		}
	}
}

func TestRunChargesSameCompanyOnceAcrossSources(t *testing.T) {
	pool := testdb.New(t)
	ws := seedWorkspace(t, pool, ledger.Solo)
	fund(t, pool, ws, 10)
	cs, p := sameCompanySources()
	s := newService(pool, p)
	now := testNow
	s.Now = func() time.Time { return now }
	quote, err := s.Quote(t.Context(), ws, cs[:2])
	if err != nil || quote.Billable != 2 || quote.CreditsRequired != 2 {
		t.Fatalf("quote = %+v, %v", quote, err)
	}
	first := mustRun(t, s, ws, "two-sources", "", cs[:2])
	if first.Hits != 2 || len(first.Companies) != 1 {
		t.Fatalf("expected two hits on one canonical company: %+v", first)
	}
	assertCharge(t, pool, ws, first, 1, 1)
	assertChargeRows(t, pool, ws, map[string]time.Time{"sam": testNow})
	before := snapshot(t, pool)
	now = testNow.Add(time.Hour)
	replay := mustRun(t, s, ws, "two-sources", "", cs[:2])
	if !reflect.DeepEqual(first, replay) || p.Calls.Load() != 2 || snapshot(t, pool) != before {
		t.Fatalf("replay altered result, provider calls, or ledger: %+v", replay)
	}
	assertInvariants(t, pool, ws)
	assertChargeRows(t, pool, ws, map[string]time.Time{"sam": testNow})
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
	assertCharge(t, pool, ws, first, 1, 0)
	assertChargeRows(t, pool, ws, map[string]time.Time{"sam": testNow})

	now = testNow.Add(s.CacheTTL - 2*time.Hour)
	second := mustRun(t, s, ws, "second-source", "", cs[1:2])
	if second.Hits != 1 || !reflect.DeepEqual(second.Companies, first.Companies) {
		t.Fatalf("second source = %+v, first = %+v", second, first)
	}
	assertCharge(t, pool, ws, second, 0, 1)
	assertChargeRows(t, pool, ws, map[string]time.Time{"sam": testNow})

	now = testNow.Add(s.CacheTTL - time.Hour)
	cached := mustRun(t, s, ws, "cached", "", cs[:1])
	if cached.Cached != 1 || !reflect.DeepEqual(cached.Companies, first.Companies) {
		t.Fatalf("cached run = %+v, first = %+v", cached, first)
	}
	assertCharge(t, pool, ws, cached, 0, 0)
	assertChargeRows(t, pool, ws, map[string]time.Time{"sam": testNow})

	now = testNow.Add(s.CacheTTL)
	expired := mustRun(t, s, ws, "expired", "", cs[2:])
	if expired.Hits != 1 || !reflect.DeepEqual(expired.Companies, first.Companies) {
		t.Fatalf("expired coverage run = %+v, first = %+v", expired, first)
	}
	assertCharge(t, pool, ws, expired, 1, 0)
	assertChargeRows(t, pool, ws, map[string]time.Time{"sam": testNow, "sunbiz": now})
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
	assertCharge(t, pool, ws, paid, 1, 0)

	now = testNow.Add(s.CacheTTL - time.Hour)
	free := mustRun(t, s, ws, "free", "", cs[1:2])
	assertCharge(t, pool, ws, free, 0, 1)
	assertChargeRows(t, pool, ws, map[string]time.Time{"sam": testNow})

	now = testNow.Add(s.CacheTTL + time.Hour)
	refresh := mustRun(t, s, ws, "refresh", "", cs[:2])
	if refresh.Cached != 1 || refresh.Hits != 1 || !reflect.DeepEqual(refresh.Companies, paid.Companies) {
		t.Fatalf("refresh = %+v, paid = %+v", refresh, paid)
	}
	assertCharge(t, pool, ws, refresh, 1, 0)
	assertChargeRows(t, pool, ws, map[string]time.Time{"sam": now})
}

func TestRunChargedLookupCoversEveryReturnedCompany(t *testing.T) {
	pool := testdb.New(t)
	ws := seedWorkspace(t, pool, ledger.Solo)
	fund(t, pool, ws, 10)
	cs, p := sameCompanySources()
	other := cands(1)[0]
	p.Results[cs[0].Ref] = append(p.Results[cs[0].Ref], p.Results[cs[1].Ref][0], record(other))
	p.Results[other.Ref] = []resolver.SourceRecordInput{record(other)}
	s := newService(pool, p)
	now := testNow
	s.Now = func() time.Time { return now }
	p.OnLookup = func(_ context.Context, c Candidate) {
		if c.Ref == other.Ref {
			now = testNow.Add(time.Hour)
		}
	}
	res := mustRun(t, s, ws, "multi-company", "", []Candidate{cs[0], cs[2], other})
	if res.Hits != 3 || len(res.Companies) != 2 {
		t.Fatalf("multi-company lookup = %+v", res)
	}
	assertCharge(t, pool, ws, res, 1, 2)
	assertChargeRows(t, pool, ws, map[string]time.Time{"sam": now, "dbpr": now, other.Ref: now})
}

func TestRunChargeSurvivesReviewMerge(t *testing.T) {
	pool := testdb.New(t)
	ws := seedWorkspace(t, pool, ledger.Solo)
	fund(t, pool, ws, 10)
	cs := []Candidate{{Ref: "acme", LegalName: "Acme LLC", State: "TX"}, {Ref: "other", LegalName: "Other Corp", State: "TX"}}
	p := hitProvider(cs, nil, nil)
	p.Results["other"][0].Facts.DBA = "Acme"
	p.Results["acme"][0].Facts.IDs = map[string]string{"uei": "acme"}
	s := newService(pool, p)
	now := testNow
	s.Now = func() time.Time { return now }
	target := mustRun(t, s, ws, "target", "", cs[:1])
	assertCharge(t, pool, ws, target, 1, 0)

	now = testNow.Add(s.CacheTTL)
	paid := mustRun(t, s, ws, "paid", "", cs[1:])
	assertCharge(t, pool, ws, paid, 1, 0)
	ctx := t.Context()
	pending := scalar[string](t, pool, `SELECT id::text FROM possible_match_candidates WHERE status='pending'`)
	if err := db.InTx(ctx, pool, func(tx pgx.Tx) error {
		return resolver.ResolveReview(ctx, tx, pending, "merge", "tester", now)
	}); err != nil {
		t.Fatal(err)
	}
	if exists := scalar[bool](t, pool, `SELECT EXISTS (SELECT 1 FROM canonical_companies WHERE id=$1)`, paid.Companies[0]); exists {
		t.Fatal("review did not delete the empty company")
	}

	refresh := Candidate{Ref: "acme-new", IDs: map[string]string{"uei": "acme-new"}}
	p.Results[refresh.Ref] = []resolver.SourceRecordInput{p.Results["acme"][0]}
	p.Results[refresh.Ref][0].ExternalRef = refresh.Ref
	now = now.Add(time.Hour)
	res := mustRun(t, s, ws, "refresh", "", []Candidate{refresh})
	if res.Hits != 1 || !reflect.DeepEqual(res.Companies, target.Companies) {
		t.Fatalf("expected a new hit for the merge target, got %+v", res)
	}
	assertCharge(t, pool, ws, res, 0, 1)
	assertChargeRows(t, pool, ws, map[string]time.Time{"acme": testNow, "other": testNow.Add(s.CacheTTL)})
}

func TestRunChargeFollowsOnlyPaidRecordThroughSplit(t *testing.T) {
	for _, moved := range []string{"sam", "dbpr"} {
		t.Run(moved, func(t *testing.T) {
			pool := testdb.New(t)
			ws := seedWorkspace(t, pool, ledger.Solo)
			fund(t, pool, ws, 10)
			cs, p := sameCompanySources()
			// Shared UEI joins the initial records. Distinct source identifiers let
			// new records resolve to the intended company after the split.
			p.Results["sam"][0].Facts.IDs["doc_number"] = "paid"
			p.Results["dbpr"][0].Facts.IDs["license"] = "free"
			s := newService(pool, p)
			first := mustRun(t, s, ws, "first", "", cs[:2])
			if first.Hits != 2 || len(first.Companies) != 1 {
				t.Fatalf("expected one company before split, got %+v", first)
			}
			assertCharge(t, pool, ws, first, 1, 1)
			oldID := first.Companies[0]
			ctx := t.Context()
			sourceID := scalar[string](t, pool, `SELECT id::text FROM source_records WHERE external_ref=$1`, moved)
			var newID string
			if err := db.InTx(ctx, pool, func(tx pgx.Tx) error {
				var err error
				newID, err = resolver.Split(ctx, tx, oldID, []string{sourceID}, "tester", "", testNow.Add(time.Hour))
				return err
			}); err != nil {
				t.Fatal(err)
			}

			now := testNow.Add(2 * time.Hour)
			s.Now = func() time.Time { return now }
			paidCompany, freeCompany := oldID, newID
			if moved == "sam" {
				paidCompany, freeCompany = newID, oldID
			}
			paid := Candidate{Ref: "new-paid", IDs: map[string]string{"doc_number": "paid"}}
			p.Results[paid.Ref] = []resolver.SourceRecordInput{record(paid)}
			p.Results[paid.Ref][0].Facts.IDs = paid.IDs
			free := Candidate{Ref: "new-free", IDs: map[string]string{"license": "free"}}
			p.Results[free.Ref] = []resolver.SourceRecordInput{record(free)}
			p.Results[free.Ref][0].Facts.IDs = free.IDs
			for _, tc := range []struct {
				candidate Candidate
				companyID string
				used      int64
			}{{paid, paidCompany, 0}, {free, freeCompany, 1}} {
				res := mustRun(t, s, ws, tc.candidate.Ref, "", []Candidate{tc.candidate})
				if res.Hits != 1 || !reflect.DeepEqual(res.Companies, []string{tc.companyID}) {
					t.Fatalf("expected %s to resolve to %s, got %+v", tc.candidate.Ref, tc.companyID, res)
				}
				assertCharge(t, pool, ws, res, tc.used, 1-tc.used)
			}
			assertChargeRows(t, pool, ws, map[string]time.Time{"sam": testNow, "new-free": now})
		})
	}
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
	if _, err := s.Run(t.Context(), ws, "", "write-fails", "", cs[:1]); err == nil || !strings.Contains(err.Error(), "reject enrichment result") {
		t.Fatalf("expected result write failure, got %v", err)
	}
	if status := scalar[string](t, pool, `SELECT status FROM credit_reservations WHERE workspace_id=$1`, ws); status != "reserved" {
		t.Fatalf("reservation status = %s, want reserved", status)
	}
	assertInvariants(t, pool, ws)
	assertChargeRows(t, pool, ws, nil)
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
		assertCharge(t, pool, ws, newOwner, 1, 0)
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
	assertCharge(t, pool, ws, old, 0, 1)
	assertChargeRows(t, pool, ws, map[string]time.Time{"dbpr": testNow})
}

func TestRunInactivePaidLinkDoesNotCoverCompany(t *testing.T) {
	pool := testdb.New(t)
	ws := seedWorkspace(t, pool, ledger.Solo)
	fund(t, pool, ws, 10)
	cs, p := sameCompanySources()
	s := newService(pool, p)
	first := mustRun(t, s, ws, "first", "", cs[:2])
	assertCharge(t, pool, ws, first, 1, 1)
	if _, err := pool.Exec(t.Context(), `UPDATE entity_merge_links SET status='split'
		WHERE source_record_id=(SELECT id FROM source_records WHERE workspace_id=$1 AND external_ref='sam')`, ws); err != nil {
		t.Fatal(err)
	}
	res := mustRun(t, s, ws, "next", "", cs[2:])
	if res.Hits != 1 || !reflect.DeepEqual(res.Companies, first.Companies) {
		t.Fatalf("expected a new hit for the original company, got %+v", res)
	}
	assertCharge(t, pool, ws, res, 1, 0)
	assertChargeRows(t, pool, ws, map[string]time.Time{"sam": testNow, "sunbiz": testNow})
}
