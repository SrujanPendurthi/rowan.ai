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
