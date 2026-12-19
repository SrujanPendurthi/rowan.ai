package api

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"rowan.ai/rowan/services/core/internal/enrich"
	"rowan.ai/rowan/services/core/internal/ledger"
	"rowan.ai/rowan/services/core/internal/registry"
	"rowan.ai/rowan/services/core/internal/resolver"
)

func registryEnv(t *testing.T) *env {
	t.Helper()
	e := newEnv(t)
	svc := &enrich.Service{Pool: e.pool, Provider: &registry.Provider{Pool: e.pool},
		CacheTTL: time.Hour, Now: e.clock}
	e.h = New(Deps{Pool: e.pool, Enrich: svc, ArtifactDir: e.dir, Now: e.clock})
	return e
}

func decodeRegistryRun(t *testing.T, rec *httptest.ResponseRecorder) enrich.RunResult {
	t.Helper()
	wantStatus(t, rec, 200)
	var result enrich.RunResult
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestEnrichDiscoveredRegistryRows(t *testing.T) {
	e := registryEnv(t)
	ws, _, token := e.tenant(ledger.Solo)
	box := discoveryBuyBox(t, e, token, "box", cand{"states_in": []string{"FL"}})
	loadDiscoveryEntities(t, e,
		discoveryEntity("sam", "Found HVAC LLC", "FL", "TAMPA", "238220", ""),
		discoveryEntity("fl_dbpr", "Found HVAC LLC", "FL", "TAMPA", "", "0601"),
	)
	page := discoveryPage(t, e, token, cand{"buy_box_id": box})
	if len(page.Candidates) != 2 {
		t.Fatalf("discovery candidates = %+v", page.Candidates)
	}
	ids := make(map[string]string)
	for _, c := range page.Candidates {
		ids[c.SourceSystem] = c.RegistryID
	}
	if ids["sam"] == "" || ids["fl_dbpr"] == "" || ids["sam"] == ids["fl_dbpr"] {
		t.Fatalf("expected distinct SAM and DBPR registry ids, got %v", ids)
	}

	first := []cand{{"ref": "sam", "legal_name": "Wrong Name Inc", "state": "TX",
		"ids": map[string]string{"registry_id": ids["sam"]}}}
	quote := e.do("POST", "/v1/enrichment/quote", token, "", cand{"candidates": first})
	wantStatus(t, quote, 200)
	if got := decode(t, quote)["credits_required"]; got != float64(1) {
		t.Fatalf("first quote credits_required = %v", got)
	}
	res := decodeRegistryRun(t, e.run(token, "run-sam", first, box))
	if res.Hits != 1 || res.CreditsCommitted != 1 || len(res.Companies) != 1 {
		t.Fatalf("first run = %+v", res)
	}
	if count := scalar[int](t, e.pool, "SELECT count(*) FROM source_records WHERE workspace_id=$1", ws); count != 2 {
		t.Fatalf("first lookup stored %d source records, want 2", count)
	}
	if count := scalar[int](t, e.pool, "SELECT count(*) FROM enrichment_charges WHERE workspace_id=$1", ws); count != 2 {
		t.Fatalf("first lookup covered %d source records, want 2", count)
	}

	second := []cand{
		{"ref": "sam-again", "ids": map[string]string{"registry_id": strings.ToUpper(ids["sam"])}},
		{"ref": "dbpr", "ids": map[string]string{"registry_id": ids["fl_dbpr"]}},
	}
	quote = e.do("POST", "/v1/enrichment/quote", token, "", cand{"candidates": second})
	wantStatus(t, quote, 200)
	if q := decode(t, quote); q["credits_required"] != float64(1) || q["already_enriched"] != float64(1) {
		t.Fatalf("overlapping quote = %v", q)
	}
	rec := e.run(token, "run-overlap", second, box)
	overlap := decodeRegistryRun(t, rec)
	if overlap.Hits != 1 || overlap.Cached != 1 || overlap.CreditsCommitted != 0 ||
		overlap.CreditsRefunded != 1 ||
		len(overlap.Companies) != 1 || overlap.Companies[0] != res.Companies[0] {
		t.Fatalf("overlapping run = %+v", overlap)
	}
	replay := e.run(token, "run-overlap", second, box)
	wantStatus(t, replay, 200)
	if replay.Header().Get("Idempotent-Replay") != "true" || replay.Body.String() != rec.Body.String() {
		t.Fatalf("replay = %s", replay.Body.String())
	}
	if count := scalar[int64](t, e.pool, "SELECT sum(committed_amount) FROM credit_reservations WHERE workspace_id=$1", ws); count != 1 {
		t.Fatalf("committed credits = %d, want one for the canonical company", count)
	}
	if count := scalar[int](t, e.pool, "SELECT count(*) FROM enrichment_charges WHERE workspace_id=$1", ws); count != 2 {
		t.Fatalf("overlap and replay left %d covered source records, want 2", count)
	}
	if err := ledger.CheckInvariants(t.Context(), e.pool, ws); err != nil {
		t.Fatal(err)
	}
}

func TestEnrichDeletedAndMalformedRegistryIDs(t *testing.T) {
	e := registryEnv(t)
	ws, _, token := e.tenant(ledger.Solo)
	box := discoveryBuyBox(t, e, token, "box", cand{"states_in": []string{"FL"}})
	deleted := discoveryEntity("sam", "Lost HVAC LLC", "FL", "TAMPA", "238220", "")
	loadDiscoveryEntities(t, e, deleted, discoveryEntity("fl_dbpr", "Lost HVAC LLC", "FL", "TAMPA", "", "0601"))
	page := discoveryPage(t, e, token, cand{"buy_box_id": box, "sources": []string{"sam"}})
	if len(page.Candidates) != 1 {
		t.Fatalf("discovery candidates = %+v", page.Candidates)
	}
	id := page.Candidates[0].RegistryID
	deleted.Tombstone = true
	loadDiscoveryEntities(t, e, deleted)
	cs := []cand{
		{"ref": "deleted", "legal_name": "Lost HVAC LLC", "state": "FL", "ids": map[string]string{"registry_id": id}},
		{"ref": "malformed", "legal_name": "Lost HVAC LLC", "state": "FL",
			"ids": map[string]string{"registry_id": strings.Replace(id, "-", "!", 1)}},
	}
	available := e.available(ws)
	res := decodeRegistryRun(t, e.run(token, "gone", cs, box))
	if res.Status != "completed" || res.ZeroHits != 2 || res.Hits != 0 || res.Failed != 0 ||
		res.CreditsCommitted != 0 || res.CreditsRefunded != 2 || e.available(ws) != available {
		t.Fatalf("zero-hit run = %+v, balance = %d, started with %d", res, e.available(ws), available)
	}
	if n := scalar[int](t, e.pool, "SELECT count(*) FROM source_fetch_cache WHERE provider='registry' AND zero_hit AND payload IS NULL"); n != 2 {
		t.Fatalf("zero-hit cache rows = %d, want 2", n)
	}
	cs[0] = cand{"ref": "deleted-again", "ids": map[string]string{"registry_id": strings.ToUpper(id)}}
	quote := e.do("POST", "/v1/enrichment/quote", token, "", cand{"candidates": cs})
	wantStatus(t, quote, 200)
	if q := decode(t, quote); q["credits_required"] != float64(0) {
		t.Fatalf("cached zero-hit quote = %v", q)
	}
	retry := decodeRegistryRun(t, e.run(token, "gone-again", cs, box))
	if retry.Cached != 2 || retry.ReservationID != "" || len(retry.Companies) != 0 || e.available(ws) != available {
		t.Fatalf("cached zero-hit run = %+v", retry)
	}
	if err := ledger.CheckInvariants(t.Context(), e.pool, ws); err != nil {
		t.Fatal(err)
	}
}

func TestEnrichBillsRepeatedRegistryIDOnce(t *testing.T) {
	e := registryEnv(t)
	ws, _, token := e.tenant(ledger.Solo)
	loadDiscoveryEntities(t, e, discoveryEntity("sam", "One Company LLC", "FL", "", "238220", ""))
	id := scalar[string](t, e.pool, "SELECT public_id::text FROM registry_entities")
	cs := []cand{
		{"ref": "first", "legal_name": "One Company LLC", "state": "FL", "ids": cand{"registry_id": id}},
		{"ref": "second", "legal_name": "Different Name LLC", "state": "TX", "ids": cand{"registry_id": strings.ToUpper(id)}},
	}
	rec := e.do("POST", "/v1/enrichment/quote", token, "", cand{"candidates": cs})
	wantStatus(t, rec, 200)
	if q := decode(t, rec); q["candidate_count"] != 2.0 || q["billable"] != 1.0 || q["credits_required"] != 1.0 {
		t.Fatalf("quote = %v, want two refs and one billable lookup", q)
	}
	before := e.available(ws)
	run := decodeRegistryRun(t, e.run(token, "repeated-id", cs, ""))
	if run.Status != "completed" || run.Hits != 2 || run.CreditsCommitted != 1 ||
		run.CreditsRefunded != 0 || len(run.Companies) != 1 || e.available(ws) != before-1 {
		t.Fatalf("run = %+v, balance = %d", run, e.available(ws))
	}
	if n := scalar[int](t, e.pool, "SELECT count(*) FROM credit_reservations WHERE workspace_id=$1 AND amount=1 AND committed_amount=1", ws); n != 1 {
		t.Fatalf("single-credit reservations = %d, want 1", n)
	}
}

func TestEnrichRegistryIDSpellings(t *testing.T) {
	e := registryEnv(t)
	anchor := discoveryEntity("sam", "Authoritative Company LLC", "FL", "", "", "")
	loadDiscoveryEntities(t, e, anchor, discoveryEntity("sam", "Another Company LLC", "FL", "", "", ""))
	id := scalar[string](t, e.pool, "SELECT public_id::text FROM registry_entities WHERE external_ref=$1", anchor.ExternalRef)
	otherID := scalar[string](t, e.pool, "SELECT public_id::text FROM registry_entities WHERE external_ref<>$1", anchor.ExternalRef)
	dashless := strings.ReplaceAll(id, "-", "")
	// Move the first dash one character to the left, keeping all the hex digits.
	misplaced := id[:7] + "-" + id[7:8] + id[9:]
	for _, tc := range []struct {
		name string
		ids  string
		hit  bool
	}{
		{"matching aliases", fmt.Sprintf(`"registry_id":%q," REGISTRY_ID ":%q`, id, strings.ToUpper(dashless)), true},
		{"conflicting aliases", fmt.Sprintf(`"registry_id":%q," REGISTRY_ID ":%q`, id, otherID), false},
		{"matching repeated key", fmt.Sprintf(`"registry_id":%q,"registry_id":%q`, id, strings.ToUpper(dashless)), true},
		{"conflicting repeated key", fmt.Sprintf(`"registry_id":%q,"registry_id":%q`, id, otherID), false},
		{"dashless UUID", fmt.Sprintf(`"registry_id":%q`, dashless), true},
		{"misplaced dash", fmt.Sprintf(`"registry_id":%q`, misplaced), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws, _, token := e.tenant(ledger.Solo)
			before := e.available(ws)
			// A malformed or conflicting ID must suppress the otherwise matching name.
			body := fmt.Sprintf(`{"candidates":[{"ref":"selected","legal_name":"Another Company LLC","state":"FL","ids":{%s}}]}`, tc.ids)
			res := decodeRegistryRun(t, e.do("POST", "/v1/enrichment/run", token, "spellings", body))
			if !tc.hit {
				if res.Status != "completed" || res.ZeroHits != 1 || res.CreditsCommitted != 0 ||
					res.CreditsRefunded != 1 || len(res.Companies) != 0 || e.available(ws) != before {
					t.Fatalf("want one refunded zero-hit, got %+v", res)
				}
				return
			}
			if res.Status != "completed" || res.Hits != 1 || res.CreditsCommitted != 1 ||
				res.CreditsRefunded != 0 || len(res.Companies) != 1 || e.available(ws) != before-1 {
				t.Fatalf("want one charged hit, got %+v", res)
			}
			rec := e.do("GET", "/v1/companies/"+res.Companies[0], token, "", nil)
			wantStatus(t, rec, 200)
			if name := str(t, decode(t, rec), "display_name"); name != anchor.Facts.LegalName {
				t.Fatalf("enriched company = %q, want %q", name, anchor.Facts.LegalName)
			}
		})
	}
}

func TestEnrichRegistryNameOnlyMatchNeedsReview(t *testing.T) {
	e := registryEnv(t)
	_, _, token := e.tenant(ledger.Solo)
	facts := resolver.RecordFacts{LegalName: "Shared Name LLC", State: "FL"}
	loadDiscoveryEntities(t, e,
		registry.Entity{SourceSystem: "sam", ExternalRef: "anchor", Facts: facts},
		registry.Entity{SourceSystem: "fl_sunbiz", ExternalRef: "name-only", Facts: facts},
	)
	id := scalar[string](t, e.pool, "SELECT public_id::text FROM registry_entities WHERE external_ref='anchor'")
	run := decodeRegistryRun(t, e.run(token, "name-only", []cand{{"ref": "selected", "ids": cand{"registry_id": id}}}, ""))
	if run.Hits != 1 || run.CreditsCommitted != 1 || len(run.Companies) != 2 {
		t.Fatalf("want one lookup and two separate companies, got %+v", run)
	}
	rec := e.do("GET", "/v1/review-queue", token, "", nil)
	wantStatus(t, rec, 200)
	var queue struct {
		Candidates []reviewJSON `json:"candidates"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &queue); err != nil {
		t.Fatal(err)
	}
	if len(queue.Candidates) != 1 {
		t.Fatalf("review queue = %+v", queue.Candidates)
	}
	match := queue.Candidates[0]
	if match.SourceSystem != "fl_sunbiz" || match.ExternalRef != "name-only" || match.Score != 0.70 ||
		!slices.Equal(match.MatchReasons, []string{"name_state"}) || !slices.Contains(run.Companies, match.CanonicalCompanyID) {
		t.Fatalf("review match = %+v", match)
	}
	for _, companyID := range run.Companies {
		rec := e.do("GET", "/v1/companies/"+companyID, token, "", nil)
		wantStatus(t, rec, 200)
		var company companyJSON
		if err := json.Unmarshal(rec.Body.Bytes(), &company); err != nil {
			t.Fatal(err)
		}
		pending := companyID != match.CanonicalCompanyID
		if len(company.Links) != 1 || company.Links[0].Status != "active" || company.Links[0].MergeMode != "seed" ||
			(company.Links[0].SourceRecordID == match.SourceRecordID) != pending || company.PendingReview != pending {
			t.Fatalf("company linked the wrong records or review state: %+v", company)
		}
	}
}
