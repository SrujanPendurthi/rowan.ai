package registry

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"rowan.ai/rowan/services/core/internal/db"
	"rowan.ai/rowan/services/core/internal/evaluate"
	"rowan.ai/rowan/services/core/internal/proxy"
	"rowan.ai/rowan/services/core/internal/quality"
)

const (
	MaxSearchLimit = 100
	searchTimeout  = 5 * time.Second
)

var (
	ErrInvalidSearch        = errors.New("invalid registry search")
	ErrSearchBuyBoxNotFound = errors.New("registry search buy box not found")
	ErrSearchTimeout        = errors.New("registry search timed out")
	cityStateSuffix         = regexp.MustCompile(`,[[:space:]\p{Zs}]*[A-Za-z]{2}$`)
)

type SearchParams struct {
	WorkspaceID, BuyBoxID string
	Sources, LicenseTypes []string
	City                  string
	ProxyOnly             bool
	Limit                 int // zero defaults to 50
	Cursor                string
	Now                   time.Time
}

type SearchPage struct {
	BuyBoxID   string            `json:"buy_box_id"`
	FilteredBy []string          `json:"filtered_by"`
	Unverified []string          `json:"unverified"`
	Candidates []SearchCandidate `json:"candidates"`
	NextCursor *string           `json:"next_cursor"`
}

type LicenseTypeCount struct {
	LicenseType string `json:"license_type"`
	Count       int64  `json:"count"`
}

func ListLicenseTypes(ctx context.Context, pool *pgxpool.Pool) ([]LicenseTypeCount, error) {
	ctx, cancel := context.WithTimeout(ctx, searchTimeout)
	defer cancel()

	rows, err := pool.Query(ctx, `SELECT license_type, count(*) FROM registry_entities
		WHERE license_type ~ '[^[:space:]]' GROUP BY license_type ORDER BY license_type`)
	if err != nil {
		return nil, fmt.Errorf("query registry license types: %w", err)
	}
	counts, err := pgx.AppendRows([]LicenseTypeCount{}, rows, pgx.RowToStructByPos[LicenseTypeCount])
	if err != nil {
		return nil, fmt.Errorf("read registry license types: %w", err)
	}
	return counts, nil
}

// SearchCandidate and SearchCriterion allowlist the public response fields.
type SearchCandidate struct {
	RegistryID         string            `json:"registry_id"`
	Name               string            `json:"name"`
	City               string            `json:"city"`
	State              string            `json:"state"`
	SourceSystem       string            `json:"source_system"`
	LicenseType        string            `json:"license_type"`
	IndividualLicensee bool              `json:"individual_licensee"`
	DataQualityStatus  quality.Status    `json:"data_quality_status"`
	ProxyFlag          string            `json:"proxy_flag"`
	ProxyLabel         string            `json:"proxy_label"`
	AlreadyEnriched    bool              `json:"already_enriched"`
	Fit                string            `json:"fit"`
	Criteria           []SearchCriterion `json:"criteria"`
}

type SearchCriterion struct {
	Criterion         string         `json:"criterion"`
	Status            string         `json:"status"`
	DataQualityStatus quality.Status `json:"data_quality_status"`
}

type searchCursor struct {
	Scope [32]byte
	Name  string
	ID    string
}

func (p *SearchParams) normalize() error {
	switch {
	case p.Limit < 0 || p.Limit > MaxSearchLimit:
		return fmt.Errorf("limit must be between 1 and %d: %w", MaxSearchLimit, ErrInvalidSearch)
	case len(p.Sources) > 3:
		return fmt.Errorf("at most three sources are allowed: %w", ErrInvalidSearch)
	case len(p.LicenseTypes) > 50:
		return fmt.Errorf("at most 50 license types are allowed: %w", ErrInvalidSearch)
	case utf8.RuneCountInString(p.City) > 100 || strings.ContainsRune(p.City, 0):
		return fmt.Errorf("city must contain at most 100 characters and no NUL: %w", ErrInvalidSearch)
	case len(p.Cursor) > 4096:
		return fmt.Errorf("invalid cursor: %w", ErrInvalidSearch)
	}
	for _, source := range p.Sources {
		if _, ok := registryTables[source]; !ok {
			return fmt.Errorf("unknown registry source: %w", ErrInvalidSearch)
		}
	}
	if len(p.Sources) == 0 {
		p.Sources = []string{"fl_dbpr", "sam"}
	} else {
		p.Sources = slices.Clone(p.Sources)
		slices.Sort(p.Sources)
		p.Sources = slices.Compact(p.Sources)
	}
	p.LicenseTypes = append([]string{}, p.LicenseTypes...)
	for i, license := range p.LicenseTypes {
		license = strings.TrimSpace(license)
		if license == "" || len(license) > 64 || strings.ContainsRune(license, 0) {
			return fmt.Errorf("invalid license type: %w", ErrInvalidSearch)
		}
		p.LicenseTypes[i] = license
	}
	slices.Sort(p.LicenseTypes)
	p.LicenseTypes = slices.Compact(p.LicenseTypes)
	p.City = strings.TrimSpace(cityStateSuffix.ReplaceAllString(strings.TrimSpace(p.City), ""))
	if p.Limit == 0 {
		p.Limit = 50
	}
	if p.Now.IsZero() {
		p.Now = time.Now()
	}
	return nil
}

func (p SearchParams) cursor(criteria evaluate.Criteria) (searchCursor, error) {
	// Only the query identity goes into the scope. Page size and request time can change.
	p.Cursor, p.Limit, p.Now = "", 0, time.Time{}
	key, err := json.Marshal(struct {
		SearchParams
		Criteria evaluate.Criteria
	}{p, criteria})
	if err != nil {
		return searchCursor{}, fmt.Errorf("encode search scope: %w", err)
	}
	return searchCursor{Scope: sha256.Sum256(key)}, nil
}

func (c *searchCursor) decode(encoded string) error {
	if encoded == "" {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	var parsed searchCursor
	var id pgtype.UUID
	if err != nil || json.Unmarshal(raw, &parsed) != nil || parsed.Scope != c.Scope ||
		id.Scan(parsed.ID) != nil || !id.Valid || id.String() != parsed.ID ||
		parsed.Name == "" || strings.ContainsRune(parsed.Name, 0) {
		return fmt.Errorf("invalid cursor for this search: %w", ErrInvalidSearch)
	}
	*c = parsed
	return nil
}

// Search reads a Buy-Box and registry page from one workspace-scoped read-only snapshot.
func Search(ctx context.Context, pool *pgxpool.Pool, p SearchParams) (SearchPage, error) {
	if err := p.normalize(); err != nil {
		return SearchPage{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, searchTimeout)
	defer cancel()

	page := SearchPage{BuyBoxID: p.BuyBoxID, Candidates: []SearchCandidate{}, FilteredBy: []string{}, Unverified: []string{}}
	err := db.InTx(ctx, pool, func(tx pgx.Tx) error {
		if err := configureSearchTx(ctx, tx); err != nil {
			return err
		}
		var raw json.RawMessage
		err := tx.QueryRow(ctx, "SELECT criteria FROM buy_boxes WHERE id=$1 AND workspace_id=$2",
			p.BuyBoxID, p.WorkspaceID).Scan(&raw)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrSearchBuyBoxNotFound
		}
		if err != nil {
			return fmt.Errorf("load discovery buy box: %w", err)
		}
		criteria, err := evaluate.ParseCriteria(raw)
		if err != nil {
			return fmt.Errorf("parse stored discovery criteria: %w", err)
		}
		cursor, err := p.cursor(criteria)
		if err != nil {
			return err
		}
		if err := cursor.decode(p.Cursor); err != nil {
			return err
		}
		return searchPage(ctx, tx, p, criteria, cursor, &page)
	})
	if err == nil {
		return page, nil
	}
	var pgErr *pgconn.PgError
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) ||
		(errors.As(err, &pgErr) && pgErr.Code == "57014") {
		return SearchPage{}, fmt.Errorf("%w: %w", ErrSearchTimeout, err)
	}
	return SearchPage{}, fmt.Errorf("registry search: %w", err)
}

func configureSearchTx(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ, READ ONLY"); err != nil {
		return err
	}
	// Keep a tighter connection-level timeout if one is configured. The
	// pg_settings value for statement_timeout is in milliseconds.
	// Custom plans let PostgreSQL use the city index for a bound city filter.
	_, err := tx.Exec(ctx, `SELECT set_config('statement_timeout',
		LEAST(COALESCE(NULLIF(setting::int, 0), $1::int), $1)::text, true),
		set_config('plan_cache_mode', 'force_custom_plan', true)
		FROM pg_settings WHERE name = 'statement_timeout'`, int32(searchTimeout.Milliseconds()))
	return err
}

type searchRow struct {
	SearchCandidate
	entity   []byte
	file     string
	loadedAt time.Time
}

func searchPage(ctx context.Context, tx pgx.Tx, p SearchParams, criteria evaluate.Criteria, cursor searchCursor, page *SearchPage) error {
	start, end := proxy.Window(p.Now)
	// PostgreSQL timestamps have microsecond resolution. Round inward to preserve
	// Analyze's inclusive window even when Now has sub-microsecond precision.
	if rounded := start.Truncate(time.Microsecond); rounded.Before(start) {
		start = rounded.Add(time.Microsecond)
	}
	end = end.Truncate(time.Microsecond)
	unverified := map[string]bool{}
	active := evaluate.Evaluate(criteria, nil).Criteria
	for _, c := range active {
		switch c.Criterion {
		case "states_in", "exclude_states":
			page.FilteredBy = append(page.FilteredBy, c.Criterion)
		case "naics_in", "exclude_naics":
			if slices.Contains(p.Sources, "sam") {
				page.FilteredBy = append(page.FilteredBy, c.Criterion)
			} else {
				unverified[c.Criterion] = true
			}
		default:
			unverified[c.Criterion] = true
		}
	}

	for {
		found, err := queryCandidates(ctx, tx, p, criteria, cursor, start, end)
		if err != nil {
			return err
		}
		for _, row := range found {
			var e Entity
			if err := json.Unmarshal(row.entity, &e); err != nil {
				return fmt.Errorf("decode discovery candidate %s: %w", row.RegistryID, err)
			}
			result := evaluate.Evaluate(criteria, citations(row.SourceSystem, row.file, row.loadedAt, e))
			if result.Fit == evaluate.FitFail {
				continue
			}
			if len(page.Candidates) == p.Limit {
				last := page.Candidates[len(page.Candidates)-1]
				cursor.Name, cursor.ID = last.Name, last.RegistryID
				raw, err := json.Marshal(cursor)
				if err != nil {
					return fmt.Errorf("encode search cursor: %w", err)
				}
				next := base64.RawURLEncoding.EncodeToString(raw)
				page.NextCursor = &next
				break
			}
			candidate := row.SearchCandidate
			candidate.IndividualLicensee = IsIndividualLicensee(row.SourceSystem, e.Facts)
			candidate.DataQualityStatus = quality.VerifiedFiling
			candidate.Fit = result.Fit
			candidate.Criteria = make([]SearchCriterion, 0, len(result.Criteria))
			for _, c := range result.Criteria {
				if c.Status == evaluate.StatusUnverified {
					unverified[c.Criterion] = true
				}
				candidate.Criteria = append(candidate.Criteria, SearchCriterion{c.Criterion, c.Status, c.DataQualityStatus})
			}
			page.Candidates = append(page.Candidates, candidate)
		}
		if page.NextCursor != nil || len(found) <= p.Limit {
			break
		}
		// SQL filters only states it can prove. If the evaluator filtered legacy
		// state values, keep reading within the deadline to fill the page.
		last := found[len(found)-1]
		cursor.Name, cursor.ID = last.Name, last.RegistryID
	}
	for _, c := range active {
		if unverified[c.Criterion] {
			page.Unverified = append(page.Unverified, c.Criterion)
		}
	}
	return setCandidateFlags(ctx, tx, page.Candidates, p.WorkspaceID, start, end)
}

func queryCandidates(ctx context.Context, tx pgx.Tx, p SearchParams, criteria evaluate.Criteria, cursor searchCursor, start, end time.Time) ([]searchRow, error) {
	query, args := candidateQuery(p, criteria, cursor, start, end)
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query candidates: %w", err)
	}
	found, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (searchRow, error) {
		var r searchRow
		err := row.Scan(&r.RegistryID, &r.Name, &r.City, &r.State, &r.SourceSystem, &r.LicenseType,
			&r.entity, &r.file, &r.loadedAt)
		return r, err
	})
	if err != nil {
		return nil, fmt.Errorf("read candidates: %w", err)
	}
	return found, nil
}

// Use the public legal name for tentative proxy matches. The registry's names
// array also contains DBPR principals, which are not company name evidence.
const sameLegalName = `lower(btrim(e.legal_name)) = lower(btrim(other.legal_name))`
const samePublicName = `e.state = other.state AND other.state ~ '[^[:space:]]' AND ` + sameLegalName

func candidateQuery(p SearchParams, criteria evaluate.Criteria, cursor searchCursor, start, end time.Time) (string, []any) {
	args := []any{p.Sources, p.LicenseTypes, p.City, p.Limit + 1}
	filter := `e.source_system = ANY($1::text[])
		AND (cardinality($2::text[]) = 0 OR e.license_type = ANY($2))
		AND ($3::text = '' OR lower(btrim(e.city)) = lower($3))`
	if cursor.ID != "" {
		args = append(args, cursor.Name, cursor.ID)
		filter += ` AND (e.legal_name, e.public_id) > ($5::text, $6::uuid)`
	}

	excludedStates := make([]string, len(criteria.ExcludeStates))
	for i, value := range criteria.ExcludeStates {
		excludedStates[i] = strings.ToUpper(strings.TrimSpace(value))
	}
	if len(criteria.StatesIn) == 0 && len(excludedStates) > 0 {
		args = append(args, excludedStates)
		filter += fmt.Sprintf(" AND (e.eval_state IS NULL OR e.eval_state <> ALL($%d::text[]))", len(args))
	}
	for _, check := range []struct {
		values  []string
		exclude bool
	}{
		{criteria.NAICSIn, false},
		{criteria.ExcludeNAICS, true},
	} {
		if len(check.values) == 0 {
			continue
		}
		args = append(args, check.values)
		pass := fmt.Sprintf(`EXISTS (SELECT 1 FROM unnest($%d::text[]) AS codes(prefix) WHERE starts_with(e.naics, prefix))`, len(args))
		if check.exclude {
			pass = "NOT (" + pass + ")"
		}
		filter += " AND (e.naics IS NULL OR " + pass + ")"
	}

	var with, join string
	if p.ProxyOnly {
		args = append(args, start, end)
		with = fmt.Sprintf(`WITH signal_refs AS MATERIALIZED (
			SELECT DISTINCT source_system, external_ref FROM registry_signals WHERE observed_at BETWEEN $%d AND $%d
		), signal_entities AS MATERIALIZED (
			SELECT e.public_id, e.state, e.legal_name FROM signal_refs s
			JOIN registry_entities e USING (source_system, external_ref)
		), proxy_candidates AS (
			SELECT public_id FROM signal_entities
			UNION
			SELECT e.public_id FROM signal_entities other JOIN registry_entities e ON `+samePublicName+`
		) `, len(args)-1, len(args))
		join = " JOIN proxy_candidates USING (public_id)"
	}

	const columns = `e.public_id, e.legal_name, e.city, e.state, e.source_system,
		e.license_type, e.entity, e.file_name, e.loaded_at`
	const order = " ORDER BY e.legal_name, e.public_id LIMIT $4"
	from := " FROM registry_entities e" + join + " WHERE " + filter
	if len(criteria.StatesIn) > 0 {
		// Each branch can read its page in index order. The global top N can
		// use at most N rows from each branch, including the unprojected rows.
		branch := "(SELECT " + columns + from + " AND "
		scans := []string{branch + "e.eval_state IS NULL" + order + ")"}
		skip := make(map[string]bool, len(excludedStates))
		for _, state := range excludedStates {
			skip[state] = true
		}
		for _, value := range criteria.StatesIn {
			state := strings.ToUpper(strings.TrimSpace(value))
			if len(state) != 2 || state[0] < 'A' || state[0] > 'Z' || state[1] < 'A' || state[1] > 'Z' || skip[state] {
				continue
			}
			skip[state] = true
			args = append(args, state)
			scans = append(scans, branch+fmt.Sprintf("e.eval_state = $%d::text", len(args))+order+")")
		}
		from = " FROM (" + strings.Join(scans, " UNION ALL ") + ") e"
	}
	return with + `SELECT e.public_id::text, e.legal_name, COALESCE(e.city,''), e.state, e.source_system,
		COALESCE(e.license_type,''), e.entity, e.file_name, e.loaded_at` + from + order, args
}

const candidateFlagsQuery = `SELECT e.public_id::text,
		CASE WHEN EXISTS (
			SELECT 1 FROM registry_signals s WHERE (s.source_system, s.external_ref) = (e.source_system, e.external_ref)
			AND s.observed_at BETWEEN $2 AND $3
		) THEN 'own_record' WHEN EXISTS (
			SELECT 1 FROM registry_entities other JOIN registry_signals s USING (source_system, external_ref)
			WHERE ` + samePublicName + ` AND s.observed_at BETWEEN $2 AND $3
		) THEN 'name_match' ELSE 'none' END,
		EXISTS (SELECT 1 FROM source_records r WHERE r.workspace_id=$4
			AND (r.source_system, r.external_ref) = (e.source_system, e.external_ref))
		FROM unnest($1::text[]) AS page(id) JOIN registry_entities e ON e.public_id = page.id::uuid`

func setCandidateFlags(ctx context.Context, tx pgx.Tx, candidates []SearchCandidate, workspaceID string, start, end time.Time) error {
	if len(candidates) == 0 {
		return nil
	}
	ids := make([]string, len(candidates))
	byID := make(map[string]*SearchCandidate, len(candidates))
	for i := range candidates {
		ids[i] = candidates[i].RegistryID
		byID[ids[i]] = &candidates[i]
	}
	rows, err := tx.Query(ctx, candidateFlagsQuery, ids, start, end, workspaceID)
	if err != nil {
		return fmt.Errorf("query candidate flags: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, flag string
		var enriched bool
		if err := rows.Scan(&id, &flag, &enriched); err != nil {
			return fmt.Errorf("scan candidate flags: %w", err)
		}
		candidate := byID[id]
		candidate.AlreadyEnriched = enriched
		candidate.ProxyFlag = flag
		candidate.ProxyLabel = proxy.LabelNone
		if flag != "none" {
			candidate.ProxyLabel = proxy.LabelPostSaleProxy
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read candidate flags: %w", err)
	}
	return nil
}
