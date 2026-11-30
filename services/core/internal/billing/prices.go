package billing

import (
	"errors"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"rowan.ai/rowan/services/core/internal/ledger"
)

const maxPackCredits = 100_000

var priceID = regexp.MustCompile(`^price_[A-Za-z0-9_]{1,128}$`)
var packSize = regexp.MustCompile(`^[1-9][0-9]*$`)

type price struct {
	tier    ledger.Tier
	credits int64
}

type ProcessorConfig struct {
	prices map[string]price
}

type Offer struct {
	PriceID string      `json:"price_id"`
	Tier    ledger.Tier `json:"tier,omitempty"`
	Credits int64       `json:"credits"`
}

func (cfg ProcessorConfig) Offers() []Offer {
	offers := make([]Offer, 0, len(cfg.prices))
	for _, id := range slices.Sorted(maps.Keys(cfg.prices)) {
		p := cfg.prices[id]
		offers = append(offers, Offer{PriceID: id, Tier: p.tier, Credits: p.credits})
	}
	return offers
}

// ParseProcessorConfig accepts comma-separated price_id=tier or
// price_id=pack:<credits> pairs. Empty configuration permits no grants.
func ParseProcessorConfig(raw string) (ProcessorConfig, error) {
	cfg := ProcessorConfig{prices: make(map[string]price)}
	if raw == "" {
		return cfg, nil
	}
	for entry := range strings.SplitSeq(raw, ",") {
		id, value, ok := strings.Cut(entry, "=")
		if !ok || !priceID.MatchString(id) {
			return ProcessorConfig{}, errors.New("invalid ROWAN_STRIPE_PRICES entry")
		}
		if _, exists := cfg.prices[id]; exists {
			return ProcessorConfig{}, errors.New("duplicate ROWAN_STRIPE_PRICES price")
		}
		tier := ledger.Tier(value)
		if credits, _, _ := ledger.TierSpec(tier); credits > 0 {
			cfg.prices[id] = price{tier: tier, credits: credits}
			continue
		}
		count, ok := strings.CutPrefix(value, "pack:")
		credits, err := strconv.ParseInt(count, 10, 64)
		if !ok || !packSize.MatchString(count) || err != nil || credits > maxPackCredits {
			return ProcessorConfig{}, errors.New("invalid ROWAN_STRIPE_PRICES tier or credit pack")
		}
		cfg.prices[id] = price{credits: credits}
	}
	return cfg, nil
}
