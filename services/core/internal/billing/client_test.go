package billing

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestStripeClientConfig(t *testing.T) {
	for _, tc := range []struct{ secret, origin, base string }{
		{"", "https://rowan.example", ""},
		{"sk_live_private", "https://rowan.example", ""},
		{"rk_test_restricted", "https://rowan.example", ""},
		{"sk_test_", "https://rowan.example", ""},
		{"sk_test_fake", "", ""},
		{"sk_test_fake", "https://rowan.example/path", ""},
		{"sk_test_fake", "https://user:secret@rowan.example", ""},
		{"sk_test_fake", "https://rowan.example#fragment", ""},
		{"sk_test_fake", "https://rowan.example", "https://example.org"},
		{"sk_test_fake", "https://rowan.example", "http://api.stripe.com"},
	} {
		if _, err := NewClient(tc.secret, tc.origin, tc.base); err == nil ||
			strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "user:secret") {
			t.Fatalf("unsafe configuration or error: %v", err)
		}
	}
	client, err := NewClient("sk_test_fake", "https://rowan.example/", "")
	if err != nil || client.base != "https://api.stripe.com" || client.returnURL != "https://rowan.example/settings/billing" {
		t.Fatal("default Stripe host or configured return origin is incorrect")
	}
	transport := client.http.Transport.(*http.Transport)
	if transport.Proxy != nil || (transport.TLSClientConfig != nil && transport.TLSClientConfig.InsecureSkipVerify) {
		t.Fatal("Stripe client allows environment proxies or disables TLS verification")
	}
}

func TestStripeClientRejectsUnsafeResponses(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"body in provider failure", 400, "sensitive response body"},
		{"redirect status", 307, ""},
		{"oversized", 200, `{"url":"https://checkout.stripe.com"}` + strings.Repeat(" ", stripeResponseLimit)},
		{"malformed", 200, `{"url"`},
		{"live", 200, `{"url":"https://checkout.stripe.com","livemode":true}`},
		{"http", 200, `{"url":"http://checkout.stripe.com"}`},
		{"userinfo", 200, `{"url":"https://user@checkout.stripe.com"}`},
		{"wrong host", 200, `{"url":"https://checkout.stripe.com.evil.example"}`},
		{"wrong Stripe host", 200, `{"url":"https://billing.stripe.com"}`},
		{"wrong port", 200, `{"url":"https://checkout.stripe.com:8443"}`},
		{"relative", 200, `{"url":"/checkout"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/checkout/sessions" {
					t.Error("Stripe API redirect was followed")
				}
				w.Header().Set("Location", "/unexpected")
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprint(w, tc.body)
			}))
			defer fake.Close()
			client, err := NewClient("sk_test_fake", "https://rowan.example", fake.URL)
			if err != nil {
				t.Fatal(err)
			}
			session, err := client.createCheckout(t.Context(), "workspace", "cus_fake", "caller", "price_fake", false)
			var got string
			if err == nil {
				got, err = client.sessionURL(session.URL, "checkout.stripe.com")
			}
			if got != "" || !errors.Is(err, ErrStripeUnavailable) || err.Error() != "Stripe request failed" {
				t.Fatalf("result %q or error %v revealed unsafe provider data", got, err)
			}
		})
	}
}

func TestStripeClientTimeoutAndFakeRedirect(t *testing.T) {
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/customers" {
			// Drain the form so the server can detect the client's timeout.
			if err := r.ParseForm(); err != nil {
				return
			}
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
			return
		}
		_, _ = fmt.Fprintf(w, `{"url":%q}`, "http://"+r.Host+"/portal")
	}))
	defer fake.Close()
	client, err := NewClient("sk_test_fake", "https://rowan.example", fake.URL)
	if err != nil {
		t.Fatal(err)
	}
	if client.http.Timeout != 5*time.Second {
		t.Fatal("Stripe client has the wrong default timeout")
	}
	got, err := client.createPortal(t.Context(), "workspace", "cus_fake", "key")
	if err != nil || got != fake.URL+"/portal" {
		t.Fatalf("fake portal URL %q, error %v", got, err)
	}
	client.http.Timeout = 50 * time.Millisecond
	if _, err := client.createCustomer(t.Context(), "workspace", "key"); !errors.Is(err, ErrStripeUnavailable) {
		t.Fatalf("timed-out request returned %v", err)
	}
}

func TestLiveSubscriptionDisplayStatus(t *testing.T) {
	for _, status := range []string{"active", "trialing", "past_due", "unpaid", "paused", "incomplete"} {
		if !liveSubscription(status) {
			t.Errorf("%q should block a new subscription", status)
		}
	}
	for _, status := range []string{"", "canceled", "incomplete_expired"} {
		if liveSubscription(status) {
			t.Errorf("%q should allow a new subscription", status)
		}
	}
}
