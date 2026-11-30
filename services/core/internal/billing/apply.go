package billing

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"rowan.ai/rowan/services/core/internal/ledger"
)

// eventIssue is a fixed operator-facing outcome. Intake commits it with any
// safe state changes. Other errors roll back processing and remain retryable.
type eventIssue string

func (i eventIssue) Error() string { return string(i) }

const (
	issueForeignAccount eventIssue = "foreign_stripe_account"
	issueVersion        eventIssue = "unsupported_stripe_version"
	issueMalformed      eventIssue = "invalid_billing_object"
	issueMissingLink    eventIssue = "missing_workspace_link"
	issueMissingWS      eventIssue = "workspace_not_found"
	issueLinkMismatch   eventIssue = "workspace_link_mismatch"
	issueUnknownPrice   eventIssue = "unknown_billing_price"
	issueAmbiguousLines eventIssue = "ambiguous_invoice_lines"
	issuePeriodOccupied eventIssue = "period_already_granted"
	issueQuantity       eventIssue = "unsupported_billing_quantity"
	issuePaidInvoice    eventIssue = "paid_invoice_needs_review"
	issuePaymentFailed  eventIssue = "invoice_payment_failed"
	issueProration      eventIssue = "proration_needs_review"
	issueCancellation   eventIssue = "cancellation_needs_review"
	issueCreditNote     eventIssue = "credit_note_needs_review"
	issueRefund         eventIssue = "refund_needs_review"
	issueDispute        eventIssue = "dispute_needs_review"
)

type stripeProcessor struct {
	config ProcessorConfig
	now    func() time.Time
}

func NewProcessor(config ProcessorConfig, now func() time.Time) Processor {
	if now == nil {
		now = time.Now
	}
	return &stripeProcessor{config: config, now: now}
}

func (p *stripeProcessor) Process(ctx context.Context, tx pgx.Tx, event Event) error {
	switch event.Type {
	case "customer.subscription.created", "customer.subscription.updated", "customer.subscription.deleted",
		"invoice.paid", "invoice.payment_failed", "checkout.session.completed", "checkout.session.async_payment_succeeded",
		"charge.refunded", "refund.created", "refund.updated", "refund.failed",
		"credit_note.created", "credit_note.updated", "credit_note.voided",
		"charge.dispute.created", "charge.dispute.updated", "charge.dispute.closed",
		"charge.dispute.funds_withdrawn", "charge.dispute.funds_reinstated":
	default:
		return nil
	}
	var env stripeEvent
	if err := json.Unmarshal(event.Payload, &env); err != nil {
		return issueMalformed
	}
	// Rowan uses a dedicated, direct-account endpoint. Connect and organization
	// destinations provide attribution in these fields and are unsupported.
	if env.Account != "" || env.Context != "" {
		return issueForeignAccount
	}
	if env.APIVersion != stripeVersion {
		return issueVersion
	}
	if !validStripeTime(env.Created) {
		return issueMalformed
	}
	switch event.Type {
	case "customer.subscription.created", "customer.subscription.updated", "customer.subscription.deleted":
		return p.subscription(ctx, tx, env, event.Type)
	case "invoice.paid":
		return p.invoice(ctx, tx, env, event.operatorRetry)
	case "invoice.payment_failed":
		return issuePaymentFailed
	case "checkout.session.completed", "checkout.session.async_payment_succeeded":
		return p.checkout(ctx, tx, env, event.operatorRetry)
	case "charge.refunded", "refund.created", "refund.updated", "refund.failed":
		return issueRefund
	case "credit_note.created", "credit_note.updated", "credit_note.voided":
		return issueCreditNote
	default:
		return issueDispute
	}
}

func (p *stripeProcessor) checkout(ctx context.Context, tx pgx.Tx, env stripeEvent, operatorRetry bool) error {
	var session stripeCheckout
	if err := json.Unmarshal(env.Data.Object, &session); err != nil || !validStripeID(session.ID, "cs_") {
		return issueMalformed
	}
	if session.Status != "complete" {
		return nil
	}
	switch session.Mode {
	case "subscription":
		if !validStripeID(session.Subscription, "sub_") {
			return issueMalformed
		}
		_, err := linkAccount(ctx, tx, session.Customer, session.Metadata.Workspace)
		return err
	case "payment":
		if session.PaymentStatus != "paid" || session.AmountTotal <= 0 {
			return nil
		}
	default:
		return nil
	}
	if !validStripeID(session.PaymentIntent, "pi_") {
		return issueMalformed
	}
	pack, ok := p.config.prices[session.Metadata.Price]
	if !ok || pack.tier != "" {
		return issueUnknownPrice
	}
	workspace, err := linkAccount(ctx, tx, session.Customer, session.Metadata.Workspace)
	if err != nil {
		return err
	}
	claimed, err := claimGrant(ctx, tx, workspace, session.PaymentIntent, "topup", pack.credits, operatorRetry)
	if err != nil || !claimed {
		return err
	}
	return ledger.GrantTopupTx(ctx, tx, workspace, pack.credits, time.Unix(env.Created, 0))
}

func (p *stripeProcessor) invoice(ctx context.Context, tx pgx.Tx, env stripeEvent, operatorRetry bool) error {
	var invoice stripeInvoice
	if err := json.Unmarshal(env.Data.Object, &invoice); err != nil || !validStripeID(invoice.ID, "in_") {
		return issueMalformed
	}
	if invoice.Status != "paid" {
		return nil
	}
	// Customer invoice balance can settle the full total without a new payment.
	// https://docs.stripe.com/billing/customer/balance
	if invoice.Parent.Type != "subscription_details" || invoice.Total <= 0 ||
		(invoice.Reason != "subscription_create" && invoice.Reason != "subscription_cycle") {
		return issuePaidInvoice
	}
	link := invoice.Parent.Details
	if !validStripeID(link.Subscription, "sub_") {
		return issueMalformed
	}
	line, hasProration, err := paidRecurringLine(invoice)
	if err != nil {
		return err
	}
	start, end := time.Unix(line.Period.Start, 0).UTC(), time.Unix(line.Period.End, 0).UTC()
	now := p.now()
	// Annual plans are unsupported. Allow at most a 35-day service period and
	// three days of advance billing on both the event and processing clocks.
	const advance = 72 * time.Hour
	if end.Sub(start) > 35*24*time.Hour || start.After(time.Unix(env.Created, 0).Add(advance)) || start.After(now.Add(advance)) {
		return issuePaidInvoice
	}
	purchased, ok := p.config.prices[line.Pricing.Details.Price]
	if !ok || purchased.tier == "" {
		return issueUnknownPrice
	}

	// Guard the overlap check across all workspaces. Always acquire this lock
	// before the workspace lock, which also serializes grants and tier updates.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 67231))`, link.Subscription); err != nil {
		return err
	}
	workspace, err := linkAccount(ctx, tx, invoice.Customer, link.Metadata.Workspace)
	if err != nil {
		return err
	}
	claimed, err := claimGrant(ctx, tx, workspace, invoice.ID, "period", purchased.credits, operatorRetry)
	if err != nil || !claimed {
		return err
	}

	// Compare service windows without grace so adjacent cycles can both grant.
	period, err := tx.Exec(ctx, `INSERT INTO billing_paid_periods (invoice_id,workspace_id,subscription_id,period_start,period_end,tier)
		SELECT $1::text,$2::uuid,$3::text,$4::timestamptz,$5::timestamptz,$6::text
		WHERE NOT EXISTS (SELECT 1 FROM billing_paid_periods
			WHERE subscription_id=$3 AND period_start<$5 AND period_end>$4)
		ON CONFLICT (invoice_id) DO NOTHING`, invoice.ID, workspace, link.Subscription, start, end, purchased.tier)
	if err != nil {
		return err
	}
	var granted bool
	if period.RowsAffected() == 1 {
		// A manual allocation can block credits for a paid period without
		// invalidating the payment or its entitlement.
		granted, err = ledger.GrantPeriodTx(ctx, tx, workspace, start, &ledger.PurchasedPeriod{Tier: purchased.tier, End: end})
		if err != nil {
			return err
		}
		if err := refreshEntitlement(ctx, tx, []string{workspace}, now); err != nil {
			return err
		}
	}
	if !granted {
		if _, err := tx.Exec(ctx, `DELETE FROM billing_grants WHERE source_id=$1`, invoice.ID); err != nil {
			return err
		}
		return issuePeriodOccupied
	}
	if hasProration {
		return issueProration
	}
	return nil
}

func paidRecurringLine(invoice stripeInvoice) (*stripeInvoiceLine, bool, error) {
	if invoice.Lines.HasMore || len(invoice.Lines.Data) == 0 {
		return nil, false, issueAmbiguousLines
	}
	var found *stripeInvoiceLine
	var hasProration bool
	for _, line := range invoice.Lines.Data {
		if line.Parent.Type == "invoice_item_details" {
			hasProration = hasProration || line.Parent.InvoiceItem.Proration
			continue
		}
		if line.Parent.Type != "subscription_item_details" {
			continue
		}
		details := line.Parent.Details
		if details.Proration == nil || (details.Subscription != "" && details.Subscription != invoice.Parent.Details.Subscription) {
			return nil, false, issueAmbiguousLines
		}
		if *details.Proration {
			hasProration = true
			continue
		}
		if line.Quantity != 1 || (line.QuantityDecimal != nil && !unitDecimal(*line.QuantityDecimal)) {
			return nil, false, issueQuantity
		}
		if found != nil || !validPeriod(line.Period.Start, line.Period.End) || line.Pricing.Type != "price_details" {
			return nil, false, issueAmbiguousLines
		}
		found = &line
	}
	if found == nil || found.Amount <= 0 {
		return nil, false, issuePaidInvoice
	}
	return found, hasProration, nil
}

// Stripe's integer invoice quantity can truncate fractional units.
func unitDecimal(value string) bool {
	whole, fraction, hasPoint := strings.Cut(value, ".")
	return whole == "1" && (!hasPoint || (fraction != "" && strings.Trim(fraction, "0") == ""))
}

func claimGrant(ctx context.Context, tx pgx.Tx, workspace, source, kind string, credits int64, operatorRetry bool) (bool, error) {
	result, err := tx.Exec(ctx, `INSERT INTO billing_grants(source_id, workspace_id, kind, credits)
		VALUES ($1,$2,$3,$4) ON CONFLICT (source_id) DO NOTHING`, source, workspace, kind, credits)
	if err != nil {
		return false, err
	}
	if result.RowsAffected() == 1 {
		return true, nil
	}
	if operatorRetry {
		// Another delivery can grant the same source after the operator retry
		// checks it. Roll back even the account link when that happens.
		return false, ErrEventAlreadyGranted
	}
	var matches bool
	err = tx.QueryRow(ctx, `SELECT workspace_id=$2 AND kind=$3 FROM billing_grants WHERE source_id=$1`, source, workspace, kind).Scan(&matches)
	if err == nil && !matches {
		return false, issueLinkMismatch
	}
	return false, err
}

func validStripeTime(seconds int64) bool {
	return seconds > 0 && seconds < 253402300800 // Year 10000; keep SQL dates representable.
}

func validPeriod(start, end int64) bool {
	return validStripeTime(start) && validStripeTime(end) && start < end
}

func validStripeID(id, prefix string) bool {
	if len(id) <= len(prefix) || len(id) > 160 || id[:len(prefix)] != prefix {
		return false
	}
	for _, ch := range id[len(prefix):] {
		if !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '_') {
			return false
		}
	}
	return true
}
