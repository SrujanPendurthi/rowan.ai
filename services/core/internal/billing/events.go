package billing

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"rowan.ai/rowan/services/core/internal/db"
)

var (
	ErrInvalidEvent     = errors.New("invalid webhook event")
	errStoreEvent       = errors.New("billing event insert failed")
	errEventTransaction = errors.New("billing event transaction failed")
	errProcessEvent     = errors.New("billing event processing failed")
	errRecordEventError = errors.New("billing event error update failed")
)

// Event contains the verified Stripe snapshot event. Payload contains its original bytes.
type Event struct {
	ID, Type string
	Payload  []byte

	operatorRetry bool
}

// Processor applies an event's effects using the supplied transaction.
// Implementations must return nil for unknown event types and keep effects within tx.
// The Stripe processor can return a fixed eventIssue to persist an operator flag.
type Processor interface {
	Process(context.Context, pgx.Tx, Event) error
}

type Intake struct {
	pool      *pgxpool.Pool
	secrets   []string
	processor Processor
}

// NewIntake uses a no-op processor when processor is nil.
func NewIntake(pool *pgxpool.Pool, secrets []string, processor Processor) *Intake {
	return &Intake{pool: pool, secrets: append([]string(nil), secrets...), processor: processor}
}

// Receive verifies a delivery, durably stores its event, then attempts processing.
func (i *Intake) Receive(ctx context.Context, payload []byte, header string, now time.Time) error {
	if err := VerifySignature(payload, header, i.secrets, now); err != nil {
		return ErrInvalidEvent
	}
	event, err := decodeEvent(payload)
	if err != nil {
		return err
	}
	if err := i.store(ctx, event, now); err != nil {
		return err
	}
	return i.process(ctx, event.ID)
}

// Intake only reads the snapshot envelope (id, type, and livemode), whose fields
// are documented at https://docs.stripe.com/api/events/object. The current API
// version is 2026-11-18.endive (https://docs.stripe.com/api/versioning).
// The endpoint's configured version determines data; intake treats it as opaque.
func decodeEvent(payload []byte) (Event, error) {
	if !utf8.Valid(payload) {
		return Event{}, ErrInvalidEvent
	}
	dec := json.NewDecoder(bytes.NewReader(payload))
	if start, err := dec.Token(); err != nil || start != json.Delim('{') {
		return Event{}, ErrInvalidEvent
	}
	var event Event
	var testMode bool
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return Event{}, ErrInvalidEvent
		}
		switch key {
		case "id", "type":
			field := &event.ID
			if key == "type" {
				field = &event.Type
			}
			if *field != "" || dec.Decode(field) != nil || *field == "" || strings.ContainsRune(*field, 0) {
				return Event{}, ErrInvalidEvent
			}
		case "livemode":
			var live *bool
			if testMode || dec.Decode(&live) != nil || live == nil || *live {
				return Event{}, ErrInvalidEvent
			}
			testMode = true
		default:
			if err := dec.Decode(new(json.RawMessage)); err != nil {
				return Event{}, ErrInvalidEvent
			}
		}
	}
	if end, err := dec.Token(); err != nil || end != json.Delim('}') {
		return Event{}, ErrInvalidEvent
	}
	if _, err := dec.Token(); err != io.EOF || event.ID == "" || event.Type == "" || !testMode {
		return Event{}, ErrInvalidEvent
	}
	event.Payload = payload
	return event, nil
}

func (i *Intake) store(ctx context.Context, event Event, now time.Time) error {
	// Commit intake before processing so a crash leaves a pending event.
	// Check JSONB compatibility without raising a cast error that can include
	// fragments of the payload in PostgreSQL diagnostics.
	var valid bool
	err := i.pool.QueryRow(ctx, `WITH incoming AS (
		SELECT convert_from($3::bytea, 'UTF8') AS body
	), checked AS (
		SELECT body, pg_input_is_valid(body, 'jsonb') AS valid FROM incoming
	), stored AS (
		INSERT INTO billing_events (event_id, type, payload, raw_payload, received_at)
		SELECT $1::text, $2::text, body::jsonb, $3, $4::timestamptz FROM checked WHERE valid
		ON CONFLICT (event_id) DO NOTHING
	)
	SELECT valid FROM checked`, event.ID, event.Type, event.Payload, now).Scan(&valid)
	if err != nil {
		return errStoreEvent
	}
	if !valid {
		return ErrInvalidEvent
	}
	return nil
}

func (i *Intake) process(ctx context.Context, id string) error {
	out, err := i.processEvent(ctx, id, false)
	if err == nil && out.Reason == string(issueMissingLink) {
		return issueMissingLink
	}
	return err
}

func (i *Intake) processEvent(ctx context.Context, id string, explicit bool) (RetryOutcome, error) {
	out := RetryOutcome{ID: id, Status: "processed"}
	var issue eventIssue
	var previous string
	err := db.InTx(ctx, i.pool, func(tx pgx.Tx) error {
		event := Event{ID: id, operatorRetry: explicit}
		var processed bool
		// Automatic deliveries only process pending events. Explicit retries
		// also lock flagged events so grant checks and processing are atomic.
		err := tx.QueryRow(ctx, `SELECT type, raw_payload, COALESCE(error,''), processed_at IS NOT NULL
			FROM billing_events WHERE event_id=$1 AND ($2 OR processed_at IS NULL) FOR UPDATE`, id, explicit).
			Scan(&event.Type, &event.Payload, &previous, &processed)
		if errors.Is(err, pgx.ErrNoRows) {
			if explicit {
				return ErrEventNotFound
			}
			return nil // The concurrent winner already committed.
		}
		if err != nil {
			return err
		}
		if explicit {
			granted, err := eventHasGrant(ctx, tx, event)
			if err != nil {
				return err
			}
			if granted {
				return ErrEventAlreadyGranted
			}
			if processed && previous == "" {
				return ErrEventAlreadyProcessed
			}
		}
		if err := i.apply(ctx, tx, event); err != nil && !errors.As(err, &issue) {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE billing_events SET
			processed_at=CASE WHEN $3::boolean THEN NULL ELSE clock_timestamp() END,
			error=NULLIF($2,''),
			link_retry_at=CASE WHEN $3 THEN COALESCE(link_retry_at,clock_timestamp()) ELSE NULL END
			WHERE event_id=$1`, id, string(issue), issue == issueMissingLink)
		return err
	})
	if err == nil {
		if issue != "" && previous != string(issue) {
			// Event identifiers are only logged when they have Stripe's ID shape.
			if validStripeID(id, "evt_") {
				slog.Warn("billing event needs attention", "event_id", id, "reason", issue.Error())
			} else {
				slog.Warn("billing event needs attention", "reason", issue.Error())
			}
		}
		switch issue {
		case "":
		case issueMissingLink:
			out.Status = "pending"
		default:
			out.Status = "flagged"
		}
		out.Reason = string(issue)
		return out, nil
	}
	for _, refusal := range []error{ErrEventNotFound, ErrEventAlreadyGranted, ErrEventAlreadyProcessed} {
		if errors.Is(err, refusal) {
			return RetryOutcome{}, refusal
		}
	}
	if !errors.Is(err, errProcessEvent) {
		return RetryOutcome{}, errEventTransaction
	}
	// The failed transaction rolled back before recording a safe error. A
	// successful concurrent retry clears it or makes this update a no-op.
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if _, err := i.pool.Exec(recordCtx, `UPDATE billing_events SET error=$2
		WHERE event_id=$1 AND processed_at IS NULL AND (error IS NULL OR error<>$3)`,
		id, "processing_failed", string(issueMissingLink)); err != nil {
		return RetryOutcome{}, errRecordEventError
	}
	return RetryOutcome{}, errProcessEvent
}

func (i *Intake) apply(ctx context.Context, tx pgx.Tx, event Event) (err error) {
	// A processor may include event data in an error or panic. Keep both private.
	defer func() {
		if recover() != nil {
			err = errProcessEvent
		}
	}()
	if i.processor != nil {
		if err := i.processor.Process(ctx, tx, event); err != nil {
			if errors.Is(err, ErrEventAlreadyGranted) {
				return ErrEventAlreadyGranted
			}
			if issue, ok := err.(eventIssue); ok {
				return issue
			}
			return errProcessEvent
		}
	}
	return nil
}
