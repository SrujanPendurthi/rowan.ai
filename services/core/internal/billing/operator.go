package billing

import (
	"context"
	"errors"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const MaxOperatorEvents = 500

var (
	ErrEventNotFound         = errors.New("billing event not found")
	ErrEventAlreadyGranted   = errors.New("billing event source already granted")
	ErrEventAlreadyProcessed = errors.New("billing event already processed")
)

var stripeEventType = regexp.MustCompile(`^(ping|[a-z0-9_]+(\.[a-z0-9_]+)+)$`)

type OperatorEvent struct {
	ID       string    `json:"id"`
	Type     string    `json:"type"`
	Received time.Time `json:"received"`
	Status   string    `json:"status"`
	Reason   string    `json:"error"`
}

type RetryOutcome struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Reason string `json:"error,omitempty"`
}

// ListUnprocessed includes acknowledged events flagged for operator attention.
func ListUnprocessed(ctx context.Context, pool *pgxpool.Pool, limit int) ([]OperatorEvent, error) {
	if limit < 1 || limit > MaxOperatorEvents {
		return nil, errors.New("invalid billing event limit")
	}
	rows, err := pool.Query(ctx, `SELECT event_id, type, received_at, processed_at IS NOT NULL, COALESCE(error,'')
		FROM billing_events WHERE processed_at IS NULL OR error IS NOT NULL
		ORDER BY received_at DESC, event_id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, errEventTransaction
	}
	defer rows.Close()
	events := make([]OperatorEvent, 0, limit)
	for rows.Next() {
		var event OperatorEvent
		var flagged bool
		if err := rows.Scan(&event.ID, &event.Type, &event.Received, &flagged, &event.Reason); err != nil {
			return nil, errEventTransaction
		}
		event.Status = "pending"
		if flagged {
			event.Status = "flagged"
		}
		event.Received = event.Received.UTC()
		if !validStripeID(event.ID, "evt_") {
			event.ID = "[invalid]"
		}
		if len(event.Type) > 160 || !stripeEventType.MatchString(event.Type) {
			event.Type = "[invalid]"
		}
		event.Reason = safeEventReason(event.Reason)
		events = append(events, event)
	}
	if rows.Err() != nil {
		return nil, errEventTransaction
	}
	return events, nil
}

func safeEventReason(reason string) string {
	switch eventIssue(reason) {
	case "", "processing_failed", issueForeignAccount, issueVersion, issueMalformed, issueMissingLink,
		issueMissingWS, issueLinkMismatch, issueUnknownPrice, issueAmbiguousLines, issuePeriodOccupied,
		issueQuantity, issuePaidInvoice, issuePaymentFailed, issueProration, issueCancellation,
		issueCreditNote, issueRefund, issueDispute:
		return reason
	default:
		return "unknown_billing_error"
	}
}

// Retry processes a stored snapshot without any Stripe credentials or requests.
func (i *Intake) Retry(ctx context.Context, id string) (RetryOutcome, error) {
	if !validStripeID(id, "evt_") {
		return RetryOutcome{}, errors.New("--event requires a Stripe event ID")
	}
	if i.processor == nil {
		return RetryOutcome{}, errors.New("billing retry requires a processor")
	}
	return i.processEvent(ctx, id, true)
}

func eventHasGrant(ctx context.Context, tx pgx.Tx, event Event) (bool, error) {
	switch event.Type {
	case "invoice.paid", "checkout.session.completed", "checkout.session.async_payment_succeeded":
	default:
		return false, nil
	}
	var granted bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM billing_events e JOIN billing_grants g ON g.source_id=CASE
			WHEN e.type='invoice.paid' THEN e.payload #>> '{data,object,id}'
			WHEN e.payload #>> '{data,object,mode}'='payment' THEN e.payload #>> '{data,object,payment_intent}'
		END WHERE e.event_id=$1
	)`, event.ID).Scan(&granted)
	return granted, err
}
