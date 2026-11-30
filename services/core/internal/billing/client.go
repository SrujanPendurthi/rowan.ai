package billing

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	stripeAPIBase       = "https://api.stripe.com"
	stripeResponseLimit = 64 << 10
	stripeTimeout       = 5 * time.Second
)

var ErrStripeUnavailable = errors.New("Stripe request failed")

type Client struct {
	secret     string
	base       string
	fakeOrigin string
	returnURL  string
	http       *http.Client
}

// NewClient pins Stripe-Version to 2026-11-18.endive, the webhook snapshot version.
// https://docs.stripe.com/api/versioning
func NewClient(secret, webOrigin, apiBase string) (*Client, error) {
	if !strings.HasPrefix(secret, "sk_test_") || len(secret) == len("sk_test_") ||
		strings.ContainsAny(secret, " \t\r\n") {
		return nil, errors.New("ROWAN_STRIPE_SECRET_KEY must be a Stripe test secret key")
	}
	origin, ok := parseOrigin(webOrigin)
	if !ok {
		return nil, errors.New("ROWAN_WEB_ORIGIN must be an HTTP or HTTPS origin")
	}
	fakeOrigin := ""
	if apiBase == "" || apiBase == stripeAPIBase {
		apiBase = stripeAPIBase
	} else {
		base, ok := parseOrigin(apiBase)
		if !ok || !isFakeHost(base.Hostname()) {
			return nil, errors.New("ROWAN_STRIPE_API_BASE_URL must be the Stripe API or a loopback test origin")
		}
		apiBase = base.Scheme + "://" + base.Host
		fakeOrigin = apiBase
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &Client{
		secret: secret, base: apiBase, fakeOrigin: fakeOrigin,
		returnURL: origin.Scheme + "://" + origin.Host + "/settings/billing",
		http: &http.Client{
			Transport:     transport,
			Timeout:       stripeTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func isFakeHost(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func parseOrigin(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil ||
		(u.Scheme != "https" && u.Scheme != "http") || (u.EscapedPath() != "" && u.EscapedPath() != "/") ||
		u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") {
		return nil, false
	}
	return u, true
}

func stripeKey(operation, workspace, key string) string {
	return fmt.Sprintf("rowan-%s-%x", operation, sha256.Sum256([]byte(workspace+"\n"+key)))
}

// https://docs.stripe.com/api/customers/create
func (c *Client) createCustomer(ctx context.Context, workspace, key string) (string, error) {
	form := url.Values{"metadata[rowan_workspace_id]": {workspace}}
	obj, _, err := c.request(ctx, http.MethodPost, "/v1/customers", key, form)
	if err != nil || !validStripeID(obj.ID, "cus_") {
		return "", ErrStripeUnavailable
	}
	return obj.ID, nil
}

// https://docs.stripe.com/api/checkout/sessions/create
// https://docs.stripe.com/metadata#copy-metadata-to-another-object
// https://docs.stripe.com/payments/existing-customers?platform=web&ui=stripe-hosted
func (c *Client) createCheckout(ctx context.Context, workspace, customer, key, priceID string, subscription bool) (stripeResponse, error) {
	form := url.Values{
		"customer":                     {customer},
		"line_items[0][price]":         {priceID},
		"line_items[0][quantity]":      {"1"},
		"mode":                         {"payment"},
		"metadata[rowan_workspace_id]": {workspace},
		"metadata[rowan_price_id]":     {priceID},
		"success_url":                  {c.returnURL + "?checkout=success&session_id={CHECKOUT_SESSION_ID}"},
		"cancel_url":                   {c.returnURL + "?checkout=canceled"},
	}
	if subscription {
		form.Set("mode", "subscription")
		form.Set("subscription_data[metadata][rowan_workspace_id]", workspace)
		form.Set("subscription_data[metadata][rowan_price_id]", priceID)
	}
	session, _, err := c.request(ctx, http.MethodPost, "/v1/checkout/sessions", key, form)
	if err != nil || (subscription && !validStripeID(session.ID, "cs_")) {
		return stripeResponse{}, ErrStripeUnavailable
	}
	return session, nil
}

// https://docs.stripe.com/api/checkout/sessions/retrieve
func (c *Client) retrieveCheckout(ctx context.Context, id string) (stripeResponse, error) {
	if !validStripeID(id, "cs_") {
		return stripeResponse{}, ErrStripeUnavailable
	}
	session, _, err := c.request(ctx, http.MethodGet, "/v1/checkout/sessions/"+id, "", nil)
	if err != nil || session.ID != id {
		return stripeResponse{}, ErrStripeUnavailable
	}
	switch session.Status {
	case "open", "expired", "complete":
		return session, nil
	default:
		return stripeResponse{}, ErrStripeUnavailable
	}
}

// Stripe rejects expiration for sessions that are no longer open. Look up the
// actual status before treating the rejection as safe to proceed.
// https://docs.stripe.com/api/checkout/sessions/expire
func (c *Client) expireCheckout(ctx context.Context, id string) (stripeResponse, error) {
	if !validStripeID(id, "cs_") {
		return stripeResponse{}, ErrStripeUnavailable
	}
	path := "/v1/checkout/sessions/" + id + "/expire"
	session, status, err := c.request(ctx, http.MethodPost, path, stripeKey("expire-checkout", id, ""), nil)
	if err != nil && status == http.StatusBadRequest {
		session, err = c.retrieveCheckout(ctx, id)
	}
	if err != nil || session.ID != id || (session.Status != "expired" && session.Status != "complete") {
		return stripeResponse{}, ErrStripeUnavailable
	}
	return session, nil
}

// https://docs.stripe.com/api/customer_portal/sessions/create
func (c *Client) createPortal(ctx context.Context, workspace, customer, key string) (string, error) {
	obj, _, err := c.request(ctx, http.MethodPost, "/v1/billing_portal/sessions", stripeKey("portal", workspace, key),
		url.Values{"customer": {customer}, "return_url": {c.returnURL}})
	if err != nil {
		return "", err
	}
	return c.sessionURL(obj.URL, "billing.stripe.com")
}

func (c *Client) sessionURL(raw, host string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || strings.Contains(raw, "\\") {
		return "", ErrStripeUnavailable
	}
	origin := u.Scheme + "://" + u.Host
	if origin != "https://"+host && (c.fakeOrigin == "" || origin != c.fakeOrigin) {
		return "", ErrStripeUnavailable
	}
	return u.String(), nil
}

type stripeResponse struct {
	ID           string `json:"id"`
	URL          string `json:"url"`
	Status       string `json:"status"`
	Subscription string `json:"subscription"`
	Livemode     bool   `json:"livemode"`
}

func (c *Client) request(ctx context.Context, method, path, key string, form url.Values) (stripeResponse, int, error) {
	var body io.Reader
	if method == http.MethodPost {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return stripeResponse{}, 0, ErrStripeUnavailable
	}
	req.SetBasicAuth(c.secret, "")
	req.Header.Set("Stripe-Version", stripeVersion)
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Idempotency-Key", key)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return stripeResponse{}, 0, ErrStripeUnavailable
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return stripeResponse{}, res.StatusCode, ErrStripeUnavailable
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, stripeResponseLimit+1))
	var result stripeResponse
	if err != nil || len(data) > stripeResponseLimit || json.Unmarshal(data, &result) != nil || result.Livemode {
		return stripeResponse{}, res.StatusCode, ErrStripeUnavailable
	}
	return result, res.StatusCode, nil
}
