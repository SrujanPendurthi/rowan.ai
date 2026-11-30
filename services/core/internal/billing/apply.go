package billing

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"

	"rowan.ai/rowan/services/core/internal/ledger"
)

// eventIssue is a fixed operator-facing outcome. Intake commits it with any
// safe state changes. Other errors roll back processing and remain retryable.
type eventIssue string

func (i eventIssue) Error() string { return string(i) }

const (
	issueForeignAccount  eventIssue = "foreign_stripe_account"
	issueVersion         eventIssue = "unsupported_stripe_version"
	issueMalformed       eventIssue = "invalid_billing_object"
	issueMissingLink     eventIssue = "missing_workspace_link"
	issueMissingWS       eventIssue = "workspace_not_found"
	issueLinkMismatch    eventIssue = "workspace_link_mismatch"
	issueUnknownPrice    eventIssue = "unknown_billing_price"
	issueAmbiguousLines  eventIssue = "ambiguous_invoice_lines"
	issueAmbiguousState  eventIssue = "ambiguous_subscription_order"
	issuePeriodOccupied  eventIssue = "period_already_granted"
	issueCanceledInvoice eventIssue = "invoice_after_cancellation"
	issueRefund          eventIssue = "refund_needs_review"
	issueDispute         eventIssue = "dispute_needs_review"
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
	case "invoice.paid", "invoice.payment_failed":
		return p.invoice(ctx, tx, env, event.Type == "invoice.paid")
	case "checkout.session.completed", "checkout.session.async_payment_succeeded":
		return p.checkout(ctx, tx, env)
	case "charge.refunded", "refund.created", "refund.updated", "refund.failed":
		return issueRefund
	default:
		return issueDispute
	}
}

func (p *stripeProcessor) checkout(ctx context.Context, tx pgx.Tx, env stripeEvent) error {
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
		_, err := linkAccount(ctx, tx, session.Customer, session.Subscription, session.Metadata.Workspace, 0)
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
	account, err := linkAccount(ctx, tx, session.Customer, "", session.Metadata.Workspace, 0)
	if err != nil {
		return err
	}
	claimed, err := claimGrant(ctx, tx, account.workspace, session.PaymentIntent, "topup", pack.credits)
	if err != nil || !claimed {
		return err
	}
	return ledger.GrantTopupTx(ctx, tx, account.workspace, pack.credits, time.Unix(env.Created, 0))
}

func (p *stripeProcessor) invoice(ctx context.Context, tx pgx.Tx, env stripeEvent, paid bool) error {
	var invoice stripeInvoice
	if err := json.Unmarshal(env.Data.Object, &invoice); err != nil || !validStripeID(invoice.ID, "in_") {
		return issueMalformed
	}
	if invoice.Parent.Type != "subscription_details" {
		return nil
	}
	link := invoice.Parent.Details
	if !validStripeID(link.Subscription, "sub_") {
		return issueMalformed
	}
	if !paid {
		if invoice.Status != "open" {
			return nil
		}
		account, err := linkAccount(ctx, tx, invoice.Customer, link.Subscription, link.Metadata.Workspace, 0)
		if err != nil || account.retired {
			return err
		}
		line, err := paidRecurringLine(invoice)
		if err != nil {
			return err
		}
		if line != nil {
			return recordPaymentStatus(ctx, tx, account.workspace, env.Created, false, time.Unix(line.Period.Start, 0))
		}
		if account.periodStart != nil {
			return recordPaymentStatus(ctx, tx, account.workspace, env.Created, false, *account.periodStart)
		}
		return nil
	}
	if invoice.Status != "paid" || invoice.AmountPaid <= 0 || invoice.AmountDue <= 0 || invoice.Total <= 0 {
		return nil
	}
	account, err := linkAccount(ctx, tx, invoice.Customer, link.Subscription, link.Metadata.Workspace, 0)
	if err != nil {
		return err
	}
	if invoice.Reason != "subscription_create" && invoice.Reason != "subscription_cycle" {
		return nil // A mid-period rebill cannot buy a second allocation.
	}
	line, err := paidRecurringLine(invoice)
	if err != nil || line == nil {
		return err
	}
	start := time.Unix(line.Period.Start, 0).UTC()
	if account.canceledAt != nil && (!time.Unix(env.Created, 0).Before(*account.canceledAt) || !start.Before(*account.canceledAt)) {
		return issueCanceledInvoice
	}
	if !account.retired {
		if err := recordPaymentStatus(ctx, tx, account.workspace, env.Created, true, start); err != nil {
			return err
		}
	}
	purchased, ok := p.config.prices[line.Pricing.Details.Price]
	if !ok || purchased.tier == "" {
		return issueUnknownPrice
	}
	claimed, err := claimGrant(ctx, tx, account.workspace, invoice.ID, "period", purchased.credits)
	if err != nil || !claimed {
		return err
	}
	granted, err := ledger.GrantPeriodTx(ctx, tx, account.workspace, start, &ledger.PurchasedPeriod{
		Tier: purchased.tier, End: time.Unix(line.Period.End, 0).UTC(),
	})
	if err != nil {
		return err
	}
	if !granted {
		// Keep the invoice for review when it collides with an existing
		// period lot, including a calendar-month allocation from rowanctl.
		if _, err := tx.Exec(ctx, `DELETE FROM billing_grants WHERE source_id=$1`, invoice.ID); err != nil {
			return err
		}
		return issuePeriodOccupied
	}
	return nil
}

func paidRecurringLine(invoice stripeInvoice) (*stripeInvoiceLine, error) {
	if invoice.Lines.HasMore || len(invoice.Lines.Data) == 0 {
		return nil, issueAmbiguousLines
	}
	var found *stripeInvoiceLine
	for _, line := range invoice.Lines.Data {
		if line.Parent.Type != "subscription_item_details" {
			continue
		}
		details := line.Parent.Details
		if details.Proration == nil || (details.Subscription != "" && details.Subscription != invoice.Parent.Details.Subscription) {
			return nil, issueAmbiguousLines
		}
		if *details.Proration || line.Amount <= 0 {
			continue
		}
		if found != nil || !validPeriod(line.Period.Start, line.Period.End) || line.Pricing.Type != "price_details" {
			return nil, issueAmbiguousLines
		}
		found = &line
	}
	return found, nil
}

func claimGrant(ctx context.Context, tx pgx.Tx, workspace, source, kind string, credits int64) (bool, error) {
	result, err := tx.Exec(ctx, `INSERT INTO billing_grants(source_id, workspace_id, kind, credits)
		VALUES ($1,$2,$3,$4) ON CONFLICT (source_id) DO NOTHING`, source, workspace, kind, credits)
	if err != nil {
		return false, err
	}
	if result.RowsAffected() == 1 {
		return true, nil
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
