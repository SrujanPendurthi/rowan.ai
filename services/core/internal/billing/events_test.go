package billing

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"rowan.ai/rowan/services/core/internal/testdb"
)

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
