package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"rowan.ai/rowan/services/core/internal/billing"
	"rowan.ai/rowan/services/core/internal/ledger"
	"rowan.ai/rowan/services/core/internal/testdb"
)

func TestBillingOperatorCommands(t *testing.T) {
	ctx := t.Context()
	pool := testdb.New(t)
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	t.Setenv("ROWAN_STRIPE_PRICES", "price_pack=pack:125")
	t.Setenv("ROWAN_STRIPE_SECRET_KEY", "")
	t.Setenv("ROWAN_STRIPE_WEBHOOK_SECRETS", "")
	var workspace string
	if err := pool.QueryRow(ctx, `INSERT INTO workspaces(name,tier,base_tier) VALUES ('billing','solo','solo')
		RETURNING id::text`).Scan(&workspace); err != nil {
		t.Fatal(err)
	}
	const checkoutType = "checkout.session.completed"
	const private = "private@example.test sk_test_private"
	store := func(id, typ, data string, received time.Time, processed *time.Time, reason string) {
		t.Helper()
		raw := fmt.Sprintf(`{"id":%q,"type":%q,"created":%d,"livemode":false,"api_version":"2026-11-18.endive",
			"data":{"object":%s}}`, id, typ, now.Unix(), data)
		if _, err := pool.Exec(ctx, `INSERT INTO billing_events
			(event_id,type,payload,raw_payload,received_at,processed_at,error)
			VALUES ($1,$2,$3::jsonb,$4,$5,$6,NULLIF($7,''))`, id, typ, raw, []byte(raw), received, processed, reason); err != nil {
			t.Fatal(err)
		}
	}
	pack := fmt.Sprintf(`{"id":"cs_test_operator","status":"complete","mode":"payment","payment_status":"paid",
		"amount_total":100,"payment_intent":"pi_operator","customer":"cus_operator","customer_email":%q,
		"metadata":{"rowan_workspace_id":%q,"rowan_price_id":"price_pack"}}`, private, workspace)
	store("evt_clean", "charge.refunded", "{}", now.Add(3*time.Minute), &now, "")
	store("evt_noise", "charge.refunded", "{}", now.Add(2*time.Minute), nil, private)
	store("evt_pack", checkoutType, pack, now.Add(time.Minute), &now, "unknown_billing_price")
	store("evt_refund", "charge.refunded", "{}", now, &now, "refund_needs_review")

	do := func(args ...string) (string, error) {
		t.Helper()
		var out bytes.Buffer
		err := run(ctx, pool, append([]string{"billing"}, args...), &out, func() time.Time { return now })
		for _, secret := range []string{"private@example.test", "sk_test_private", "pi_operator", "customer_email"} {
			if strings.Contains(out.String(), secret) || (err != nil && strings.Contains(err.Error(), secret)) {
				t.Fatal("operator output exposed event data")
			}
		}
		return out.String(), err
	}

	listed, err := do("unprocessed", "--limit", "2")
	lines := strings.Split(strings.TrimSpace(listed), "\n")
	if err != nil || len(lines) != 2 {
		t.Fatalf("list returned %d rows, error %v", len(lines), err)
	}
	var pending, flagged billing.OperatorEvent
	if err := json.Unmarshal([]byte(lines[0]), &pending); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &flagged); err != nil {
		t.Fatal(err)
	}
	if pending.ID != "evt_noise" || pending.Type != "charge.refunded" || pending.Status != "pending" ||
		!pending.Received.Equal(now.Add(2*time.Minute)) || pending.Reason != "unknown_billing_error" ||
		flagged.ID != "evt_pack" || flagged.Status != "flagged" || flagged.Reason != "unknown_billing_price" {
		t.Fatal("list did not return the newest pending and flagged events with safe reasons")
	}

	out, err := do("retry", "--event", "evt_refund")
	if err != nil || !strings.Contains(out, `"status":"flagged","error":"refund_needs_review"`) {
		t.Fatalf("refund retry outcome %q, error %v", out, err)
	}
	out, err = do("retry", "--event", "evt_pack")
	if err != nil || !strings.Contains(out, `"id":"evt_pack","status":"processed"`) {
		t.Fatalf("pack retry outcome %q, error %v", out, err)
	}
	store("evt_duplicate", checkoutType, pack, now, &now, "unknown_billing_price")
	for _, id := range []string{"evt_pack", "evt_duplicate"} {
		out, err := do("retry", "--event", id)
		if out != "" || !errors.Is(err, billing.ErrEventAlreadyGranted) {
			t.Fatalf("granted event retry returned output %q, error %v", out, err)
		}
	}
	if _, err := do("retry", "--event", "evt_missing"); !errors.Is(err, billing.ErrEventNotFound) {
		t.Fatalf("missing event error %v", err)
	}
	if _, err := do("retry", "--event", "evt_clean"); !errors.Is(err, billing.ErrEventAlreadyProcessed) {
		t.Fatalf("clean event error %v", err)
	}
	if _, err := do("retry", "--event", private); err == nil {
		t.Fatal("retry accepted malformed event ID")
	}
	var untouched bool
	if err := pool.QueryRow(ctx, `SELECT processed_at=$1 AND error='unknown_billing_price'
		FROM billing_events WHERE event_id='evt_duplicate'`, now).Scan(&untouched); err != nil || !untouched {
		t.Fatalf("refused retry modified the flagged row, error %v", err)
	}
	if available, err := ledger.Available(ctx, pool, workspace, now); err != nil || available != 125 {
		t.Fatalf("available credits %d, error %v", available, err)
	}
}
