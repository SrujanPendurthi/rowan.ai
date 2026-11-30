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
	return &Client{
		secret: secret, base: apiBase, fakeOrigin: fakeOrigin,
		returnURL: origin.Scheme + "://" + origin.Host + "/settings/billing",
		http: &http.Client{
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
	obj, err := c.post(ctx, "/v1/customers", key, form)
	if err != nil || !validStripeID(obj.ID, "cus_") {
		return "", ErrStripeUnavailable
	}
	return obj.ID, nil
}

// https://docs.stripe.com/api/checkout/sessions/create
// https://docs.stripe.com/metadata#copy-metadata-to-another-object
// https://docs.stripe.com/payments/existing-customers?platform=web&ui=stripe-hosted
func (c *Client) createCheckout(ctx context.Context, workspace, customer, key, priceID string, subscription bool) (string, error) {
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
	return c.sessionURL(ctx, "/v1/checkout/sessions", "checkout.stripe.com", stripeKey("checkout", workspace, key), form)
}

// https://docs.stripe.com/api/customer_portal/sessions/create
func (c *Client) createPortal(ctx context.Context, workspace, customer, key string) (string, error) {
	return c.sessionURL(ctx, "/v1/billing_portal/sessions", "billing.stripe.com", stripeKey("portal", workspace, key),
		url.Values{"customer": {customer}, "return_url": {c.returnURL}})
}

func (c *Client) sessionURL(ctx context.Context, path, host, key string, form url.Values) (string, error) {
	obj, err := c.post(ctx, path, key, form)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(obj.URL)
	if err != nil || u.User != nil || strings.Contains(obj.URL, "\\") {
		return "", ErrStripeUnavailable
	}
	origin := u.Scheme + "://" + u.Host
	if origin != "https://"+host && (c.fakeOrigin == "" || origin != c.fakeOrigin) {
		return "", ErrStripeUnavailable
	}
	return u.String(), nil
}

type stripeResponse struct {
	ID       string `json:"id"`
	URL      string `json:"url"`
	Livemode bool   `json:"livemode"`
}

func (c *Client) post(ctx context.Context, path, key string, form url.Values) (stripeResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, strings.NewReader(form.Encode()))
	if err != nil {
		return stripeResponse{}, ErrStripeUnavailable
	}
	req.SetBasicAuth(c.secret, "")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Idempotency-Key", key)
	req.Header.Set("Stripe-Version", stripeVersion)
	res, err := c.http.Do(req)
	if err != nil {
		return stripeResponse{}, ErrStripeUnavailable
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return stripeResponse{}, ErrStripeUnavailable
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, stripeResponseLimit+1))
	var result stripeResponse
	if err != nil || len(body) > stripeResponseLimit || json.Unmarshal(body, &result) != nil || result.Livemode {
		return stripeResponse{}, ErrStripeUnavailable
	}
	return result, nil
}
