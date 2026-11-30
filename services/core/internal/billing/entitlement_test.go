package billing

import (
	"context"
	"fmt"
	"testing"
	"time"
)

const replacementSub = "sub_replacement"

func invoiceForSubscription(id, workspace, sub, price string, start time.Time) map[string]any {
	invoice := paidInvoice(id, workspace, price, start)
	invoice["parent"].(map[string]any)["subscription_details"].(map[string]any)["subscription"] = sub
	invoiceLine(invoice)["parent"].(map[string]any)["subscription_item_details"].(map[string]any)["subscription"] = sub
	return invoice
}

func invoiceLine(invoice map[string]any) map[string]any {
	return invoice["lines"].(map[string]any)["data"].([]map[string]any)[0]
}

func subscriptionItem(sub map[string]any) map[string]any {
	return sub["items"].(map[string]any)["data"].([]map[string]any)[0]
}

func (f *billingFixture) tier(want string) {
	f.t.Helper()
	billingValue(f, want, `SELECT tier FROM workspaces WHERE id=$1`, f.workspace)
}

func TestStripeTierRequiresPaidActivePeriodInEitherOrder(t *testing.T) {
	for _, invoiceFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("invoice_first_%v", invoiceFirst), func(t *testing.T) {
			f := newBillingFixture(t)
			start := billingNow.Add(-time.Hour)
			invoice := paidInvoice("in_paid", f.workspace, "price_team", start)
			sub := subscription(f.workspace, subID, "price_team", "active", start)
			pay := func() { f.deliver("evt_paid", "invoice.paid", start, invoice, nil) }
			activate := func() { f.deliver("evt_active", "customer.subscription.updated", start, sub, nil) }

			if invoiceFirst {
				pay()
				f.tier("solo")
				activate()
			} else {
				activate()
				f.tier("solo")
				pay()
			}
			f.tier("deal_team")
			f.deliver("evt_upgrade", "customer.subscription.updated", start.Add(time.Second),
				subscription("", subID, "price_fund", "active", start), nil)
			f.tier("deal_team")
		})
	}
}

func TestStripeNonEntitledStatesPreserveOnlyPreviouslyPaidTier(t *testing.T) {
	for _, state := range []string{"incomplete", "trialing", "past_due", "unpaid", "paused", "canceled", "incomplete_expired"} {
		t.Run(state, func(t *testing.T) {
			f := newBillingFixture(t)
			start := billingNow.Add(-time.Hour)
			end := start.AddDate(0, 1, 0)
			f.deliver("evt_active", "customer.subscription.created", start,
				subscription(f.workspace, subID, "price_team", "active", start), nil)
			f.deliver("evt_paid", "invoice.paid", start, paidInvoice("in_paid", "", "price_team", start), nil)
			f.tier("deal_team")
			// A fresh unpaid snapshot may point at a different price and period.
			at := start.Add(time.Second)
			snapshot := subscription("", subID, "price_fund", state, end)
			snapshot["created"] = start.Unix()
			f.deliver("evt_state", "customer.subscription.updated", at, snapshot, nil)
			f.tier("deal_team")
			for _, sweep := range []struct {
				at   time.Time
				tier string
			}{{end.Add(-time.Second), "deal_team"}, {end, "solo"}} {
				if err := f.intake.downgradeCanceled(t.Context(), sweep.at); err != nil {
					t.Fatal(err)
				}
				f.tier(sweep.tier)
				f.invariants()
			}
		})
	}
}

func TestStripeIncompleteExpiredKeepsBaselineAndFreesWorkspace(t *testing.T) {
	f := newBillingFixture(t)
	if _, err := f.pool.Exec(t.Context(), `UPDATE workspaces SET tier='deal_team' WHERE id=$1`, f.workspace); err != nil {
		t.Fatal(err)
	}
	start := billingNow.Add(-time.Hour)
	f.deliver("evt_incomplete", "customer.subscription.created", start,
		subscription(f.workspace, subID, "price_fund", "incomplete", start), nil)
	f.tier("deal_team")
	at := start.Add(time.Minute)
	f.deliver("evt_expired", "customer.subscription.updated", at,
		subscription("", subID, "price_fund", "incomplete_expired", start), nil)
	f.tier("deal_team")
	f.deliver("evt_replacement", "customer.subscription.created", at,
		subscription("", replacementSub, "price_fund", "active", at), nil)
	f.tier("deal_team")
	billingValue(f, replacementSub, `SELECT subscription_id FROM billing_accounts`)
	f.deliver("evt_paid", "invoice.paid", at, invoiceForSubscription("in_new", "", replacementSub, "price_fund", at), nil)
	f.tier("fund")
}

func TestStripeReplacementWaitsForTerminalStateAtSameSecond(t *testing.T) {
	for _, replacementFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("replacement_first_%v", replacementFirst), func(t *testing.T) {
			f := newBillingFixture(t)
			start := billingNow.Add(-time.Hour)
			at := start.Add(time.Minute)
			f.deliver("evt_old", "customer.subscription.created", start,
				subscription(f.workspace, subID, "price_team", "active", start), nil)
			cancel := func() {
				f.deliver("evt_canceled", "customer.subscription.deleted", at,
					subscription("", subID, "price_team", "canceled", start), nil)
			}
			replacement := subscription("", replacementSub, "price_fund", "active", at)
			if replacementFirst {
				f.deliver("evt_replacement", "customer.subscription.created", at, replacement, issueReplacementPending)
				f.outcome("evt_replacement", issueReplacementPending, false)
				billingValue(f, subID, `SELECT subscription_id FROM billing_accounts`)
				cancel()
				if err := f.intake.retryLinked(t.Context()); err != nil {
					t.Fatal(err)
				}
			} else {
				cancel()
				f.deliver("evt_replacement", "customer.subscription.created", at, replacement, nil)
			}
			f.outcome("evt_replacement", "", true)
			billingValue(f, replacementSub, `SELECT subscription_id FROM billing_accounts`)
			f.invariants()
		})
	}
}

func TestStripeOverlappingSubscriptionStaysFlaggedAfterCancellation(t *testing.T) {
	f := newBillingFixture(t)
	start := billingNow.Add(-time.Hour)
	at := start.Add(time.Minute)
	f.deliver("evt_old", "customer.subscription.created", start,
		subscription(f.workspace, subID, "price_team", "active", start), nil)
	overlap := subscription("", replacementSub, "price_fund", "active", start)
	f.deliver("evt_overlap", "customer.subscription.created", start, overlap, issueReplacementPending)
	f.deliver("evt_canceled", "customer.subscription.deleted", at, subscription("", subID, "price_team", "canceled", start), nil)
	// A newer event about the same object cannot conceal when Stripe created it.
	f.deliver("evt_overlap_update", "customer.subscription.updated", at.Add(time.Second), overlap, nil)
	f.outcome("evt_overlap_update", issueConcurrentSubscription, true)
	if err := f.intake.retryLinked(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.outcome("evt_overlap", issueConcurrentSubscription, true)
	billingValue(f, subID, `SELECT subscription_id FROM billing_accounts`)
	f.tier("solo")
	f.invariants()
}

func TestStripeReplacementPendingRetryIsBounded(t *testing.T) {
	f := newBillingFixture(t)
	start := billingNow.Add(-time.Hour)
	f.deliver("evt_old", "customer.subscription.created", start,
		subscription(f.workspace, subID, "price_team", "active", start), nil)
	f.deliver("evt_pending", "customer.subscription.created", billingNow,
		subscription("", replacementSub, "price_fund", "active", billingNow), issueReplacementPending)
	if _, err := f.pool.Exec(t.Context(), `UPDATE billing_events SET replacement_retry_until=clock_timestamp()-interval '1 second',
		link_retry_at=clock_timestamp() WHERE event_id='evt_pending'`); err != nil {
		t.Fatal(err)
	}
	if err := f.intake.retryLinked(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.outcome("evt_pending", issueConcurrentSubscription, true)
	billingValue(f, subID, `SELECT subscription_id FROM billing_accounts`)
}

func TestStripeSameDayResubscribeGrantsBothPaidPeriods(t *testing.T) {
	for _, newInvoiceFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("new_invoice_first_%v", newInvoiceFirst), func(t *testing.T) {
			f := newBillingFixture(t)
			start := billingNow.Add(-time.Hour)
			canceled := start.Add(time.Minute)
			replaced := canceled.Add(time.Second)
			f.deliver("evt_old", "customer.subscription.created", start,
				subscription(f.workspace, subID, "price_team", "active", start), nil)
			oldPayment := func() {
				f.deliver("evt_old_paid", "invoice.paid", start, paidInvoice("in_old", "", "price_team", start), nil)
				f.outcome("evt_old_paid", "", true)
			}
			if !newInvoiceFirst {
				oldPayment()
			}
			f.deliver("evt_canceled", "customer.subscription.deleted", canceled,
				subscription("", subID, "price_team", "canceled", start), nil)
			f.deliver("evt_new", "customer.subscription.created", replaced,
				subscription("", replacementSub, "price_fund", "active", replaced), nil)
			f.deliver("evt_new_paid", "invoice.paid", replaced,
				invoiceForSubscription("in_new", "", replacementSub, "price_fund", replaced), nil)
			f.outcome("evt_new_paid", "", true)
			if newInvoiceFirst {
				oldPayment()
			}
			f.deliver("evt_new_duplicate", "invoice.paid", replaced,
				invoiceForSubscription("in_new_duplicate", "", replacementSub, "price_fund", replaced), nil)
			f.outcome("evt_new_duplicate", issuePeriodOccupied, true)
			billingValue(f, 2, `SELECT count(*) FROM billing_grants`)
			billingValue(f, "rollover", `SELECT bucket_type FROM credit_buckets WHERE granted=2500`)
			billingValue(f, "included", `SELECT bucket_type FROM credit_buckets WHERE granted=7500`)
			f.tier("fund")
		})
	}
}

func TestStripeQuantityMustBeOne(t *testing.T) {
	for _, quantity := range []int{0, 2, -1} {
		t.Run(fmt.Sprint(quantity), func(t *testing.T) {
			f := newBillingFixture(t)
			start := billingNow.Add(-time.Hour)
			sub := subscription(f.workspace, subID, "price_team", "active", start)
			subscriptionItem(sub)["quantity"] = quantity
			f.deliver("evt_quantity_sub", "customer.subscription.created", start, sub, nil)
			f.outcome("evt_quantity_sub", issueQuantity, true)
			invoice := paidInvoice("in_quantity", f.workspace, "price_team", start)
			invoiceLine(invoice)["quantity"] = quantity
			f.deliver("evt_quantity_invoice", "invoice.paid", start, invoice, nil)
			f.outcome("evt_quantity_invoice", issueQuantity, true)
			invoiceLine(invoice)["quantity"] = 1
			f.deliver("evt_unit_invoice", "invoice.paid", start, invoice, nil)
			f.outcome("evt_unit_invoice", issueQuantity, true)
			billingValue(f, 0, `SELECT count(*) FROM billing_grants`)
			f.tier("solo")
		})
	}
}

func TestStripePaidCustomerBalanceInvoiceGrants(t *testing.T) {
	f := newBillingFixture(t)
	start := billingNow.Add(-time.Hour)
	f.deliver("evt_active", "customer.subscription.created", start,
		subscription(f.workspace, subID, "price_team", "active", start), nil)
	invoice := paidInvoice("in_balance", "", "price_team", start)
	invoice["amount_paid"], invoice["amount_due"] = 0, 0
	f.deliver("evt_balance", "invoice.paid", start, invoice, nil)
	f.outcome("evt_balance", "", true)
	billingValue(f, 1, `SELECT count(*) FROM billing_grants`)
	f.tier("deal_team")
}

func TestStripeCreditNotesAreFlagged(t *testing.T) {
	f := newBillingFixture(t)
	f.deliver("evt_grant", "invoice.paid", billingNow, paidInvoice("in_note", f.workspace, "price_team", billingNow), nil)
	for _, action := range []string{"created", "updated", "voided"} {
		f.deliver("evt_"+action, "credit_note."+action, billingNow, map[string]any{"id": "cn_billing"}, nil)
		f.outcome("evt_"+action, issueCreditNote, true)
		billingValue(f, int64(2500), `SELECT balance_remaining FROM credit_buckets`)
	}
}

func TestStripePaidPackNeedsCustomerAndPaymentIntent(t *testing.T) {
	f := newBillingFixture(t)
	for _, field := range []string{"customer", "payment_intent"} {
		session := checkout(f.workspace, "payment", "paid")
		delete(session, field)
		f.deliver("evt_no_"+field, "checkout.session.completed", billingNow, session, nil)
		f.outcome("evt_no_"+field, issueMalformed, true)
		billingValue(f, 0, `SELECT count(*) FROM billing_grants`)
	}
}

func TestStripeDowngradeConcurrentWithResubscription(t *testing.T) {
	f := newBillingFixture(t)
	// Seed an expired entitlement and keep the processor clock before expiry.
	processor := f.intake.processor.(*stripeProcessor)
	oldStart := billingNow.Add(-time.Hour)
	oldEnd := oldStart.AddDate(0, 1, 0)
	f.deliver("evt_old", "customer.subscription.created", oldStart,
		subscription(f.workspace, subID, "price_team", "active", oldStart), nil)
	f.deliver("evt_old_paid", "invoice.paid", oldStart, paidInvoice("in_old", "", "price_team", oldStart), nil)
	f.deliver("evt_deleted", "customer.subscription.deleted", billingNow,
		subscription("", subID, "price_team", "canceled", oldStart), nil)
	f.tier("deal_team")

	processor.now = func() time.Time { return oldEnd }
	at := oldEnd
	state := billingPayload(t, "evt_new", "customer.subscription.created", at,
		subscription("", replacementSub, "price_fund", "active", at), nil)
	payment := billingPayload(t, "evt_new_paid", "invoice.paid", at,
		invoiceForSubscription("in_new", "", replacementSub, "price_fund", at), nil)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	start := make(chan struct{})
	outcomes := make(chan error, 2)
	go func() {
		<-start
		outcomes <- f.intake.downgradeCanceled(ctx, oldEnd)
	}()
	go func() {
		<-start
		if err := f.receive(ctx, state); err != nil {
			outcomes <- err
			return
		}
		outcomes <- f.receive(ctx, payment)
	}()
	close(start)
	for range 2 {
		if err := <-outcomes; err != nil {
			t.Fatal(err)
		}
	}
	f.tier("fund")
	billingValue(f, 2, `SELECT count(*) FROM billing_grants`)
	f.invariants()
}

func TestStripeInvoiceAndServiceStartCanEqualCancellationSecond(t *testing.T) {
	f := newBillingFixture(t)
	at := billingNow.Add(-time.Hour)
	f.deliver("evt_deleted", "customer.subscription.deleted", at,
		subscription(f.workspace, subID, "price_team", "canceled", at), nil)
	f.deliver("evt_paid", "invoice.paid", at, paidInvoice("in_same_second", "", "price_team", at), nil)
	f.outcome("evt_paid", "", true)
	billingValue(f, 1, `SELECT count(*) FROM billing_grants`)
	f.tier("solo")
}

func TestStripePaidInvoiceCannotEntitleInactiveSubscription(t *testing.T) {
	for _, state := range []string{"incomplete", "trialing", "past_due", "unpaid", "paused"} {
		t.Run(state, func(t *testing.T) {
			f := newBillingFixture(t)
			at := billingNow.Add(-time.Hour)
			f.deliver("evt_state", "customer.subscription.created", at,
				subscription(f.workspace, subID, "price_fund", state, at), nil)
			f.tier("solo")
			f.deliver("evt_paid", "invoice.paid", at, paidInvoice("in_inactive", "", "price_fund", at), nil)
			billingValue(f, 1, `SELECT count(*) FROM billing_grants`)
			f.tier("solo")
		})
	}
}
