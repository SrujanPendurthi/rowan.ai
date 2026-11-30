package api

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"rowan.ai/rowan/services/core/internal/billing"
)

const (
	billingBodyLimit   = 256 << 10
	billingInFlight    = 16
	billingReadTimeout = 10 * time.Second
)

func (s *server) billingWebhook() http.HandlerFunc {
	enabled := len(s.BillingSecrets) > 0 && s.Pool != nil
	intake := billing.NewIntake(s.Pool, s.BillingSecrets, s.BillingProcessor)
	slots := make(chan struct{}, billingInFlight)
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !enabled {
			w.Header().Set("Connection", "close")
			s.write(w, errorResponse(503, "billing_unavailable", "billing unavailable", nil))
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			w.Header().Set("Connection", "close")
			s.write(w, rateLimited(time.Second))
			return
		}

		if r.ContentLength > billingBodyLimit {
			w.Header().Set("Connection", "close")
			s.write(w, errorResponse(413, "payload_too_large", "payload too large", nil))
			return
		}
		invalid := errorResponse(400, "invalid_request", "invalid request", nil)
		signatures := r.Header.Values("Stripe-Signature")
		if len(signatures) != 1 || len(signatures[0]) == 0 || len(signatures[0]) > billing.MaxSignatureBytes {
			w.Header().Set("Connection", "close")
			s.write(w, invalid)
			return
		}
		controller := http.NewResponseController(w)
		deadlineErr := controller.SetReadDeadline(time.Now().Add(billingReadTimeout))
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, billingBodyLimit))
		if err != nil {
			w.Header().Set("Connection", "close")
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				s.write(w, errorResponse(413, "payload_too_large", "payload too large", nil))
			} else {
				s.write(w, invalid)
			}
			return
		}
		if deadlineErr == nil {
			_ = controller.SetReadDeadline(time.Time{})
		}
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		switch err := intake.Receive(ctx, body, signatures[0], s.Now()); {
		case errors.Is(err, billing.ErrInvalidEvent):
			s.write(w, invalid)
		case err != nil:
			slog.Error("billing webhook failed", "err", err)
			s.write(w, errorResponse(500, "internal", "internal error", nil))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}
}

func (s *server) billingOverview(c *call) (response, error) {
	ctx, cancel := context.WithTimeout(c.ctx(), 5*time.Second)
	defer cancel()
	out, err := billing.ReadOverview(ctx, s.Pool, s.BillingConfig, s.BillingClient != nil,
		c.key.WorkspaceID, c.r.URL.Query().Get("session_id"))
	if err != nil {
		if errors.Is(err, billing.ErrInvalidSessionID) {
			return response{}, badRequest("invalid checkout session ID")
		}
		return response{}, err
	}
	resp := jsonResponse(http.StatusOK, out)
	resp.headers["Cache-Control"] = "no-store"
	return resp, nil
}

func billingMutation(h handlerFunc) handlerFunc {
	return func(s *server, c *call) (response, error) {
		var resp response
		switch {
		case c.key.Kind != "session":
			resp = errorResponse(403, "browser_session_required", "billing requires a browser session", nil)
		case s.BillingClient == nil:
			resp = errorResponse(503, "billing_unavailable", "billing unavailable", nil)
		case len(c.r.Header.Values("Idempotency-Key")) > 1:
			resp = mapError(badRequest("send one Idempotency-Key header"))
		default:
			resp = s.idempotent(c, h)
		}
		resp.headers["Cache-Control"] = "no-store"
		return resp, nil
	}
}

func (s *server) billingCheckout(c *call) (response, error) {
	var body *struct {
		PriceID string `json:"price_id"`
	}
	if c.decode(&body) != nil || body == nil || body.PriceID == "" {
		return response{}, badRequest("expected an object with price_id")
	}
	ctx, cancel := context.WithTimeout(c.ctx(), 25*time.Second)
	defer cancel()
	url, err := s.BillingClient.Checkout(ctx, s.Pool, s.BillingConfig, c.key.WorkspaceID,
		c.r.Header.Get("Idempotency-Key"), body.PriceID, s.Now)
	if errors.Is(err, billing.ErrCustomerMismatch) {
		slog.Error("billing customer link conflict", "workspace_id", c.key.WorkspaceID)
	}
	return billingSessionResponse(url, err)
}

func (s *server) billingPortal(c *call) (response, error) {
	var body *struct{}
	if c.decode(&body) != nil || body == nil {
		return response{}, badRequest("expected an empty object")
	}
	ctx, cancel := context.WithTimeout(c.ctx(), 15*time.Second)
	defer cancel()
	url, err := s.BillingClient.Portal(ctx, s.Pool, c.key.WorkspaceID, c.r.Header.Get("Idempotency-Key"))
	return billingSessionResponse(url, err)
}

func billingSessionResponse(url string, err error) (response, error) {
	switch {
	case err == nil:
		return jsonResponse(http.StatusOK, map[string]string{"url": url}), nil
	case errors.Is(err, billing.ErrUnknownPrice):
		return errorResponse(400, "unknown_billing_price", "price is not configured", nil), nil
	case errors.Is(err, billing.ErrLiveSubscription):
		resp := errorResponse(409, "billing_subscription_exists", "Manage the existing subscription in the billing portal.", nil)
		resp.transient = true
		return resp, nil
	case errors.Is(err, billing.ErrCheckoutInProgress):
		resp := errorResponse(409, "request_in_progress", "Another subscription checkout is in progress. Please retry.", nil)
		resp.transient = true
		return resp, nil
	case errors.Is(err, billing.ErrCheckoutCompleted):
		resp := errorResponse(409, "billing_checkout_completed", "The previous subscription checkout completed. Manage billing in the portal.", nil)
		resp.transient = true
		return resp, nil
	case errors.Is(err, billing.ErrCheckoutExpired):
		return errorResponse(409, "billing_checkout_expired", "The subscription checkout expired. Start a new checkout.", nil), nil
	case errors.Is(err, billing.ErrCheckoutRecovery):
		return errorResponse(503, "billing_checkout_needs_review", "Subscription checkout needs operator review.", nil), nil
	case errors.Is(err, billing.ErrNoCustomer):
		resp := errorResponse(409, "billing_customer_missing", "Start a checkout before opening the billing portal.", nil)
		resp.transient = true
		return resp, nil
	case errors.Is(err, billing.ErrCustomerRecovery), errors.Is(err, billing.ErrCustomerMismatch):
		return errorResponse(503, "billing_customer_needs_review", "Billing setup needs operator review.", nil), nil
	case errors.Is(err, billing.ErrStripeUnavailable):
		return errorResponse(502, "billing_provider_unavailable", "Stripe request failed. Please retry.", nil), nil
	default:
		return response{}, err
	}
}
