CREATE TABLE enrichment_charges (
    workspace_id uuid NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    source_record_id uuid NOT NULL REFERENCES source_records(id) ON DELETE CASCADE,
    charged_at timestamptz NOT NULL,
    PRIMARY KEY (workspace_id, source_record_id)
);

CREATE INDEX enrichment_charges_source_record_idx ON enrichment_charges (source_record_id);
