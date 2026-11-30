ALTER TABLE registry_entities
    ADD COLUMN public_id uuid NOT NULL DEFAULT gen_random_uuid() UNIQUE,
    ADD COLUMN naics text GENERATED ALWAYS AS (
        CASE WHEN source_system = 'sam' AND jsonb_typeof(entity #> '{extra,primary_naics}') = 'string'
             THEN NULLIF(entity #>> '{extra,primary_naics}', '') END
    ) STORED,
    ADD COLUMN city text GENERATED ALWAYS AS (
        CASE WHEN jsonb_typeof(entity #> '{raw,city}') = 'string' THEN NULLIF(entity #>> '{raw,city}', '') END
    ) STORED,
    ADD COLUMN license_type text GENERATED ALWAYS AS (
        CASE WHEN source_system = 'fl_dbpr' AND jsonb_typeof(entity #> '{extra,occupation_code}') = 'string'
             THEN NULLIF(entity #>> '{extra,occupation_code}', '') END
    ) STORED,
    ADD COLUMN eval_state text COLLATE "C" GENERATED ALWAYS AS (
        CASE WHEN state COLLATE "C" ~ '^[A-Za-z]{2}$' AND entity #>> '{facts,State}' = state
             THEN upper(state COLLATE "C") END
    ) STORED;

CREATE INDEX registry_entities_eval_state_page_idx ON registry_entities (eval_state, legal_name, public_id);
CREATE INDEX registry_entities_page_idx ON registry_entities (legal_name, public_id);
CREATE INDEX registry_entities_discovery_name_idx ON registry_entities (state, lower(btrim(legal_name)));
CREATE INDEX registry_signals_observed_at_idx ON registry_signals (observed_at) INCLUDE (source_system, external_ref);
