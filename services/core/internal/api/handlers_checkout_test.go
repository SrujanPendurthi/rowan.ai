package api

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"rowan.ai/rowan/services/core/internal/billing"
	"rowan.ai/rowan/services/core/internal/ledger"
)

const checkoutKey = "sk_test_fake"
const webBillingURL = "https://rowan.example/settings/billing"

func (e *env) billingSessionKey(workspace string) string {
	e.t.Helper()
	user := scalar[string](e.t, e.pool, `INSERT INTO users(workspace_id,email,password_hash)
		VALUES ($1,$2,'test') RETURNING id::text`, workspace, workspace+"@example.test")
	id, token := e.key(workspace, 100, 100)
	if _, err := e.pool.Exec(e.t.Context(), `UPDATE api_keys SET kind='session', user_id=$2, expires_at=$3 WHERE id=$1`,
		id, user, testNow.Add(time.Hour)); err != nil {
		e.t.Fatal(err)
	}
	return token
}

func billingConfig(t *testing.T) billing.ProcessorConfig {
	t.Helper()
	config, err := billing.ParseProcessorConfig("price_team=deal_team,price_pack=pack:125")
	if err != nil {
		t.Fatal(err)
	}
	return config
}

func (e *env) enableCheckout(fakeURL string) {
	e.t.Helper()
	config := billingConfig(e.t)
	client, err := billing.NewClient(checkoutKey, "https://rowan.example", fakeURL)
	if err != nil {
		e.t.Fatal(err)
	}
	e.h = New(Deps{Pool: e.pool, Now: e.clock, BillingConfig: config, BillingClient: client,
		BillingSecrets: []string{fakeWebhookSecret}, BillingProcessor: billing.NewProcessor(config, e.clock)})
}

type stripeCall struct {
	path, key string
	form      url.Values
}

func recordStripeCall(t *testing.T, r *http.Request) stripeCall {
	t.Helper()
	user, pass, ok := r.BasicAuth()
	if !ok || user != checkoutKey || pass != "" || r.Method != http.MethodPost ||
		r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" ||
		r.Header.Get("Stripe-Version") != "2026-11-18.endive" || r.URL.RawQuery != "" ||
		r.Header.Get("Origin") != "" {
		t.Error("unexpected outbound Stripe request method, headers, or query")
	}
	if err := r.ParseForm(); err != nil {
		t.Error(err)
	}
	return stripeCall{r.URL.Path, r.Header.Get("Idempotency-Key"), r.PostForm}
}

func expectedStripeKey(op, ws, key string) string {
	return fmt.Sprintf("rowan-%s-%x", op, sha256.Sum256([]byte(ws+"\n"+key)))
}

func TestBillingCheckoutAndPortalRoutes(t *testing.T) {
	e := newEnv(t)
	workspace, other := e.workspace(ledger.Solo), e.workspace(ledger.Fund)
	_, agent := e.key(workspace, 100, 100)
	session := e.billingSessionKey(workspace)
	e.h = New(Deps{Pool: e.pool, Now: e.clock, BillingConfig: billingConfig(t)})
	get := func(token, query string) map[string]any {
		rec := e.do("GET", "/v1/billing"+query, token, "", nil)
		wantStatus(t, rec, 200)
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("billing overview is cacheable")
		}
		return decode(t, rec)
	}
	off := get(agent, "")
	if !reflect.DeepEqual(off, map[string]any{
		"enabled": false, "tier": "solo", "base_tier": "solo", "status": nil, "renewal_at": nil, "paid_through": nil,
		"has_customer": false, "subscription_live": false, "checkout_confirmed": false,
		"offers": []any{map[string]any{"price_id": "price_pack", "credits": float64(125)},
			map[string]any{"price_id": "price_team", "tier": "deal_team", "credits": float64(2500)}},
	}) {
		t.Fatalf("unexpected off overview: %+v", off)
	}
	sub := cand{"price_id": "price_team"}
	pack := cand{"price_id": "price_pack"}
	const checkoutPath = "/v1/billing/checkout"
	const portalPath = "/v1/billing/portal"
	wantError(t, e.do("POST", checkoutPath, session, "off", sub), 503, "billing_unavailable")
	wantError(t, e.do("POST", portalPath, session, "off", cand{}), 503, "billing_unavailable")

	var calls []stripeCall
	var mu sync.Mutex
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := recordStripeCall(t, r)
		mu.Lock()
		calls = append(calls, call)
		mu.Unlock()
		switch call.path {
		case "/v1/customers":
			_, _ = fmt.Fprint(w, `{"id":"cus_checkout"}`)
		case "/v1/checkout/sessions":
			var linked bool
			err := e.pool.QueryRow(r.Context(), `SELECT EXISTS (SELECT 1 FROM billing_accounts
				WHERE workspace_id=$1 AND customer_id='cus_checkout')`, workspace).Scan(&linked)
			if err != nil || !linked {
				t.Error("checkout called before customer linkage committed")
			}
			_, _ = fmt.Fprint(w, `{"url":"https://checkout.stripe.com/c/pay/cs_test_checkout"}`)
		case "/v1/billing_portal/sessions":
			_, _ = fmt.Fprint(w, `{"url":"https://billing.stripe.com/p/session?secret=test_fake"}`)
		default:
			t.Error("unexpected Stripe endpoint")
			w.WriteHeader(404)
		}
	}))
	defer fake.Close()
	e.enableCheckout(fake.URL)
	wantError(t, e.do("POST", checkoutPath, "", "", sub), 401, "unauthorized")
	wantError(t, e.do("POST", checkoutPath, agent, "", sub), 403, "browser_session_required")
	wantError(t, e.do("POST", portalPath, agent, "agent", cand{}), 403, "browser_session_required")
	wantError(t, e.do("POST", checkoutPath, session, "", sub), 400, "idempotency_key_required")
	wantError(t, e.do("POST", portalPath, session, "", cand{}), 400, "idempotency_key_required")
	wantError(t, e.do("POST", portalPath, session, "missing", cand{}), 409, "billing_customer_missing")
	wantError(t, e.do("POST", checkoutPath, session, "unknown", cand{"price_id": "price_unknown"}), 400, "unknown_billing_price")
	wantError(t, e.do("POST", checkoutPath, session, "metadata", cand{"price_id": "price_team", "metadata": other}), 400, "invalid_request")
	wantError(t, e.do("POST", portalPath, session, "return", cand{"return_url": "https://untrusted.example"}), 400, "invalid_request")

	req := httptest.NewRequest("POST", "https://untrusted.example"+checkoutPath, strings.NewReader(`{"price_id":"price_team"}`))
	req.Header.Set("Authorization", "Bearer "+session)
	req.Header.Set("Origin", "https://untrusted.example")
	req.Header.Set("Idempotency-Key", "subscribe")
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	wantStatus(t, rec, 200)
	if decode(t, rec)["url"] != "https://checkout.stripe.com/c/pay/cs_test_checkout" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("checkout URL or response headers are incorrect")
	}
	replay := e.do("POST", checkoutPath, session, "subscribe", sub)
	wantStatus(t, replay, 200)
	if replay.Header().Get("Idempotent-Replay") != "true" || replay.Body.String() != rec.Body.String() {
		t.Fatal("same checkout request did not replay")
	}
	wantError(t, e.do("POST", checkoutPath, session, "subscribe", pack), 409, "idempotency_key_reuse")

	renewal := testNow.AddDate(0, 1, 0)
	if _, err := e.pool.Exec(t.Context(), `UPDATE billing_accounts SET status='active', renewal_at=$2 WHERE workspace_id=$1`, workspace, renewal); err != nil {
		t.Fatal(err)
	}
	wantError(t, e.do("POST", checkoutPath, session, "already", sub), 409, "billing_subscription_exists")
	wantStatus(t, e.do("POST", checkoutPath, session, "topup", pack), 200)
	rec = e.do("POST", portalPath, session, "manage", cand{})
	wantStatus(t, rec, 200)
	if decode(t, rec)["url"] != "https://billing.stripe.com/p/session?secret=test_fake" {
		t.Fatal("portal URL is incorrect")
	}
	start := webBillingURL + "?checkout=success&session_id={CHECKOUT_SESSION_ID}"
	cancel := webBillingURL + "?checkout=canceled"
	want := []stripeCall{
		{"/v1/customers", expectedStripeKey("customer", workspace, "subscribe"), url.Values{"metadata[rowan_workspace_id]": {workspace}}},
		{"/v1/checkout/sessions", expectedStripeKey("checkout", workspace, "subscribe"), url.Values{
			"customer": {"cus_checkout"}, "mode": {"subscription"}, "line_items[0][price]": {"price_team"}, "line_items[0][quantity]": {"1"},
			"metadata[rowan_workspace_id]": {workspace}, "metadata[rowan_price_id]": {"price_team"},
			"subscription_data[metadata][rowan_workspace_id]": {workspace}, "subscription_data[metadata][rowan_price_id]": {"price_team"},
			"success_url": {start}, "cancel_url": {cancel},
		}},
		{"/v1/checkout/sessions", expectedStripeKey("checkout", workspace, "topup"), url.Values{
			"customer": {"cus_checkout"}, "mode": {"payment"}, "line_items[0][price]": {"price_pack"}, "line_items[0][quantity]": {"1"},
			"metadata[rowan_workspace_id]": {workspace}, "metadata[rowan_price_id]": {"price_pack"}, "success_url": {start}, "cancel_url": {cancel},
		}},
		{"/v1/billing_portal/sessions", expectedStripeKey("portal", workspace, "manage"), url.Values{
			"customer": {"cus_checkout"}, "return_url": {webBillingURL},
		}},
	}
	mu.Lock()
	matches := reflect.DeepEqual(calls, want)
	mu.Unlock()
	if !matches {
		t.Fatal("Stripe requests did not match the expected endpoint, idempotency key, and exact form")
	}

	const query = "?session_id=cs_test_checkout"
	out := get(session, query)
	gotRenewal, err := time.Parse(time.RFC3339, str(t, out, "renewal_at"))
	if err != nil || !gotRenewal.Equal(renewal) || out["checkout_confirmed"] != false || out["status"] != "active" ||
		out["paid_through"] != nil || out["subscription_live"] != true {
		t.Fatalf("unexpected pending overview: %+v", out)
	}
	for index, paid := range []string{"unpaid", "paid"} {
		event := cand{"id": fmt.Sprintf("evt_return_%d", index), "type": "checkout.session.completed",
			"api_version": "2026-11-18.endive", "livemode": false, "created": testNow.Unix(),
			"data": cand{"object": cand{"id": "cs_test_checkout", "customer": "cus_checkout", "status": "complete",
				"mode": "payment", "payment_status": paid, "amount_total": 400, "payment_intent": "pi_checkout",
				"metadata": cand{"rowan_workspace_id": workspace, "rowan_price_id": "price_pack"}}}}
		raw, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		body := string(raw)
		wantStatus(t, webhookRequest(e.h, "POST", "/stripe/webhook", strings.NewReader(body), signWebhook(body, testNow)), 200)
		if get(session, query)["checkout_confirmed"] != (paid == "paid") {
			t.Fatal("confirmation did not track the paid grant")
		}
	}
	_, otherAgent := e.key(other, 100, 100)
	if get(otherAgent, query)["checkout_confirmed"] != false || e.available(workspace) != 125 {
		t.Fatal("checkout confirmation or credits did not respect workspace boundaries")
	}
	wantError(t, e.do("GET", "/v1/billing?session_id=untrusted", session, "", nil), 400, "invalid_request")
}

func TestBillingCustomerCreationSerializesAndRetainsFirstKey(t *testing.T) {
	e := newEnv(t)
	workspace := e.workspace(ledger.Solo)
	session := e.billingSessionKey(workspace)
	var customers, checkouts atomic.Int32
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := recordStripeCall(t, r)
		switch call.path {
		case "/v1/customers":
			if call.key != expectedStripeKey("customer", workspace, "first") {
				t.Error("customer retry changed the original idempotency key")
			}
			if customers.Add(1) == 1 {
				w.WriteHeader(502)
				_, _ = fmt.Fprint(w, "sensitive response body")
				return
			}
			_, _ = fmt.Fprint(w, `{"id":"cus_single"}`)
		case "/v1/checkout/sessions":
			checkouts.Add(1)
			if call.form.Get("customer") != "cus_single" {
				t.Error("checkout used the wrong customer")
			}
			_, _ = fmt.Fprint(w, `{"url":"https://checkout.stripe.com/retry"}`)
		default:
			t.Error("unexpected Stripe endpoint")
			w.WriteHeader(404)
		}
	}))
	defer fake.Close()
	e.enableCheckout(fake.URL)
	post := func(key string) *httptest.ResponseRecorder {
		return e.do("POST", "/v1/billing/checkout", session, key, cand{"price_id": "price_pack"})
	}
	rec := post("first")
	wantError(t, rec, 502, "billing_provider_unavailable")
	if strings.Contains(rec.Body.String(), "sensitive response body") || strings.Contains(rec.Body.String(), checkoutKey) {
		t.Fatal("provider error exposed sensitive data")
	}
	// Two distinct callers retry while the original result is unknown.
	start := make(chan struct{})
	done := make(chan *httptest.ResponseRecorder, 2)
	for _, key := range []string{"second", "third"} {
		go func() {
			<-start
			done <- post(key)
		}()
	}
	close(start)
	for range 2 {
		wantStatus(t, <-done, 200)
	}
	if customers.Load() != 2 || checkouts.Load() != 2 ||
		scalar[string](t, e.pool, `SELECT customer_id FROM billing_accounts WHERE workspace_id=$1`, workspace) != "cus_single" {
		t.Fatal("concurrent checkout failed to retain a single customer link")
	}
}

func TestBillingExpiredCustomerCreationNeedsReview(t *testing.T) {
	e := newEnv(t)
	workspace := e.workspace(ledger.Solo)
	session := e.billingSessionKey(workspace)
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("Stripe called despite an expired customer idempotency key")
		w.WriteHeader(500)
	}))
	defer fake.Close()
	e.enableCheckout(fake.URL)
	if _, err := e.pool.Exec(context.Background(), `INSERT INTO billing_customer_requests(workspace_id, stripe_key, created_at)
		VALUES ($1,'expired',clock_timestamp()-interval '24 hours')`, workspace); err != nil {
		t.Fatal(err)
	}
	wantError(t, e.do("POST", "/v1/billing/checkout", session, "new", cand{"price_id": "price_pack"}),
		503, "billing_customer_needs_review")
}
