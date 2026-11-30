package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"rowan.ai/rowan/services/core/internal/retention"
)

func retentionCmd(ctx context.Context, pool *pgxpool.Pool, args []string, out io.Writer) error {
	command := args[0]
	if command != "sessions" && command != "idempotency" && command != "restricted-sam" {
		return errors.New(usage)
	}
	flags := newFlags("retention " + command)
	apply := flags.Bool("apply", false, "apply retention")
	dryRun := flags.Bool("dry-run", false, "report without changing data (default)")
	var ageFlag string
	if command != "restricted-sam" {
		flags.StringVar(&ageFlag, "older-than", "", "required retention age")
	}
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 0 || (*apply && *dryRun) {
		return errors.New(usage)
	}

	var result any
	var err error
	switch command {
	case "restricted-sam":
		result, err = retention.RestrictedSAM(ctx, pool, *apply)
	default:
		age, parseErr := time.ParseDuration(ageFlag)
		if parseErr != nil || age <= 0 {
			return errors.New("--older-than must specify a positive duration")
		}
		if command == "sessions" {
			result, err = retention.Sessions(ctx, pool, age, *apply)
		} else {
			result, err = retention.IdempotencyRecords(ctx, pool, age, *apply)
		}
	}
	if err != nil {
		return fmt.Errorf("%s retention (processed %v): %w", command, result, err)
	}
	return json.NewEncoder(out).Encode(struct {
		Apply  bool `json:"apply"`
		Result any  `json:"result"`
	}{*apply, result})
}
