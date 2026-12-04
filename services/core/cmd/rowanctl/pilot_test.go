package main

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"rowan.ai/rowan/services/core/internal/db"
	"rowan.ai/rowan/services/core/internal/registry"
	"rowan.ai/rowan/services/core/internal/resolver"
	"rowan.ai/rowan/services/core/internal/testdb"
)

func TestPilotHelp(t *testing.T) {
	for _, args := range [][]string{
		{"pilot", "--help"}, {"pilot", "merge-sample", "-h"},
		{"pilot", "name-recall", "--help"}, {"load", "sunbiz-events", "--help"},
	} {
		var out bytes.Buffer
		if err := run(t.Context(), nil, args, &out, time.Now); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"pilot merge-sample", "pilot name-recall", "TopUnmapped"} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("help for %v missing %q", args, want)
			}
		}
	}
}

func TestPilotRejectsBadOptions(t *testing.T) {
	for _, args := range [][]string{
		{"pilot"}, {"pilot", "other"}, {"pilot", "merge-sample"},
		{"pilot", "merge-sample", "--out", "sample.csv", "--n", "0"},
		{"pilot", "merge-sample", "--out", "sample.csv", "unexpected"},
		{"pilot", "name-recall"}, {"pilot", "name-recall", "--in", "names.csv", "--state", "Florida"},
	} {
		if err := run(t.Context(), nil, args, io.Discard, time.Now); err == nil {
			t.Errorf("%v: want validation error", args)
		}
	}
}

func TestPilotMergeSample(t *testing.T) {
	pool := testdb.New(t)
	makePilotLinks(t, pool)
	dir := t.TempDir()

	runSample := func(n, seed int, filename string) (string, string) {
		t.Helper()
		var summary bytes.Buffer
		path := filepath.Join(dir, filename)
		args := []string{"merge-sample", "--n", fmt.Sprint(n), "--seed", fmt.Sprint(seed), "--out", path}
		if err := pilotCmd(t.Context(), pool, args, io.Discard, &summary, time.Now); err != nil {
			t.Fatal(err)
		}
		return readPilotTestFile(t, path), summary.String()
	}

	sample, summary := runSample(5, 42, "sample.csv")
	if again, _ := runSample(5, 42, "repeat.csv"); sample != again {
		t.Fatal("same seed produced different samples")
	}
	if !strings.Contains(summary, "below_0.90=3") || !strings.Contains(summary, "unresolved=3") ||
		!strings.Contains(summary, "restricted=1") || !strings.Contains(summary, "seed=42") {
		t.Fatalf("summary = %q", summary)
	}
	rows, err := csv.NewReader(strings.NewReader(sample)).ReadAll()
	if err != nil || len(rows) != 6 {
		t.Fatalf("sample = %q, err = %v", sample, err)
	}
	if want := []string{"matched_source", "matched_source_id", "matched_legal_name", "matched_principal", "matched_city", "matched_state",
		"merged_source", "merged_source_id", "merged_legal_name", "merged_principal", "merged_city", "merged_state",
		"score", "match_reasons", "label", "notes"}; !slices.Equal(rows[0], want) {
		t.Fatalf("header = %v", rows[0])
	}
	seen := map[string]bool{}
	low := 0
	for _, row := range rows[1:] {
		if row[0] != "fl_sunbiz" || row[1] != row[7] || (row[2] != row[8] && row[2] != "Renamed Corp") ||
			(row[3] != "Jane Doe" && row[2] != "Renamed Corp") ||
			row[4] != "Orlando" || row[5] != "FL" || row[6] != "fl_dbpr" || row[9] != "Jane Doe" ||
			row[10] != "Tampa" || row[11] != "FL" || row[14] != "" || row[15] != "" || seen[row[1]] {
			t.Fatalf("invalid sample row %v", row)
		}
		seen[row[1]] = true
		switch row[12] {
		case "0.880":
			low++
			if !strings.Contains(row[13], "name_principal_state") {
				t.Fatalf("missing 0.88 rule in %v", row)
			}
		case "0.970":
			if !strings.Contains(row[13], "hard_id:fein") {
				t.Fatalf("missing hard ID rule in %v", row)
			}
		default:
			t.Fatalf("unexpected auto score in %v", row)
		}
	}
	if low != 3 {
		t.Fatalf("sample contained %d low-score pairs, want 3", low)
	}
	all, summary := runSample(200, 42, "all.csv")
	rows, err = csv.NewReader(strings.NewReader(all)).ReadAll()
	if err != nil || len(rows) != 14 || !strings.Contains(summary, "below_0.90=6") {
		t.Fatalf("short population: %d CSV rows, summary=%q, err=%v", len(rows), summary, err)
	}
	pairs := make(map[string][]string)
	for _, row := range rows[1:] {
		pairs[row[7]] = row
	}
	if row := pairs["company-12"]; row == nil || row[1] != "company-12" || row[2] != "Renamed Corp" {
		t.Fatalf("sample did not retain the original peer after re-ingest: %v", row)
	}
	for _, ref := range []string{"manual-review", "company-13", "company-14", "company-15", "company-16"} {
		if row := pairs[ref]; row != nil {
			t.Errorf("unexpected sampled pair: %v", row)
		}
	}
}

func makePilotLinks(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := t.Context()
	err := db.InTx(ctx, pool, func(tx pgx.Tx) error {
		var ws string
		if err := tx.QueryRow(ctx, "INSERT INTO workspaces(name,tier,base_tier) VALUES ('pilot','solo','solo') RETURNING id::text").Scan(&ws); err != nil {
			return err
		}
		now := time.Now()
		type link struct{ canonical, record string }
		for i := range 17 {
			ref := fmt.Sprintf("company-%02d", i)
			var sides []link
			for j, source := range []string{"fl_sunbiz", "fl_dbpr"} {
				facts := resolver.RecordFacts{LegalName: ref + " LLC", State: "FL", Principal: "Jane Doe"}
				if i >= 6 {
					facts.IDs = map[string]string{"fein": ref}
				}
				city := []string{"Orlando", "Tampa"}[j]
				res, err := resolver.Resolve(ctx, tx, resolver.SourceRecordInput{
					WorkspaceID: ws, SourceSystem: source, ExternalRef: ref, Facts: facts,
					Payload: json.RawMessage(fmt.Sprintf(`{"raw":{"city":%q}}`, city)),
				}, now) // resolver can create both links with the same timestamp
				if err != nil {
					return err
				}
				sides = append(sides, link{res.CanonicalID, res.SourceRecordID})
			}
			switch i {
			case 12:
				// Move a genuine review candidate into an existing company.
				review, err := resolver.Resolve(ctx, tx, resolver.SourceRecordInput{
					WorkspaceID: ws, SourceSystem: "fl_sunbiz", ExternalRef: "manual-review",
					Facts: resolver.RecordFacts{LegalName: "Other Corp", DBA: ref, State: "FL"},
				}, now)
				if err != nil {
					return err
				}
				if review.Decision != resolver.Review {
					return fmt.Errorf("manual move fixture: got %v", review.Decision)
				}
				if err := resolver.ResolveReview(ctx, tx, review.ReviewCandidateID, "merge", "pilot", now); err != nil {
					return err
				}
				// The auto pair remains valid, even if the stored peer's facts change.
				_, err = resolver.Resolve(ctx, tx, resolver.SourceRecordInput{
					WorkspaceID: ws, SourceSystem: "fl_sunbiz", ExternalRef: ref,
					Facts:   resolver.RecordFacts{LegalName: "Renamed Corp", State: "FL"},
					Payload: json.RawMessage(`{"raw":{"city":"Orlando"}}`),
				}, now)
				if err != nil {
					return err
				}
			case 13:
				if _, err := resolver.Split(ctx, tx, sides[1].canonical, []string{sides[0].record}, "pilot", "test", now); err != nil {
					return err
				}
				var cleared bool
				if err := tx.QueryRow(ctx, `SELECT matched_source_record_id IS NULL FROM entity_merge_links
					WHERE source_record_id=$1`, sides[1].record).Scan(&cleared); err != nil {
					return err
				}
				if !cleared {
					return errors.New("split did not clear match to moved peer")
				}
				// The sampler must also reject a stale pointer to an active record in another company.
				if _, err := tx.Exec(ctx, `UPDATE entity_merge_links SET matched_source_record_id=$2
					WHERE source_record_id=$1`, sides[1].record, sides[0].record); err != nil {
					return err
				}
			case 14:
				// Legacy auto link with no saved match.
				if _, err := tx.Exec(ctx, "UPDATE entity_merge_links SET matched_source_record_id=NULL WHERE source_record_id=$1", sides[1].record); err != nil {
					return err
				}
			case 15:
				// Simulate a stale pointer to an inactive member of the same company.
				if _, err := tx.Exec(ctx, "UPDATE entity_merge_links SET status='split' WHERE source_record_id=$1", sides[0].record); err != nil {
					return err
				}
			case 16:
				if _, err := tx.Exec(ctx, `INSERT INTO field_citations(canonical_company_id,source_record_id,field_name,field_value,
					origin_type,data_quality_status,export_policy,source_system,source_ref,retrieved_at)
					VALUES ($1,$2,'principal','"Jane Doe"','raw_source','verified_filing','display_only','fl_dbpr',$3,now())`,
					sides[1].canonical, sides[1].record, ref); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestPilotNameRecall(t *testing.T) {
	pool := testdb.New(t)
	entities := []registry.Entity{
		{SourceSystem: "fl_sunbiz", ExternalRef: "1", Facts: resolver.RecordFacts{LegalName: "A.C.M.E., LLC", State: "FL"}},
		{SourceSystem: "sam", ExternalRef: "2", Facts: resolver.RecordFacts{LegalName: "Acme Incorporated", State: "FL"}},
		{SourceSystem: "sam", ExternalRef: "3", Facts: resolver.RecordFacts{LegalName: "Other Company", State: "GA"}},
		{SourceSystem: "fl_dbpr", ExternalRef: "4", Facts: resolver.RecordFacts{LegalName: "Electric Works", DBA: "Sparks", State: "FL"}},
	}
	next := func() (registry.Entity, bool, error) {
		if len(entities) == 0 {
			return registry.Entity{}, false, nil
		}
		entity := entities[0]
		entities = entities[1:]
		return entity, true, nil
	}
	if _, err := registry.Load(t.Context(), pool, registry.LoadMeta{FileName: "pilot", LoadedAt: time.Now()}, next, nil); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "names.csv")
	input := "\uFEFF\"id\",name\n1, Acme Ltd. \n2,Other Company\n3,\"Missing, Inc.\"\n4,Sparks LLC\n5,---\n"
	if err := os.WriteFile(path, []byte(input), 0600); err != nil {
		t.Fatal(err)
	}

	var out, summary bytes.Buffer
	if err := pilotCmd(t.Context(), pool, []string{"name-recall", "--in", path, "--state", "fl"}, &out, &summary, time.Now); err != nil {
		t.Fatal(err)
	}
	if want := "id,name\n2,Other Company\n3,\"Missing, Inc.\"\n5,---\n"; out.String() != want ||
		!strings.Contains(summary.String(), "hits=2 total=5 recall=40.00%") {
		t.Fatalf("out=%q summary=%q", out.String(), summary.String())
	}
	out.Reset()
	summary.Reset()
	misses := filepath.Join(dir, "misses.csv")
	if err := pilotCmd(t.Context(), pool, []string{"name-recall", "--in", path, "--misses", misses}, &out, &summary, time.Now); err != nil {
		t.Fatal(err)
	}
	if want := "id,name\n3,\"Missing, Inc.\"\n5,---\n"; readPilotTestFile(t, misses) != want ||
		out.Len() != 0 || !strings.Contains(summary.String(), "hits=3 total=5 recall=60.00%") {
		t.Fatalf("out=%q summary=%q", out.String(), summary.String())
	}
}

func TestPilotNameRecallRejectsInvalidCSV(t *testing.T) {
	for _, input := range []string{"", "company\nACME\n", "name,name\nACME,ACME\n", "name,extra\nACME\n"} {
		path := filepath.Join(t.TempDir(), "names.csv")
		if err := os.WriteFile(path, []byte(input), 0600); err != nil {
			t.Fatal(err)
		}
		if err := run(t.Context(), nil, []string{"pilot", "name-recall", "--in", path}, io.Discard, time.Now); err == nil {
			t.Errorf("input %q: want validation error", input)
		}
	}
}

func TestPilotCSVPreservesExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "existing.csv")
	if err := os.WriteFile(path, []byte("labeled sample"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writePilotCSV(path, nil, [][]string{{"header"}}); !errors.Is(err, os.ErrExist) {
		t.Fatalf("write existing file: %v", err)
	}
	if got := readPilotTestFile(t, path); got != "labeled sample" {
		t.Fatalf("existing data changed to %q", got)
	}
}

func TestLoadSunbizEventsCommandReportsUnmapped(t *testing.T) {
	pool := testdb.New(t)
	var out bytes.Buffer
	args := []string{"load", "sunbiz-events", fixtures + "corevent.txt"}
	if err := run(t.Context(), pool, args, &out, time.Now); err != nil {
		t.Fatal(err)
	}
	var stats registry.EventStats
	if err := json.Unmarshal(out.Bytes(), &stats); err != nil || stats.Unmapped != 1 ||
		!slices.Equal(stats.TopUnmapped, []string{"ANNUAL REPORT (1)"}) {
		t.Fatalf("out=%q err=%v", out.String(), err)
	}
}

func readPilotTestFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
