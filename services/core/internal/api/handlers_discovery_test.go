package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"rowan.ai/rowan/services/core/internal/evaluate"
	"rowan.ai/rowan/services/core/internal/ledger"
	"rowan.ai/rowan/services/core/internal/proxy"
	"rowan.ai/rowan/services/core/internal/quality"
	"rowan.ai/rowan/services/core/internal/registry"
	"rowan.ai/rowan/services/core/internal/resolver"
)

const candidatesPath = "/v1/discovery/candidates"
const licenseTypesPath = "/v1/discovery/license-types"

func discoveryEntity(source, name, state, city, naics, license string) registry.Entity {
	return registry.Entity{
		SourceSystem: source, ExternalRef: "private-ref-" + name + state + source,
		Facts: resolver.RecordFacts{
			LegalName: name, State: state, Principal: "PRIVATE PRINCIPAL", RegisteredAgent: "PRIVATE AGENT",
			Address1: "PRIVATE STREET", IDs: map[string]string{"license:fl": "PRIVATE LICENSE"},
		},
		Extra: map[string]any{"primary_naics": naics, "occupation_code": license},
		Raw:   map[string]string{"city": city},
	}
}

func loadDiscoveryEntities(t *testing.T, e *env, entries ...registry.Entity) {
	t.Helper()
	bySource := map[string][]registry.Entity{}
	for _, entry := range entries {
		bySource[entry.SourceSystem] = append(bySource[entry.SourceSystem], entry)
	}
	for source, rows := range bySource {
		meta := registry.LoadMeta{SourceSystem: source, FileName: "private-source-file", LoadedAt: testNow}
		i := 0
		_, err := registry.Load(t.Context(), e.pool, meta, func() (registry.Entity, bool, error) {
			if i == len(rows) {
				return registry.Entity{}, false, nil
			}
			entry := rows[i]
			i++
			return entry, true, nil
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
	}
}

func discoveryBuyBox(t *testing.T, e *env, token, key string, criteria cand) string {
	t.Helper()
	rec := e.do("POST", "/v1/buy-boxes", token, key, cand{"name": "discovery", "criteria": criteria})
	wantStatus(t, rec, 201)
	return str(t, decode(t, rec), "id")
}

func discoveryPage(t *testing.T, e *env, token string, request cand) registry.SearchPage {
	t.Helper()
	rec := e.do("POST", candidatesPath, token, "", request)
	wantStatus(t, rec, 200)
	// Inspect raw bytes so fields omitted by the typed decoder cannot escape detection.
	for _, secret := range []string{
		"PRIVATE PRINCIPAL", "PRIVATE AGENT", "PRIVATE STREET", "PRIVATE LICENSE", "private-ref-", "private-source-file",
		`"principal"`, `"agent"`, `"registered_agent"`, `"address"`, `"external_ref"`, `"license_number"`,
		`"filing_number"`, `"citation"`, `"citations"`, `"observed"`, `"naics"`,
	} {
		if strings.Contains(rec.Body.String(), secret) {
			t.Fatalf("discovery response leaks %q: %s", secret, rec.Body.String())
		}
	}
	var page registry.SearchPage
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	return page
}

func TestDiscoveryLicenseTypes(t *testing.T) {
	e := newEnv(t)
	_, token := e.key(e.workspace(ledger.Solo), 1000, 100)
	wantStatus(t, e.do("GET", licenseTypesPath, "", "", nil), 401)

	read := func() string {
		rec := e.do("GET", licenseTypesPath, token, "", nil)
		wantStatus(t, rec, 200)
		return strings.TrimSpace(rec.Body.String())
	}
	if got := read(); got != `{"license_types":[]}` {
		t.Fatalf("empty license types: %s", got)
	}
	loadDiscoveryEntities(t, e,
		discoveryEntity("fl_dbpr", "First", "FL", "TAMPA", "", "0601"),
		discoveryEntity("fl_dbpr", "Second", "FL", "TAMPA", "", "0601"),
		discoveryEntity("fl_dbpr", "Third", "FL", "ORLANDO", "", "0801"),
		discoveryEntity("fl_dbpr", "Blank", "FL", "TAMPA", "", " \t "),
		discoveryEntity("sam", "Unlicensed", "FL", "TAMPA", "238220", ""),
	)
	if got := read(); got != `{"license_types":[{"license_type":"0601","count":2},{"license_type":"0801","count":1}]}` {
		t.Fatalf("license types: %s", got)
	}
}

func TestDiscoveryCandidatesApplyOnlyCitedFilters(t *testing.T) {
	e := newEnv(t)
	ws := e.workspace(ledger.Solo)
	_, token := e.key(ws, 1000, 100)
	box := discoveryBuyBox(t, e, token, "box", cand{
		"states_in": []string{" fl ", "FL", "gA", "TX"}, "exclude_states": []string{"tx"},
		"naics_in": []string{"23"}, "exclude_naics": []string{"236"}, "revenue_min_cents": 100,
	})
	sam := discoveryEntity("sam", "Acme HVAC LLC", "fl", "TAMPA", "238220", "")
	loadDiscoveryEntities(t, e, sam,
		discoveryEntity("fl_dbpr", "Acme HVAC LLC", "FL", "TAMPA", "", "0601"),
		discoveryEntity("fl_dbpr", "Bayside HVAC LLC", "FL", "ORLANDO", "", "0601"),
		discoveryEntity("fl_dbpr", "Coastal Roofing LLC", "FL", "TAMPA", "", "0602"),
		discoveryEntity("fl_dbpr", "Georgia HVAC LLC", "GA", "", "", "0601"),
		discoveryEntity("fl_dbpr", "Unknown State LLC", "", "", "", "0601"),
		discoveryEntity("fl_sunbiz", "Delta Corp", "FL", "MIAMI", "", ""),
		discoveryEntity("sam", "Excluded Industry LLC", "FL", "TAMPA", "236115", ""),
		discoveryEntity("sam", "Wrong Industry LLC", "FL", "TAMPA", "541111", ""),
		discoveryEntity("sam", "Excluded State LLC", "TX", "DALLAS", "238220", ""),
		discoveryEntity("sam", "Wrong State LLC", "NV", "RENO", "238220", ""),
		discoveryEntity("sam", "A Legacy State LLC", " Nevada ", "RENO", "238220", ""),
		discoveryEntity("sam", "A Second Legacy State LLC", " California ", "SACRAMENTO", "238220", ""),
	)
	if _, err := e.pool.Exec(t.Context(), `INSERT INTO source_records(workspace_id,source_system,external_ref,payload,content_hash,fetched_at)
		VALUES ($1,'sam',$2,'{}','\x00',now())`, ws, sam.ExternalRef); err != nil {
		t.Fatal(err)
	}
	page := discoveryPage(t, e, token, cand{"buy_box_id": box})
	if page.BuyBoxID != box || len(page.Candidates) != 6 || page.NextCursor != nil ||
		!slices.Equal(page.FilteredBy, []string{"naics_in", "exclude_naics", "states_in", "exclude_states"}) ||
		!slices.Equal(page.Unverified, []string{"naics_in", "exclude_naics", "states_in", "exclude_states", "revenue_min_cents"}) {
		t.Fatalf("unexpected discovery page: %+v", page)
	}
	for _, c := range page.Candidates {
		if !validUUID(c.RegistryID) || c.DataQualityStatus != quality.VerifiedFiling || c.Fit != evaluate.FitPartialUnverified ||
			c.AlreadyEnriched != (c.SourceSystem == "sam") || (c.SourceSystem == "sam" && c.State != "fl") || len(c.Criteria) != 5 {
			t.Fatalf("unexpected candidate: %+v", c)
		}
		for _, criterion := range c.Criteria {
			wantStatus, wantQuality := evaluate.StatusMet, quality.VerifiedFiling
			if criterion.Criterion == "revenue_min_cents" ||
				(c.SourceSystem == "fl_dbpr" && strings.Contains(criterion.Criterion, "naics")) ||
				(c.State == "" && strings.Contains(criterion.Criterion, "states")) {
				wantStatus, wantQuality = evaluate.StatusUnverified, quality.Missing
			}
			if criterion.Status != wantStatus || criterion.DataQualityStatus != wantQuality {
				t.Fatalf("%s candidate criterion = %+v", c.SourceSystem, criterion)
			}
		}
	}
	short := discoveryPage(t, e, token, cand{"buy_box_id": box, "limit": 2})
	if len(short.Candidates) != 2 || short.NextCursor == nil || short.Candidates[0].Name != "Acme HVAC LLC" ||
		short.Candidates[1].Name != "Acme HVAC LLC" {
		t.Fatalf("legacy state filtering left a gap in the page: %+v", short)
	}
	tail := discoveryPage(t, e, token, cand{"buy_box_id": box, "cursor": *short.NextCursor})
	if !slices.EqualFunc(tail.Candidates, page.Candidates[2:], func(a, b registry.SearchCandidate) bool {
		return a.RegistryID == b.RegistryID
	}) || tail.NextCursor != nil {
		t.Fatalf("paging across indexed state branches: %+v", tail)
	}
	dbpr := discoveryPage(t, e, token, cand{"buy_box_id": box, "sources": []string{"fl_dbpr"}})
	if len(dbpr.Candidates) != 5 ||
		!slices.Equal(dbpr.FilteredBy, []string{"states_in", "exclude_states"}) ||
		!slices.Equal(dbpr.Unverified, page.Unverified) {
		t.Fatalf("DBPR-only search must retain rows without NAICS: %+v", dbpr)
	}
	filtered := discoveryPage(t, e, token, cand{"buy_box_id": box, "city": " Tampa, FL ", "license_types": []string{"0601"}})
	if len(filtered.Candidates) != 1 || filtered.Candidates[0].SourceSystem != "fl_dbpr" ||
		filtered.Candidates[0].City != "TAMPA" || filtered.Candidates[0].LicenseType != "0601" {
		t.Fatalf("city and license filter: %+v", filtered)
	}
	cityFirst := discoveryPage(t, e, token, cand{"buy_box_id": box, "city": " Tampa , fl ", "limit": 1})
	if cityFirst.NextCursor == nil {
		t.Fatal("expected another Tampa page")
	}
	cityRest := discoveryPage(t, e, token, cand{"buy_box_id": box, "city": "Tampa", "cursor": *cityFirst.NextCursor})
	if len(cityRest.Candidates) != 2 || cityRest.NextCursor != nil {
		t.Fatalf("city normalization changed cursor scope: %+v", cityRest)
	}
	sunbiz := discoveryPage(t, e, token, cand{"buy_box_id": box, "sources": []string{"fl_sunbiz"}})
	if len(sunbiz.Candidates) != 1 || sunbiz.Candidates[0].City != "MIAMI" || sunbiz.Candidates[0].SourceSystem != "fl_sunbiz" {
		t.Fatalf("Sunbiz selection: %+v", sunbiz)
	}
	for _, query := range []string{"SELECT count(*) FROM credit_buckets", "SELECT count(*) FROM credit_ledger_entries",
		"SELECT count(*) FROM credit_reservations", "SELECT count(*) FROM enrichment_runs"} {
		if n := scalar[int](t, e.pool, query); n != 0 {
			t.Fatalf("read-only search wrote rows: %s returned %d", query, n)
		}
	}
}

func TestDiscoveryCandidatesWithOnlyNonPostalStates(t *testing.T) {
	e := newEnv(t)
	ws := e.workspace(ledger.Solo)
	_, token := e.key(ws, 1000, 100)
	box := discoveryBuyBox(t, e, token, "box", cand{"states_in": []string{" Florida ", "F", "1!"}})
	loadDiscoveryEntities(t, e,
		discoveryEntity("sam", "Postal State LLC", "FL", "", "", ""),
		discoveryEntity("sam", "Matching Legacy State LLC", "florida", "", "", ""),
		discoveryEntity("sam", "Other Legacy State LLC", "Nevada", "", "", ""),
		discoveryEntity("sam", "Unknown State LLC", "", "", "", ""),
	)
	page := discoveryPage(t, e, token, cand{"buy_box_id": box})
	if len(page.Candidates) != 2 || page.NextCursor != nil ||
		!slices.Equal(page.FilteredBy, []string{"states_in"}) || !slices.Equal(page.Unverified, []string{"states_in"}) {
		t.Fatalf("page = %+v", page)
	}
	legacy, unknown := page.Candidates[0], page.Candidates[1]
	if legacy.Name != "Matching Legacy State LLC" ||
		!slices.Equal(legacy.Criteria, []registry.SearchCriterion{{Criterion: "states_in", Status: evaluate.StatusMet, DataQualityStatus: quality.VerifiedFiling}}) ||
		unknown.Name != "Unknown State LLC" ||
		!slices.Equal(unknown.Criteria, []registry.SearchCriterion{{Criterion: "states_in", Status: evaluate.StatusUnverified, DataQualityStatus: quality.Missing}}) {
		t.Fatalf("candidates = %+v", page.Candidates)
	}
}

func TestDiscoveryCandidatesKeysetAndScope(t *testing.T) {
	e := newEnv(t)
	ws, _, token := e.tenant(ledger.Solo)
	other, _, otherToken := e.tenant(ledger.Solo)
	criteria := cand{"headcount_min": 10}
	box := discoveryBuyBox(t, e, token, "box", criteria)
	anotherBox := discoveryBuyBox(t, e, token, "another", criteria)
	otherBox := discoveryBuyBox(t, e, otherToken, "box", criteria)
	sam := discoveryEntity("sam", "Equal Name LLC", "FL", "", "", "")
	loadDiscoveryEntities(t, e, sam,
		discoveryEntity("fl_dbpr", "Equal Name LLC", "TX", "", "", ""),
		discoveryEntity("fl_sunbiz", "Equal Name LLC", "AZ", "", "", ""),
		discoveryEntity("sam", "Earlier LLC", "NJ", "", "", ""),
		discoveryEntity("sam", "Later LLC", "CA", "", "", ""),
	)
	if _, err := e.pool.Exec(t.Context(), `INSERT INTO source_records(workspace_id,source_system,external_ref,payload,content_hash,fetched_at)
		VALUES ($1,'sam',$2,'{}','\x00',now())`, other, sam.ExternalRef); err != nil {
		t.Fatal(err)
	}
	sources := []string{"sam", "fl_sunbiz", "fl_dbpr"}
	first := discoveryPage(t, e, token, cand{"buy_box_id": box, "sources": sources, "limit": 2})
	if len(first.Candidates) != 2 || first.NextCursor == nil || first.Candidates[0].Name != "Earlier LLC" {
		t.Fatalf("unexpected first page: %+v", first)
	}
	cursor := *first.NextCursor
	wantError(t, e.do("POST", candidatesPath, otherToken, "", cand{"buy_box_id": box}), 404, "not_found")
	wantError(t, e.do("POST", candidatesPath, "", "", cand{"buy_box_id": box}), 401, "unauthorized")
	for _, req := range []cand{
		{"buy_box_id": box, "sources": sources, "cursor": "garbage"},
		{"buy_box_id": box, "sources": sources, "cursor": cursor, "city": "Miami"},
		{"buy_box_id": box, "cursor": cursor},
		{"buy_box_id": anotherBox, "sources": sources, "cursor": cursor},
	} {
		wantError(t, e.do("POST", candidatesPath, token, "", req), 400, "invalid_request")
	}
	wantError(t, e.do("POST", candidatesPath, otherToken, "", cand{"buy_box_id": otherBox, "sources": sources, "cursor": cursor}),
		400, "invalid_request")

	all := append([]registry.SearchCandidate{}, first.Candidates...)
	for next := first.NextCursor; next != nil; {
		page := discoveryPage(t, e, token, cand{"buy_box_id": box, "sources": []string{"fl_dbpr", "sam", "fl_sunbiz"}, "cursor": *next, "limit": 2})
		all = append(all, page.Candidates...)
		if len(all) > 5 {
			t.Fatalf("paging repeated results: %+v", all)
		}
		next = page.NextCursor
	}
	if len(all) != 5 || all[4].Name != "Later LLC" || len(first.FilteredBy) != 0 || !slices.Equal(first.Unverified, []string{"headcount_min"}) {
		t.Fatalf("bad pages: %+v (first metadata %+v)", all, first)
	}
	seen := map[string]bool{}
	for _, c := range all {
		if seen[c.RegistryID] || c.AlreadyEnriched || c.Fit != evaluate.FitPartialUnverified ||
			len(c.Criteria) != 1 || c.Criteria[0].Status != evaluate.StatusUnverified {
			t.Fatalf("unexpected paged result: %+v", c)
		}
		seen[c.RegistryID] = true
	}
	_, limited := e.key(ws, 100, 1)
	discoveryPage(t, e, limited, cand{"buy_box_id": box})
	wantError(t, e.do("POST", candidatesPath, limited, "", cand{"buy_box_id": box}), 429, "rate_limited")
}

func TestDiscoveryCandidatesProxyWindow(t *testing.T) {
	e := newEnv(t)
	_, _, token := e.tenant(ledger.Solo)
	box := discoveryBuyBox(t, e, token, "box", cand{"headcount_min": 1})
	start, end := proxy.Window(testNow)
	own := discoveryEntity("fl_sunbiz", "Acme LLC", "FL", "", "", "")
	youngest := discoveryEntity("sam", "Youngest LLC", "FL", "", "", "")
	tooOld := discoveryEntity("sam", "Old LLC", "FL", "", "", "")
	tooNew := discoveryEntity("sam", "New LLC", "FL", "", "", "")
	noState := discoveryEntity("fl_sunbiz", "No State LLC", "", "", "", "")
	loadDiscoveryEntities(t, e, own, youngest, tooOld, tooNew, noState,
		discoveryEntity("fl_dbpr", "ACME LLC", "FL", "", "", ""),
		discoveryEntity("sam", "Acme LLC", "TX", "", "", ""),
		discoveryEntity("sam", "No State LLC", "", "", "", ""),
		discoveryEntity("fl_dbpr", "Other Name LLC", "FL", "", "", ""),
	)
	// A public name matching a non-public registry alias is insufficient.
	if _, err := e.pool.Exec(t.Context(), `UPDATE registry_entities SET names=names || ARRAY['other name']
		WHERE source_system=$1 AND external_ref=$2`, own.SourceSystem, own.ExternalRef); err != nil {
		t.Fatal(err)
	}
	for i, entry := range []struct {
		entity registry.Entity
		when   time.Time
	}{
		{own, start}, {youngest, end}, {tooOld, start.Add(-time.Microsecond)},
		{tooNew, end.Add(time.Microsecond)}, {noState, start},
	} {
		if _, err := e.pool.Exec(t.Context(), `INSERT INTO registry_signals(source_system,external_ref,signal_type,observed_at,citation,dedupe_key)
			VALUES ($1,$2,'officer_change',$3,'{}',$4)`, entry.entity.SourceSystem, entry.entity.ExternalRef, entry.when, fmt.Sprint(i)); err != nil {
			t.Fatal(err)
		}
	}
	for _, proxyOnly := range []bool{false, true} {
		page := discoveryPage(t, e, token, cand{"buy_box_id": box, "proxy_only": proxyOnly, "sources": []string{"sam", "fl_sunbiz", "fl_dbpr"}})
		if (!proxyOnly && len(page.Candidates) != 9) || (proxyOnly && len(page.Candidates) != 4) {
			t.Fatalf("proxy_only=%v candidates=%+v", proxyOnly, page.Candidates)
		}
		for _, c := range page.Candidates {
			flag, label := "none", proxy.LabelNone
			switch {
			case c.SourceSystem == "fl_sunbiz" || c.Name == "Youngest LLC":
				flag = "own_record"
			case c.Name == "ACME LLC" && c.State == "FL":
				flag = "name_match"
			}
			if flag != "none" {
				label = proxy.LabelPostSaleProxy
			}
			if c.ProxyFlag != flag || c.ProxyLabel != label || (proxyOnly && flag == "none") {
				t.Fatalf("proxy_only=%v candidate=%+v, want %s/%s", proxyOnly, c, flag, label)
			}
		}
	}
}

func TestDiscoveryCandidatesValidatesBounds(t *testing.T) {
	e := newEnv(t)
	_, _, token := e.tenant(ledger.Solo)
	box := discoveryBuyBox(t, e, token, "box", cand{"revenue_min_cents": 1})
	for _, req := range []cand{
		{"limit": 0}, {"limit": 101}, {"sources": []string{"sam", "sam", "sam", "sam"}},
		{"sources": []string{"unknown"}}, {"license_types": slices.Repeat([]string{"0601"}, 51)},
		{"license_types": []string{strings.Repeat("a", 65)}}, {"cursor": strings.Repeat("a", 4097)},
		{"city": strings.Repeat("a", 101)}, {"city": "a\x00b"},
	} {
		req["buy_box_id"] = box
		wantError(t, e.do("POST", candidatesPath, token, "", req), 400, "invalid_request")
	}
	entries := make([]registry.Entity, 51)
	for i := range entries {
		entries[i] = discoveryEntity("sam", fmt.Sprintf("Company %03d", i), "FL", "", "", "")
	}
	loadDiscoveryEntities(t, e, entries...)
	if page := discoveryPage(t, e, token, cand{"buy_box_id": box}); len(page.Candidates) != 50 || page.NextCursor == nil {
		t.Fatalf("default limit: %+v", page)
	}
	if page := discoveryPage(t, e, token, cand{"buy_box_id": box, "limit": 100}); len(page.Candidates) != 51 || page.NextCursor != nil {
		t.Fatalf("maximum limit: %+v", page)
	}
}

func TestDiscoveryCandidatesMapsDeadlineTo503(t *testing.T) {
	e := newEnv(t)
	ws := e.workspace(ledger.Solo)
	ctx, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	s := &server{Deps: Deps{Pool: e.pool}}
	req := httptest.NewRequest("POST", candidatesPath, nil).WithContext(ctx)
	body := []byte(fmt.Sprintf(`{"buy_box_id":%q}`, ws))
	result, err := s.discoveryCandidates(&call{r: req, body: body, key: apiKey{WorkspaceID: ws}, now: testNow})
	if err != nil || result.status != 503 || !strings.Contains(string(result.body), `"code":"search_timeout"`) {
		t.Fatalf("expired search: response=%+v, err=%v", result, err)
	}
}

func TestDiscoveryCandidatesMapsStatementTimeoutTo503(t *testing.T) {
	e := newEnv(t)
	ws := e.workspace(ledger.Solo)
	lock, err := e.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback(context.Background())
	if _, err := lock.Exec(t.Context(), "LOCK TABLE buy_boxes IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	config := e.pool.Config()
	config.ConnConfig.RuntimeParams["statement_timeout"] = "100ms"
	var canceledByStatementTimeout bool
	pool := tracedPool(t, config, queryTrace{end: func(err error) {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "57014" && strings.Contains(pgErr.Message, "statement timeout") {
			canceledByStatementTimeout = true
		}
	}})
	s := &server{Deps: Deps{Pool: pool}}
	req := httptest.NewRequest("POST", candidatesPath, nil).WithContext(t.Context())
	body := []byte(fmt.Sprintf(`{"buy_box_id":%q}`, ws))
	result, err := s.discoveryCandidates(&call{r: req, body: body, key: apiKey{WorkspaceID: ws}, now: testNow})
	if !canceledByStatementTimeout || err != nil || result.status != 503 || !strings.Contains(string(result.body), `"code":"search_timeout"`) {
		t.Fatalf("statement timeout observed=%v, response=%+v, err=%v", canceledByStatementTimeout, result, err)
	}
}

func TestDiscoveryCandidatesIndividualLicensee(t *testing.T) {
	e := newEnv(t)
	_, _, token := e.tenant(ledger.Solo)
	box := discoveryBuyBox(t, e, token, "kb", cand{"states_in": []string{"FL"}})
	person := discoveryEntity("fl_dbpr", "SMITH JANE M", "FL", "TAMPA", "", "0601")
	person.Facts.Principal = person.Facts.LegalName
	business := discoveryEntity("fl_dbpr", "ACME LLC", "FL", "TAMPA", "", "0601")
	business.Facts.Principal = business.Facts.LegalName
	loadDiscoveryEntities(t, e, person, business)

	page := discoveryPage(t, e, token, cand{"buy_box_id": box})
	if len(page.Candidates) != 2 || page.Candidates[0].Name != "ACME LLC" || page.Candidates[0].IndividualLicensee ||
		page.Candidates[1].Name != "SMITH JANE M" || !page.Candidates[1].IndividualLicensee {
		t.Fatalf("candidates = %+v", page.Candidates)
	}
}
