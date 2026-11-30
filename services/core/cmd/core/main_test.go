package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"rowan.ai/rowan/services/core/internal/api"
	"rowan.ai/rowan/services/core/internal/enrich"
	"rowan.ai/rowan/services/core/internal/ledger"
	"rowan.ai/rowan/services/core/internal/resolver"
	"rowan.ai/rowan/services/core/internal/testdb"
)

func TestBillingWebhookSecretsOnlyInTestMode(t *testing.T) {
	const configured = "old, , new"
	for _, mode := range []string{"", "off", "live", "unknown"} {
		if len(billingWebhookSecrets(mode, configured)) != 0 {
			t.Errorf("billing accepted mode %q", mode)
		}
	}
	if len(billingWebhookSecrets("test", " , ")) != 0 ||
		!slices.Equal(billingWebhookSecrets("test", configured), []string{"old", "new"}) {
		t.Fatal("test billing did not parse the configured rotation secrets")
	}
}

func TestShutdownDrainsEnrichmentAndReplayDoesNotChargeAgain(t *testing.T) {
	pool := testdb.New(t)
	ctx, deadline := context.WithTimeout(t.Context(), 15*time.Second)
	defer deadline()
	now := time.Now().UTC()
	var ws string
	if err := pool.QueryRow(ctx, "INSERT INTO workspaces(name,tier,base_tier) VALUES ('shutdown','solo','solo') RETURNING id::text").Scan(&ws); err != nil {
		t.Fatal(err)
	}
	if err := ledger.GrantTopup(ctx, pool, ws, 10, now); err != nil {
		t.Fatal(err)
	}
	token, err := api.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO api_keys(workspace_id,key_hash,label,monthly_spend_cap)
		VALUES ($1,$2,'shutdown',10)`, ws, api.HashKey(token)); err != nil {
		t.Fatal(err)
	}

	lookupStarted, releaseLookup := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseLookup) })
	defer release()
	provider := &enrich.FakeProvider{
		Results: map[string][]resolver.SourceRecordInput{
			"candidate": {{SourceSystem: "fake", ExternalRef: "filing", FetchedAt: now,
				Facts: resolver.RecordFacts{LegalName: "Shutdown Co", State: "FL"}}},
		},
		OnLookup: func(ctx context.Context, _ enrich.Candidate) {
			close(lookupStarted)
			select {
			case <-releaseLookup:
			case <-ctx.Done():
			}
		},
	}
	deps := api.Deps{Pool: pool, Enrich: &enrich.Service{Pool: pool, Provider: provider, Now: time.Now}}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: api.New(deps)}
	defer srv.Close()
	shuttingDown := make(chan struct{})
	srv.RegisterOnShutdown(func() { close(shuttingDown) })
	serverCtx, stop := context.WithCancel(ctx)
	defer stop()
	drained := make(chan error, 1)
	go func() { drained <- serve(serverCtx, srv, listener) }()

	request := func(base string) *http.Request {
		req, err := http.NewRequestWithContext(ctx, "POST", base+"/v1/enrichment/run",
			strings.NewReader(`{"candidates":[{"ref":"candidate","legal_name":"Shutdown Co","state":"FL"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Idempotency-Key", "shutdown")
		return req
	}
	req := request("http://" + listener.Addr().String())
	type result struct {
		status int
		body   string
		err    error
	}
	finished := make(chan result, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			finished <- result{err: err}
			return
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		finished <- result{resp.StatusCode, string(body), err}
	}()

	select {
	case <-lookupStarted:
	case res := <-finished:
		t.Fatalf("request finished before lookup: %+v", res)
	case <-ctx.Done():
		t.Fatal("lookup did not start")
	}
	stop()
	select {
	case <-shuttingDown:
	case <-ctx.Done():
		t.Fatal("shutdown did not start")
	}
	release()
	res := <-finished
	if res.err != nil || res.status != http.StatusOK {
		t.Fatalf("enrichment during shutdown: %+v", res)
	}
	select {
	case err := <-drained:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("shutdown did not drain")
	}

	replay := httptest.NewRecorder()
	api.New(deps).ServeHTTP(replay, request(""))
	if replay.Code != http.StatusOK || replay.Header().Get("Idempotent-Replay") != "true" ||
		replay.Body.String() != res.body || provider.Calls.Load() != 1 {
		t.Fatalf("replay status=%d body=%s calls=%d", replay.Code, replay.Body, provider.Calls.Load())
	}
	var committed int64
	if err := pool.QueryRow(ctx, `SELECT sum(committed_amount) FROM credit_reservations WHERE workspace_id=$1`, ws).
		Scan(&committed); err != nil || committed != 1 {
		t.Fatalf("credits committed=%d err=%v", committed, err)
	}
	if err := ledger.CheckInvariants(ctx, pool, ws); err != nil {
		t.Fatal(err)
	}
}

func TestBillingStartupRequiresTestConfiguration(t *testing.T) {
	valid := map[string]string{
		"ROWAN_BILLING":                "test",
		"ROWAN_STRIPE_SECRET_KEY":      "sk_test_fake",
		"ROWAN_STRIPE_WEBHOOK_SECRETS": "fake_wh",
		"ROWAN_STRIPE_PRICES":          "price_fake=solo",
		"ROWAN_WEB_ORIGIN":             "http://localhost:3000",
		"ROWAN_STRIPE_API_BASE_URL":    "http://127.0.0.1:1",
	}
	for k, v := range valid {
		t.Setenv(k, v)
	}
	if secrets, _, client, err := loadBillingConfig(); err != nil || len(secrets) != 1 || client == nil {
		t.Fatalf("complete test mode config failed: %v", err)
	}
	for _, required := range []string{"ROWAN_STRIPE_SECRET_KEY", "ROWAN_STRIPE_WEBHOOK_SECRETS", "ROWAN_STRIPE_PRICES", "ROWAN_WEB_ORIGIN"} {
		t.Run(required, func(t *testing.T) {
			t.Setenv(required, "")
			if _, _, _, err := loadBillingConfig(); err == nil {
				t.Fatal("missing setting was accepted")
			}
		})
	}
	t.Setenv("ROWAN_STRIPE_SECRET_KEY", "sk_live_fake")
	if _, _, _, err := loadBillingConfig(); err == nil {
		t.Fatal("live secret key was accepted")
	}
	t.Setenv("ROWAN_BILLING", "off")
	if secrets, cfg, client, err := loadBillingConfig(); err != nil || len(secrets) != 0 || len(cfg.Offers()) != 1 || client != nil {
		t.Fatalf("billing off failed to preserve read-only offers: %v", err)
	}
}
