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
	if err := pool.QueryRow(t.Context(), `INSERT INTO workspaces (name,tier,base_tier) VALUES ('billing','solo','solo') RETURNING id::text`).Scan(&workspace); err != nil {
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
	start := billingNow.AddDate(0, -4, 0)
	invoice := paidInvoice("in_delayed", "", "price_team", start)
	invoice["client_reference_id"] = f.workspace // Untrusted, even if it names a real workspace.
	invoice["metadata"] = map[string]any{"rowan_workspace_id": f.workspace}
	body := billingPayload(t, "evt_delayed", "invoice.paid", start, invoice, nil)
	if err := f.intake.Receive(t.Context(), body, testSignature(body, "fake_secret", start), start); err != issueMissingLink {
		t.Fatalf("original delivery returned %v", err)
	}
	if _, err := f.pool.Exec(t.Context(), `UPDATE billing_events
		SET link_retry_at=clock_timestamp()-interval '4 months' WHERE event_id='evt_delayed'`); err != nil {
		t.Fatal(err)
	}
	f.outcome("evt_delayed", issueMissingLink, false)
	if err := f.intake.retryLinked(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.outcome("evt_delayed", issueMissingLink, false)
	billingValue(f, 0, `SELECT count(*) FROM billing_grants`)
	f.deliver("evt_checkout", "checkout.session.completed", billingNow, checkout(f.workspace, "subscription", "paid"), nil)
	if err := f.intake.retryLinked(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.outcome("evt_delayed", "", true)
	billingValue(f, int64(2500), `SELECT credits FROM billing_grants WHERE source_id='in_delayed' AND workspace_id=$1`, f.workspace)
	f.deliver("evt_delayed", "invoice.paid", start, invoice, nil)
	f.tier("solo")
	billingValue(f, 1, `SELECT count(*) FROM billing_paid_periods`)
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
	f.outcome("evt_next", issueProration, true)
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

func TestStripeManualAndInvoiceGrantOverlap(t *testing.T) {
	for _, manualFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("manual_first_%v", manualFirst), func(t *testing.T) {
			f := newBillingFixture(t)
			start := billingNow.Add(-time.Hour)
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
			billingValue(f, 1, `SELECT count(*) FROM billing_paid_periods`)
			f.tier("deal_team")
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
		{"negative line", func(o map[string]any) { invoiceLine(o)["amount"] = -1 }, issuePaidInvoice},
		{"quantity over one", func(o map[string]any) { invoiceLine(o)["quantity"] = 2 }, issueQuantity},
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
			billingValue(f, 0, `SELECT count(*) FROM billing_paid_periods`)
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
	for _, issue := range []eventIssue{issueMissingWS, issueLinkMismatch, issueForeignAccount, issueVersion} {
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

func TestStripeFlagsWithoutClawback(t *testing.T) {
	f := newBillingFixture(t)
	start := billingNow.AddDate(0, 0, -10)
	f.deliver("evt_paid", "invoice.paid", start, paidInvoice("in_cycle", f.workspace, "price_team", start), nil)
	failed := paidInvoice("in_cycle", "", "price_team", start)
	failed["status"] = "open"
	scheduled := subscription("", subID, "price_team", "active", start)
	scheduled["cancel_at_period_end"] = true
	for _, tc := range []struct {
		typ    string
		object map[string]any
		issue  eventIssue
	}{
		{"invoice.payment_failed", failed, issuePaymentFailed},
		{"charge.refunded", map[string]any{"id": "ch_original"}, issueRefund},
		{"charge.dispute.created", map[string]any{"id": "dp_original"}, issueDispute},
		{"credit_note.created", map[string]any{"id": "cn_original"}, issueCreditNote},
		{"credit_note.updated", map[string]any{"id": "cn_original"}, issueCreditNote},
		{"credit_note.voided", map[string]any{"id": "cn_original"}, issueCreditNote},
		{"customer.subscription.updated", scheduled, issueCancellation},
		{"customer.subscription.deleted", subscription("", subID, "price_team", "canceled", start), issueCancellation},
	} {
		id := "evt_" + strings.ReplaceAll(tc.typ, ".", "_")
		f.deliver(id, tc.typ, billingNow, tc.object, nil)
		f.outcome(id, tc.issue, true)
		f.tier("deal_team")
		billingValue(f, int64(2500), `SELECT balance_remaining FROM credit_buckets`)
	}
	billingValue(f, "canceled", `SELECT status FROM billing_accounts`)
	billingValue(f, true, `SELECT renewal_at IS NULL FROM billing_accounts`)
	billingValue(f, 1, `SELECT count(*) FROM billing_grants`)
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
	invoice := paidInvoice("in_rollback", f.workspace, "price_team", billingNow)
	f.deliver("evt_rollback", "invoice.paid", billingNow, invoice, errProcessEvent)
	f.outcome("evt_rollback", "processing_failed", false)
	f.tier("solo")
	billingValue(f, 0, `SELECT count(*) FROM billing_grants`)
	billingValue(f, 0, `SELECT count(*) FROM billing_accounts`)
	billingValue(f, 0, `SELECT count(*) FROM billing_paid_periods`)
	billingValue(f, 0, `SELECT count(*) FROM credit_buckets`)
	if _, err := f.pool.Exec(ctx, `DROP TRIGGER reject_entry ON credit_ledger_entries`); err != nil {
		t.Fatal(err)
	}
	f.deliver("evt_rollback", "invoice.paid", billingNow, invoice, nil)
	f.outcome("evt_rollback", "", true)
	f.tier("deal_team")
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

func TestStripeConcurrentConflictingCustomerLinks(t *testing.T) {
	f := newBillingFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var other string
	if err := f.pool.QueryRow(ctx, `INSERT INTO workspaces (name,tier,base_tier)
		VALUES ('other','solo','solo') RETURNING id::text`).Scan(&other); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for index, workspace := range []string{f.workspace, other} {
		suffix := fmt.Sprint(index)
		invoice := invoiceForSubscription("in_conflict"+suffix, workspace, "sub_conflict"+suffix, "price_team", billingNow)
		body := billingPayload(t, "evt_conflict"+suffix, "invoice.paid", billingNow, invoice, nil)
		go func() {
			<-start
			results <- f.receive(ctx, body)
		}()
	}
	close(start)
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	billingValue(f, 1, `SELECT count(*) FROM billing_accounts`)
	billingValue(f, 1, `SELECT count(*) FROM billing_grants g JOIN billing_accounts a USING (workspace_id)`)
	billingValue(f, 1, `SELECT count(*) FROM billing_events WHERE error='workspace_link_mismatch' AND processed_at IS NOT NULL`)
	billingValue(f, 1, `SELECT count(*) FROM credit_buckets`)
	f.invariants()
	if err := ledger.CheckInvariants(ctx, f.pool, other); err != nil {
		t.Fatal(err)
	}
}

func TestStripeLinkedRetryContinuesAfterFailedEvent(t *testing.T) {
	f := newBillingFixture(t)
	ctx := t.Context()
	f.deliver("evt_fail", "invoice.paid", billingNow, paidInvoice("in_fail", "", "price_team", billingNow), issueMissingLink)
	f.deliver("evt_good", "invoice.paid", billingNow, paidInvoice("in_good", "", "price_solo", billingNow), issueMissingLink)
	f.deliver("evt_link", "checkout.session.completed", billingNow, checkout(f.workspace, "subscription", "paid"), nil)
	if _, err := f.pool.Exec(ctx, `UPDATE billing_events SET link_retry_at=clock_timestamp()-interval '1 hour'
		WHERE event_id='evt_fail';
		CREATE FUNCTION reject_team_grant() RETURNS trigger LANGUAGE plpgsql AS
		$$ BEGIN IF NEW.credits=2500 THEN RAISE EXCEPTION 'test retry failure'; END IF; RETURN NEW; END; $$;
		CREATE TRIGGER reject_team BEFORE INSERT ON billing_grants
		FOR EACH ROW EXECUTE FUNCTION reject_team_grant()`); err != nil {
		t.Fatal(err)
	}
	f.intake.maintain(ctx, billingNow)
	f.outcome("evt_fail", issueMissingLink, false)
	f.outcome("evt_good", "", true)
	billingValue(f, true, `SELECT link_retry_at > clock_timestamp() FROM billing_events WHERE event_id='evt_fail'`)
	billingValue(f, 1, `SELECT count(*) FROM billing_grants WHERE source_id='in_good'`)
	f.invariants()
}

func TestStripeInvoiceQuantityDecimal(t *testing.T) {
	for _, tc := range []struct {
		decimal any
		want    error
	}{
		{nil, nil}, {"1", nil}, {"1.000000000000", nil},
		{"", issueQuantity}, {"1.", issueQuantity}, {"01", issueQuantity},
		{"1.000000000001", issueQuantity}, {"0.999999999999", issueQuantity},
		{"1e0", issueQuantity}, {"+1", issueQuantity}, {" 1", issueQuantity},
	} {
		t.Run(fmt.Sprint(tc.decimal), func(t *testing.T) {
			invoice := paidInvoice("in_decimal", "", "price_team", billingNow)
			invoiceLine(invoice)["quantity_decimal"] = tc.decimal
			raw, err := json.Marshal(invoice)
			if err != nil {
				t.Fatal(err)
			}
			var decoded stripeInvoice
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatal(err)
			}
			if _, _, err := paidRecurringLine(decoded); err != tc.want {
				t.Fatalf("quantity_decimal %q returned %v, want %v", tc.decimal, err, tc.want)
			}
		})
	}
}
