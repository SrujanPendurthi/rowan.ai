package billing

import "encoding/json"

// These snapshot shapes are pinned to 2026-11-18.endive.
// https://docs.stripe.com/api/versioning
// https://docs.stripe.com/api/events/object
const stripeVersion = "2026-11-18.endive"

type stripeEvent struct {
	APIVersion string `json:"api_version"`
	Account    string `json:"account"`
	Context    string `json:"context"`
	Created    int64  `json:"created"`
	Data       struct {
		Object json.RawMessage `json:"object"`
	} `json:"data"`
}

// Task 3 must set these keys server-side from the authenticated workspace and
// allowlisted price. Copy workspace metadata to subscription_data.metadata when
// creating a subscription Checkout Session. Stripe snapshots it onto invoices.
// https://docs.stripe.com/metadata#copy-metadata-to-another-object
type checkoutMetadata struct {
	Workspace string `json:"rowan_workspace_id"`
	Price     string `json:"rowan_price_id"`
}

// https://docs.stripe.com/api/checkout/sessions/object
type stripeCheckout struct {
	ID            string           `json:"id"`
	Customer      string           `json:"customer"`
	Subscription  string           `json:"subscription"`
	PaymentIntent string           `json:"payment_intent"`
	PaymentStatus string           `json:"payment_status"`
	Status        string           `json:"status"`
	Mode          string           `json:"mode"`
	AmountTotal   int64            `json:"amount_total"`
	Metadata      checkoutMetadata `json:"metadata"`
}

type stripePriceRef struct {
	ID string `json:"id"`
}

// https://docs.stripe.com/api/subscriptions/object
// Since Basil the period is on the subscription item, not the subscription.
type stripeSubscription struct {
	ID                string           `json:"id"`
	Customer          string           `json:"customer"`
	Status            string           `json:"status"`
	CancelAtPeriodEnd bool             `json:"cancel_at_period_end"`
	CancelAt          int64            `json:"cancel_at"`
	Metadata          checkoutMetadata `json:"metadata"`
	Items             struct {
		Data    []stripeSubscriptionItem `json:"data"`
		HasMore bool                     `json:"has_more"`
	} `json:"items"`
}

type stripeSubscriptionItem struct {
	Quantity    int64          `json:"quantity"`
	Price       stripePriceRef `json:"price"`
	PeriodStart int64          `json:"current_period_start"`
	PeriodEnd   int64          `json:"current_period_end"`
}

// https://docs.stripe.com/api/invoices/object
// Since Basil subscription and its metadata snapshot are under parent.
type stripeInvoice struct {
	ID       string              `json:"id"`
	Customer string              `json:"customer"`
	Status   string              `json:"status"`
	Reason   string              `json:"billing_reason"`
	Total    int64               `json:"total"`
	Parent   stripeInvoiceParent `json:"parent"`
	Lines    struct {
		Data    []stripeInvoiceLine `json:"data"`
		HasMore bool                `json:"has_more"`
	} `json:"lines"`
}

type stripeInvoiceParent struct {
	Type    string `json:"type"`
	Details struct {
		Subscription string           `json:"subscription"`
		Metadata     checkoutMetadata `json:"metadata"`
	} `json:"subscription_details"`
}

// https://docs.stripe.com/api/invoice-line-item/object
// The recurring line's period is the service period. Invoice period_start
// describes invoice item accrual and is not the service period.
type stripeInvoiceLine struct {
	Amount          int64   `json:"amount"`
	Quantity        int64   `json:"quantity"`
	QuantityDecimal *string `json:"quantity_decimal"`
	Parent          struct {
		Type    string `json:"type"`
		Details struct {
			Subscription string `json:"subscription"`
			Proration    *bool  `json:"proration"`
		} `json:"subscription_item_details"`
		InvoiceItem struct {
			Proration bool `json:"proration"`
		} `json:"invoice_item_details"`
	} `json:"parent"`
	Period struct {
		Start int64 `json:"start"`
		End   int64 `json:"end"`
	} `json:"period"`
	Pricing struct {
		Type    string `json:"type"`
		Details struct {
			Price string `json:"price"`
		} `json:"price_details"`
	} `json:"pricing"`
}
