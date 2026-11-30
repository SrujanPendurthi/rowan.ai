package api

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"rowan.ai/rowan/services/core/internal/enrich"
	"rowan.ai/rowan/services/core/internal/evaluate"
	"rowan.ai/rowan/services/core/internal/export"
	"rowan.ai/rowan/services/core/internal/ledger"
	"rowan.ai/rowan/services/core/internal/quality"
	"rowan.ai/rowan/services/core/internal/registry"
)

func TestConnectorsSourcingLoop(t *testing.T) {
	ctx := t.Context()
	e := registryEnv(t)
	td := "../registry/testdata/"
	if _, err := registry.LoadSAM(ctx, e.pool, td+"sam_public_v2.dat", "sha256:sam", testNow); err != nil {
		t.Fatal(err)
	}
	if _, err := registry.LoadSunbizCorp(ctx, e.pool, td+"cordata_q1.txt", "sha256:cor", testNow); err != nil {
		t.Fatal(err)
	}
	if _, err := registry.LoadSunbizEvents(ctx, e.pool, td+"corevent.txt", "sha256:evt", testNow); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"dbpr_construction.csv", "dbpr_electrical.csv"} {
		if _, err := registry.LoadDBPR(ctx, e.pool, td+f, "sha256:"+f, testNow); err != nil {
			t.Fatal(err)
		}
	}

	ws, keyID, token := e.tenant(ledger.Solo)
	server := httptest.NewServer(e.h)
	t.Cleanup(server.Close)
	call := func(method, path, key string, in, out any, status int) (http.Header, []byte) {
		t.Helper()
		var body []byte
		if in != nil {
			var err error
			body, err = json.Marshal(in)
			if err != nil {
				t.Fatal(err)
			}
		}
		req, err := http.NewRequestWithContext(ctx, method, server.URL+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		if in != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != status {
			t.Fatalf("%s %s: status %d, want %d: %s", method, path, resp.StatusCode, status, raw)
		}
		if out != nil {
			if err := json.Unmarshal(raw, out); err != nil {
				t.Fatalf("%s %s: decode %q: %v", method, path, raw, err)
			}
		}
		return resp.Header, raw
	}

	var box buyBoxJSON
	call("POST", "/v1/buy-boxes", "discovery-box", cand{
		"name": "FL HVAC", "criteria": cand{
			"states_in": []string{"FL"}, "naics_in": []string{"23822"}, "revenue_min_cents": 200000000,
		},
	}, &box, 201)

	creditState := func() string {
		t.Helper()
		return scalar[string](t, e.pool, `SELECT jsonb_build_array(
			(SELECT jsonb_agg(b ORDER BY b.id) FROM credit_buckets b WHERE b.workspace_id=$1),
			(SELECT jsonb_agg(l ORDER BY l.id) FROM credit_ledger_entries l WHERE l.workspace_id=$1),
			(SELECT jsonb_agg(r ORDER BY r.id) FROM credit_reservations r WHERE r.workspace_id=$1))::text`, ws)
	}
	before := creditState()
	var page registry.SearchPage
	call("POST", candidatesPath, "", cand{
		"buy_box_id": box.ID, "sources": []string{"sam", "fl_dbpr", "fl_sunbiz"},
	}, &page, 200)
	if page.BuyBoxID != box.ID || !slices.Contains(page.Unverified, "revenue_min_cents") {
		t.Fatalf("discovery page = %+v", page)
	}
	discovered := map[string]registry.SearchCandidate{}
	for _, c := range page.Candidates {
		if c.Name == "ACME HVAC LLC" {
			if !validUUID(c.RegistryID) || c.DataQualityStatus != quality.VerifiedFiling || c.AlreadyEnriched {
				t.Fatalf("discovered candidate = %+v", c)
			}
			discovered[c.SourceSystem] = c
		}
	}
	for _, source := range []string{"sam", "fl_dbpr", "fl_sunbiz"} {
		if _, ok := discovered[source]; !ok {
			t.Fatalf("no ACME candidate for %s in %+v", source, page.Candidates)
		}
	}
	if after := creditState(); after != before {
		t.Fatalf("discovery changed credit tables: %s -> %s", before, after)
	}

	selected := discovered["sam"]
	cs := []cand{{"ref": "selected", "legal_name": selected.Name, "state": selected.State, "ids": cand{"registry_id": selected.RegistryID}}}
	var quote quoteJSON
	call("POST", "/v1/enrichment/quote", "", cand{"candidates": cs}, &quote, 200)
	if quote.CreditsRequired != 1 || quote.CreditsAvailable != 500 || quote.Shortfall != 0 {
		t.Fatalf("quote = %+v", quote)
	}
	if after := creditState(); after != before {
		t.Fatalf("quote changed credit tables: %s -> %s", before, after)
	}

	var run enrich.RunResult
	call("POST", "/v1/enrichment/run", "conn-1", cand{"buy_box_id": box.ID, "candidates": cs}, &run, 200)
	if run.Status != "completed" || run.CreditsCommitted != 1 || run.CreditsRefunded != 0 || run.Hits != 1 || len(run.Companies) != 1 {
		t.Fatalf("run = %+v", run)
	}
	var credits struct {
		Total       int64 `json:"total"`
		MonthToDate struct {
			Spent int64 `json:"spent"`
		} `json:"month_to_date"`
	}
	call("GET", "/v1/credits", "", nil, &credits, 200)
	if credits.Total != 499 || credits.MonthToDate.Spent != 1 {
		t.Fatalf("credits = %+v", credits)
	}

	companyID := run.Companies[0]
	var company companyJSON
	call("GET", "/v1/companies/"+companyID, "", nil, &company, 200)
	if company.DisplayName != selected.Name || len(company.Links) != 3 || company.PendingReview {
		t.Fatalf("company = %+v", company)
	}
	systems := map[string]bool{}
	for _, citation := range company.Citations {
		systems[citation.SourceSystem] = true
		if citation.Status != quality.VerifiedFiling || citation.RowKey == "" || citation.SourceRef == "" {
			t.Fatalf("citation = %+v", citation)
		}
	}
	for source := range discovered {
		if !systems[source] {
			t.Fatalf("no %s citation, got %v", source, systems)
		}
	}
	var proxy struct {
		Label   string `json:"label"`
		Signals []struct {
			Type     string           `json:"type"`
			Citation quality.Citation `json:"citation"`
		} `json:"signals"`
	}
	if err := json.Unmarshal(company.ProxySummary, &proxy); err != nil {
		t.Fatal(err)
	}
	if proxy.Label != "post_sale_proxy" || len(proxy.Signals) != 1 ||
		proxy.Signals[0].Type != "registered_agent_change" || proxy.Signals[0].Citation.TableName != "corevent" {
		t.Fatalf("proxy = %+v", proxy)
	}

	var evaluations struct {
		Evaluations []struct {
			ID       string                     `json:"id"`
			Fit      string                     `json:"fit"`
			Criteria []evaluate.CriterionResult `json:"criteria_breakdown"`
		} `json:"evaluations"`
	}
	call("GET", "/v1/buy-boxes/"+box.ID+"/evaluations", "", nil, &evaluations, 200)
	if len(evaluations.Evaluations) != 1 || evaluations.Evaluations[0].ID != companyID ||
		evaluations.Evaluations[0].Fit != evaluate.FitPartialUnverified {
		t.Fatalf("evaluations = %+v", evaluations)
	}
	if !slices.ContainsFunc(evaluations.Evaluations[0].Criteria, func(c evaluate.CriterionResult) bool {
		return c.Criterion == "revenue_min_cents" && c.Status == evaluate.StatusUnverified &&
			c.DataQualityStatus == quality.Missing && c.Citation == nil
	}) {
		t.Fatalf("missing unverified revenue criterion: %+v", evaluations)
	}

	req := cand{"buy_box_id": box.ID, "columns": []string{"naics", "revenue_cents"}, "fit": []string{"partial_unverified"}}
	checkExport := func(key, value, redacted string) {
		t.Helper()
		headers, body := call("POST", "/v1/exports", key, req, nil, 200)
		rows, err := csv.NewReader(bytes.NewReader(body)).ReadAll()
		if err != nil || len(rows) != 2 || len(rows[1]) != 10 ||
			rows[1][0] != companyID || rows[1][4] != value || rows[1][5] != "verified_filing" ||
			!strings.HasPrefix(rows[1][6], "sam:") || rows[0][8] != "revenue_cents__data_quality_status" ||
			rows[1][7] != "" || rows[1][8] != "missing" || headers.Get("Content-Type") != "text/csv; charset=utf-8" ||
			headers.Get("X-Rowan-Redacted-Fields") != redacted {
			t.Fatalf("export: body=%q, headers=%v, err=%v", body, headers, err)
		}
	}
	checkExport("allowed-naics", "238220", "")
	if _, err := e.pool.Exec(ctx, `UPDATE field_citations SET export_policy='fund_only'
		WHERE canonical_company_id=$1 AND field_name='naics'`, companyID); err != nil {
		t.Fatal(err)
	}
	checkExport("gated-naics", export.Redacted, "naics")
	if n := scalar[int](t, e.pool, `SELECT count(*) FROM export_audits WHERE workspace_id=$1 AND user_or_key_id=$2`, ws, "api_key:"+keyID); n != 2 {
		t.Fatalf("agent export audits = %d, want 2", n)
	}
	if err := ledger.CheckInvariants(ctx, e.pool, ws); err != nil {
		t.Fatal(err)
	}
}
