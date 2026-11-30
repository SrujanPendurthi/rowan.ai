package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"rowan.ai/rowan/services/core/internal/billing"
)

func billingCmd(ctx context.Context, pool *pgxpool.Pool, args []string, out io.Writer, now func() time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	encoder := json.NewEncoder(out)
	switch args[0] {
	case "unprocessed":
		fs := newFlags("billing unprocessed")
		limit := fs.Int("limit", 50, "maximum events")
		if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 || *limit < 1 || *limit > billing.MaxOperatorEvents {
			return errors.New("usage: rowanctl billing unprocessed [--limit 1..500]")
		}
		events, err := billing.ListUnprocessed(ctx, pool, *limit)
		if err != nil {
			return err
		}
		for _, event := range events {
			if err := encoder.Encode(event); err != nil {
				return err
			}
		}
		return nil
	case "retry":
		fs := newFlags("billing retry")
		event := fs.String("event", "", "Stripe event ID")
		if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 || *event == "" {
			return errors.New("usage: rowanctl billing retry --event ID")
		}
		config, err := billing.ParseProcessorConfig(os.Getenv("ROWAN_STRIPE_PRICES"))
		if err != nil {
			return err
		}
		if len(config.Offers()) == 0 {
			return errors.New("billing retry requires ROWAN_STRIPE_PRICES")
		}
		intake := billing.NewIntake(pool, nil, billing.NewProcessor(config, now))
		result, err := intake.Retry(ctx, *event)
		if err != nil {
			return err
		}
		return encoder.Encode(result)
	default:
		return errors.New(usage)
	}
}
