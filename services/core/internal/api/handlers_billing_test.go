package api

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"rowan.ai/rowan/services/core/internal/billing"
	"rowan.ai/rowan/services/core/internal/ledger"
	"rowan.ai/rowan/services/core/internal/testdb"
)

const fakeWebhookSecret = "fake_webhook_secret"

func signWebhook(body string, at time.Time) string {
	mac := hmac.New(sha256.New, []byte(fakeWebhookSecret))
	_, _ = fmt.Fprintf(mac, "%d.%s", at.Unix(), body)
	return fmt.Sprintf("t=%d,v1=%x", at.Unix(), mac.Sum(nil))
}

func webhookRequest(handler http.Handler, method, path string, body io.Reader, signature string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, body)
	if signature != "" {
		req.Header.Set("Stripe-Signature", signature)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestBillingWebhookValidationAndRouteIsolation(t *testing.T) {
	pool := testdb.New(t)
	clock := func() time.Time { return testNow }
	off := New(Deps{Pool: pool, Now: clock})
	enabled := New(Deps{Pool: pool, Now: clock, BillingSecrets: []string{fakeWebhookSecret}})
	body := "{ \"type\":\"unknown.type\", \"id\":\"evt_unknown\", \"livemode\":false }\n"
	signature := signWebhook(body, testNow)
	post := func(handler http.Handler, body io.Reader, signature string) *httptest.ResponseRecorder {
		return webhookRequest(handler, http.MethodPost, "/stripe/webhook", body, signature)
	}
	wantError(t, post(off, strings.NewReader(body), signature), 503, "billing_unavailable")

	for _, tc := range []struct{ body, signature string }{
		{body, ""},
		{body, "t=bad,v1=wrong"},
		{body, signWebhook(body, testNow.Add(-6*time.Minute))},
		{body, signWebhook(body, testNow.Add(6*time.Minute))},
		{strings.TrimSpace(body), signature},
	} {
		rec := post(enabled, strings.NewReader(tc.body), tc.signature)
		wantError(t, rec, 400, "invalid_request")
		if rec.Body.String() != `{"error":{"code":"invalid_request","message":"invalid request"}}` {
			t.Fatal("webhook rejection contained extra detail")
		}
	}
	duplicateHeader := httptest.NewRequest(http.MethodPost, "/stripe/webhook", strings.NewReader(body))
	duplicateHeader.Header.Add("Stripe-Signature", signature)
	duplicateHeader.Header.Add("Stripe-Signature", signature)
	rec := httptest.NewRecorder()
	enabled.ServeHTTP(rec, duplicateHeader)
	wantError(t, rec, 400, "invalid_request")
	for _, invalid := range []string{
		`{"id":"evt_bad","type":"unknown.type","livemode":true}`,
		`{"id":"evt_bad","type":"unknown.type","livemode":true,"livemode":false}`,
		`{"id":"evt_bad","type":"unknown.type","livemode":null}`,
		`{"id":"evt_bad","type":"unknown.type"}`,
		`{"id":"evt_bad","type":"unknown.type","livemode":false} {}`,
		`{"type":"unknown.type","livemode":false}`,
		`{"id":"evt_bad","livemode":false}`,
		`{"id":"evt_bad","type":"unknown.type","livemode":false,"data":"\u0000"}`,
	} {
		wantError(t, post(enabled, strings.NewReader(invalid), signWebhook(invalid, testNow)), 400, "invalid_request")
	}
	oversized := body + strings.Repeat(" ", billingBodyLimit+1-len(body))
	oversizedSignature := signWebhook(oversized, testNow)
	wantError(t, post(enabled, strings.NewReader(oversized), oversizedSignature), 413, "payload_too_large")
	wantError(t, post(enabled, io.NopCloser(strings.NewReader(oversized)), oversizedSignature), 413, "payload_too_large")
	redirect := webhookRequest(enabled, http.MethodPost, "/ignored/../stripe/webhook", strings.NewReader(body), signature)
	wantStatus(t, redirect, http.StatusTemporaryRedirect)
	if got := redirect.Header().Get("Location"); got != "/stripe/webhook" {
		t.Fatalf("cleaned webhook path redirected to %q", got)
	}
	for _, path := range []string{"/stripe/webhook/", "/stripe/%77ebhook", "/api/v1/stripe/webhook"} {
		rec := webhookRequest(enabled, http.MethodPost, path, strings.NewReader(body), signature)
		wantStatus(t, rec, http.StatusNotFound)
	}
	for _, method := range []string{"GET", "HEAD", "PUT", "OPTIONS"} {
		wantStatus(t, webhookRequest(enabled, method, "/stripe/webhook", nil, signature), 404)
	}
	wantError(t, webhookRequest(enabled, http.MethodPost, "/v1/exports", strings.NewReader(body), signature), 401, "unauthorized")
	if n := scalar[int](t, pool, `SELECT count(*) FROM billing_events`); n != 0 {
		t.Fatalf("rejected deliveries stored %d events", n)
	}

	atLimit := body + strings.Repeat(" ", billingBodyLimit-len(body))
	wantStatus(t, post(enabled, strings.NewReader(atLimit), signWebhook(atLimit, testNow)), 200)
	wantStatus(t, post(enabled, strings.NewReader(body), signature), 200)
	if n := scalar[int](t, pool, `SELECT count(*) FROM billing_events WHERE event_id='evt_unknown'
		AND type='unknown.type' AND payload->>'id' = event_id AND processed_at IS NOT NULL AND error IS NULL`); n != 1 {
		t.Fatalf("stored and acknowledged unknown events = %d, want 1", n)
	}
	if got := scalar[[]byte](t, pool, `SELECT raw_payload FROM billing_events WHERE event_id='evt_unknown'`); !bytes.Equal(got, []byte(atLimit)) {
		t.Fatal("stored bytes differ from the verified body")
	}
}

type billingBlockedBody struct {
	started chan<- struct{}
	release <-chan struct{}
}

func (b billingBlockedBody) Read(_ []byte) (int, error) {
	b.started <- struct{}{}
	<-b.release
	return 0, io.EOF
}

func TestBillingWebhookCapsBodiesInFlight(t *testing.T) {
	pool := testdb.New(t)
	handler := New(Deps{Pool: pool, BillingSecrets: []string{fakeWebhookSecret}})
	started := make(chan struct{}, billingInFlight)
	release := make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	results := make(chan *httptest.ResponseRecorder, billingInFlight)
	const invalidSignature = "t=bad,v1=wrong"
	for range billingInFlight {
		go func() {
			results <- webhookRequest(handler, http.MethodPost, "/stripe/webhook", billingBlockedBody{started, release}, invalidSignature)
		}()
	}
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for range billingInFlight {
		select {
		case <-started:
		case <-timer.C:
			t.Fatal("webhook did not admit the expected body readers")
		}
	}
	rec := webhookRequest(handler, http.MethodPost, "/stripe/webhook", nil, invalidSignature)
	wantError(t, rec, 429, "rate_limited")
	if rec.Header().Get("Retry-After") != "1" {
		t.Fatal("webhook did not tell the sender when to retry")
	}
	finish()
	for range billingInFlight {
		wantError(t, <-results, 400, "invalid_request")
	}
	wantError(t, webhookRequest(handler, http.MethodPost, "/stripe/webhook", nil, invalidSignature), 400, "invalid_request")
}

type billingProcessorFunc func(context.Context, pgx.Tx, billing.Event) error

func (f billingProcessorFunc) Process(ctx context.Context, tx pgx.Tx, event billing.Event) error {
	return f(ctx, tx, event)
}

func TestBillingWebhookSerializesConcurrentDeliveries(t *testing.T) {
	e := newEnv(t)
	workspace := e.workspace(ledger.Solo)
	secondLock := make(chan struct{})
	var locks, calls atomic.Int32
	pool := tracedPool(t, e.pool.Config(), queryTrace{start: func(_ context.Context, sql string) {
		if strings.Contains(sql, "FROM billing_events") && strings.Contains(sql, "FOR UPDATE") && locks.Add(1) == 2 {
			close(secondLock)
		}
	}})
	firstStarted := make(chan struct{})
	release := make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	handler := New(Deps{
		Pool: pool, Now: e.clock, BillingSecrets: []string{fakeWebhookSecret},
		BillingProcessor: billingProcessorFunc(func(ctx context.Context, tx pgx.Tx, event billing.Event) error {
			if calls.Add(1) == 1 {
				close(firstStarted)
			}
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
			_, err := tx.Exec(ctx, `INSERT INTO billing_grants(source_id, workspace_id, kind, credits)
				VALUES ($1, $2, 'test', 1)`, event.ID, workspace)
			return err
		}),
	})
	body := `{"id":"evt_concurrent","type":"test.event","livemode":false}`
	responses := make(chan *httptest.ResponseRecorder, 2)
	send := func() {
		responses <- webhookRequest(handler, http.MethodPost, "/stripe/webhook", strings.NewReader(body), signWebhook(body, testNow))
	}
	wait := func(signal <-chan struct{}) {
		t.Helper()
		select {
		case <-signal:
		case <-time.After(5 * time.Second):
			t.Fatal("delivery did not reach the expected step")
		}
	}
	go send()
	wait(firstStarted)
	go send()
	wait(secondLock)
	finish()
	for range 2 {
		wantStatus(t, <-responses, 200)
	}
	if calls.Load() != 1 || scalar[int](t, pool, `SELECT count(*) FROM billing_grants`) != 1 {
		t.Fatal("concurrent duplicate applied more or less than one grant")
	}
}

func TestBillingWebhookFailureRollsBackAndRetries(t *testing.T) {
	e := newEnv(t)
	workspace := e.workspace(ledger.Solo)
	var logs bytes.Buffer
	originalLog := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(originalLog) })
	for _, fail := range []string{"return", "panic"} {
		t.Run(fail, func(t *testing.T) {
			attempt := 0
			handler := New(Deps{
				Pool: e.pool, Now: e.clock, BillingSecrets: []string{fakeWebhookSecret},
				BillingProcessor: billingProcessorFunc(func(ctx context.Context, tx pgx.Tx, event billing.Event) error {
					if _, err := tx.Exec(ctx, `INSERT INTO billing_grants(source_id, workspace_id, kind, credits)
						VALUES ($1, $2, 'test', 1)`, event.ID, workspace); err != nil {
						return err
					}
					attempt++
					if attempt == 1 {
						detail := fakeWebhookSecret + " " + string(event.Payload)
						if fail == "panic" {
							panic(detail)
						}
						return errors.New(detail)
					}
					return nil
				}),
			})
			id := "evt_" + fail
			body := fmt.Sprintf(`{"id":%q,"type":"test.event","livemode":false}`, id)
			deliver := func() *httptest.ResponseRecorder {
				return webhookRequest(handler, http.MethodPost, "/stripe/webhook", strings.NewReader(body), signWebhook(body, testNow))
			}
			rec := deliver()
			wantError(t, rec, 500, "internal")
			if strings.Contains(rec.Body.String(), id) {
				t.Fatal("response leaked the processor error")
			}
			if !scalar[bool](t, e.pool, `SELECT processed_at IS NULL AND error='processing_failed' FROM billing_events WHERE event_id=$1`, id) ||
				scalar[int](t, e.pool, `SELECT count(*) FROM billing_grants WHERE source_id=$1`, id) != 0 {
				t.Fatal("processing failure did not roll back and record a safe error")
			}
			wantStatus(t, deliver(), 200)
			if !scalar[bool](t, e.pool, `SELECT processed_at IS NOT NULL AND error IS NULL FROM billing_events WHERE event_id=$1`, id) ||
				scalar[int](t, e.pool, `SELECT count(*) FROM billing_grants WHERE source_id=$1`, id) != 1 {
				t.Fatal("retry did not atomically apply the grant and mark the event processed")
			}
		})
	}
	if logged := logs.String(); !strings.Contains(logged, "billing event processing failed") ||
		strings.Contains(logged, "evt_") || strings.Contains(logged, fakeWebhookSecret) {
		t.Fatal("billing failure logs were missing or included sensitive data")
	}
}

func TestBillingWebhookMissingLinkReturnsRetryable500(t *testing.T) {
	e := newEnv(t)
	workspace := e.workspace(ledger.Solo)
	config, err := billing.ParseProcessorConfig("price_solo=solo")
	if err != nil {
		t.Fatal(err)
	}
	handler := New(Deps{
		Pool: e.pool, Now: e.clock, BillingSecrets: []string{fakeWebhookSecret},
		BillingProcessor: billing.NewProcessor(config, e.clock),
	})
	at := testNow.Unix()
	invoice := fmt.Sprintf(`{"id":"evt_missing_link","type":"invoice.paid","livemode":false,
		"api_version":"2026-11-18.endive","created":%d,"data":{"object":{
		"id":"in_missing_link","customer":"cus_link","status":"paid","billing_reason":"subscription_cycle",
		"amount_paid":1700,"amount_due":1700,"total":1700,
		"parent":{"type":"subscription_details","subscription_details":{"subscription":"sub_link"}},
		"lines":{"data":[{"amount":1700,"quantity":1,"parent":{"type":"subscription_item_details",
		"subscription_item_details":{"subscription":"sub_link","proration":false}},
		"period":{"start":%d,"end":%d},"pricing":{"type":"price_details","price_details":{"price":"price_solo"}}}]}
		}}}`, at, at, testNow.AddDate(0, 1, 0).Unix())
	post := func(body string) *httptest.ResponseRecorder {
		return webhookRequest(handler, http.MethodPost, "/stripe/webhook", strings.NewReader(body), signWebhook(body, testNow))
	}
	wantError(t, post(invoice), 500, "internal")
	if !scalar[bool](t, e.pool, `SELECT processed_at IS NULL AND error='missing_workspace_link'
		FROM billing_events WHERE event_id='evt_missing_link'`) {
		t.Fatal("missing link did not stay pending")
	}
	link := fmt.Sprintf(`{"id":"evt_link","type":"checkout.session.completed","livemode":false,
		"api_version":"2026-11-18.endive","created":%d,"data":{"object":{
		"id":"cs_test_link","customer":"cus_link","subscription":"sub_link","status":"complete",
		"mode":"subscription","metadata":{"rowan_workspace_id":%q}}}}`, at, workspace)
	wantStatus(t, post(link), 200)
	wantStatus(t, post(invoice), 200)
	if got := scalar[int](t, e.pool, `SELECT count(*) FROM billing_grants WHERE source_id='in_missing_link'`); got != 1 {
		t.Fatalf("grants = %d, want 1", got)
	}
	if err := ledger.CheckInvariants(t.Context(), e.pool, workspace); err != nil {
		t.Fatal(err)
	}
}
