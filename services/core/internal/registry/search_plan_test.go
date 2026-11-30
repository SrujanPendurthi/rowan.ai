package registry

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"rowan.ai/rowan/services/core/internal/evaluate"
	"rowan.ai/rowan/services/core/internal/proxy"
	"rowan.ai/rowan/services/core/internal/testdb"
)

func TestDiscoveryQueryPlans(t *testing.T) {
	if testing.Short() {
		t.Skip("query plans require a generated registry")
	}
	ctx := t.Context()
	pool := testdb.New(t)
	// Only 24 rows are in WY, and only one row in the other source shares
	// the anchor name. Every entity has a signal in the window so the date
	// filter is broad and the own-record predicate must look up by reference.
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	start, end := proxy.Window(now)
	if _, err := pool.Exec(ctx, `INSERT INTO registry_entities
		(source_system, external_ref, legal_name, names, state, entity, content_hash, file_name, loaded_at)
		SELECT source, n::text, name, ARRAY[lower(name)], state,
			jsonb_build_object('facts', jsonb_build_object('LegalName', name, 'State', state)),
			'\x00', 'generated', $1
		FROM (
			SELECT n, CASE WHEN n % 2 = 0 THEN 'sam' ELSE 'fl_dbpr' END AS source,
				CASE WHEN n >= 23999 THEN 'Rare Target LLC' ELSE 'Company ' || n END AS name,
				CASE WHEN n > 23976 THEN 'WY' ELSE 'FL' END AS state
			FROM generate_series(1, 24000) AS series(n)
		) generated`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO registry_signals
		(source_system, external_ref, signal_type, observed_at, citation, dedupe_key)
		SELECT source_system, external_ref, 'entity_change', $1, '{}', external_ref
		FROM registry_entities`, start.Add(end.Sub(start)/2)); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"registry_entities", "registry_signals"} {
		if _, err := pool.Exec(ctx, "ANALYZE "+table); err != nil {
			t.Fatal(err)
		}
	}
	var anchor pgtype.UUID
	if err := pool.QueryRow(ctx, `SELECT public_id FROM registry_entities
		WHERE source_system='sam' AND external_ref='24000'`).Scan(&anchor); err != nil {
		t.Fatal(err)
	}

	assertPlan := func(t *testing.T, query string, args []any, indexes ...string) map[string][]string {
		t.Helper()
		var raw []byte
		if err := pool.QueryRow(t.Context(), "EXPLAIN (ANALYZE, TIMING OFF, FORMAT JSON) "+query, args...).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		t.Logf("PostgreSQL plan and timing:\n%s", raw)
		type node struct {
			NodeType     string  `json:"Node Type"`
			RelationName string  `json:"Relation Name"`
			IndexName    string  `json:"Index Name"`
			IndexCond    string  `json:"Index Cond"`
			ActualLoops  float64 `json:"Actual Loops"`
			Plans        []node  `json:"Plans"`
		}
		var explained []struct{ Plan node }
		if err := json.Unmarshal(raw, &explained); err != nil {
			t.Fatal(err)
		}
		if len(explained) != 1 {
			t.Fatalf("expected one query plan, got %d", len(explained))
		}
		used := map[string][]string{}
		var walk func(node)
		walk = func(n node) {
			if n.RelationName == "registry_entities" && strings.HasSuffix(n.NodeType, "Seq Scan") {
				t.Error("plan scans registry_entities sequentially")
			}
			if n.IndexName != "" && n.ActualLoops > 0 {
				used[n.IndexName] = append(used[n.IndexName], n.IndexCond)
			}
			for _, child := range n.Plans {
				walk(child)
			}
		}
		walk(explained[0].Plan)
		for _, index := range indexes {
			if len(used[index]) == 0 {
				t.Errorf("plan did not execute a scan using %s; used %v", index, used)
			}
		}
		return used
	}

	t.Run("rare state", func(t *testing.T) {
		params := SearchParams{Limit: 10}
		if err := params.normalize(); err != nil {
			t.Fatal(err)
		}
		query, args := candidateQuery(params, evaluate.Criteria{StatesIn: []string{"WY"}}, searchCursor{}, start, end)
		const index = "registry_entities_eval_state_page_idx"
		used := assertPlan(t, query, args, index)
		// The unprojected-state branch can use the same index. Require a
		// state equality condition so the rare-state branch is exercised too.
		if !slices.ContainsFunc(used[index], func(cond string) bool {
			return strings.Contains(cond, "eval_state") && strings.Contains(cond, " = ")
		}) {
			t.Errorf("rare-state branch did not probe %s by state equality: %v", index, used[index])
		}
	})
	t.Run("registry ID name match", func(t *testing.T) {
		assertPlan(t, selectRegistryID, []any{3, anchor},
			"registry_entities_public_id_key", "registry_entities_discovery_name_idx")
	})
	t.Run("own-record flag", func(t *testing.T) {
		// source_records is empty, so any executed registry_signals scan is
		// for the own-record branch or its fallback. Check the flag so that
		// the name-match branch of the CASE cannot mask a missing own probe.
		args := []any{[]string{anchor.String()}, start, end, "00000000-0000-0000-0000-000000000001"}
		var id, flag string
		var enriched bool
		if err := pool.QueryRow(t.Context(), candidateFlagsQuery, args...).Scan(&id, &flag, &enriched); err != nil {
			t.Fatal(err)
		}
		if id != anchor.String() || flag != "own_record" || enriched {
			t.Fatalf("flag for %s = %q, already_enriched=%t", id, flag, enriched)
		}
		assertPlan(t, candidateFlagsQuery, args, "registry_entities_public_id_key", "registry_signals_ref_idx")
	})
}
