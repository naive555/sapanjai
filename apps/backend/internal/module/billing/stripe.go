package billing

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/stripe/stripe-go/v86"
	"github.com/stripe/stripe-go/v86/webhook"
)

// This is the only file in the repository that may import stripe-go. That
// keeps Stripe types out of entitlement code and the service testable offline.

// integrationIdentifier groups this integration's sessions in Stripe's
// reporting. Keep it fixed: a new value breaks comparison over time.
const integrationIdentifier = "sapanjai_billing_fepumlri"

// checkoutInput is what a Checkout Session needs. Two Stripe parameters are
// left out on purpose: PaymentMethodTypes, because setting it would remove
// PromptPay, and AutomaticTax, because without a tax registration it collects
// nothing and reports no error. See docs/12-billing-and-metering.md.
type checkoutInput struct {
	CustomerID string
	PriceID    string
	SuccessURL string
	CancelURL  string

	// All three carry the organization id so the webhook can map events back.
	// SubscriptionMetadata is the copy later renewal events still reference.
	ClientReferenceID    string
	Metadata             map[string]string
	SubscriptionMetadata map[string]string
}

// customerInput describes a new Stripe Customer. IdempotencyKey must be
// deterministic: see customerIdempotencyKey.
type customerInput struct {
	OrganizationID string
	Name           string
	Email          string
	IdempotencyKey string
}

// portalInput describes a Customer Portal session.
type portalInput struct {
	CustomerID string
	ReturnURL  string
}

// stripeAPI is the seam for every Stripe network call, so tests can mock it.
type stripeAPI interface {
	// CreateCustomer returns the new Customer's id.
	CreateCustomer(ctx context.Context, in customerInput) (string, error)
	// CreateCheckoutSession returns the hosted Checkout URL to redirect to.
	CreateCheckoutSession(ctx context.Context, in checkoutInput) (string, error)
	// CreatePortalSession returns the hosted Customer Portal URL.
	CreatePortalSession(ctx context.Context, in portalInput) (string, error)
}

// stripeClient adapts *stripe.Client to stripeAPI. The SDK pins the API
// version, so it changes only with a go.mod bump.
type stripeClient struct {
	sc *stripe.Client
}

// NewStripeClient returns nil when apiKey is empty, which the service reports
// as BILLING_NOT_CONFIGURED.
func NewStripeClient(apiKey string) stripeAPI {
	if apiKey == "" {
		return nil
	}
	return &stripeClient{sc: stripe.NewClient(apiKey)}
}

func (c *stripeClient) CreateCustomer(ctx context.Context, in customerInput) (string, error) {
	params := &stripe.CustomerCreateParams{
		Metadata: map[string]string{metadataOrganizationID: in.OrganizationID},
	}
	if in.Name != "" {
		params.Name = stripe.String(in.Name)
	}
	if in.Email != "" {
		params.Email = stripe.String(in.Email)
	}
	if in.IdempotencyKey != "" {
		params.SetIdempotencyKey(in.IdempotencyKey)
	}

	cus, err := c.sc.V1Customers.Create(ctx, params)
	if err != nil {
		return "", fmt.Errorf("stripe: create customer: %w", err)
	}
	return cus.ID, nil
}

func (c *stripeClient) CreateCheckoutSession(ctx context.Context, in checkoutInput) (string, error) {
	params := &stripe.CheckoutSessionCreateParams{
		Mode:       stripe.String(string(stripe.CheckoutSessionModeSubscription)),
		Customer:   stripe.String(in.CustomerID),
		SuccessURL: stripe.String(in.SuccessURL),
		CancelURL:  stripe.String(in.CancelURL),
		LineItems: []*stripe.CheckoutSessionCreateLineItemParams{{
			// A catalogue Price, never inline PriceData, so invoices show the
			// plan's own product name.
			Price:    stripe.String(in.PriceID),
			Quantity: stripe.Int64(1),
		}},
		ClientReferenceID:     stripe.String(in.ClientReferenceID),
		Metadata:              in.Metadata,
		IntegrationIdentifier: stripe.String(integrationIdentifier),
		SubscriptionData: &stripe.CheckoutSessionCreateSubscriptionDataParams{
			Metadata: in.SubscriptionMetadata,
		},
	}

	sess, err := c.sc.V1CheckoutSessions.Create(ctx, params)
	if err != nil {
		return "", fmt.Errorf("stripe: create checkout session: %w", err)
	}
	return sess.URL, nil
}

func (c *stripeClient) CreatePortalSession(ctx context.Context, in portalInput) (string, error) {
	sess, err := c.sc.V1BillingPortalSessions.Create(ctx, &stripe.BillingPortalSessionCreateParams{
		Customer:  stripe.String(in.CustomerID),
		ReturnURL: stripe.String(in.ReturnURL),
	})
	if err != nil {
		return "", fmt.Errorf("stripe: create portal session: %w", err)
	}
	return sess.URL, nil
}

// ---- Webhook ----

// StripeAPIVersion is the API version the SDK pins. The webhook endpoint in the
// Stripe dashboard must use the same release train or every event is rejected,
// so check it whenever the SDK is bumped. Exported so tests can build valid
// payloads without importing stripe-go.
const StripeAPIVersion = stripe.APIVersion

// Event types the webhook acts on.
const (
	eventCheckoutSessionCompleted = "checkout.session.completed"
	eventSubscriptionCreated      = "customer.subscription.created"
	eventSubscriptionUpdated      = "customer.subscription.updated"
	eventSubscriptionDeleted      = "customer.subscription.deleted"
	eventInvoicePaid              = "invoice.paid"
	eventInvoicePaymentFailed     = "invoice.payment_failed"
)

// Stripe's own spellings, stored verbatim in org_subscriptions.status.
const (
	statusPastDue  = "past_due"
	statusCanceled = "canceled"
)

// subscriptionState is a Stripe event reduced to what the reconciler needs.
// Event types carry different subsets; an empty field means "keep the stored
// value", never "clear it".
type subscriptionState struct {
	// OrganizationID and PlanID come from Stripe metadata, which can be edited
	// in the dashboard, so recorded linkage and PriceID take precedence.
	OrganizationID string
	PlanID         string

	CustomerID     string
	SubscriptionID string
	Status         string

	// PriceID is the primary way to resolve the plan: a plan switch in the
	// Customer Portal changes it but leaves PlanID at the original purchase.
	PriceID string

	CurrentPeriodEnd  *time.Time
	CancelAtPeriodEnd *bool

	// Cancelled marks customer.subscription.deleted, which clears
	// stripe_subscription_id: NULL there means "not paying".
	Cancelled bool
}

// webhookEvent is a verified Stripe event. Created is Stripe's timestamp, used
// to reject out-of-order deliveries.
type webhookEvent struct {
	ID      string
	Type    string
	Created time.Time
	State   subscriptionState
}

// stripeWebhooks verifies and decodes webhook bodies. It is separate from
// stripeAPI because its secret is configured independently.
type stripeWebhooks interface {
	// ConstructEvent verifies signature against payload and returns the
	// decoded event. payload MUST be the exact bytes Stripe sent.
	ConstructEvent(payload []byte, signature string) (webhookEvent, error)
}

// stripeWebhookVerifier implements stripeWebhooks with the SDK, which compares
// signatures in constant time and rejects timestamps older than 5 minutes.
type stripeWebhookVerifier struct {
	secret string
}

// NewStripeWebhooks returns nil when secret is empty, which the service reports
// as BILLING_NOT_CONFIGURED.
func NewStripeWebhooks(secret string) stripeWebhooks {
	if secret == "" {
		return nil
	}
	return &stripeWebhookVerifier{secret: secret}
}

func (v *stripeWebhookVerifier) ConstructEvent(payload []byte, signature string) (webhookEvent, error) {
	// Never set IgnoreAPIVersionMismatch: fields move between API versions, so
	// a mismatched event could reconcile zero values instead of failing.
	ev, err := webhook.ConstructEvent(payload, signature, v.secret)
	if err != nil {
		// Safe to log: SDK errors contain neither the secret nor the payload.
		return webhookEvent{}, err
	}

	out := webhookEvent{ID: ev.ID, Type: string(ev.Type), Created: time.Unix(ev.Created, 0).UTC()}

	var raw json.RawMessage
	if ev.Data != nil {
		raw = ev.Data.Raw
	}

	switch out.Type {
	case eventCheckoutSessionCompleted:
		var sess stripe.CheckoutSession
		if err := json.Unmarshal(raw, &sess); err != nil {
			return webhookEvent{}, fmt.Errorf("stripe: decode checkout session: %w", err)
		}
		out.State = checkoutSessionState(&sess)

	case eventSubscriptionCreated, eventSubscriptionUpdated, eventSubscriptionDeleted:
		var sub stripe.Subscription
		if err := json.Unmarshal(raw, &sub); err != nil {
			return webhookEvent{}, fmt.Errorf("stripe: decode subscription: %w", err)
		}
		out.State = subscriptionObjectState(&sub)
		out.State.Cancelled = out.Type == eventSubscriptionDeleted

	case eventInvoicePaid, eventInvoicePaymentFailed:
		var inv stripe.Invoice
		if err := json.Unmarshal(raw, &inv); err != nil {
			return webhookEvent{}, fmt.Errorf("stripe: decode invoice: %w", err)
		}
		out.State = invoiceState(&inv, out.Type == eventInvoicePaid)
	}

	return out, nil
}

// checkoutSessionState flattens a completed Checkout Session. It sets no
// Status, because a finished checkout does not say what state the subscription
// is in; the customer.subscription events do.
func checkoutSessionState(sess *stripe.CheckoutSession) subscriptionState {
	st := subscriptionState{
		// Prefer client_reference_id: only Service.Checkout writes it.
		OrganizationID: firstNonEmpty(sess.ClientReferenceID, sess.Metadata[metadataOrganizationID]),
		PlanID:         sess.Metadata[metadataPlanID],
	}
	if sess.Customer != nil {
		st.CustomerID = sess.Customer.ID
	}
	if sess.Subscription != nil {
		// Only ID is populated here; every other field is a zero value.
		st.SubscriptionID = sess.Subscription.ID
	}
	return st
}

// subscriptionObjectState flattens a customer.subscription.* payload, the
// authoritative view of what the customer is paying for.
func subscriptionObjectState(sub *stripe.Subscription) subscriptionState {
	cancelAtPeriodEnd := sub.CancelAtPeriodEnd
	st := subscriptionState{
		OrganizationID:    sub.Metadata[metadataOrganizationID],
		PlanID:            sub.Metadata[metadataPlanID],
		SubscriptionID:    sub.ID,
		Status:            string(sub.Status),
		CancelAtPeriodEnd: &cancelAtPeriodEnd,
	}
	if sub.Customer != nil {
		st.CustomerID = sub.Customer.ID
	}
	// This API version keeps current_period_end on the item, not the
	// subscription. Checkout always creates exactly one item.
	if sub.Items != nil && len(sub.Items.Data) > 0 {
		item := sub.Items.Data[0]
		if item.Price != nil {
			st.PriceID = item.Price.ID
		}
		if item.CurrentPeriodEnd > 0 {
			end := time.Unix(item.CurrentPeriodEnd, 0).UTC()
			st.CurrentPeriodEnd = &end
		}
	}
	return st
}

// invoiceState flattens invoice.paid and invoice.payment_failed. A failed
// payment means past_due. A successful one sets no status, because a paid
// invoice can belong to a subscription that is being cancelled.
func invoiceState(inv *stripe.Invoice, paid bool) subscriptionState {
	st := subscriptionState{}
	if !paid {
		st.Status = statusPastDue
	}
	if inv.Customer != nil {
		st.CustomerID = inv.Customer.ID
	}
	// This API version has no top-level invoice.subscription.
	if inv.Parent != nil && inv.Parent.SubscriptionDetails != nil {
		if sub := inv.Parent.SubscriptionDetails.Subscription; sub != nil {
			st.SubscriptionID = sub.ID
		}
		// Never read PlanID from this metadata. It is frozen at the original
		// purchase, so a renewal would undo a plan change made in the portal.
		st.OrganizationID = inv.Parent.SubscriptionDetails.Metadata[metadataOrganizationID]
	}
	return st
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
