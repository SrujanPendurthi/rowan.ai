CREATE TABLE registry_suppressions (
    source_system text NOT NULL CHECK (source_system = 'sam'),
    external_ref text NOT NULL,
    suppressed_at timestamptz NOT NULL,
    purged_at timestamptz,
    PRIMARY KEY (source_system, external_ref)
);

CREATE INDEX api_keys_session_retention_idx ON api_keys ((LEAST(expires_at, revoked_at)), id)
    WHERE kind = 'session';
CREATE INDEX idempotency_records_retention_idx ON idempotency_records (created_at, workspace_id, key)
    WHERE state = 'done';
CREATE INDEX export_audits_actor_idx ON export_audits (user_or_key_id);
CREATE INDEX export_audits_artifact_idx ON export_audits (artifact_ref);
CREATE INDEX possible_match_candidates_actor_idx ON possible_match_candidates (resolved_by);
CREATE INDEX do_not_merge_pairs_actor_idx ON do_not_merge_pairs (created_by);
CREATE INDEX field_citations_sam_row_idx ON field_citations (row_key)
    WHERE source_system = 'sam';
CREATE INDEX field_citations_sam_ref_idx ON field_citations (source_ref)
    WHERE source_system = 'sam';

ALTER TABLE export_audits ADD COLUMN artifact_revoked_at timestamptz;
ALTER TABLE idempotency_records ADD COLUMN response_revoked_at timestamptz;
CREATE INDEX export_audits_retention_idx ON export_audits (workspace_id, id)
    WHERE artifact_revoked_at IS NULL AND row_count > 0;
