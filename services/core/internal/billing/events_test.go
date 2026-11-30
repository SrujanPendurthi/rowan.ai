package billing

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"rowan.ai/rowan/services/core/internal/testdb"
)

func TestDuplicateLockTimeoutDoesNotRecordProcessorFailure(t *testing.T) {
	pool := testdb.New(t)
	ctx := t.Context()
	now := time.Unix(1_800_000_000, 0)
	body := []byte(`{"id":"evt_locked","type":"test.event","livemode":false}`)
	event, err := decodeEvent(body)
	if err != nil {
		t.Fatal(err)
	}
	intake := NewIntake(pool, nil, testProcessor(func(context.Context, pgx.Tx, Event) error {
		t.Error("duplicate reached the processor")
		return nil
	}))
	if err := intake.store(ctx, event, now); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT 1 FROM billing_events WHERE event_id=$1 FOR UPDATE`, event.ID); err != nil {
		t.Fatal(err)
	}
	wait, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if err := intake.process(wait, event.ID); !errors.Is(err, errEventTransaction) {
		t.Fatalf("duplicate lock timeout returned %v", err)
	}
	var pending bool
	if err := tx.QueryRow(ctx, `SELECT processed_at IS NULL AND error IS NULL FROM billing_events WHERE event_id=$1`, event.ID).Scan(&pending); err != nil || !pending {
		t.Fatalf("clean pending row = %v, err = %v", pending, err)
	}
}

type testProcessor func(context.Context, pgx.Tx, Event) error

func (f testProcessor) Process(ctx context.Context, tx pgx.Tx, event Event) error {
	return f(ctx, tx, event)
}

func TestRetryAfterCrashBetweenInsertAndProcess(t *testing.T) {
	pool := testdb.New(t)
	ctx := t.Context()
	now := time.Unix(1_800_000_000, 0)
	original := []byte("{ \"type\" : \"future.type\", \"id\":\"evt_crash\", \"livemode\":false }\n")
	if err := VerifySignature(original, testSignature(original, "old", now), []string{"old"}, now); err != nil {
		t.Fatal(err)
	}
	event, err := decodeEvent(original)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a process that exits immediately after committing intake.
	intake := NewIntake(pool, []string{"old"}, nil)
	if err := intake.store(ctx, event, now); err != nil {
		t.Fatal(err)
	}
	var pending bool
	if err := pool.QueryRow(ctx, `SELECT processed_at IS NULL FROM billing_events WHERE event_id=$1`, event.ID).Scan(&pending); err != nil || !pending {
		t.Fatalf("pending=%v, err=%v", pending, err)
	}

	calls := 0
	restarted := NewIntake(pool, []string{"new"}, testProcessor(func(_ context.Context, _ pgx.Tx, got Event) error {
		calls++
		if got.ID != event.ID || got.Type != event.Type || !bytes.Equal(got.Payload, original) {
			t.Error("processor did not receive the originally verified event")
		}
		return nil
	}))
	// A retry has a new timestamp/signature. This deliberately varies the JSON
	// bytes and type as well to check that it cannot replace the stored event.
	retry := []byte(`{"id":"evt_crash","livemode":false,"type":"different.type"}`)
	at := now.Add(24 * time.Hour)
	for range 2 {
		if err := restarted.Receive(ctx, retry, testSignature(retry, "new", at), at); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Fatalf("processor calls = %d, want 1", calls)
	}
}

func TestFlaggedEventRequiresExplicitRetry(t *testing.T) {
	f := newBillingFixture(t)
	const id = "evt_unknown_price"
	obj := checkout(f.workspace, "payment", "paid")
	noPrices, err := ParseProcessorConfig("")
	if err != nil {
		t.Fatal(err)
	}
	configured := f.intake
	f.intake = NewIntake(f.pool, []string{"fake_secret"}, NewProcessor(noPrices, func() time.Time { return billingNow }))
	f.deliver(id, "checkout.session.completed", billingNow, obj, nil)
	f.outcome(id, issueUnknownPrice, true)

	f.intake = configured
	f.deliver(id, "checkout.session.completed", billingNow, obj, nil)
	f.outcome(id, issueUnknownPrice, true)
	billingValue(f, 0, `SELECT count(*) FROM billing_grants`)

	out, err := f.intake.Retry(t.Context(), id)
	if err != nil || out.Status != "processed" || out.Reason != "" {
		t.Fatalf("explicit retry outcome %+v, error %v", out, err)
	}
	f.outcome(id, "", true)
	billingValue(f, 1, `SELECT count(*) FROM billing_grants`)
	f.invariants()
}
