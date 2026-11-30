package billing

import (
	"context"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"
)

const secondSub = "sub_second"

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

func TestStripeSweepConcurrentWithResubscription(t *testing.T) {
	f := newBillingFixture(t)
	// Grant the old period before the sweep clock reaches the end of its grace.
	processor := f.intake.processor.(*stripeProcessor)
	oldStart := billingNow.Add(-time.Hour)
	afterGrace := oldStart.AddDate(0, 1, 0).Add(72 * time.Hour)
	f.deliver("evt_old", "customer.subscription.created", oldStart,
		subscription(f.workspace, subID, "price_team", "active", oldStart), nil)
	f.deliver("evt_old_paid", "invoice.paid", oldStart, paidInvoice("in_old", "", "price_team", oldStart), nil)
	f.deliver("evt_deleted", "customer.subscription.deleted", billingNow,
		subscription("", subID, "price_team", "canceled", oldStart), nil)
	f.tier("deal_team")

	processor.now = func() time.Time { return afterGrace }
	at := afterGrace
	state := billingPayload(t, "evt_new", "customer.subscription.created", at,
		subscription("", secondSub, "price_fund", "active", at), nil)
	payment := billingPayload(t, "evt_new_paid", "invoice.paid", at,
		invoiceForSubscription("in_new", "", secondSub, "price_fund", at), nil)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	start := make(chan struct{})
	outcomes := make(chan error, 2)
	go func() {
		<-start
		outcomes <- f.intake.sweepEntitlements(ctx, afterGrace)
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

func (f *billingFixture) sweep(at time.Time) {
	f.t.Helper()
	if err := f.intake.sweepEntitlements(f.t.Context(), at); err != nil {
		f.t.Fatal(err)
	}
	f.invariants()
}

func TestStripeAbandonedSubscriptionNeverBlocksPaidCheckout(t *testing.T) {
	for _, abandonedFirst := range []bool{false, true} {
		t.Run(fmt.Sprint(abandonedFirst), func(t *testing.T) {
			f := newBillingFixture(t)
			at := billingNow.Add(-time.Hour)
			abandoned := func() {
				f.deliver("evt_incomplete", "customer.subscription.created", at.Add(-time.Minute),
					subscription(f.workspace, subID, "price_fund", "incomplete", at.Add(-time.Minute)), nil)
			}
			if abandonedFirst {
				abandoned()
				f.tier("solo")
			}
			session := checkout(f.workspace, "subscription", "paid")
			session["subscription"] = secondSub
			f.deliver("evt_checkout", "checkout.session.completed", at, session, nil)
			f.deliver("evt_paid", "invoice.paid", at, invoiceForSubscription("in_second", "", secondSub, "price_team", at), nil)
			if !abandonedFirst {
				abandoned()
			}
			f.tier("deal_team")
			billingValue(f, 1, `SELECT count(*) FROM billing_grants`)
		})
	}
}

func TestStripeSameSecondInvoiceAndSubscriptionEvents(t *testing.T) {
	for _, order := range []string{"PUD", "PDU", "UPD", "UDP", "DUP", "DPU"} {
		t.Run(order, func(t *testing.T) {
			f := newBillingFixture(t)
			at := billingNow.Add(-time.Hour)
			want := "solo"
			for _, event := range order {
				switch event {
				case 'P':
					f.deliver("evt_paid", "invoice.paid", at, paidInvoice("in_paid", f.workspace, "price_team", at), nil)
					want = "deal_team"
				case 'U':
					f.deliver("evt_active", "customer.subscription.updated", at,
						subscription(f.workspace, subID, "price_fund", "active", at), nil)
				case 'D':
					f.deliver("evt_delete", "customer.subscription.deleted", at,
						subscription(f.workspace, subID, "price_team", "canceled", at), nil)
					f.outcome("evt_delete", issueCancellation, true)
				}
				f.tier(want)
			}
			billingValue(f, 1, `SELECT count(*) FROM billing_grants`)
			end := at.AddDate(0, 1, 0)
			f.sweep(end.Add(72*time.Hour - time.Second))
			f.tier("deal_team")
			f.sweep(end.Add(72 * time.Hour))
			f.tier("solo")
		})
	}
}

func TestStripeRenewalWithSweepAndClockSkew(t *testing.T) {
	for _, order := range []string{"PU", "UP", "P"} {
		for _, skew := range []time.Duration{-3 * time.Minute, 3 * time.Minute} {
			t.Run(fmt.Sprintf("%s/%s", order, skew), func(t *testing.T) {
				f := newBillingFixture(t)
				next := billingNow
				start := next.AddDate(0, -1, 0)
				f.deliver("evt_initial", "invoice.paid", start, paidInvoice("in_initial", f.workspace, "price_team", start), nil)

				clock := next.Add(skew)
				f.intake.processor.(*stripeProcessor).now = func() time.Time { return clock }
				want := "deal_team"
				f.sweep(clock)
				f.tier(want)
				for _, event := range order {
					switch event {
					case 'P':
						f.deliver("evt_renewal", "invoice.paid", next, paidInvoice("in_renewal", "", "price_fund", next), nil)
						if skew > 0 {
							want = "fund"
						}
					case 'U':
						f.deliver("evt_renewal_display", "customer.subscription.updated", next,
							subscription("", subID, "price_fund", "active", next), nil)
						billingValue(f, true, `SELECT renewal_at=$1 FROM billing_accounts`, next.AddDate(0, 1, 0))
					}
					f.tier(want)
					f.sweep(clock)
					f.tier(want)
				}
				f.sweep(next) // A renewal paid before the service start takes effect here.
				f.tier("fund")
				f.sweep(next.Add(72 * time.Hour))
				f.tier("fund")
				billingValue(f, int64(10000), `SELECT sum(balance_remaining)::bigint FROM credit_buckets`)
			})
		}
	}
}

func TestStripeSameDayResubscribeGrantsBothPaidPeriods(t *testing.T) {
	for _, order := range []string{"OND", "ODN", "NOD", "NDO", "DNO", "DON", "ON", "NO"} {
		t.Run(order, func(t *testing.T) {
			f := newBillingFixture(t)
			at := billingNow.Add(-time.Hour)
			f.deliver("evt_checkout", "checkout.session.completed", at, checkout(f.workspace, "subscription", "paid"), nil)
			f.deliver("evt_old_active", "customer.subscription.created", at,
				subscription("", subID, "price_fund", "active", at), nil)
			for _, event := range order {
				switch event {
				case 'O':
					f.deliver("evt_old", "invoice.paid", at, paidInvoice("in_old", "", "price_fund", at), nil)
				case 'N':
					f.deliver("evt_new", "invoice.paid", at.Add(time.Minute),
						invoiceForSubscription("in_new", "", secondSub, "price_team", at.Add(time.Minute)), nil)
				case 'D':
					f.deliver("evt_deleted", "customer.subscription.deleted", at.Add(time.Minute),
						subscription("", subID, "price_fund", "canceled", at), nil)
					f.outcome("evt_deleted", issueCancellation, true)
				}
			}
			billingValue(f, 2, `SELECT count(*) FROM billing_paid_periods`)
			billingValue(f, 2, `SELECT count(*) FROM billing_grants`)
			billingValue(f, "rollover", `SELECT bucket_type FROM credit_buckets WHERE granted=7500`)
			billingValue(f, "included", `SELECT bucket_type FROM credit_buckets WHERE granted=2500`)
			f.tier("fund")
			f.sweep(at.AddDate(0, 1, 0).Add(72 * time.Hour))
			f.tier("deal_team")
		})
	}
}

func TestStripeShiftedStartCannotGrantOverlappingPeriod(t *testing.T) {
	for _, shift := range []time.Duration{-time.Hour, time.Hour} {
		t.Run(shift.String(), func(t *testing.T) {
			f := newBillingFixture(t)
			at := billingNow.Add(-2 * time.Hour)
			f.deliver("evt_paid", "invoice.paid", at, paidInvoice("in_original", f.workspace, "price_team", at), nil)
			f.deliver("evt_shift", "invoice.paid", at.Add(time.Minute),
				paidInvoice("in_shift", "", "price_fund", at.Add(shift)), nil)
			f.outcome("evt_shift", issuePeriodOccupied, true)
			billingValue(f, 1, `SELECT count(*) FROM billing_paid_periods`)
			billingValue(f, int64(2500), `SELECT balance_remaining FROM credit_buckets`)
			f.tier("deal_team")
		})
	}
}

func TestStripeQuantityAndCustomerBalanceUsePaidInvoice(t *testing.T) {
	f := newBillingFixture(t)
	at := billingNow.Add(-time.Hour)
	sub := subscription(f.workspace, subID, "price_team", "active", at)
	subscriptionItem(sub)["quantity"] = 2
	f.deliver("evt_unsupported_sub", "customer.subscription.updated", at, sub, nil)
	f.outcome("evt_unsupported_sub", issueQuantity, true)
	invoice := paidInvoice("in_balance", "", "price_team", at)
	invoice["amount_paid"], invoice["amount_due"], invoice["starting_balance"] = 0, 0, -1700
	invoiceLine(invoice)["quantity"] = 2
	f.deliver("evt_quantity", "invoice.paid", at, invoice, nil)
	f.outcome("evt_quantity", issueQuantity, true)
	f.tier("solo")
	invoiceLine(invoice)["quantity"] = 1
	f.deliver("evt_balance", "invoice.paid", at, invoice, nil)
	f.outcome("evt_balance", "", true)
	billingValue(f, int64(2500), `SELECT balance_remaining FROM credit_buckets`)
	f.tier("deal_team")
}

func TestStripeBaseTierCanRiseAbovePaidTier(t *testing.T) {
	f := newBillingFixture(t)
	at := billingNow.Add(-time.Hour)
	f.deliver("evt_paid", "invoice.paid", at, paidInvoice("in_team", f.workspace, "price_team", at), nil)
	f.tier("deal_team")
	billingValue(f, "solo", `SELECT base_tier FROM workspaces WHERE id=$1`, f.workspace)
	if _, err := f.pool.Exec(t.Context(), `UPDATE workspaces SET base_tier='fund' WHERE id=$1`, f.workspace); err != nil {
		t.Fatal(err)
	}
	f.sweep(billingNow)
	f.tier("fund")
	f.deliver("evt_lower_paid", "invoice.paid", at, invoiceForSubscription("in_solo", "", secondSub, "price_solo", at), nil)
	f.tier("fund")
	billingValue(f, int64(500), `SELECT credits FROM billing_grants WHERE source_id='in_solo'`)
	f.sweep(at.AddDate(0, 1, 0).Add(72 * time.Hour))
	f.tier("fund")
	billingValue(f, "fund", `SELECT base_tier FROM workspaces WHERE id=$1`, f.workspace)
}

func TestStripeEntitlementSweepDrainsBatches(t *testing.T) {
	f := newBillingFixture(t)
	at := billingNow.Add(time.Hour)
	const beyondBatch = maintenanceBatch + 1
	for index := range beyondBatch {
		other := *f
		if err := f.pool.QueryRow(t.Context(), `INSERT INTO workspaces(name,tier,base_tier)
			VALUES ('sweep','solo','solo') RETURNING id::text`).Scan(&other.workspace); err != nil {
			t.Fatal(err)
		}
		suffix := fmt.Sprintf("_sweep_%d", index)
		invoice := invoiceForSubscription("in"+suffix, other.workspace, "sub"+suffix, "price_fund", at)
		invoice["customer"] = "cus" + suffix
		other.deliver("evt"+suffix, "invoice.paid", billingNow, invoice, nil)
	}
	f.sweep(at.Add(-time.Second))
	billingValue(f, 0, `SELECT count(*) FROM workspaces WHERE tier='fund'`)
	f.sweep(at)
	billingValue(f, beyondBatch, `SELECT count(*) FROM workspaces WHERE tier='fund'`)
	f.sweep(at.AddDate(0, 1, 0).Add(72 * time.Hour))
	billingValue(f, 0, `SELECT count(*) FROM workspaces WHERE tier='fund'`)
}

func TestStripeShuffledDuplicateEventsPreserveCreditsAndTier(t *testing.T) {
	for _, seed := range []uint64{1, 7, 23, 49, 103, 20261130} {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			f := newBillingFixture(t)
			next := billingNow.Add(-time.Hour)
			first := next.AddDate(0, -1, 0)
			body := func(id, typ string, at time.Time, object map[string]any) []byte {
				return billingPayload(t, id, typ, at, object, nil)
			}
			events := [][]byte{
				body("evt_old", "invoice.paid", first, paidInvoice("in_old", "", "price_solo", first)),
				body("evt_next", "invoice.paid", next, paidInvoice("in_next", "", "price_team", next)),
				body("evt_second_sub", "invoice.paid", next, invoiceForSubscription("in_second_sub", "", secondSub, "price_fund", next)),
				body("evt_display", "customer.subscription.updated", next, subscription("", subID, "price_team", "active", next)),
				body("evt_deleted", "customer.subscription.deleted", next, subscription("", subID, "price_team", "canceled", next)),
				body("evt_checkout", "checkout.session.completed", first, checkout(f.workspace, "subscription", "paid")),
				body("evt_pack", "checkout.session.completed", next, checkout(f.workspace, "payment", "paid")),
			}
			deliveries := append(events, events...)
			for _, index := range rand.New(rand.NewPCG(seed, 0)).Perm(len(deliveries)) {
				if err := f.receive(t.Context(), deliveries[index]); err != nil && err != issueMissingLink {
					t.Fatal(err)
				}
				f.invariants()
			}
			if err := f.intake.retryLinked(t.Context()); err != nil {
				t.Fatal(err)
			}
			f.sweep(billingNow)
			billingValue(f, 0, `SELECT count(*) FROM billing_events WHERE processed_at IS NULL`)
			billingValue(f, 4, `SELECT count(*) FROM billing_grants`)
			billingValue(f, int64(10625), `SELECT sum(balance_remaining)::bigint FROM credit_buckets`)
			f.tier("fund")
		})
	}
}

func TestStripeMaintenanceWithBillingOffAfterBaseTierIsLowered(t *testing.T) {
	f := newBillingFixture(t)
	ctx := t.Context()
	at := billingNow.Add(-time.Hour)
	off := NewIntake(f.pool, nil, nil)
	setBase := func(tier string) {
		t.Helper()
		if _, err := f.pool.Exec(ctx, `UPDATE workspaces SET base_tier=$2 WHERE id=$1`, f.workspace, tier); err != nil {
			t.Fatal(err)
		}
	}
	setBase("fund")
	f.deliver("evt_paid", "invoice.paid", at, paidInvoice("in_paid", f.workspace, "price_team", at), nil)
	f.tier("fund")
	// Leave a due linked event behind to verify that off mode skips replay.
	pending := billingPayload(t, "evt_pending", "invoice.paid", at, paidInvoice("in_pending", "", "price_fund", at), nil)
	event, err := decodeEvent(pending)
	if err != nil {
		t.Fatal(err)
	}
	if err := off.store(ctx, event, at); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE billing_events SET error='missing_workspace_link',
		link_retry_at=clock_timestamp() WHERE event_id='evt_pending'`); err != nil {
		t.Fatal(err)
	}
	setBase("solo")
	off.maintain(ctx, billingNow)
	f.tier("deal_team")
	f.outcome("evt_pending", issueMissingLink, false)

	end := at.AddDate(0, 1, 0).Add(72 * time.Hour)
	setBase("fund")
	off.maintain(ctx, end)
	f.tier("fund")
	setBase("solo")
	off.maintain(ctx, end)
	f.tier("solo")
	f.invariants()
}

func TestStripePaidPeriodBounds(t *testing.T) {
	const day = 24 * time.Hour
	for _, tc := range []struct {
		name                           string
		duration, afterEvent, afterNow time.Duration
		want                           eventIssue
	}{
		{"at both limits", 35 * day, 3 * day, 3 * day, ""},
		{"duration over", 35*day + time.Second, 0, 0, issuePaidInvoice},
		{"annual", 365 * day, 0, 0, issuePaidInvoice},
		{"advance over event limit", 30 * day, 3*day + time.Second, 0, issuePaidInvoice},
		{"advance over now limit", 30 * day, 0, 3*day + time.Second, issuePaidInvoice},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBillingFixture(t)
			start := billingNow.Add(tc.afterNow)
			invoice := paidInvoice("in_bound", f.workspace, "price_team", start)
			invoiceLine(invoice)["period"] = map[string]int64{"start": start.Unix(), "end": start.Add(tc.duration).Unix()}
			f.deliver("evt_bound", "invoice.paid", start.Add(-tc.afterEvent), invoice, nil)
			f.outcome("evt_bound", tc.want, true)
			want := 0
			if tc.want == "" {
				want = 1
			}
			billingValue(f, want, `SELECT count(*) FROM billing_grants`)
			billingValue(f, want, `SELECT count(*) FROM billing_paid_periods`)
			f.tier("solo")
		})
	}
}

func TestStripeSubscriptionCheckoutConfirmsAfterPaidInvoice(t *testing.T) {
	f := newBillingFixture(t)
	cfg := f.intake.processor.(*stripeProcessor).config
	at := billingNow.Add(-time.Hour)
	get := func() Overview {
		t.Helper()
		out, err := ReadOverview(t.Context(), f.pool, cfg, true, f.workspace, "cs_test_billing")
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	f.deliver("evt_checkout", "checkout.session.completed", at, checkout(f.workspace, "subscription", "paid"), nil)
	f.deliver("evt_active", "customer.subscription.created", at, subscription("", subID, "price_team", "active", at), nil)
	if out := get(); out.CheckoutConfirmed || out.PaidThrough != nil || !out.SubscriptionLive {
		t.Fatalf("display status without a paid period confirmed checkout: %+v", out)
	}
	f.deliver("evt_unrelated", "invoice.paid", at, invoiceForSubscription("in_unrelated", "", secondSub, "price_fund", at), nil)
	if get().CheckoutConfirmed {
		t.Fatal("an unrelated paid subscription confirmed checkout")
	}
	f.deliver("evt_paid", "invoice.paid", at, paidInvoice("in_checkout", "", "price_team", at), nil)
	out := get()
	if !out.CheckoutConfirmed || out.PaidThrough == nil || !out.PaidThrough.Equal(at.AddDate(0, 1, 0)) ||
		out.Tier != "fund" || out.BaseTier != "solo" {
		t.Fatalf("wrong paid checkout overview: %+v", out)
	}
}
