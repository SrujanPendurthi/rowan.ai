// Package enrich quotes and runs metered enrichment lookups against the credit ledger.
package enrich

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/time/rate"

	"rowan.ai/rowan/services/core/internal/db"
	"rowan.ai/rowan/services/core/internal/ledger"
	"rowan.ai/rowan/services/core/internal/resolver"
)

var (
	ErrInvalidRequest = errors.New("invalid enrichment request")
	// ErrRunInProgress means another call with the same idempotency key has not finished.
	ErrRunInProgress = errors.New("enrichment run in progress")
	// ErrWorkspaceBusy means another enrichment run holds the workspace lease.
	ErrWorkspaceBusy = errors.New("workspace enrichment is busy")
	// ErrTooManyCandidates is an ErrInvalidRequest: one request may not exceed MaxCandidates distinct refs.
	ErrTooManyCandidates = fmt.Errorf("too many candidates (max %d): %w", MaxCandidates, ErrInvalidRequest)
)

// MaxCandidates caps distinct candidate refs per Quote or Run so one request stays inside runTimeout.
const MaxCandidates = 500

const (
	runTimeout         = 10 * time.Minute
	storeLookupTimeout = 30 * time.Second
	settleTimeout      = 2 * time.Minute
	cleanupTimeout     = 5 * time.Second
)

type Candidate struct {
	Ref, LegalName, State string
	IDs                   map[string]string
}

// Provider looks up one candidate. An empty slice with nil error is a zero-hit.
type Provider interface {
	Name() string
	Lookup(ctx context.Context, c Candidate) ([]resolver.SourceRecordInput, error)
}

type Quote struct {
	CandidateCount, AlreadyEnriched, Billable int
	CreditsRequired, CreditsAvailable         int64
	Shortfall, OverageEstimateCents           int64
}

type Service struct {
	Pool     *pgxpool.Pool
	Provider Provider
	// Limiter is nil for unlimited lookups. Set it for outside services.
	Limiter  *rate.Limiter
	CacheTTL time.Duration
	Now      func() time.Time

	storeTimeout time.Duration // zero uses storeLookupTimeout
}

type RunResult struct {
	RunID         string `json:"run_id"`
	ReservationID string `json:"reservation_id"`
	Hits          int    `json:"hits"`
	ZeroHits      int    `json:"zero_hits"`
	Failed        int    `json:"failed"`
	Cached        int    `json:"cached"`
	// Unprocessed counts candidates never attempted because the run stopped early.
	// Hits+ZeroHits+Failed+Cached+Unprocessed always equals the deduped candidate count.
	Unprocessed int `json:"unprocessed"`
	// Status is "completed", "partial" (stopped early), or "failed" (every lookup failed).
	Status           string   `json:"status"`
	CreditsCommitted int64    `json:"credits_committed"`
	CreditsRefunded  int64    `json:"credits_refunded"`
	Companies        []string `json:"companies"`
}

func decodeRunResult(raw []byte) (RunResult, error) {
	var res RunResult
	err := json.Unmarshal(raw, &res)
	return res, err
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// classify maps malformed-UUID input to ErrInvalidRequest.
func classify(op string, err error) error {
	var pgErr *pgconn.PgError
	if errors.Is(err, pgx.ErrNoRows) || (errors.As(err, &pgErr) && pgErr.Code == "22P02") {
		return fmt.Errorf("enrich: %s: %w: %w", op, ErrInvalidRequest, err)
	}
	return fmt.Errorf("enrich: %s: %w", op, err)
}

// dedupe keeps the first candidate per Ref and rejects empty refs.
func dedupe(cs []Candidate) ([]Candidate, error) {
	seen := make(map[string]bool, len(cs))
	out := make([]Candidate, 0, len(cs))
	for _, c := range cs {
		if c.Ref == "" {
			return nil, fmt.Errorf("enrich: empty candidate ref: %w", ErrInvalidRequest)
		}
		if !seen[c.Ref] {
			seen[c.Ref] = true
			out = append(out, c)
		}
	}
	if len(out) > MaxCandidates {
		return nil, fmt.Errorf("enrich: %d candidates: %w", len(out), ErrTooManyCandidates)
	}
	return out, nil
}

func (s *Service) tier(ctx context.Context, workspaceID string) (ledger.Tier, error) {
	var tier ledger.Tier
	if err := s.Pool.QueryRow(ctx, `SELECT tier FROM workspaces WHERE id=$1`, workspaceID).Scan(&tier); err != nil {
		return "", classify("workspace", err)
	}
	return tier, nil
}

// Quote is read-only: it never writes credit tables, cache, or runs.
func (s *Service) Quote(ctx context.Context, workspaceID string, cs []Candidate) (Quote, error) {
	cs, err := dedupe(cs)
	if err != nil {
		return Quote{}, err
	}
	tier, err := s.tier(ctx, workspaceID)
	if err != nil {
		return Quote{}, err
	}
	now := s.now()
	cached, err := s.freshCache(ctx, cacheKeys(workspaceID, cs), now)
	if err != nil {
		return Quote{}, err
	}
	billable, already := 0, 0
	for _, g := range groupByIdentity(workspaceID, cs) {
		if _, ok := cached[g.key]; ok {
			already += g.n
		} else {
			billable++
		}
	}
	available, err := ledger.Available(ctx, s.Pool, workspaceID, now)
	if err != nil {
		return Quote{}, err
	}
	_, _, overage := ledger.TierSpec(tier)
	q := Quote{CandidateCount: len(cs), AlreadyEnriched: already, Billable: billable, CreditsAvailable: available}
	q.CreditsRequired = int64(q.Billable)
	q.Shortfall = max(0, q.CreditsRequired-available)
	q.OverageEstimateCents = q.Shortfall * overage
	return q, nil
}

// abandonedAfter bounds a crashed run's lease and matches the ledger.ReleaseStale window.
// Keep runTimeout + storeLookupTimeout + settleTimeout and cleanup below it.
const abandonedAfter = 15 * time.Minute

// claimNewRun creates the run and acquires its lease in one short transaction.
// PostgreSQL's transaction clock stamps both the run's created_at and the lease's expiry.
// A run ID on commit error lets the caller clean up a claim with an unknown commit outcome.
func (s *Service) claimNewRun(ctx context.Context, workspaceID, idemKey, buyBoxID string, count int, hash []byte) (string, error) {
	var runID string
	err := db.InTx(ctx, s.Pool, func(tx pgx.Tx) error {
		var id string
		if err := tx.QueryRow(ctx, `INSERT INTO enrichment_runs(workspace_id,idempotency_key,buy_box_id,candidate_count,status,request_hash)
			VALUES ($1,$2,NULLIF($3,'')::uuid,$4,'running',$5)
			ON CONFLICT (workspace_id, idempotency_key) DO NOTHING RETURNING id::text`,
			workspaceID, idemKey, buyBoxID, count, hash).Scan(&id); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, `INSERT INTO enrichment_leases(workspace_id,run_id,expires_at)
			VALUES ($1,$2,now()+make_interval(secs => $3))
			ON CONFLICT (workspace_id) DO UPDATE SET run_id=EXCLUDED.run_id, expires_at=EXCLUDED.expires_at
			WHERE enrichment_leases.expires_at < now()
			RETURNING run_id::text`, workspaceID, id, abandonedAfter.Seconds()).Scan(&runID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrWorkspaceBusy
		}
		return err
	})
	return runID, err
}

// claimRun claims a new run and its lease. An existing key is handled without acquiring a lease.
func (s *Service) claimRun(ctx context.Context, workspaceID, idemKey, buyBoxID string, cs []Candidate) (string, *RunResult, error) {
	hash := requestHash(buyBoxID, cs)
	for range 3 {
		id, err := s.claimNewRun(ctx, workspaceID, idemKey, buyBoxID, len(cs), hash)
		if err == nil {
			return id, nil, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return id, nil, classify("claim run", err)
		}
		var existing int
		var raw, storedHash []byte
		var runID, reservationID string
		var abandoned bool
		err = s.Pool.QueryRow(ctx, `SELECT id::text, candidate_count, request_hash, result, COALESCE(reservation_id::text,''),
			created_at < now() - make_interval(secs => $3)
			FROM enrichment_runs WHERE workspace_id=$1 AND idempotency_key=$2`,
			workspaceID, idemKey, abandonedAfter.Seconds()).Scan(&runID, &existing, &storedHash, &raw, &reservationID, &abandoned)
		if errors.Is(err, pgx.ErrNoRows) {
			continue // the run row disappeared between claim and read
		}
		if err != nil {
			return "", nil, fmt.Errorf("enrich: load run: %w", err)
		}
		if existing != len(cs) || (storedHash != nil && !bytes.Equal(storedHash, hash)) {
			return "", nil, fmt.Errorf("enrich: run key reused with different request: %w", ledger.ErrIdempotencyConflict)
		}
		if raw == nil {
			if !abandoned {
				return "", nil, ErrRunInProgress
			}
			defer s.releaseLease(ctx, workspaceID, runID)
			res, err := s.recoverAbandoned(ctx, runID, reservationID)
			if err != nil {
				return "", nil, err
			}
			return "", &res, nil
		}
		stored, err := decodeRunResult(raw)
		if err != nil {
			return "", nil, fmt.Errorf("enrich: decode stored run: %w", err)
		}
		return "", &stored, nil
	}
	return "", nil, ErrRunInProgress
}

// releaseLease attempts cleanup even when the run's context has expired.
func (s *Service) releaseLease(ctx context.Context, workspaceID, runID string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	if _, err := s.Pool.Exec(ctx, `DELETE FROM enrichment_leases WHERE workspace_id=$1 AND run_id=$2`, workspaceID, runID); err != nil {
		slog.Error("release enrichment lease", "workspace_id", workspaceID, "run_id", runID, "err", err)
	}
}

// recoverAbandoned refunds a dead run's reservation and finalizes its row as failed.
func (s *Service) recoverAbandoned(ctx context.Context, runID, reservationID string) (RunResult, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
	defer cancel()
	res := RunResult{RunID: runID, ReservationID: reservationID, Companies: []string{}, Status: "failed"}
	if reservationID != "" {
		_, err := ledger.Settle(ctx, s.Pool, reservationID, 0, s.now())
		if err != nil && !errors.Is(err, ledger.ErrIdempotencyConflict) {
			return RunResult{}, fmt.Errorf("enrich: refund abandoned run: %w", err)
		}
		// Conflict means the reservation was already committed: report what was charged.
		var amount, committed int64
		if err := s.Pool.QueryRow(ctx, `SELECT amount, committed_amount FROM credit_reservations WHERE id=$1`, reservationID).Scan(&amount, &committed); err != nil {
			return RunResult{}, fmt.Errorf("enrich: load abandoned reservation: %w", err)
		}
		res.CreditsCommitted, res.CreditsRefunded = committed, amount-committed
	}
	raw, err := json.Marshal(res)
	if err != nil {
		return RunResult{}, fmt.Errorf("enrich: marshal result: %w", err)
	}
	tag, err := s.Pool.Exec(ctx, `UPDATE enrichment_runs SET status='failed', result=$2, finished_at=$3 WHERE id=$1 AND result IS NULL`,
		runID, raw, s.now())
	if err != nil {
		return RunResult{}, fmt.Errorf("enrich: finalize abandoned run: %w", err)
	}
	if tag.RowsAffected() == 0 {
		if err := s.Pool.QueryRow(ctx, `SELECT result FROM enrichment_runs WHERE id=$1`, runID).Scan(&raw); err != nil {
			return RunResult{}, fmt.Errorf("enrich: load finalized run: %w", err)
		}
		return decodeRunResult(raw)
	}
	return res, nil
}

// dropRun deletes a run row that never reserved credits.
func (s *Service) dropRun(ctx context.Context, runID string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	if _, err := s.Pool.Exec(ctx, `DELETE FROM enrichment_runs WHERE id=$1 AND reservation_id IS NULL`, runID); err != nil {
		return fmt.Errorf("enrich: drop run: %w", err)
	}
	return nil
}

// Run reserves one credit per uncached distinct lookup and charges hits that add uncovered companies.
// Reusing idemKey replays the stored result without calling the provider or the ledger.
func (s *Service) Run(ctx context.Context, workspaceID, apiKeyID, idemKey, buyBoxID string, cs []Candidate) (RunResult, error) {
	if idemKey == "" {
		return RunResult{}, fmt.Errorf("enrich: idempotency key required: %w", ErrInvalidRequest)
	}
	cs, err := dedupe(cs)
	if err != nil {
		return RunResult{}, err
	}
	if _, err := s.tier(ctx, workspaceID); err != nil {
		return RunResult{}, err
	}
	if buyBoxID != "" {
		var ok bool
		err := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM buy_boxes WHERE id=$1 AND workspace_id=$2)`, buyBoxID, workspaceID).Scan(&ok)
		if err != nil {
			return RunResult{}, classify("buy box", err)
		}
		if !ok {
			return RunResult{}, fmt.Errorf("enrich: buy box not in workspace: %w", ErrInvalidRequest)
		}
	}
	// Keep the caller's lookup deadline (including time spent in the API before Run).
	// A disconnected client can replay the key, so a disconnect alone does not stop the run.
	deadline := time.Now().Add(runTimeout)
	if callerDeadline, ok := ctx.Deadline(); ok && callerDeadline.Before(deadline) {
		deadline = callerDeadline
	}
	ctx, cancel := context.WithDeadline(context.WithoutCancel(ctx), deadline)
	defer cancel()
	runID, stored, err := s.claimRun(ctx, workspaceID, idemKey, buyBoxID, cs)
	if runID != "" {
		defer s.releaseLease(ctx, workspaceID, runID)
	}
	if err != nil {
		if runID != "" {
			err = errors.Join(err, s.dropRun(ctx, runID))
		}
		return RunResult{}, err
	}
	if stored != nil {
		return *stored, nil
	}
	return s.execute(ctx, deadline, workspaceID, apiKeyID, idemKey, runID, cs)
}

// group is one distinct lookup: the first candidate plus how many refs share its identity.
type group struct {
	key string
	c   Candidate
	n   int
}

// groupByIdentity collapses candidates with the same cacheKey into one lookup.
func groupByIdentity(workspaceID string, cs []Candidate) []group {
	idx := map[string]int{}
	var out []group
	for _, c := range cs {
		k := cacheKey(workspaceID, c)
		if i, ok := idx[k]; ok {
			out[i].n++
			continue
		}
		idx[k] = len(out)
		out = append(out, group{key: k, c: c, n: 1})
	}
	return out
}

func (s *Service) execute(ctx context.Context, lookupDeadline time.Time, workspaceID, apiKeyID, idemKey, runID string, cs []Candidate) (RunResult, error) {
	now := s.now()
	groups := groupByIdentity(workspaceID, cs)
	keys := make([]string, len(groups))
	for i, g := range groups {
		keys[i] = g.key
	}
	cached, err := s.freshCache(ctx, keys, now)
	if err != nil {
		return RunResult{}, errors.Join(err, s.dropRun(ctx, runID))
	}
	var billable, hitCached []group
	res := RunResult{RunID: runID, Companies: []string{}}
	for _, g := range groups {
		row, ok := cached[g.key]
		switch {
		case !ok:
			billable = append(billable, g)
		case row.zeroHit:
			res.Cached += g.n
		default:
			hitCached = append(hitCached, g)
		}
	}
	if len(billable) > 0 {
		r, err := ledger.Reserve(ctx, s.Pool, ledger.ReserveRequest{WorkspaceID: workspaceID, APIKeyID: apiKeyID,
			IdempotencyKey: idemKey, Amount: int64(len(billable))}, now)
		if err == nil && r.Status != "reserved" {
			err = fmt.Errorf("enrich: reservation for key already settled: %w", ledger.ErrIdempotencyConflict)
		}
		if err != nil {
			return RunResult{}, errors.Join(err, s.dropRun(ctx, runID))
		}
		res.ReservationID = r.ID
		// Persist the link at once so a crash leaves a recoverable row.
		if _, err := s.Pool.Exec(ctx, `UPDATE enrichment_runs SET reservation_id=$2 WHERE id=$1`, runID, r.ID); err != nil {
			settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
			defer cancel()
			_, refundErr := ledger.Settle(settleCtx, s.Pool, r.ID, 0, now)
			return RunResult{}, errors.Join(fmt.Errorf("enrich: link reservation: %w", err), refundErr, s.dropRun(ctx, runID))
		}
	}
	companies := map[string]struct{}{}
	add := func(results []resolver.ResolveResult) {
		for _, result := range results {
			companies[result.CanonicalID] = struct{}{}
		}
	}
	var runErr error
	// Lookup-level counters drive settlement and status; res counters are per ref.
	var used int64
	lookupFailed, cachedHits := 0, 0
	for _, g := range hitCached {
		if runErr = ctx.Err(); runErr != nil {
			break
		}
		results, err := s.resolveCached(ctx, workspaceID, cached[g.key].payload, now)
		if err != nil {
			res.Failed += g.n
			continue
		}
		add(results)
		res.Cached += g.n
		cachedHits++
	}
	// Pending charges cover each record's current company until settlement.
	chargedRecords := map[string]struct{}{}
	storeBudget := s.storeTimeout
	if storeBudget == 0 {
		storeBudget = storeLookupTimeout
	}
	for _, g := range billable {
		if runErr != nil {
			break
		}
		if runErr = ctx.Err(); runErr != nil {
			break
		}
		if s.Limiter != nil {
			if err := s.Limiter.Wait(ctx); err != nil {
				runErr = err
				break
			}
		}
		recs, err := s.Provider.Lookup(ctx, g.c)
		if err != nil {
			if runErr = ctx.Err(); runErr != nil {
				break
			}
			res.Failed += g.n
			lookupFailed++
			continue
		}
		// Finish persisting an in-flight answer after the lookup deadline. Each
		// write gets its own cap and may use at most one store budget past that deadline.
		storeDeadline := lookupDeadline.Add(storeBudget)
		if perLookup := time.Now().Add(storeBudget); perLookup.Before(storeDeadline) {
			storeDeadline = perLookup
		}
		storeCtx, cancel := context.WithDeadline(context.WithoutCancel(ctx), storeDeadline)
		results, charge, err := s.storeLookup(storeCtx, workspaceID, g.key, recs, slices.Collect(maps.Keys(chargedRecords)), s.now())
		cancel()
		switch {
		case err != nil:
			res.Failed += g.n
			lookupFailed++
		case len(recs) == 0:
			res.ZeroHits += g.n
		default:
			res.Hits += g.n
			add(results)
			if charge {
				used++
				for _, result := range results {
					chargedRecords[result.SourceRecordID] = struct{}{}
				}
			}
		}
	}
	for id := range companies {
		res.Companies = append(res.Companies, id)
	}
	sort.Strings(res.Companies)
	res.Unprocessed = len(cs) - (res.Hits + res.ZeroHits + res.Failed + res.Cached)
	res.Status = "completed"
	switch {
	case res.Unprocessed > 0 || runErr != nil:
		res.Status = "partial"
	case len(billable) > 0 && lookupFailed == len(billable) && cachedHits == 0:
		res.Status = "failed"
	}
	return s.finish(ctx, workspaceID, res, used, int64(len(billable)), slices.Collect(maps.Keys(chargedRecords)))
}

// hasUncoveredCompany probes active links for the companies returned by one lookup.
func hasUncoveredCompany(ctx context.Context, tx pgx.Tx, workspaceID string, companyIDs, pendingCharges []string, cutoff time.Time) (bool, error) {
	var uncovered bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM unnest($2::uuid[]) AS company(id)
		WHERE NOT EXISTS (
			SELECT 1 FROM entity_merge_links l
			LEFT JOIN enrichment_charges c ON c.workspace_id=$1 AND c.source_record_id=l.source_record_id AND c.charged_at>$3
			WHERE l.canonical_company_id=company.id AND l.status='active'
			AND (c.source_record_id IS NOT NULL OR l.source_record_id=ANY($4::uuid[]))
		)
	)`, workspaceID, companyIDs, cutoff, pendingCharges).Scan(&uncovered)
	if err != nil {
		return false, fmt.Errorf("enrich: check charge coverage: %w", err)
	}
	return uncovered, nil
}

// finish settles credits and writes charge history atomically with a fresh timeout.
func (s *Service) finish(ctx context.Context, workspaceID string, res RunResult, used, billable int64, chargedRecords []string) (RunResult, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
	defer cancel()
	err := db.InTx(ctx, s.Pool, func(tx pgx.Tx) error {
		if len(chargedRecords) > 0 {
			// Charge inserts take source-record FK locks. Take the resolver's
			// workspace lock first, before the run, lease, and ledger locks.
			if err := resolver.LockWorkspace(ctx, tx, workspaceID); err != nil {
				return err
			}
		}
		var raw []byte
		if err := tx.QueryRow(ctx, `SELECT result FROM enrichment_runs WHERE id=$1 FOR UPDATE`, res.RunID).Scan(&raw); err != nil {
			return err
		}
		if raw != nil {
			// Abandoned-run recovery already finalized this run.
			var err error
			res, err = decodeRunResult(raw)
			return err
		}

		// Hold the lease through commit so an expired owner cannot settle after a takeover.
		var owner string
		err := tx.QueryRow(ctx, `SELECT run_id::text FROM enrichment_leases
			WHERE workspace_id=$1 AND run_id=$2 FOR UPDATE`, workspaceID, res.RunID).Scan(&owner)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrWorkspaceBusy
		}
		if err != nil {
			return err
		}

		now := s.now()
		if res.ReservationID != "" {
			settled, changed, err := ledger.SettleInTx(ctx, tx, res.ReservationID, used, now)
			switch {
			case err == nil:
				res.CreditsCommitted = settled.CommittedAmount
				if changed && settled.CommittedAmount > 0 {
					_, err := tx.Exec(ctx, `INSERT INTO enrichment_charges (workspace_id, source_record_id, charged_at)
						SELECT $1, source_record_id, $3 FROM unnest($2::uuid[]) AS records(source_record_id)
						ON CONFLICT (workspace_id, source_record_id) DO UPDATE SET charged_at=EXCLUDED.charged_at`,
						workspaceID, chargedRecords, now)
					if err != nil {
						return fmt.Errorf("record charged sources: %w", err)
					}
				}
			case errors.Is(err, ledger.ErrIdempotencyConflict):
				// ReleaseStale already refunded the reservation: hits are delivered free.
			default:
				return err
			}
			res.CreditsRefunded = billable - res.CreditsCommitted
		}
		raw, err = json.Marshal(res)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE enrichment_runs SET status=$2, hit_count=$3, zero_hit_count=$4,
			failed_count=$5, result=$6, finished_at=$7 WHERE id=$1`,
			res.RunID, res.Status, res.Hits, res.ZeroHits, res.Failed, raw, now)
		return err
	})
	if err != nil {
		return RunResult{}, fmt.Errorf("enrich: finalize run: %w", err)
	}
	return res, nil
}
