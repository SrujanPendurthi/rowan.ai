// Command core serves the Rowan agent HTTP API.
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"golang.org/x/time/rate"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"rowan.ai/rowan/services/core/internal/api"
	"rowan.ai/rowan/services/core/internal/db"
	"rowan.ai/rowan/services/core/internal/enrich"
	"rowan.ai/rowan/services/core/internal/ledger"
	"rowan.ai/rowan/services/core/internal/proxy"
	"rowan.ai/rowan/services/core/internal/registry"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context) error {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		log.Fatal("DATABASE_URL is required")
	}
	pool, err := db.Open(ctx, dsn)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := db.Migrate(ctx, pool); err != nil {
		return err
	}
	// Hold a dedicated session so restricted-SAM retention cannot race exports.
	maintenance, err := pgx.ConnectConfig(ctx, pool.Config().ConnConfig)
	if err != nil {
		return err
	}
	defer maintenance.Close(context.Background())
	if err := db.LockSAMMaintenance(ctx, maintenance, false); err != nil {
		return err
	}
	var provider enrich.Provider
	switch os.Getenv("ROWAN_PROVIDER") {
	case "fake":
		provider = &enrich.FakeProvider{}
	case "registry":
		provider = &registry.Provider{Pool: pool, MaxPerSource: 3}
	default:
		return errors.New("no provider configured: set ROWAN_PROVIDER=registry or fake")
	}
	artifactDir := os.Getenv("ROWAN_ARTIFACT_DIR")
	if artifactDir == "" {
		artifactDir = "artifacts"
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	svc := &enrich.Service{Pool: pool, Provider: provider,
		// ponytail: per-process provider limiter; share it (Redis/PG) if more than one instance runs.
		Limiter:  rate.NewLimiter(5, 5),
		CacheTTL: 30 * 24 * time.Hour, Now: time.Now}
	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           api.New(api.Deps{Pool: pool, Enrich: svc, ArtifactDir: artifactDir, Now: time.Now}),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		// Covers the 10m handler budget, 30s last lookup write, 2m settlement,
		// transaction cleanup, response persistence, and HTTP read time.
		WriteTimeout: 14 * time.Minute,
		IdleTimeout:  120 * time.Second,
	}
	go sweep(ctx, pool)
	go proxyLoop(ctx, pool)
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Printf("core listening on :%s", port)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return err
	}
	return nil
}

// sweep expires due credit lots and refunds stale reservations at startup, then every minute until ctx ends.
// Errors are logged; the loop keeps running.
func sweep(ctx context.Context, pool *pgxpool.Pool) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		sweepOnce(ctx, pool)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// proxyLoop recomputes proxy summaries at startup, then daily until ctx ends. Errors are logged.
func proxyLoop(ctx context.Context, pool *pgxpool.Pool) {
	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()
	for {
		recomputeProxies(ctx, pool)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func recomputeProxies(ctx context.Context, pool *pgxpool.Pool) {
	if _, err := proxy.RecomputeAll(ctx, pool, time.Now()); err != nil {
		log.Printf("recompute proxy summaries: %v", err)
	}
}

func sweepOnce(ctx context.Context, pool *pgxpool.Pool) {
	now := time.Now()
	if _, err := ledger.ExpireDue(ctx, pool, now); err != nil {
		log.Printf("expire credits: %v", err)
	}
	if _, err := ledger.ReleaseStale(ctx, pool, 15*time.Minute, now); err != nil {
		log.Printf("release stale reservations: %v", err)
	}
}
