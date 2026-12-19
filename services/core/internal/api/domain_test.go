package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"rowan.ai/rowan/services/core/internal/db"
	"rowan.ai/rowan/services/core/internal/enrich"
	"rowan.ai/rowan/services/core/internal/ledger"
	"rowan.ai/rowan/services/core/internal/quality"
	"rowan.ai/rowan/services/core/internal/resolver"
)

// runCompany enriches one candidate and returns its canonical company id.
func (e *env) runCompany(token, idem string) string {
	e.t.Helper()
	cs := candidates(1)
	e.provide(cs)
	rec := e.run(token, idem, cs, "")
	wantStatus(e.t, rec, 200)
	companies, _ := decode(e.t, rec)["companies"].([]any)
	if len(companies) != 1 {
		e.t.Fatalf("companies = %v", companies)
	}
	return companies[0].(string)
}

func (e *env) ingest(ws string, in resolver.SourceRecordInput) resolver.ResolveResult {
	e.t.Helper()
	in.WorkspaceID, in.FetchedAt = ws, testNow
	var res resolver.ResolveResult
	err := db.InTx(context.Background(), e.pool, func(tx pgx.Tx) error {
		var err error
		res, err = resolver.Resolve(context.Background(), tx, in, testNow)
		return err
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return res
}

func TestCompanyResponseHasProvenance(t *testing.T) {
	e := newEnv(t)
	_, _, token := e.tenant(ledger.Solo)
	id := e.runCompany(token, "k1")
	rec := e.do("GET", "/v1/companies/"+id, token, "", nil)
	wantStatus(t, rec, 200)
	body := decode(t, rec)
	if body["id"] != id || body["display_name"] != "Zephyr Plumbing LLC" || body["pending_review"] != false {
		t.Fatalf("company = %v", body)
	}
	if v, _ := body["proxy_summary"].(map[string]any); v == nil || v["label"] != "none" {
		t.Fatalf("proxy_summary = %v", body["proxy_summary"])
	}
	citations, _ := body["citations"].([]any)
	if len(citations) < 2 {
		t.Fatalf("citations = %v", citations)
	}
	for _, c := range citations {
		m := c.(map[string]any)
		for _, k := range []string{"data_quality_status", "origin_type", "export_policy", "source_system", "source_ref", "retrieved_at", "field_name"} {
			if s, _ := m[k].(string); s == "" {
				t.Fatalf("citation %v lacks %s", m, k)
			}
		}
		if _, ok := m["field_value"]; !ok {
			t.Fatalf("citation %v lacks field_value", m)
		}
	}
	links, _ := body["links"].([]any)
	if len(links) != 1 {
		t.Fatalf("links = %v", links)
	}
	link := links[0].(map[string]any)
	reasons, _ := link["match_reasons"].([]any)
	if link["source_record_id"] == "" || link["merge_mode"] != "seed" || link["status"] != "active" ||
		link["merge_confidence_score"] == nil || reasons == nil {
		t.Fatalf("link = %v", link)
	}
}

func TestCrossWorkspace404(t *testing.T) {
	e := newEnv(t)
	_, _, tok1 := e.tenant(ledger.Solo)
	_, _, tok2 := e.tenant(ledger.Solo)
	company := e.runCompany(tok1, "k1")
	otherCompany := e.runCompany(tok2, "k1")
	bb := e.buyBox(tok1, "kb")
	wantStatus(t, e.do("GET", "/v1/companies/"+company, tok1, "", nil), 200)

	wantError(t, e.do("GET", "/v1/companies/"+company, tok2, "", nil), 404, "not_found")
	names := e.do("POST", "/v1/companies/names", tok2, "", cand{"ids": []string{otherCompany, company}})
	wantStatus(t, names, 200)
	if got := sub[map[string]any](t, decode(t, names), "names"); len(got) != 1 || got[otherCompany] != "Zephyr Plumbing LLC" {
		t.Fatalf("expected only the caller's company in names, got %v", got)
	}
	wantError(t, e.do("GET", "/v1/buy-boxes/"+bb, tok2, "", nil), 404, "not_found")
	wantError(t, e.do("GET", "/v1/buy-boxes/"+bb+"/evaluations", tok2, "", nil), 404, "not_found")
	wantError(t, e.do("POST", "/v1/discovery/search", tok2, "", cand{"buy_box_id": bb}), 404, "not_found")
	wantError(t, e.do("POST", "/v1/companies/"+company+"/split", tok2, "s1",
		cand{"source_record_ids": []string{company}, "reason": "x"}), 404, "not_found")
	wantError(t, e.do("POST", "/v1/exports", tok2, "x1", cand{"buy_box_id": bb, "columns": []string{"state"}}), 404, "not_found")
	// Malformed ids are not found, not server errors.
	wantError(t, e.do("GET", "/v1/companies/not-a-uuid", tok1, "", nil), 404, "not_found")
}

func TestCompanyNamesRejectsInvalidIDs(t *testing.T) {
	e := newEnv(t)
	_, _, token := e.tenant(ledger.Solo)
	for _, tc := range []struct {
		name string
		ids  []string
	}{
		{"empty", []string{}},
		{"over limit", slices.Repeat([]string{"00000000-0000-4000-8000-000000000001"}, 501)},
		{"non-UUID", []string{"bad-id"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantError(t, e.do("POST", "/v1/companies/names", token, "", cand{"ids": tc.ids}), 400, "invalid_request")
		})
	}
}

func TestBuyBoxCreateAndGet(t *testing.T) {
	e := newEnv(t)
	_, _, token := e.tenant(ledger.Solo)
	body := cand{"name": "TX trades", "thesis_notes": "notes", "criteria": cand{"states_in": []string{"TX"}}}
	rec := e.do("POST", "/v1/buy-boxes", token, "k1", body)
	wantStatus(t, rec, 201)
	id := str(t, decode(t, rec), "id")
	replay := e.do("POST", "/v1/buy-boxes", token, "k1", body)
	if replay.Header().Get("Idempotent-Replay") != "true" || replay.Body.String() != rec.Body.String() {
		t.Fatal("create not idempotent")
	}
	if n := scalar[int](t, e.pool, `SELECT count(*) FROM buy_boxes`); n != 1 {
		t.Fatalf("buy boxes = %d", n)
	}
	got := e.do("GET", "/v1/buy-boxes/"+id, token, "", nil)
	wantStatus(t, got, 200)
	gb := decode(t, got)
	crit, _ := gb["criteria"].(map[string]any)
	if gb["name"] != "TX trades" || gb["thesis_notes"] != "notes" || crit["states_in"] == nil {
		t.Fatalf("buy box = %v", gb)
	}
}

func TestBuyBoxRejectsInvalidCriteria(t *testing.T) {
	e := newEnv(t)
	_, _, token := e.tenant(ledger.Solo)
	for i, criteria := range []string{`{"naics_in":[""]}`, `{"revenue_min_cents":-5}`, `{}`, `{"nope":1}`,
		`{"revenue_min_cents":9,"revenue_max_cents":1}`, `null`, ``} {
		raw := `{"name":"x","criteria":` + criteria + `}`
		if criteria == "" {
			raw = `{"name":"x"}`
		}
		wantError(t, e.do("POST", "/v1/buy-boxes", token, "k"+string(rune('a'+i)), raw), 400, "invalid_request")
	}
	wantError(t, e.do("POST", "/v1/buy-boxes", token, "kz", `{"name":"  ","criteria":{"states_in":["TX"]}}`), 400, "invalid_request")
}

func TestBuyBoxEvaluatesExistingCompaniesAndDiscovery(t *testing.T) {
	e := newEnv(t)
	_, _, token := e.tenant(ledger.Solo)
	company := e.runCompany(token, "k1")
	bb := e.buyBox(token, "kb") // created after the company exists

	rec := e.do("POST", "/v1/discovery/search", token, "", cand{"buy_box_id": bb})
	wantStatus(t, rec, 200)
	results, _ := decode(t, rec)["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("results = %v", results)
	}
	r := results[0].(map[string]any)
	if r["id"] != company || r["display_name"] != "Zephyr Plumbing LLC" || r["fit"] != "partial_unverified" || r["overall_score"] != 0.5 {
		t.Fatalf("result = %v", r)
	}
	breakdown, _ := r["criteria_breakdown"].([]any)
	statuses := map[string]string{}
	for _, b := range breakdown {
		m := b.(map[string]any)
		statuses[m["criterion"].(string)] = m["status"].(string) + "/" + m["data_quality_status"].(string)
	}
	if statuses["states_in"] != "MET/verified_filing" || statuses["revenue_min_cents"] != "UNVERIFIED_LOW_CONFIDENCE/commercial_estimate" {
		t.Fatalf("breakdown = %v", statuses)
	}

	filter := func(fit ...string) int {
		rec := e.do("POST", "/v1/discovery/search", token, "", cand{"buy_box_id": bb, "fit": fit})
		wantStatus(t, rec, 200)
		list, _ := decode(t, rec)["results"].([]any)
		return len(list)
	}
	if filter("match") != 0 || filter("partial_unverified", "fail") != 1 {
		t.Fatal("fit filter wrong")
	}
	wantError(t, e.do("POST", "/v1/discovery/search", token, "", cand{"buy_box_id": bb, "fit": []string{"bogus"}}), 400, "invalid_request")
	wantError(t, e.do("POST", "/v1/discovery/search", token, "", cand{"buy_box_id": "nope"}), 400, "invalid_request")

	ev := e.do("GET", "/v1/buy-boxes/"+bb+"/evaluations", token, "", nil)
	wantStatus(t, ev, 200)
	list, _ := decode(t, ev)["evaluations"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["criteria_breakdown"] == nil {
		t.Fatalf("evaluations = %v", list)
	}
}

func TestDiscoveryOrderedByScore(t *testing.T) {
	e := newEnv(t)
	ws, _, token := e.tenant(ledger.Solo)
	bb := e.buyBox(token, "kb")
	low := e.ingest(ws, resolver.SourceRecordInput{SourceSystem: "x", ExternalRef: "low",
		Facts: resolver.RecordFacts{LegalName: "Low Co", State: "TX"}})
	high := e.ingest(ws, resolver.SourceRecordInput{SourceSystem: "x", ExternalRef: "high",
		Facts: resolver.RecordFacts{LegalName: "High Co", State: "TX"},
		Citations: []quality.Citation{citation("state", `"TX"`, quality.VerifiedFiling, quality.Allow),
			citation("revenue_cents", `300000000`, quality.VerifiedFiling, quality.Allow)}})
	rec := e.do("POST", "/v1/discovery/search", token, "", cand{"buy_box_id": bb})
	wantStatus(t, rec, 200)
	results, _ := decode(t, rec)["results"].([]any)
	if len(results) != 2 || results[0].(map[string]any)["id"] != high.CanonicalID || results[1].(map[string]any)["id"] != low.CanonicalID {
		t.Fatalf("order = %v", results)
	}
	if results[0].(map[string]any)["fit"] != "match" {
		t.Fatalf("high = %v", results[0])
	}
}

func TestQuoteIsFree(t *testing.T) {
	e := newEnv(t)
	ws, _, token := e.tenant(ledger.Solo)
	before := scalar[string](t, e.pool, `SELECT (SELECT count(*) FROM credit_ledger_entries)::text || (SELECT count(*) FROM credit_reservations)::text`)
	rec := e.do("POST", "/v1/enrichment/quote", token, "", cand{"candidates": candidates(3)})
	wantStatus(t, rec, 200)
	q := decode(t, rec)
	if q["candidate_count"] != float64(3) || q["billable"] != float64(3) || q["already_enriched"] != float64(0) ||
		q["credits_required"] != float64(3) || q["credits_available"] != float64(500) || q["shortfall"] != float64(0) {
		t.Fatalf("quote = %v", q)
	}
	after := scalar[string](t, e.pool, `SELECT (SELECT count(*) FROM credit_ledger_entries)::text || (SELECT count(*) FROM credit_reservations)::text`)
	if before != after || e.available(ws) != 500 {
		t.Fatal("quote wrote to the ledger")
	}
	wantError(t, e.do("POST", "/v1/enrichment/quote", token, "", cand{"candidates": []cand{{"ref": ""}}}), 400, "invalid_request")
}

func TestReviewQueueResolve(t *testing.T) {
	e := newEnv(t)
	ws, keyID, token := e.tenant(ledger.Solo)
	first := e.ingest(ws, resolver.SourceRecordInput{SourceSystem: "fl_sunbiz", ExternalRef: "first",
		Facts:   resolver.RecordFacts{LegalName: "Acme LLC", State: "TX", Address1: "1 Main St", Principal: "Jane Doe"},
		Payload: json.RawMessage(`{"raw":{"city":"Austin"}}`),
		Citations: []quality.Citation{
			citation("principal", `"Jane Doe"`, quality.VerifiedFiling, quality.FundOnly),
		}})
	second := e.ingest(ws, resolver.SourceRecordInput{SourceSystem: "fl_dbpr", ExternalRef: "second",
		Facts:   resolver.RecordFacts{LegalName: "Other Corp", DBA: "ACME", State: "tx", Address1: "2 Oak St", Principal: "Jean Ray"},
		Payload: json.RawMessage(`{"city":"Dallas"}`)})

	rec := e.do("GET", "/v1/review-queue", token, "", nil)
	wantStatus(t, rec, 200)
	queue, _ := decode(t, rec)["candidates"].([]any)
	if len(queue) != 1 {
		t.Fatalf("queue = %v", queue)
	}
	item := queue[0].(map[string]any)
	id := str(t, item, "id")
	if item["score"] == nil || item["match_reasons"] == nil || item["canonical_company_id"] == "" || item["source_record_id"] == "" {
		t.Fatalf("item = %v", item)
	}
	incoming := sub[map[string]any](t, item, "source_record")
	peers := sub[[]any](t, item, "target_records")
	if len(peers) != 1 {
		t.Fatalf("target records = %v", peers)
	}
	target := peers[0].(map[string]any)
	for _, record := range []struct {
		got  map[string]any
		want map[string]string
	}{
		{incoming, map[string]string{"id": second.SourceRecordID, "source_system": "fl_dbpr", "external_ref": "second",
			"name": "Other Corp", "address": "2 Oak St", "city": "Dallas", "state": "tx", "principal": "Jean Ray"}},
		{target, map[string]string{"id": first.SourceRecordID, "source_system": "fl_sunbiz", "external_ref": "first",
			"name": "Acme LLC", "address": "1 Main St", "city": "Austin", "state": "TX", "principal": "[REDACTED]"}},
	} {
		for key, want := range record.want {
			if got := record.got[key]; got != want {
				t.Errorf("%s for %v = %v, want %q", key, record.got["id"], got, want)
			}
		}
	}

	wantError(t, e.do("POST", "/v1/review-queue/"+id+"/resolve", token, "r0", cand{"action": "bogus"}), 400, "invalid_request")
	wantError(t, e.do("POST", "/v1/review-queue/00000000-0000-0000-0000-000000000000/resolve", token, "r00", cand{"action": "merge"}), 404, "not_found")
	res := e.do("POST", "/v1/review-queue/"+id+"/resolve", token, "r1", cand{"action": "merge"})
	wantStatus(t, res, 200)
	if decode(t, res)["status"] != "merged" {
		t.Fatalf("resolve = %s", res.Body.String())
	}
	replay := e.do("POST", "/v1/review-queue/"+id+"/resolve", token, "r1", cand{"action": "merge"})
	if replay.Header().Get("Idempotent-Replay") != "true" || replay.Body.String() != res.Body.String() {
		t.Fatal("resolve not replayed")
	}
	if by := scalar[string](t, e.pool, `SELECT resolved_by FROM possible_match_candidates WHERE id=$1`, id); by != "api_key:"+keyID {
		t.Fatalf("resolved_by = %q", by)
	}
	wantError(t, e.do("POST", "/v1/review-queue/"+id+"/resolve", token, "r2", cand{"action": "reject"}), 409, "already_resolved")
	rec = e.do("GET", "/v1/review-queue", token, "", nil)
	if q, _ := decode(t, rec)["candidates"].([]any); len(q) != 0 {
		t.Fatalf("queue not drained: %v", q)
	}
}

func TestReviewResolveDoNotMerge409AndCrossWorkspace(t *testing.T) {
	e := newEnv(t)
	ws, _, token := e.tenant(ledger.Solo)
	_, _, other := e.tenant(ledger.Solo)
	e.ingest(ws, resolver.SourceRecordInput{SourceSystem: "filing", ExternalRef: "first",
		Facts: resolver.RecordFacts{LegalName: "Acme LLC", State: "TX"}})
	e.ingest(ws, resolver.SourceRecordInput{SourceSystem: "filing", ExternalRef: "second",
		Facts: resolver.RecordFacts{LegalName: "Other Corp", DBA: "ACME", State: "tx"}})
	id := scalar[string](t, e.pool, `SELECT id::text FROM possible_match_candidates`)
	wantError(t, e.do("POST", "/v1/review-queue/"+id+"/resolve", other, "r1", cand{"action": "merge"}), 404, "not_found")
	if st := scalar[string](t, e.pool, `SELECT status FROM possible_match_candidates WHERE id=$1`, id); st != "pending" {
		t.Fatalf("cross-workspace call changed status to %s", st)
	}
	if _, err := e.pool.Exec(t.Context(), `INSERT INTO do_not_merge_pairs(record_a_id,record_b_id,reason,created_by)
		SELECT LEAST(a.id,b.id),GREATEST(a.id,b.id),'t','t' FROM source_records a, source_records b
		WHERE a.external_ref='second' AND b.external_ref='first'`); err != nil {
		t.Fatal(err)
	}
	wantError(t, e.do("POST", "/v1/review-queue/"+id+"/resolve", token, "r2", cand{"action": "merge"}), 409, "do_not_merge")
}

func TestSplit(t *testing.T) {
	e := newEnv(t)
	ws, keyID, token := e.tenant(ledger.Solo)
	a := e.ingest(ws, resolver.SourceRecordInput{SourceSystem: "x", ExternalRef: "A",
		Facts: resolver.RecordFacts{LegalName: "Acme A", IDs: map[string]string{"ein": "1"}}})
	c := e.ingest(ws, resolver.SourceRecordInput{SourceSystem: "x", ExternalRef: "C",
		Facts: resolver.RecordFacts{LegalName: "Cee Corp", IDs: map[string]string{"ein": "1"}}})
	if a.CanonicalID != c.CanonicalID {
		t.Fatal("seed did not merge")
	}
	path := "/v1/companies/" + a.CanonicalID + "/split"
	wantError(t, e.do("POST", path, token, "s0", cand{"source_record_ids": []string{}, "reason": "x"}), 422, "invalid_split")
	wantError(t, e.do("POST", path, token, "s00", cand{"source_record_ids": []string{a.SourceRecordID, c.SourceRecordID}, "reason": "x"}), 422, "invalid_split")
	rec := e.do("POST", path, token, "s1", cand{"source_record_ids": []string{c.SourceRecordID}, "reason": "wrong merge"})
	wantStatus(t, rec, 200)
	newID := str(t, decode(t, rec), "new_canonical_id")
	if newID == a.CanonicalID {
		t.Fatal("split returned old canonical")
	}
	replay := e.do("POST", path, token, "s1", cand{"source_record_ids": []string{c.SourceRecordID}, "reason": "wrong merge"})
	if replay.Header().Get("Idempotent-Replay") != "true" || replay.Body.String() != rec.Body.String() {
		t.Fatal("split not replayed")
	}
	if n := scalar[int](t, e.pool, `SELECT count(*) FROM do_not_merge_pairs WHERE created_by=$1 AND reason='wrong merge'`, "api_key:"+keyID); n != 1 {
		t.Fatalf("do-not-merge pairs by actor = %d", n)
	}
	if got := scalar[string](t, e.pool, `SELECT canonical_company_id::text FROM entity_merge_links WHERE source_record_id=$1`, c.SourceRecordID); got != newID {
		t.Fatalf("record moved to %s", got)
	}
}

func TestExportRedactsAndAudits(t *testing.T) {
	e := newEnv(t)
	_, keyID, token := e.tenant(ledger.Solo)
	e.runCompany(token, "k1")
	bb := e.buyBox(token, "kb")
	req := cand{"buy_box_id": bb, "columns": []string{"state", "revenue_cents"}}

	wantError(t, e.do("POST", "/v1/exports", token, "x0", cand{"buy_box_id": bb, "columns": []string{"ssn"}}), 400, "invalid_request")
	wantError(t, e.do("POST", "/v1/exports", token, "x00", cand{"buy_box_id": "nope", "columns": []string{"state"}}), 400, "invalid_request")
	rec := e.do("POST", "/v1/exports", token, "x1", req)
	wantStatus(t, rec, 200)
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/csv") {
		t.Fatalf("content-type = %q", ct)
	}
	if rf := rec.Header().Get("X-Rowan-Redacted-Fields"); rf != "revenue_cents" {
		t.Fatalf("redacted header = %q", rf)
	}
	csv := rec.Body.String()
	if !strings.Contains(csv, "[REDACTED]") || strings.Contains(csv, "250000000") || !strings.Contains(csv, "verified_filing") {
		t.Fatalf("csv = %s", csv)
	}
	if by := scalar[string](t, e.pool, `SELECT user_or_key_id FROM export_audits`); by != "api_key:"+keyID {
		t.Fatalf("audit actor = %q", by)
	}
	replay := e.do("POST", "/v1/exports", token, "x1", req)
	if replay.Header().Get("Idempotent-Replay") != "true" || replay.Body.String() != csv ||
		!strings.HasPrefix(replay.Header().Get("Content-Type"), "text/csv") || replay.Header().Get("X-Rowan-Redacted-Fields") != "revenue_cents" {
		t.Fatalf("replay lost csv headers: %v", replay.Header())
	}
	if n := scalar[int](t, e.pool, `SELECT count(*) FROM export_audits`); n != 1 {
		t.Fatalf("audits = %d", n)
	}
}

func TestExportFundTierSeesGatedColumn(t *testing.T) {
	e := newEnv(t)
	_, _, token := e.tenant(ledger.Fund)
	e.runCompany(token, "k1")
	bb := e.buyBox(token, "kb")
	rec := e.do("POST", "/v1/exports", token, "x1", cand{"buy_box_id": bb, "columns": []string{"revenue_cents"}})
	wantStatus(t, rec, 200)
	if rec.Header().Get("X-Rowan-Redacted-Fields") != "" || !strings.Contains(rec.Body.String(), "250000000") {
		t.Fatalf("fund export redacted: %v %s", rec.Header(), rec.Body.String())
	}
}

func TestCredits(t *testing.T) {
	e := newEnv(t)
	ws := e.workspace(ledger.Solo)
	e.fund(ws)
	if err := ledger.GrantTopup(t.Context(), e.pool, ws, 40, testNow); err != nil {
		t.Fatal(err)
	}
	_, token := e.key(ws, 100, 100)
	cs := candidates(3)
	e.provide(cs[:2]) // c3 is a zero-hit
	wantStatus(t, e.run(token, "k1", cs, ""), 200)
	rec := e.do("GET", "/v1/credits", token, "", nil)
	wantStatus(t, rec, 200)
	body := decode(t, rec)
	avail, _ := body["available"].(map[string]any)
	mtd, _ := body["month_to_date"].(map[string]any)
	if avail["included"] != float64(498) || avail["topup"] != float64(40) || avail["rollover"] != float64(0) ||
		body["total"] != float64(538) || mtd["spent"] != float64(2) || mtd["cap"] != float64(100) {
		t.Fatalf("credits = %v", body)
	}
	// Another key's spend does not count against this key.
	_, otherTok := e.key(ws, 50, 100)
	mtd2, _ := decode(t, e.do("GET", "/v1/credits", otherTok, "", nil))["month_to_date"].(map[string]any)
	if mtd2["spent"] != float64(0) || mtd2["cap"] != float64(50) {
		t.Fatalf("other key = %v", mtd2)
	}
}

func TestIdempotencyInProgressAndStaleTakeover(t *testing.T) {
	e := newEnv(t)
	ws, _, token := e.tenant(ledger.Solo)
	cs := candidates(1)
	e.provide(cs)
	first := e.run(token, "k1", cs, "")
	wantStatus(t, first, 200)
	// Simulate a crash after the work finished but before the response was stored.
	if _, err := e.pool.Exec(t.Context(), `UPDATE idempotency_records SET state='in_progress', status_code=NULL,
		response_body=NULL, response_headers=NULL, created_at=$2 WHERE workspace_id=$1`, ws, testNow); err != nil {
		t.Fatal(err)
	}
	wantError(t, e.run(token, "k1", cs, ""), 409, "request_in_progress")
	e.advance(16 * time.Minute)
	retry := e.run(token, "k1", cs, "")
	wantStatus(t, retry, 200)
	if decode(t, retry)["run_id"] != decode(t, first)["run_id"] {
		t.Fatal("takeover re-ran instead of recovering the stored run")
	}
	if retry.Header().Get("Idempotent-Replay") != "" {
		t.Fatal("takeover flagged as replay")
	}
	replay := e.run(token, "k1", cs, "")
	if replay.Header().Get("Idempotent-Replay") != "true" {
		t.Fatal("takeover result not stored")
	}
}

func TestServerErrorsAreNotStoredOrLeaked(t *testing.T) {
	e := newEnv(t)
	_, _, token := e.tenant(ledger.Solo)
	nilEnrich := New(Deps{Pool: e.pool, Enrich: nil, ArtifactDir: e.dir, Now: e.clock})
	e.h = nilEnrich // Run dereferences the nil service: panic => 500.
	rec := e.run(token, "k1", candidates(1), "")
	body := wantError(t, rec, 500, "internal")
	if strings.Contains(rec.Body.String(), "nil pointer") || body["quote"] != nil {
		t.Fatalf("500 leaked detail: %s", rec.Body.String())
	}
	if n := scalar[int](t, e.pool, `SELECT count(*) FROM idempotency_records`); n != 0 {
		t.Fatalf("5xx row kept: %d", n)
	}
}

func TestMapError(t *testing.T) {
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{ledger.ErrSpendCapExceeded, 403, "spend_cap_exceeded"},
		{resolver.ErrInvalidSplit, 422, "invalid_split"},
		{resolver.ErrAlreadyResolved, 409, "already_resolved"},
		{resolver.ErrDoNotMerge, 409, "do_not_merge"},
		{enrich.ErrRunInProgress, 409, "request_in_progress"},
		{ledger.ErrIdempotencyConflict, 409, "idempotency_key_reuse"},
		{enrich.ErrInvalidRequest, 400, "invalid_request"},
		{resolver.ErrInvalidRequest, 400, "invalid_request"},
		{ledger.ErrInvalidRequest, 400, "invalid_request"},
		{errNotFound, 404, "not_found"},
		{context.DeadlineExceeded, 500, "internal"},
	}
	for _, tc := range cases {
		resp := mapError(wrapf(tc.err))
		var body struct {
			Error struct{ Code, Message string }
		}
		if err := json.Unmarshal(resp.body, &body); err != nil {
			t.Fatal(err)
		}
		if resp.status != tc.status || body.Error.Code != tc.code || body.Error.Message == "" {
			t.Fatalf("%v => %d %s", tc.err, resp.status, resp.body)
		}
		if tc.status == 500 && strings.Contains(string(resp.body), "deadline") {
			t.Fatal("500 leaked error text")
		}
	}
}

func TestIdempotencyConcurrentSameKeyChargesOnce(t *testing.T) {
	e := newEnv(t)
	ws, _, token := e.tenant(ledger.Solo)
	cs := candidates(2)
	e.provide(cs)
	e.provider.OnLookup = func(context.Context, enrich.Candidate) { time.Sleep(40 * time.Millisecond) }
	type result struct {
		code int
		body string
	}
	results := make(chan result, 6)
	for range cap(results) {
		go func() {
			rec := e.run(token, "same", cs, "")
			results <- result{rec.Code, rec.Body.String()}
		}()
	}
	ok := 0
	var bad []string
	for range cap(results) {
		switch r := <-results; {
		case r.code == 200:
			ok++
		case r.code == 409 && strings.Contains(r.body, `"request_in_progress"`): // owner still working
		default:
			bad = append(bad, fmt.Sprintf("%d %s", r.code, r.body))
		}
	}
	if len(bad) > 0 {
		t.Fatalf("unexpected responses: %v", bad)
	}
	if ok == 0 {
		t.Fatal("no request succeeded")
	}
	if e.provider.Calls.Load() != 2 || e.available(ws) != 498 {
		t.Fatalf("calls=%d available=%d, want 2 lookups and one charge", e.provider.Calls.Load(), e.available(ws))
	}
}

func TestEnrichmentBusyIsRetryable(t *testing.T) {
	e := newEnv(t)
	ws, _, token := e.tenant(ledger.Solo)
	cs := candidates(1)
	e.provide(cs)
	if _, err := e.pool.Exec(t.Context(), `WITH holder AS (
		INSERT INTO enrichment_runs(workspace_id,idempotency_key,status) VALUES ($1,'holder','running')
		RETURNING id, workspace_id
	)
	INSERT INTO enrichment_leases(workspace_id,run_id,expires_at)
	SELECT workspace_id,id,now()+interval '15 minutes' FROM holder`, ws); err != nil {
		t.Fatal(err)
	}
	busy := e.run(token, "retry", cs, "")
	wantError(t, busy, 409, "enrichment_busy")
	if got := busy.Header().Get("Retry-After"); got != "5" {
		t.Fatalf("Retry-After = %q, want 5", got)
	}
	if n := scalar[int](t, e.pool, `SELECT count(*) FROM idempotency_records WHERE workspace_id=$1 AND key='retry'`, ws); n != 0 {
		t.Fatalf("busy response left %d idempotency records", n)
	}
	if e.provider.Calls.Load() != 0 {
		t.Fatal("busy request called provider")
	}
	if _, err := e.pool.Exec(t.Context(), `UPDATE enrichment_leases SET expires_at=now()-interval '1 second'
		WHERE workspace_id=$1`, ws); err != nil {
		t.Fatal(err)
	}
	first := e.run(token, "retry", cs, "")
	wantStatus(t, first, 200)
	if body := decode(t, first); body["credits_committed"] != 1.0 || e.provider.Calls.Load() != 1 {
		t.Fatalf("retry = %v, calls=%d", body, e.provider.Calls.Load())
	}
	replay := e.run(token, "retry", cs, "")
	wantStatus(t, replay, 200)
	if replay.Header().Get("Idempotent-Replay") != "true" || replay.Body.String() != first.Body.String() {
		t.Fatalf("successful retry was not stored for replay: %v, %s", replay.Header(), replay.Body.String())
	}
}

func TestIdempotencyFencedAfterTakeover(t *testing.T) {
	e := newEnv(t)
	ws, keyID, _ := e.tenant(ledger.Solo)
	srv := &server{Deps: Deps{Pool: e.pool, ArtifactDir: e.dir, Now: e.clock}}
	newCall := func(now time.Time) *call {
		return &call{r: httptest.NewRequest("POST", "/v1/x", nil), key: apiKey{ID: keyID, WorkspaceID: ws}, now: now}
	}
	hash := []byte("h")
	a, b := newCall(testNow), newCall(testNow.Add(16*time.Minute))
	_, claimedA, owned, err := srv.claim(a, "k1", hash)
	if err != nil || !owned {
		t.Fatalf("A claim owned=%v err=%v", owned, err)
	}
	_, claimedB, owned, err := srv.claim(b, "k1", hash)
	if err != nil || !owned {
		t.Fatalf("B takeover owned=%v err=%v", owned, err)
	}
	if claimedA.Equal(claimedB) {
		t.Fatal("takeover kept the old fencing token")
	}
	srv.store(b, "k1", claimedB, jsonResponse(200, map[string]string{"by": "b"}))
	// A's late store and release must not touch B's row.
	srv.store(a, "k1", claimedA, jsonResponse(201, map[string]string{"by": "a"}))
	srv.release(a, "k1", claimedA)
	var status int
	var body string
	if err := e.pool.QueryRow(t.Context(), `SELECT status_code, convert_from(response_body,'UTF8') FROM idempotency_records
		WHERE workspace_id=$1 AND key='k1'`, ws).Scan(&status, &body); err != nil {
		t.Fatalf("B's row gone: %v", err)
	}
	if status != 200 || !strings.Contains(body, `"b"`) {
		t.Fatalf("B's row overwritten: %d %s", status, body)
	}
}

func TestEnrichRunForeignBuyBoxIsNotFound(t *testing.T) {
	e := newEnv(t)
	wsA, _, tokenA := e.tenant(ledger.Solo)
	_, _, tokenB := e.tenant(ledger.Solo)
	bb := e.buyBox(tokenB, "kb")
	cs := candidates(1)
	e.provide(cs)
	wantError(t, e.run(tokenA, "k1", cs, bb), 404, "not_found")
	if n := scalar[int](t, e.pool, `SELECT count(*) FROM credit_reservations WHERE workspace_id=$1`, wsA); n != 0 {
		t.Fatalf("reservations = %d", n)
	}
	if e.provider.Calls.Load() != 0 {
		t.Fatal("provider called for a foreign buy box")
	}
}

func TestDiscoveryLeadIndividualLicenseeRequiresAllActiveRecords(t *testing.T) {
	e := newEnv(t)
	ws, _, token := e.tenant(ledger.Solo)
	person := e.ingest(ws, resolver.SourceRecordInput{
		SourceSystem: "fl_dbpr", ExternalRef: "individual",
		Facts: resolver.RecordFacts{LegalName: "SMITH JANE M", Principal: "SMITH JANE M"},
		Citations: []quality.Citation{
			citation("legal_name", `"SMITH JANE M"`, quality.VerifiedFiling, quality.FundOnly),
			citation("principal", `"SMITH JANE M"`, quality.VerifiedFiling, quality.FundOnly),
		},
	})
	box := e.buyBox(token, "kb")

	check := func(t *testing.T, want bool) {
		t.Helper()
		rec := e.do("POST", "/v1/discovery/search", token, "", cand{"buy_box_id": box})
		wantStatus(t, rec, 200)
		results, _ := decode(t, rec)["results"].([]any)
		if len(results) != 1 {
			t.Fatalf("results = %v", results)
		}
		row := results[0].(map[string]any)
		if row["display_name"] != "[REDACTED]" || strings.Contains(rec.Body.String(), "SMITH JANE M") {
			t.Fatalf("redacted name leaked: %s", rec.Body.String())
		}
		if row["individual_licensee"] != want {
			t.Fatalf("individual_licensee = %v, want %v", row["individual_licensee"], want)
		}
	}
	exec := func(t *testing.T, query string, args ...any) {
		t.Helper()
		if _, err := e.pool.Exec(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}

	check(t, true)
	for _, tc := range []struct {
		source, name string
		want         bool
	}{
		{"fl_dbpr", "DOE JOHN", true},
		{"sam", "SMITH JANE M", false},
		{"fl_sunbiz", "SMITH JANE M", false},
		{"fl_dbpr", "ACME INC", false},
	} {
		t.Run(tc.source+"/"+tc.name, func(t *testing.T) {
			ref := tc.source + "/" + tc.name
			exec(t, `WITH record AS (
				INSERT INTO source_records(workspace_id,source_system,external_ref,payload,content_hash,fetched_at)
				VALUES ($1,$2,$3,jsonb_build_object('facts',jsonb_build_object('LegalName',$4::text,'Principal',$4::text)),'',$5)
				RETURNING id
			)
			INSERT INTO entity_merge_links(canonical_company_id,source_record_id,merge_confidence_score,match_reasons,merge_mode,status)
			SELECT $6,id,1,'{}','manual','active' FROM record`, ws, tc.source, ref, tc.name, testNow, person.CanonicalID)
			check(t, tc.want)
			exec(t, `UPDATE entity_merge_links SET status='split'
				WHERE source_record_id=(SELECT id FROM source_records WHERE workspace_id=$1 AND source_system=$2 AND external_ref=$3)`,
				ws, tc.source, ref)
			check(t, true)
		})
	}
	exec(t, `UPDATE entity_merge_links SET status='split' WHERE source_record_id=$1`, person.SourceRecordID)
	check(t, false)
}
