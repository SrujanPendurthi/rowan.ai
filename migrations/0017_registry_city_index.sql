CREATE INDEX registry_entities_city_page_idx ON registry_entities (lower(btrim(city)), legal_name, public_id);
