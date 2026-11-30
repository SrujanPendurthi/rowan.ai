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
	dryRun := flags.Bool("dry-run", false, "report without changing data (default)")
	var apply bool
	var ageFlag string
	if command != "restricted-sam" {
		flags.BoolVar(&apply, "apply", false, "apply retention")
		flags.StringVar(&ageFlag, "older-than", "", "required retention age")
	}
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 0 || (apply && *dryRun) {
		return errors.New(usage)
	}
	if command == "restricted-sam" {
		result, err := retention.RestrictedSAM(ctx, pool)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(struct {
			Result retention.RestrictedResult `json:"result"`
			Note   string                     `json:"note"`
		}{result, "Export audits are potentially affected based on workspace. Removal awaits a policy decision."})
	}

	age, err := time.ParseDuration(ageFlag)
	if err != nil || age <= 0 {
		return errors.New("--older-than must specify a positive duration")
	}
	var result int64
	if command == "sessions" {
		result, err = retention.Sessions(ctx, pool, age, apply)
	} else {
		result, err = retention.IdempotencyRecords(ctx, pool, age, apply)
	}
	if err != nil {
		return fmt.Errorf("%s retention (processed %v): %w", command, result, err)
	}
	return json.NewEncoder(out).Encode(struct {
		Apply  bool  `json:"apply"`
		Result int64 `json:"result"`
	}{apply, result})
}
