ALTER TABLE entity_merge_links
    ADD COLUMN matched_source_record_id uuid REFERENCES source_records(id);
