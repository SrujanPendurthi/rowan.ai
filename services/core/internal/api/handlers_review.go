package api

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"rowan.ai/rowan/services/core/internal/db"
	"rowan.ai/rowan/services/core/internal/export"
	"rowan.ai/rowan/services/core/internal/quality"
	"rowan.ai/rowan/services/core/internal/resolver"
)

type reviewJSON struct {
	ID                 string             `json:"id"`
	CanonicalCompanyID string             `json:"canonical_company_id"`
	SourceRecordID     string             `json:"source_record_id"`
	SourceSystem       string             `json:"source_system"`
	ExternalRef        string             `json:"external_ref"`
	Score              float64            `json:"score"`
	MatchReasons       []string           `json:"match_reasons"`
	SourceRecord       reviewRecordJSON   `json:"source_record"`
	TargetRecords      []reviewRecordJSON `json:"target_records"`
}

type reviewRecordJSON struct {
	ID           string `json:"id"`
	SourceSystem string `json:"source_system"`
	ExternalRef  string `json:"external_ref"`
	Name         string `json:"name"`
	Address      string `json:"address"`
	City         string `json:"city"`
	State        string `json:"state"`
	Principal    string `json:"principal"`
}

func (r *reviewRecordJSON) redact(fields []string) {
	if slices.Contains(fields, "legal_name") || slices.Contains(fields, "dba") {
		r.Name = export.Redacted
	}
	if slices.Contains(fields, "address") {
		r.Address, r.City = export.Redacted, export.Redacted
	}
	if slices.Contains(fields, "city") {
		r.City = export.Redacted
	}
	if slices.Contains(fields, "state") {
		r.State = export.Redacted
	}
	if slices.Contains(fields, "principal") {
		r.Principal = export.Redacted
	}
}

func (s *server) reviewQueue(c *call) (response, error) {
	ctx, ws := c.ctx(), c.key.WorkspaceID
	// Read the workspace tier and review citations from the same snapshot.
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return response{}, fmt.Errorf("begin review queue read: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	tier, err := workspaceTier(ctx, tx, ws)
	if err != nil {
		return response{}, err
	}
	allowed := []string{}
	for _, policy := range []quality.ExportPolicy{quality.Allow, quality.DealTeamPlus, quality.FundOnly} {
		if export.Permitted(policy, tier) {
			allowed = append(allowed, string(policy))
		}
	}
	// Review candidates target a company. Show its current active records alongside the candidate record.
	rows, err := tx.Query(ctx, `SELECT p.id::text,p.canonical_company_id::text,p.source_record_id::text,
		p.score::float8,p.match_reasons,r.id::text,r.source_system,r.external_ref,
		COALESCE(NULLIF(r.payload #>> '{facts,LegalName}',''), r.payload #>> '{facts,DBA}', ''),
		COALESCE(r.payload #>> '{facts,Address1}',''),
		COALESCE(r.payload #>> '{raw,raw,city}',r.payload #>> '{raw,city}',''),
		COALESCE(r.payload #>> '{facts,State}',''),
		COALESCE(r.payload #>> '{facts,Principal}',''),
		ARRAY(SELECT c.field_name FROM field_citations c
			WHERE c.source_record_id=r.id AND NOT (c.export_policy=ANY($2::text[])))
		FROM possible_match_candidates p
		JOIN LATERAL (
			SELECT p.source_record_id
			UNION ALL
			SELECT l.source_record_id FROM entity_merge_links l
			WHERE l.canonical_company_id=p.canonical_company_id AND l.status='active'
				AND l.source_record_id<>p.source_record_id
		) records ON true
		JOIN source_records r ON r.id=records.source_record_id AND r.workspace_id=p.workspace_id
		WHERE p.workspace_id=$1 AND p.status='pending'
		ORDER BY p.score DESC,p.id,r.id`, ws, allowed)
	if err != nil {
		return response{}, fmt.Errorf("list review queue: %w", err)
	}
	defer rows.Close()
	list := []reviewJSON{}
	for rows.Next() {
		var candidate reviewJSON
		var record reviewRecordJSON
		var restricted []string
		if err := rows.Scan(&candidate.ID, &candidate.CanonicalCompanyID, &candidate.SourceRecordID,
			&candidate.Score, &candidate.MatchReasons, &record.ID, &record.SourceSystem, &record.ExternalRef,
			&record.Name, &record.Address, &record.City, &record.State, &record.Principal, &restricted); err != nil {
			return response{}, fmt.Errorf("scan review queue: %w", err)
		}
		if len(list) == 0 || list[len(list)-1].ID != candidate.ID {
			candidate.TargetRecords = []reviewRecordJSON{}
			list = append(list, candidate)
		}
		entry := &list[len(list)-1]
		record.redact(restricted)
		if record.ID == entry.SourceRecordID {
			entry.SourceRecord = record
			entry.SourceSystem, entry.ExternalRef = record.SourceSystem, record.ExternalRef
		} else {
			entry.TargetRecords = append(entry.TargetRecords, record)
		}
	}
	if err := rows.Err(); err != nil {
		return response{}, fmt.Errorf("read review queue: %w", err)
	}
	return jsonResponse(200, map[string]any{"candidates": list}), nil
}

func (s *server) resolveReview(c *call) (response, error) {
	id, err := c.pathID("id")
	if err != nil {
		return response{}, err
	}
	var in struct {
		Action string `json:"action"`
	}
	if err := c.decode(&in); err != nil {
		return response{}, err
	}
	err = db.InTx(c.ctx(), s.Pool, func(tx pgx.Tx) error {
		// ResolveReview takes no workspace; prove ownership first, in the same tx.
		var owned bool
		if err := tx.QueryRow(c.ctx(), `SELECT EXISTS (SELECT 1 FROM possible_match_candidates WHERE id=$1 AND workspace_id=$2)`,
			id, c.key.WorkspaceID).Scan(&owned); err != nil {
			return fmt.Errorf("check candidate workspace: %w", err)
		}
		if !owned {
			return errNotFound
		}
		return resolver.ResolveReview(c.ctx(), tx, id, in.Action, c.actor(), c.now)
	})
	if err != nil {
		return response{}, err
	}
	status := "rejected"
	if in.Action == "merge" {
		status = "merged"
	}
	return jsonResponse(200, map[string]string{"candidate_id": id, "status": status}), nil
}
