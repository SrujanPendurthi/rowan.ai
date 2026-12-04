package main

import (
	"bufio"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"rowan.ai/rowan/services/core/internal/export"
	"rowan.ai/rowan/services/core/internal/resolver"
)

func pilotHelp(args []string) bool {
	if len(args) < 2 || len(args) > 3 {
		return false
	}
	last := args[len(args)-1]
	if last != "-h" && last != "--help" {
		return false
	}
	if len(args) == 2 {
		return args[0] == "pilot"
	}
	return args[0] == "pilot" && (args[1] == "merge-sample" || args[1] == "name-recall") ||
		args[0] == "load" && args[1] == "sunbiz-events"
}

func pilotCmd(ctx context.Context, pool *pgxpool.Pool, args []string, out, summary io.Writer, now func() time.Time) error {
	switch args[0] {
	case "merge-sample":
		return pilotMergeSample(ctx, pool, args[1:], summary, now)
	case "name-recall":
		return pilotNameRecall(ctx, pool, args[1:], out, summary)
	default:
		return errors.New(usage)
	}
}

type pilotLink struct {
	id, mode, source, ref, city string
	createdAt                   time.Time
	facts                       resolver.RecordFacts
	score                       float64
	reasons                     []string
	restricted                  bool
}

func (l pilotLink) identity() []string {
	return []string{l.source, l.ref, l.facts.LegalName, l.facts.Principal, l.city, l.facts.State}
}

type pilotPair struct {
	matched, merged pilotLink
}

type pilotReservoir struct {
	pairs []pilotPair
	seen  int
}

// add retains a uniform sample without replacement from a single score band.
func (r *pilotReservoir) add(pair pilotPair, capacity int, rng *rand.Rand) {
	r.seen++
	if len(r.pairs) < capacity {
		r.pairs = append(r.pairs, pair)
	} else if i := rng.IntN(r.seen); i < capacity {
		r.pairs[i] = pair
	}
}

const pilotLinksQuery = `WITH companies AS (
	SELECT DISTINCT canonical_company_id FROM entity_merge_links
	WHERE status = 'active' AND merge_mode = 'auto' AND merge_confidence_score >= 0.850
)
SELECT l.canonical_company_id::text, r.id::text, l.merge_mode, l.created_at, r.source_system, r.external_ref,
	COALESCE(r.payload->'facts', '{}'), COALESCE(r.payload #>> '{raw,raw,city}', r.payload #>> '{raw,city}', ''),
	l.merge_confidence_score, l.match_reasons,
	EXISTS (SELECT 1 FROM registry_suppressions x WHERE (x.source_system, x.external_ref) = (r.source_system, r.external_ref))
	OR EXISTS (
		SELECT 1 FROM field_citations c WHERE c.source_record_id = r.id AND (
			c.export_policy <> 'allow' OR
			(c.source_system = 'sam' AND EXISTS (SELECT 1 FROM registry_suppressions x
				WHERE x.source_system = c.source_system AND x.external_ref IN (c.row_key, c.source_ref)))
		)
	)
FROM companies c JOIN entity_merge_links l USING (canonical_company_id)
JOIN source_records r ON r.id = l.source_record_id
WHERE l.status = 'active'
ORDER BY l.canonical_company_id, r.id`

// The link stores its canonical company, score, and rules, but no matched record ID.
// Only report a pair when one current member could have produced the saved decision.
func pilotMatchedLink(merged pilotLink, members []pilotLink) (pilotLink, bool) {
	var matched pilotLink
	for _, peer := range members {
		if peer.id == merged.id || peer.createdAt.After(merged.createdAt) {
			continue
		}
		score, reasons := resolver.Score(merged.facts, peer.facts)
		if score != merged.score || !slices.Equal(reasons, merged.reasons) {
			continue
		}
		if matched.id != "" {
			return pilotLink{}, false
		}
		matched = peer
	}
	return matched, matched.id != ""
}

func pilotMergeSample(ctx context.Context, pool *pgxpool.Pool, args []string, summary io.Writer, now func() time.Time) error {
	fs := newFlags("pilot merge-sample")
	n := fs.Int("n", 200, "maximum sample size")
	seed := fs.Int64("seed", now().UnixNano(), "random seed")
	path := fs.String("out", "", "output CSV file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || *n <= 0 || *path == "" {
		return errors.New("merge-sample requires --out FILE and a positive --n")
	}
	rng := rand.New(rand.NewPCG(uint64(*seed), 0))
	rows, err := pool.Query(ctx, pilotLinksQuery)
	if err != nil {
		return fmt.Errorf("query pilot merge links: %w", err)
	}
	defer rows.Close()

	var low, high pilotReservoir
	var unresolved, restricted int
	addCompany := func(members []pilotLink) {
		seen := make(map[[2]string]bool)
		for _, merged := range members {
			if merged.mode != "auto" || resolver.Classify(merged.score) != resolver.AutoMerge {
				continue
			}
			matched, ok := pilotMatchedLink(merged, members)
			if !ok {
				unresolved++
				continue
			}
			if merged.restricted || matched.restricted {
				restricted++
				continue
			}
			a, b := resolver.OrderedPair(merged.id, matched.id)
			key := [2]string{a, b}
			if seen[key] {
				continue
			}
			seen[key] = true
			pair := pilotPair{matched: matched, merged: merged}
			if merged.score < 0.90 {
				low.add(pair, *n, rng)
			} else {
				high.add(pair, *n, rng)
			}
		}
	}
	var previousCompany string
	var members []pilotLink
	for rows.Next() {
		var company string
		var link pilotLink
		if err := rows.Scan(&company, &link.id, &link.mode, &link.createdAt, &link.source, &link.ref,
			&link.facts, &link.city, &link.score, &link.reasons, &link.restricted); err != nil {
			return fmt.Errorf("scan pilot merge link: %w", err)
		}
		if company != previousCompany {
			addCompany(members)
			members = members[:0]
			previousCompany = company
		}
		members = append(members, link)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read pilot merge links: %w", err)
	}
	addCompany(members)

	rng.Shuffle(len(low.pairs), func(i, j int) { low.pairs[i], low.pairs[j] = low.pairs[j], low.pairs[i] })
	rng.Shuffle(len(high.pairs), func(i, j int) { high.pairs[i], high.pairs[j] = high.pairs[j], high.pairs[i] })
	// Reserve half the slots (rounded up) for scores below 0.90 and fill any shortfall from the other band.
	lowCount := min(len(low.pairs), max(*n/2+*n%2, *n-len(high.pairs)))
	highCount := min(len(high.pairs), *n-lowCount)
	pairs := append(low.pairs[:lowCount:lowCount], high.pairs[:highCount]...)
	rng.Shuffle(len(pairs), func(i, j int) { pairs[i], pairs[j] = pairs[j], pairs[i] })
	records := [][]string{{
		"matched_source", "matched_source_id", "matched_legal_name", "matched_principal", "matched_city", "matched_state",
		"merged_source", "merged_source_id", "merged_legal_name", "merged_principal", "merged_city", "merged_state",
		"score", "match_reasons", "label", "notes",
	}}
	for _, pair := range pairs {
		row := append(pair.matched.identity(), pair.merged.identity()...)
		row = append(row, strconv.FormatFloat(pair.merged.score, 'f', 3, 64), strings.Join(pair.merged.reasons, "; "), "", "")
		for i, value := range row {
			row[i] = export.SafeCell(value)
		}
		records = append(records, row)
	}
	if err := writePilotCSV(*path, nil, records); err != nil {
		return err
	}
	_, err = fmt.Fprintf(summary,
		"sampled=%d requested=%d below_0.90=%d available_below_0.90=%d seed=%d unresolved=%d restricted=%d; reconstructed pairs, target at least half below 0.90 when available\n",
		len(pairs), *n, lowCount, low.seen, *seed, unresolved, restricted)
	return err
}

func pilotNameRecall(ctx context.Context, pool *pgxpool.Pool, args []string, out, summary io.Writer) error {
	fs := newFlags("pilot name-recall")
	path := fs.String("in", "", "input CSV with a name column")
	stateFlag := fs.String("state", "", "optional two-letter state code")
	missesPath := fs.String("misses", "", "misses CSV file (default stdout)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || *path == "" {
		return errors.New("name-recall requires --in FILE")
	}
	state := strings.ToUpper(strings.TrimSpace(*stateFlag))
	if state != "" && (len(state) != 2 || state[0] < 'A' || state[0] > 'Z' || state[1] < 'A' || state[1] > 'Z') {
		return errors.New("--state must be a two-letter state code")
	}

	input, err := os.Open(*path)
	if err != nil {
		return fmt.Errorf("open names CSV: %w", err)
	}
	defer input.Close()
	buffered := bufio.NewReader(input)
	const bom = "\uFEFF"
	if prefix, _ := buffered.Peek(len(bom)); string(prefix) == bom {
		_, _ = buffered.Discard(len(bom))
	}
	reader := csv.NewReader(buffered)
	header, err := reader.Read()
	if err != nil {
		return fmt.Errorf("read names CSV header: %w", err)
	}
	nameColumn := -1
	for i, column := range header {
		if strings.EqualFold(strings.TrimSpace(column), "name") {
			if nameColumn >= 0 {
				return errors.New("names CSV must have exactly one name column")
			}
			nameColumn = i
		}
	}
	if nameColumn < 0 {
		return errors.New("names CSV requires a name column")
	}
	records, err := reader.ReadAll()
	if err != nil {
		return fmt.Errorf("read names CSV: %w", err)
	}
	normalized := make([]string, len(records))
	hitsByName := make(map[string]bool)
	var names []string
	for i, row := range records {
		name := resolver.NormalizeName(row[nameColumn])
		normalized[i] = name
		if _, added := hitsByName[name]; name != "" && !added {
			hitsByName[name] = false
			names = append(names, name)
		}
	}

	if len(names) > 0 {
		// The registry loader writes names with resolver.NormalizeName, including aliases.
		rows, err := pool.Query(ctx, `SELECT candidate.name FROM unnest($1::text[]) AS candidate(name)
			WHERE EXISTS (SELECT 1 FROM registry_entities e WHERE e.names @> ARRAY[candidate.name]
				AND ($2 = '' OR e.state = $2 OR e.eval_state = $2))`, names, state)
		if err != nil {
			return fmt.Errorf("query pilot registry names: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				return fmt.Errorf("scan pilot registry name: %w", err)
			}
			hitsByName[name] = true
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("read pilot registry names: %w", err)
		}
	}

	misses := [][]string{header}
	hits := 0
	for i, row := range records {
		if hitsByName[normalized[i]] {
			hits++
		} else {
			misses = append(misses, row)
		}
	}
	if err := writePilotCSV(*missesPath, out, misses); err != nil {
		return err
	}
	if len(records) == 0 {
		_, err = fmt.Fprintln(summary, "hits=0 total=0 recall=n/a")
	} else {
		_, err = fmt.Fprintf(summary, "hits=%d total=%d recall=%.2f%%\n", hits, len(records), 100*float64(hits)/float64(len(records)))
	}
	return err
}

func writePilotCSV(path string, out io.Writer, records [][]string) (err error) {
	if path != "" {
		file, openErr := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if openErr != nil {
			return fmt.Errorf("create pilot CSV: %w", openErr)
		}
		defer func() {
			if closeErr := file.Close(); closeErr != nil {
				err = errors.Join(err, fmt.Errorf("close pilot CSV: %w", closeErr))
			}
			if err != nil {
				if removeErr := os.Remove(path); removeErr != nil {
					err = errors.Join(err, fmt.Errorf("remove partial pilot CSV: %w", removeErr))
				}
			}
		}()
		out = file
	}
	if err := csv.NewWriter(out).WriteAll(records); err != nil {
		return fmt.Errorf("write pilot CSV: %w", err)
	}
	return nil
}
