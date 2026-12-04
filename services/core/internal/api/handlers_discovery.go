package api

import (
	"errors"
	"net/http"

	"rowan.ai/rowan/services/core/internal/registry"
)

func (s *server) discoveryLicenseTypes(c *call) (response, error) {
	counts, err := registry.ListLicenseTypes(c.ctx(), s.Pool)
	if err != nil {
		return response{}, err
	}
	return jsonResponse(http.StatusOK, map[string]any{"license_types": counts}), nil
}

func (s *server) discoveryCandidates(c *call) (response, error) {
	var in struct {
		BuyBoxID     string   `json:"buy_box_id"`
		Sources      []string `json:"sources"`
		LicenseTypes []string `json:"license_types"`
		City         string   `json:"city"`
		ProxyOnly    bool     `json:"proxy_only"`
		Limit        *int     `json:"limit"`
		Cursor       string   `json:"cursor"`
	}
	if err := c.decode(&in); err != nil {
		return response{}, err
	}
	if !validUUID(in.BuyBoxID) {
		return response{}, badRequest("buy_box_id must be a UUID")
	}
	var limit int
	if in.Limit != nil {
		limit = *in.Limit
		if limit < 1 || limit > registry.MaxSearchLimit {
			return response{}, badRequest("limit must be between 1 and 100")
		}
	}
	page, err := registry.Search(c.ctx(), s.Pool, registry.SearchParams{
		WorkspaceID: c.key.WorkspaceID, BuyBoxID: in.BuyBoxID, Sources: in.Sources,
		LicenseTypes: in.LicenseTypes, City: in.City, ProxyOnly: in.ProxyOnly,
		Limit: limit, Cursor: in.Cursor, Now: c.now,
	})
	switch {
	case errors.Is(err, registry.ErrInvalidSearch):
		return response{}, badRequest(err.Error())
	case errors.Is(err, registry.ErrSearchBuyBoxNotFound):
		return response{}, errNotFound
	case errors.Is(err, registry.ErrSearchTimeout):
		return errorResponse(http.StatusServiceUnavailable, "search_timeout", "registry search timed out", nil), nil
	case err != nil:
		return response{}, err
	default:
		return jsonResponse(http.StatusOK, page), nil
	}
}
