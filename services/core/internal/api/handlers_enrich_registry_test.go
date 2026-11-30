package api

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"rowan.ai/rowan/services/core/internal/enrich"
	"rowan.ai/rowan/services/core/internal/ledger"
	"rowan.ai/rowan/services/core/internal/registry"
)

func registryEnv(t *testing.T) *env {
	t.Helper()
	e := newEnv(t)
	svc := &enrich.Service{Pool: e.pool, Provider: &registry.Provider{Pool: e.pool},
		CacheTTL: time.Hour, Now: e.clock}
	e.h = New(Deps{Pool: e.pool, Enrich: svc, Now: e.clock})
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
	if overlap.Hits != 1 || overlap.Cached != 1 || overlap.CreditsCommitted != 1 ||
		len(overlap.Companies) != 1 || overlap.Companies[0] != res.Companies[0] {
		t.Fatalf("overlapping run = %+v", overlap)
	}
	replay := e.run(token, "run-overlap", second, box)
	wantStatus(t, replay, 200)
	if replay.Header().Get("Idempotent-Replay") != "true" || replay.Body.String() != rec.Body.String() {
		t.Fatalf("replay = %s", replay.Body.String())
	}
	if count := scalar[int64](t, e.pool, "SELECT sum(committed_amount) FROM credit_reservations WHERE workspace_id=$1", ws); count != 2 {
		t.Fatalf("committed credits = %d, want one per distinct id", count)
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
