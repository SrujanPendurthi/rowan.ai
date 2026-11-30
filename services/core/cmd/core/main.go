// Command core serves the Rowan agent HTTP API.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"golang.org/x/time/rate"

	"github.com/jackc/pgx/v5/pgxpool"

	"rowan.ai/rowan/services/core/internal/api"
	"rowan.ai/rowan/services/core/internal/billing"
	"rowan.ai/rowan/services/core/internal/db"
	"rowan.ai/rowan/services/core/internal/enrich"
	"rowan.ai/rowan/services/core/internal/ledger"
	"rowan.ai/rowan/services/core/internal/proxy"
	"rowan.ai/rowan/services/core/internal/registry"
)

// Allow 30s to read the request, 10m for the handler, 30s for the last lookup
// store, 2m to settle, and 40s for transaction cleanup and response persistence.
const shutdownGrace = 13*time.Minute + 40*time.Second

// Only test mode can opt in. Secrets are comma-separated to support rotation.
func billingWebhookSecrets(mode, configured string) []string {
	var secrets []string
	if mode == "test" {
		for secret := range strings.SplitSeq(configured, ",") {
			if secret = strings.TrimSpace(secret); secret != "" {
				secrets = append(secrets, secret)
			}
		}
	}
	return secrets
}

func loadBillingConfig() ([]string, billing.ProcessorConfig, *billing.Client, error) {
	config, err := billing.ParseProcessorConfig(os.Getenv("ROWAN_STRIPE_PRICES"))
	if err != nil {
		return nil, config, nil, err
	}
	mode := os.Getenv("ROWAN_BILLING")
	if mode != "test" {
		return nil, config, nil, nil
	}
	secrets := billingWebhookSecrets(mode, os.Getenv("ROWAN_STRIPE_WEBHOOK_SECRETS"))
	if len(secrets) == 0 || len(config.Offers()) == 0 {
		return nil, config, nil, errors.New("ROWAN_BILLING=test requires ROWAN_STRIPE_WEBHOOK_SECRETS and ROWAN_STRIPE_PRICES")
	}
	client, err := billing.NewClient(os.Getenv("ROWAN_STRIPE_SECRET_KEY"), os.Getenv("ROWAN_WEB_ORIGIN"), os.Getenv("ROWAN_STRIPE_API_BASE_URL"))
	return secrets, config, client, err
}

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
		return errors.New("DATABASE_URL is required")
	}
	secrets, config, billingClient, err := loadBillingConfig()
	if err != nil {
		return err
	}
	var billingProcessor billing.Processor
	if billingClient != nil {
		billingProcessor = billing.NewProcessor(config, time.Now)
	}
	pool, err := db.Open(ctx, dsn)
	if err != nil {
		return err
	}
	closePool := true
	defer func() {
		if closePool {
			pool.Close()
		}
	}()
	if err := db.Migrate(ctx, pool); err != nil {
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
		Addr: ":" + port,
		Handler: api.New(api.Deps{
			Pool: pool, Enrich: svc, ArtifactDir: artifactDir, Now: time.Now,
			BillingSecrets: secrets, BillingProcessor: billingProcessor,
			BillingConfig: config, BillingClient: billingClient,
		}),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		// Keep the write deadline longer than the request drain budget.
		WriteTimeout: 14 * time.Minute,
		IdleTimeout:  120 * time.Second,
	}
	listener, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go sweep(workerCtx, pool)
	go proxyLoop(workerCtx, pool)
	go billing.NewIntake(pool, secrets, billingProcessor).RunMaintenance(workerCtx)
	log.Printf("core listening on %s", listener.Addr())
	err = serve(ctx, srv, listener)
	// A timed-out handler may still hold a connection. Let main exit without
	// blocking on pool.Close; the run and reservation leases allow recovery.
	closePool = !errors.Is(err, context.DeadlineExceeded)
	return err
}

func serve(ctx context.Context, srv *http.Server, listener net.Listener) error {
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(listener) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	// Keep request contexts live as Shutdown closes listeners and drains handlers.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("drain HTTP requests: %w", err)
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
