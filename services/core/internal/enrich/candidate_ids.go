package enrich

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"
)

const registryIDKey = "registry_id"

func isRegistryIDKey(key string) bool {
	return strings.ToLower(strings.TrimSpace(key)) == registryIDKey
}

func parseRegistryID(value string) pgtype.UUID {
	value = strings.ToLower(strings.TrimSpace(value))
	var id pgtype.UUID
	// pgtype accepts any separator in the four dash positions.
	if err := id.Scan(value); err != nil || (len(value) == 36 && value != id.String()) {
		return pgtype.UUID{}
	}
	return id
}

// RegistryID reports whether the candidate supplied an authoritative registry
// identity. An invalid UUID with present=true is an explicit zero-hit lookup.
func (c Candidate) RegistryID() (id pgtype.UUID, present bool) {
	for key, value := range c.IDs {
		if !isRegistryIDKey(key) {
			continue
		}
		parsed := parseRegistryID(value)
		if !parsed.Valid || (present && id != parsed) {
			return pgtype.UUID{}, true
		}
		id, present = parsed, true
	}
	return id, present
}

// CandidateIDs decodes candidate identity hints without losing duplicate registry
// keys. Conflicting or malformed registry IDs remain explicit zero-hit lookups.
type CandidateIDs map[string]string

func (ids *CandidateIDs) UnmarshalJSON(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	start, err := dec.Token()
	if err != nil {
		return err
	}
	if start == nil {
		*ids = nil
		return nil
	}
	if start != json.Delim('{') {
		return fmt.Errorf("candidate ids must be a JSON object")
	}
	if *ids == nil {
		*ids = make(CandidateIDs)
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return err
		}
		name := key.(string) // JSON object keys are strings.
		var value string
		if err := dec.Decode(&value); err != nil {
			return err
		}
		if isRegistryIDKey(name) {
			name = registryIDKey
			value = parseRegistryID(value).String()
			if prior, exists := (*ids)[name]; exists && prior != value {
				value = ""
			}
		}
		(*ids)[name] = value
	}
	_, err = dec.Token()
	return err
}
