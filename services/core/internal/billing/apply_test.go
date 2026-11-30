package billing

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"rowan.ai/rowan/services/core/internal/ledger"
	"rowan.ai/rowan/services/core/internal/testdb"
)

var billingNow = time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

const (
	customer = "cus_billing"
	subID    = "sub_billing"
)

type billingFixture struct {
	t         *testing.T
	pool      *pgxpool.Pool
	intake    *Intake
	workspace string
}

func newBillingFixture(t *testing.T) *billingFixture {
	t.Helper()
	pool := testdb.New(t)
	cfg, err := ParseProcessorConfig("price_solo=solo,price_team=deal_team,price_fund=fund,price_pack=pack:125")
	if err != nil {
		t.Fatal(err)
	}
	intake := NewIntake(pool, []string{"fake_secret"}, NewProcessor(cfg, func() time.Time { return billingNow }))
	var workspace string
	if err := pool.QueryRow(t.Context(), `INSERT INTO workspaces (name,tier) VALUES ('billing','solo') RETURNING id::text`).Scan(&workspace); err != nil {
		t.Fatal(err)
	}
	return &billingFixture{t: t, pool: pool, intake: intake, workspace: workspace}
}

func billingPayload(t *testing.T, id, typ string, created time.Time, object map[string]any, extra map[string]any) []byte {
	t.Helper()
	event := map[string]any{
		"id": id, "type": typ, "livemode": false, "api_version": stripeVersion,
		"created": created.Unix(), "data": map[string]any{"object": object},
	}
	for key, value := range extra {
		event[key] = value
	}
	body, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func paidInvoice(id, workspace, price string, start time.Time) map[string]any {
	return map[string]any{
		"id": id, "customer": customer, "status": "paid", "billing_reason": "subscription_cycle",
		"amount_paid": 1700, "amount_due": 1700, "total": 1700,
		"parent": map[string]any{"type": "subscription_details", "subscription_details": map[string]any{
			"subscription": subID, "metadata": map[string]any{"rowan_workspace_id": workspace},
		}},
		"lines": map[string]any{"has_more": false, "data": []map[string]any{recurringLine(price, start, false)}},
	}
}

func recurringLine(price string, start time.Time, proration bool) map[string]any {
	return map[string]any{
		"amount": 1700, "quantity": 1,
		"parent": map[string]any{"type": "subscription_item_details", "subscription_item_details": map[string]any{
			"subscription": subID, "proration": proration,
		}},
		"period":  map[string]any{"start": start.Unix(), "end": start.AddDate(0, 1, 0).Unix()},
		"pricing": map[string]any{"type": "price_details", "price_details": map[string]any{"price": price}},
	}
}

func subscription(workspace, id, price, status string, start time.Time) map[string]any {
	return map[string]any{
		"id": id, "customer": customer, "status": status, "created": start.Unix(), "metadata": map[string]any{"rowan_workspace_id": workspace},
		"items": map[string]any{"data": []map[string]any{{
			"price": map[string]any{"id": price}, "quantity": 1, "current_period_start": start.Unix(),
			"current_period_end": start.AddDate(0, 1, 0).Unix(),
		}}, "has_more": false},
	}
}

func checkout(workspace, mode, status string) map[string]any {
	return map[string]any{
		"id": "cs_test_billing", "customer": customer, "status": "complete", "payment_status": status, "mode": mode,
		"amount_total": 400, "subscription": subID, "payment_intent": "pi_pack",
		"metadata": map[string]any{"rowan_workspace_id": workspace, "rowan_price_id": "price_pack"},
	}
}

func (f *billingFixture) receive(ctx context.Context, body []byte) error {
	return f.intake.Receive(ctx, body, testSignature(body, "fake_secret", billingNow), billingNow)
}

func (f *billingFixture) deliver(id, typ string, at time.Time, object map[string]any, want error) {
	f.t.Helper()
	got := f.receive(f.t.Context(), billingPayload(f.t, id, typ, at, object, nil))
	if !errors.Is(got, want) {
		f.t.Fatalf("%s returned %v, want %v", id, got, want)
	}
	f.invariants()
}

func (f *billingFixture) invariants() {
	f.t.Helper()
	if err := ledger.CheckInvariants(f.t.Context(), f.pool, f.workspace); err != nil {
		f.t.Fatal(err)
	}
}

func billingValue[T comparable](f *billingFixture, want T, sql string, args ...any) {
	f.t.Helper()
	var got T
	if err := f.pool.QueryRow(f.t.Context(), sql, args...).Scan(&got); err != nil || got != want {
		f.t.Fatalf("query %q got %v, want %v, err %v", sql, got, want, err)
	}
}

func (f *billingFixture) outcome(id string, issue eventIssue, processed bool) {
	f.t.Helper()
	billingValue(f, string(issue), `SELECT COALESCE(error,'') FROM billing_events WHERE event_id=$1`, id)
	billingValue(f, processed, `SELECT processed_at IS NOT NULL FROM billing_events WHERE event_id=$1`, id)
}

func TestStripeInvoiceWaitsForCheckoutAndStoredRetry(t *testing.T) {
	f := newBillingFixture(t)
	start := billingNow.AddDate(0, 0, -5)
	invoice := paidInvoice("in_delayed", "", "price_solo", start)
	invoice["client_reference_id"] = f.workspace // Untrusted, even if it names a real workspace.
	invoice["metadata"] = map[string]any{"rowan_workspace_id": f.workspace}
	f.deliver("evt_delayed", "invoice.paid", start, invoice, issueMissingLink)
	f.outcome("evt_delayed", issueMissingLink, false)
	if err := f.intake.retryLinked(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.outcome("evt_delayed", issueMissingLink, false)
	billingValue(f, 0, `SELECT count(*) FROM billing_grants`)
	f.deliver("evt_checkout", "checkout.session.completed", start.Add(time.Minute), checkout(f.workspace, "subscription", "paid"), nil)
	if err := f.intake.retryLinked(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.outcome("evt_delayed", "", true)
	billingValue(f, int64(500), `SELECT credits FROM billing_grants WHERE source_id='in_delayed' AND workspace_id=$1`, f.workspace)
	f.deliver("evt_delayed", "invoice.paid", start, invoice, nil)
	billingValue(f, 1, `SELECT count(*) FROM credit_buckets`)
	f.invariants()
}

func TestStripePlanChangeAndReverseDeliveryUseInvoicePriceAndPeriod(t *testing.T) {
	f := newBillingFixture(t)
	first := billingNow.AddDate(0, -2, 0)
	next := first.AddDate(0, 1, 0)
	change := first.AddDate(0, 0, 12)
	f.deliver("evt_created", "customer.subscription.created", first, subscription(f.workspace, subID, "price_solo", "active", first), nil)
	f.deliver("evt_updated", "customer.subscription.updated", change, subscription("", subID, "price_team", "active", first), nil)
	f.deliver("evt_stale_update", "customer.subscription.updated", first.Add(time.Minute), subscription("", subID, "price_fund", "active", first), nil)
	f.tier("solo")
	billingValue(f, "deal_team", `SELECT subscription_tier FROM billing_accounts`)

	proration := paidInvoice("in_proration", "", "price_team", change)
	proration["billing_reason"] = "subscription_update"
	f.deliver("evt_proration", "invoice.paid", change, proration, nil)
	f.outcome("evt_proration", issuePaidInvoice, true)
	billingValue(f, 0, `SELECT count(*) FROM billing_grants`)
	renewal := paidInvoice("in_next", "", "price_team", next)
	renewal["lines"] = map[string]any{"data": []map[string]any{
		recurringLine("price_team", change, true), recurringLine("price_team", next, false),
	}}
	f.deliver("evt_next", "invoice.paid", next, renewal, nil)
	initial := paidInvoice("in_first", "", "price_solo", first)
	initial["billing_reason"] = "subscription_create"
	f.deliver("evt_first", "invoice.paid", first, initial, nil)
	f.deliver("evt_distinct_same_invoice", "invoice.paid", first.Add(time.Second), initial, nil)
	f.deliver("evt_second_invoice_same_date", "invoice.paid", first, paidInvoice("in_same_date", "", "price_solo", first), nil)
	f.outcome("evt_second_invoice_same_date", issuePeriodOccupied, true)
	billingValue(f, int64(2500), `SELECT credits FROM billing_grants WHERE source_id='in_next'`)
	billingValue(f, int64(500), `SELECT credits FROM billing_grants WHERE source_id='in_first'`)
	billingValue(f, true, `SELECT period_start=$1::date AND granted_at=$2 AND expires_at=$3 AND bucket_type='rollover'
		FROM credit_buckets WHERE granted=500`, first.Format("2006-01-02"), first, first.AddDate(0, 0, 60))
	billingValue(f, true, `SELECT period_start=$1::date AND granted_at=$2 AND expires_at=$3 AND bucket_type='included'
		FROM credit_buckets WHERE granted=2500`, next.Format("2006-01-02"), next, next.AddDate(0, 0, 90))
	billingValue(f, 2, `SELECT count(*) FROM credit_buckets`)
}

func TestStripePlanChangeKeepsAlreadyGrantedCredits(t *testing.T) {
	f := newBillingFixture(t)
	next := billingNow.Add(-time.Hour)
	start := next.AddDate(0, -1, 0)
	change := start.AddDate(0, 0, 7)
	f.deliver("evt_before_change", "invoice.paid", start, paidInvoice("in_before_change", f.workspace, "price_solo", start), nil)
	f.deliver("evt_change", "customer.subscription.updated", change, subscription("", subID, "price_team", "active", start), nil)
	f.deliver("evt_unknown_plan", "customer.subscription.updated", change.Add(time.Minute), subscription("", subID, "price_unknown", "active", start), nil)
	f.outcome("evt_unknown_plan", issueUnknownPrice, true)
	f.tier("solo")
	billingValue(f, int64(500), `SELECT balance_remaining FROM credit_buckets`)

	renewal := subscription("", subID, "price_team", "active", next)
	renewal["created"] = start.Unix()
	f.deliver("evt_renewed", "customer.subscription.updated", next, renewal, nil)
	f.tier("solo")
	f.deliver("evt_renewal_paid", "invoice.paid", next, paidInvoice("in_renewal", "", "price_team", next), nil)
	f.tier("deal_team")
	billingValue(f, int64(500), `SELECT balance_remaining FROM credit_buckets WHERE bucket_type='rollover'`)
}

func TestStripeManualAndInvoiceGrantsShareUTCDate(t *testing.T) {
	for _, manualFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("manual_first_%v", manualFirst), func(t *testing.T) {
			f := newBillingFixture(t)
			start := billingNow.AddDate(0, 0, -2)
			manualStart := time.Date(start.Year(), start.Month(), 1, 0, 0, 0, 0, time.UTC)
			manual := func() {
				if err := ledger.GrantPeriod(t.Context(), f.pool, f.workspace, manualStart); err != nil {
					t.Fatal(err)
				}
				f.invariants()
			}
			if manualFirst {
				manual()
			}
			f.deliver("evt_overlap", "invoice.paid", start, paidInvoice("in_overlap", f.workspace, "price_team", start), nil)
			if manualFirst {
				f.outcome("evt_overlap", issuePeriodOccupied, true)
				billingValue(f, 0, `SELECT count(*) FROM billing_grants`)
				billingValue(f, int64(500), `SELECT granted FROM credit_buckets`)
			} else {
				manual()
				f.outcome("evt_overlap", "", true)
				billingValue(f, 1, `SELECT count(*) FROM billing_grants`)
				billingValue(f, int64(2500), `SELECT granted FROM credit_buckets`)
			}
			billingValue(f, 1, `SELECT count(*) FROM credit_buckets`)
		})
	}
}

func TestStripeRejectsIneligibleInvoices(t *testing.T) {
	f := newBillingFixture(t)
	start := billingNow.AddDate(0, 0, -2)
	for i, tc := range []struct {
		name  string
		edit  func(map[string]any)
		issue eventIssue
	}{
		{"draft", func(o map[string]any) { o["status"] = "draft" }, ""},
		{"void", func(o map[string]any) { o["status"] = "void" }, ""},
		{"uncollectible", func(o map[string]any) { o["status"] = "uncollectible" }, ""},
		{"not paid", func(o map[string]any) { o["status"] = "open" }, ""},
		{"fractional quantity", func(o map[string]any) { invoiceLine(o)["quantity_decimal"] = "1.5" }, issueQuantity},
		{"no subscription", func(o map[string]any) { delete(o, "parent") }, issuePaidInvoice},
		{"zero total", func(o map[string]any) { o["total"] = 0 }, issuePaidInvoice},
		{"proration only", func(o map[string]any) {
			o["lines"] = map[string]any{"data": []map[string]any{recurringLine("price_solo", start, true)}}
		}, issuePaidInvoice},
		{"truncated", func(o map[string]any) { o["lines"].(map[string]any)["has_more"] = true }, issueAmbiguousLines},
		{"multiple recurring", func(o map[string]any) {
			o["lines"] = map[string]any{"data": []map[string]any{recurringLine("price_solo", start, false), recurringLine("price_team", start, false)}}
		}, issueAmbiguousLines},
		{"unknown price", func(o map[string]any) {
			o["lines"] = map[string]any{"data": []map[string]any{recurringLine("price_unknown", start, false)}}
		}, issueUnknownPrice},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := *f
			fixture.t = t
			f := &fixture
			id := fmt.Sprintf("evt_ineligible_%d", i)
			obj := paidInvoice(fmt.Sprintf("in_ineligible_%d", i), f.workspace, "price_solo", start)
			tc.edit(obj)
			f.deliver(id, "invoice.paid", start, obj, nil)
			f.outcome(id, tc.issue, true)
			billingValue(f, 0, `SELECT count(*) FROM billing_grants`)
			billingValue(f, 0, `SELECT count(*) FROM credit_buckets`)
		})
	}
}

func TestStripeFlagsWorkspaceAccountAndVersionMismatches(t *testing.T) {
	f := newBillingFixture(t)
	var alerts bytes.Buffer
	originalLog := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&alerts, nil)))
	t.Cleanup(func() { slog.SetDefault(originalLog) })
	start := billingNow.AddDate(0, 0, -1)
	unknown := "00000000-0000-0000-0000-000000000999"
	f.deliver("evt_unknown_workspace", "invoice.paid", start, paidInvoice("in_bad", unknown, "price_solo", start), nil)
	f.outcome("evt_unknown_workspace", issueMissingWS, true)
	f.deliver("evt_bind", "checkout.session.completed", start, checkout(f.workspace, "subscription", "paid"), nil)
	f.deliver("evt_mismatch", "invoice.paid", start, paidInvoice("in_bad", unknown, "price_solo", start), nil)
	f.outcome("evt_mismatch", issueLinkMismatch, true)
	badCustomer := paidInvoice("in_customer_mismatch", f.workspace, "price_solo", start)
	badCustomer["customer"] = "cus_someone_else"
	f.deliver("evt_customer_mismatch", "invoice.paid", start, badCustomer, nil)
	f.outcome("evt_customer_mismatch", issueLinkMismatch, true)
	badSub := subscription(f.workspace, "sub_someone_else", "price_team", "active", start)
	f.deliver("evt_sub_mismatch", "customer.subscription.created", start, badSub, issueReplacementPending)
	f.outcome("evt_sub_mismatch", issueReplacementPending, false)
	for i, tc := range []struct {
		env   map[string]any
		issue eventIssue
	}{
		{map[string]any{"account": "acct_other"}, issueForeignAccount},
		{map[string]any{"context": "acct_other"}, issueForeignAccount},
		{map[string]any{"api_version": "2024-10-28.acacia"}, issueVersion},
	} {
		id := fmt.Sprintf("evt_env_%d", i)
		payload := billingPayload(t, id, "invoice.paid", start, paidInvoice("in_bad", f.workspace, "price_solo", start), tc.env)
		if err := f.receive(t.Context(), payload); err != nil {
			t.Fatal(err)
		}
		f.outcome(id, tc.issue, true)
		f.invariants()
	}
	billingValue(f, 1, `SELECT count(*) FROM billing_accounts`)
	billingValue(f, 0, `SELECT count(*) FROM billing_grants`)
	for _, issue := range []eventIssue{issueMissingWS, issueLinkMismatch, issueReplacementPending, issueForeignAccount, issueVersion} {
		if !strings.Contains(alerts.String(), "reason="+string(issue)) {
			t.Errorf("missing operator warning for %s", issue)
		}
	}
	if strings.Contains(alerts.String(), f.workspace) || strings.Contains(alerts.String(), customer) {
		t.Fatal("operator warning exposed the workspace or customer")
	}
}

func TestStripePacksArePaidFixedAndDedupedByPayment(t *testing.T) {
	f := newBillingFixture(t)
	start := billingNow.Add(-time.Hour)
	f.deliver("evt_unpaid_pack", "checkout.session.completed", start, checkout(f.workspace, "payment", "unpaid"), nil)
	zero := checkout(f.workspace, "payment", "paid")
	zero["amount_total"] = 0
	f.deliver("evt_zero_pack", "checkout.session.completed", start, zero, nil)
	billingValue(f, 0, `SELECT count(*) FROM billing_grants`)
	pack := checkout(f.workspace, "payment", "paid")
	pack["metadata"].(map[string]any)["credits"] = "99999999"
	f.deliver("evt_paid_pack", "checkout.session.async_payment_succeeded", start, pack, nil)
	pack["id"] = "cs_duplicate_payment"
	f.deliver("evt_duplicate_pack", "checkout.session.completed", start, pack, nil)
	billingValue(f, int64(125), `SELECT credits FROM billing_grants WHERE source_id='pi_pack' AND kind='topup'`)
	billingValue(f, 1, `SELECT count(*) FROM credit_buckets WHERE bucket_type='topup'`)
	billingValue(f, true, `SELECT expires_at=$1 AND period_start IS NULL FROM credit_buckets WHERE bucket_type='topup'`, start.AddDate(1, 0, 0))
	pack["payment_intent"] = "pi_unknown_pack"
	pack["metadata"].(map[string]any)["rowan_price_id"] = "price_solo"
	f.deliver("evt_unknown_pack", "checkout.session.completed", start, pack, nil)
	f.outcome("evt_unknown_pack", issueUnknownPrice, true)
	billingValue(f, 1, `SELECT count(*) FROM billing_grants`)
}

func TestStripeFailureCancellationAndMoneyReversals(t *testing.T) {
	f := newBillingFixture(t)
	start := billingNow.AddDate(0, 0, -10)
	end := start.AddDate(0, 1, 0)
	f.deliver("evt_create", "customer.subscription.created", start, subscription(f.workspace, subID, "price_team", "active", start), nil)
	failed := paidInvoice("in_cycle", "", "price_team", start)
	failed["status"] = "open"
	f.deliver("evt_failed", "invoice.payment_failed", start.Add(time.Second), failed, nil)
	billingValue(f, "past_due", `SELECT status FROM billing_accounts`)
	billingValue(f, 0, `SELECT count(*) FROM billing_grants`)
	paidAt := start.Add(time.Minute)
	paid := paidInvoice("in_cycle", "", "price_team", start)
	f.deliver("evt_paid", "invoice.paid", paidAt, paid, nil)
	f.deliver("evt_stale_failure", "invoice.payment_failed", start.Add(2*time.Second), failed, nil)
	billingValue(f, "active", `SELECT status FROM billing_accounts`)
	for _, tc := range []struct {
		id, typ string
		issue   eventIssue
	}{
		{"evt_refund", "charge.refunded", issueRefund},
		{"evt_dispute", "charge.dispute.created", issueDispute},
	} {
		f.deliver(tc.id, tc.typ, billingNow, map[string]any{"id": "ch_original"}, nil)
		f.outcome(tc.id, tc.issue, true)
	}
	ended := billingNow.Add(-time.Hour)
	deletion := subscription("", subID, "price_team", "canceled", start)
	deletion["ended_at"] = ended.Unix()
	f.deliver("evt_deleted", "customer.subscription.deleted", ended, deletion, nil)
	f.deliver("evt_same_second_update", "customer.subscription.updated", ended, subscription("", subID, "price_fund", "active", start), nil)
	f.deliver("evt_invoice_after_cancel", "invoice.paid", ended.Add(time.Minute), paidInvoice("in_after_cancel", "", "price_team", end), nil)
	f.outcome("evt_invoice_after_cancel", issueCanceledInvoice, true)
	billingValue(f, "canceled", `SELECT status FROM billing_accounts`)
	billingValue(f, 1, `SELECT count(*) FROM billing_grants`)
	for _, sweep := range []struct {
		when time.Time
		want string
	}{{end.Add(-time.Second), "deal_team"}, {end, "solo"}} {
		if err := f.intake.downgradeCanceled(t.Context(), sweep.when); err != nil {
			t.Fatal(err)
		}
		billingValue(f, sweep.want, `SELECT tier FROM workspaces WHERE id=$1`, f.workspace)
		billingValue(f, sweep.want, `SELECT tier FROM billing_accounts`)
		billingValue(f, int64(2500), `SELECT balance_remaining FROM credit_buckets`)
		f.invariants()
	}
}

func TestLatePaymentForOlderPeriodKeepsCurrentFailure(t *testing.T) {
	f := newBillingFixture(t)
	current := billingNow.AddDate(0, 0, -2)
	previous := current.AddDate(0, -1, 0)
	f.deliver("evt_latest_state", "customer.subscription.created", current, subscription(f.workspace, subID, "price_team", "active", current), nil)
	failed := paidInvoice("in_failed_renewal", "", "price_team", current)
	failed["status"] = "open"
	f.deliver("evt_failed_renewal", "invoice.payment_failed", current.Add(time.Minute), failed, nil)
	f.deliver("evt_previous_paid_late", "invoice.paid", billingNow, paidInvoice("in_previous_paid", "", "price_solo", previous), nil)
	billingValue(f, int64(500), `SELECT credits FROM billing_grants WHERE source_id='in_previous_paid'`)
	billingValue(f, "past_due", `SELECT status FROM billing_accounts`)
}

func TestStripeReplacementKeepsCanceledSubscriptionHistory(t *testing.T) {
	f := newBillingFixture(t)
	start := billingNow.AddDate(0, -1, 0)
	ended := billingNow.Add(-time.Hour)
	f.deliver("evt_canceled", "customer.subscription.deleted", ended, subscription(f.workspace, subID, "price_team", "canceled", start), nil)
	newInvoice := paidInvoice("in_replacement", "", "price_fund", billingNow)
	newInvoice["parent"].(map[string]any)["subscription_details"].(map[string]any)["subscription"] = "sub_replacement"
	line := recurringLine("price_fund", billingNow, false)
	line["parent"].(map[string]any)["subscription_item_details"].(map[string]any)["subscription"] = "sub_replacement"
	newInvoice["lines"] = map[string]any{"data": []map[string]any{line}}
	f.deliver("evt_new_invoice_before_state", "invoice.paid", billingNow, newInvoice, issueMissingLink)
	replacement := subscription("", "sub_replacement", "price_fund", "active", billingNow)
	f.deliver("evt_replacement", "customer.subscription.created", billingNow, replacement, nil)
	if err := f.intake.retryLinked(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.outcome("evt_new_invoice_before_state", "", true)
	billingValue(f, int64(7500), `SELECT credits FROM billing_grants WHERE source_id='in_replacement'`)
	f.invariants()
	f.deliver("evt_old_paid", "invoice.paid", start, paidInvoice("in_old", "", "price_team", start), nil)
	f.deliver("evt_old_failed", "invoice.payment_failed", billingNow, func() map[string]any {
		obj := paidInvoice("in_old_failed", "", "price_team", start)
		obj["status"] = "open"
		return obj
	}(), nil)
	billingValue(f, int64(2500), `SELECT credits FROM billing_grants WHERE source_id='in_old'`)
	billingValue(f, "fund", `SELECT tier FROM workspaces WHERE id=$1`, f.workspace)
	billingValue(f, "active", `SELECT status FROM billing_accounts WHERE subscription_id='sub_replacement'`)
}

func TestStripeConcurrentEventsAndReservations(t *testing.T) {
	f := newBillingFixture(t)
	start := billingNow.AddDate(0, -1, -5)
	if err := ledger.GrantTopup(t.Context(), f.pool, f.workspace, 300, start); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	open := make(chan struct{})
	outcomes := make(chan error, 6)
	first := billingPayload(t, "evt_concurrent_paid", "invoice.paid", start, paidInvoice("in_concurrent", f.workspace, "price_solo", start), nil)
	sameSource := billingPayload(t, "evt_same_source", "invoice.paid", start, paidInvoice("in_concurrent", f.workspace, "price_solo", start), nil)
	next := billingPayload(t, "evt_next_invoice", "invoice.paid", start.AddDate(0, 1, 0), paidInvoice("in_next", f.workspace, "price_team", start.AddDate(0, 1, 0)), nil)
	pack := billingPayload(t, "evt_concurrent_pack", "checkout.session.completed", start, checkout(f.workspace, "payment", "paid"), nil)
	var wg sync.WaitGroup
	for _, body := range [][]byte{first, first, sameSource, next, pack} {
		wg.Go(func() {
			<-open
			outcomes <- f.receive(ctx, body)
		})
	}
	wg.Go(func() {
		<-open
		_, err := ledger.Reserve(ctx, f.pool, ledger.ReserveRequest{WorkspaceID: f.workspace, IdempotencyKey: "concurrent", Amount: 25}, billingNow)
		outcomes <- err
	})
	close(open)
	wg.Wait()
	close(outcomes)
	for err := range outcomes {
		if err != nil {
			t.Fatal(err)
		}
	}
	billingValue(f, 3, `SELECT count(*) FROM billing_grants`)
	billingValue(f, 4, `SELECT count(*) FROM credit_buckets`)
	billingValue(f, 1, `SELECT count(*) FROM credit_reservations`)
	f.invariants()
}

func TestStripeLedgerFailureRollsBackSourceAndRetries(t *testing.T) {
	f := newBillingFixture(t)
	ctx := t.Context()
	if _, err := f.pool.Exec(ctx, `CREATE FUNCTION reject_billing_grant() RETURNS trigger LANGUAGE plpgsql AS
		$$ BEGIN RAISE EXCEPTION 'test ledger write failure'; END $$;
		CREATE TRIGGER reject_entry BEFORE INSERT ON credit_ledger_entries
		FOR EACH ROW EXECUTE FUNCTION reject_billing_grant()`); err != nil {
		t.Fatal(err)
	}
	invoice := paidInvoice("in_rollback", f.workspace, "price_solo", billingNow)
	f.deliver("evt_rollback", "invoice.paid", billingNow, invoice, errProcessEvent)
	f.outcome("evt_rollback", "processing_failed", false)
	billingValue(f, 0, `SELECT count(*) FROM billing_grants`)
	billingValue(f, 0, `SELECT count(*) FROM billing_accounts`)
	billingValue(f, 0, `SELECT count(*) FROM credit_buckets`)
	if _, err := f.pool.Exec(ctx, `DROP TRIGGER reject_entry ON credit_ledger_entries`); err != nil {
		t.Fatal(err)
	}
	f.deliver("evt_rollback", "invoice.paid", billingNow, invoice, nil)
	f.outcome("evt_rollback", "", true)
	billingValue(f, 1, `SELECT count(*) FROM billing_grants`)
	billingValue(f, 1, `SELECT count(*) FROM credit_buckets`)
}

func TestParseProcessorConfig(t *testing.T) {
	cfg, err := ParseProcessorConfig("price_solo=solo,price_pack=pack:100000")
	if err != nil || cfg.prices["price_solo"] != (price{tier: ledger.Solo, credits: 500}) ||
		cfg.prices["price_pack"] != (price{credits: maxPackCredits}) {
		t.Fatalf("parsed configuration = %#v, error = %v", cfg, err)
	}
	for _, invalid := range []string{
		"price_solo", "not_a_price=solo", "price_solo=unknown", "price_solo=solo,price_solo=fund",
		"price_solo=solo,", "price_solo =solo", "price_solo=solo ", "price_pack=pack:0",
		"price_pack=pack:-1", "price_pack=pack:+1", "price_pack=pack:01", "price_pack=pack:100001",
		"price_pack=pack:999999999999999999999999", "price_pack=pack:10.5",
	} {
		if _, err := ParseProcessorConfig(invalid); err == nil {
			t.Errorf("accepted invalid price configuration %q", invalid)
		}
	}
}
