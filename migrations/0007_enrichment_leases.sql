CREATE TABLE enrichment_leases (
    workspace_id uuid PRIMARY KEY REFERENCES workspaces(id),
    run_id uuid NOT NULL,
    expires_at timestamptz NOT NULL
);
