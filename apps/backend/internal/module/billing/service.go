// Package billing implements /billing: Stripe Checkout, the Customer Portal,
// the Stripe webhook and the usage view.
//
// Stripe is the billing record; org_subscriptions.plan_id is the entitlement
// record. Entitlements are resolved by subscription.Service from Postgres
// alone, and only its AssignPlanTx changes plan_id. Usage is never reported to
// Stripe. See docs/12-billing-and-metering.md.
package billing

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/url"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/sapanjai/backend/internal/infra/database"
	"github.com/sapanjai/backend/internal/infra/database/db"
	"github.com/sapanjai/backend/internal/module/auditlog"
	"github.com/sapanjai/backend/internal/shared/apperror"
)

var _ billingStore = (*database.Store)(nil)

// defaultCurrency is the only currency plans are sold in today. It is not
// configuration, because adding one is a pricing decision.
const defaultCurrency = "thb"

// Billing intervals, matching the plan_prices_interval_check constraint.
const (
	intervalMonth   = "month"
	intervalYear    = "year"
	defaultInterval = intervalMonth
)

// metadataOrganizationID is the Stripe metadata key the webhook uses to map an
// event back to an organization.
const metadataOrganizationID = "organization_id"

// metadataPlanID is the Stripe metadata key telling the webhook which plan to
// assign.
const metadataPlanID = "plan_id"

// billingStore is the subset of *database.Store this service needs, narrowed
// so unit tests can hand-mock it.
type billingStore interface {
	GetPlanByID(ctx context.Context, id uuid.UUID) (db.Plan, error)
	GetActivePlanPrice(ctx context.Context, arg db.GetActivePlanPriceParams) (db.PlanPrice, error)
	GetOrgBillingRef(ctx context.Context, organizationID uuid.UUID) (db.GetOrgBillingRefRow, error)
	ClaimOrgStripeCustomer(ctx context.Context, arg db.ClaimOrgStripeCustomerParams) (*string, error)
	GetOrganizationByID(ctx context.Context, id uuid.UUID) (db.Organization, error)

	// Read-only: internal/module/mcp and internal/job/usagerollup write these.
	CountUsageEventsForOrgSince(ctx context.Context, arg db.CountUsageEventsForOrgSinceParams) (int64, error)
	ListUsageRollupsForOrgPeriod(ctx context.Context, arg db.ListUsageRollupsForOrgPeriodParams) ([]db.ListUsageRollupsForOrgPeriodRow, error)

	// WithTx is for the webhook: the stripe_events claim and the change it
	// guards must commit together, or a failure would leave the event marked
	// handled and Stripe's retry would do nothing.
	WithTx(ctx context.Context, fn func(q db.Querier) error) error
}

// Service implements the /billing routes.
type Service struct {
	store  billingStore
	stripe stripeAPI
	audit  *auditlog.Service
	log    *slog.Logger

	// webhooks is separate from stripe because their secrets are configured
	// independently, and either can be missing without disabling the other.
	webhooks stripeWebhooks

	// subs is the only way this package changes plan_id.
	subs planAssigner

	// limits resolves the cap for GET /billing/usage.
	limits limitResolver

	// appPublicURL is the frontend origin, not this API's: Stripe redirects
	// people to it.
	appPublicURL string
}

// NewService builds a billing Service. stripeClient and webhooks may each be
// nil when their secret is unset; routes that need the missing one answer
// BILLING_NOT_CONFIGURED.
func NewService(
	store billingStore,
	stripeClient stripeAPI,
	webhooks stripeWebhooks,
	subs planAssigner,
	limits limitResolver,
	audit *auditlog.Service,
	appPublicURL string,
	log *slog.Logger,
) *Service {
	return &Service{
		store:        store,
		stripe:       stripeClient,
		webhooks:     webhooks,
		subs:         subs,
		limits:       limits,
		audit:        audit,
		appPublicURL: appPublicURL,
		log:          log,
	}
}

// Checkout starts a Stripe Checkout Session for planID and returns its hosted
// URL. organizationID must come from the verified active organization, never
// from the request body. Entitlements do not change here; the webhook changes
// them once payment completes.
func (s *Service) Checkout(ctx context.Context, organizationID, actorID uuid.UUID, actorEmail, planID, interval string) (string, error) {
	if s.stripe == nil {
		return "", apperror.New(apperror.BillingNotConfigured)
	}

	plan, err := s.resolvePurchasablePlan(ctx, planID)
	if err != nil {
		return "", err
	}

	if interval == "" {
		interval = defaultInterval
	}
	if interval != intervalMonth && interval != intervalYear {
		// The HTTP handler already rejects this; other callers may not.
		return "", apperror.New(apperror.PlanNotPurchasable)
	}
	price, err := s.store.GetActivePlanPrice(ctx, db.GetActivePlanPriceParams{
		PlanID:          plan.ID,
		Currency:        defaultCurrency,
		BillingInterval: interval,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// The plan exists but has no active price: an operator problem, so
			// it is not reported as NOT_FOUND.
			return "", apperror.New(apperror.PlanNotPurchasable)
		}
		return "", err
	}

	customerID, err := s.ensureCustomer(ctx, organizationID, actorEmail)
	if err != nil {
		return "", err
	}

	orgIDStr := organizationID.String()
	tags := map[string]string{metadataOrganizationID: orgIDStr, metadataPlanID: plan.ID.String()}

	sessionURL, err := s.stripe.CreateCheckoutSession(ctx, checkoutInput{
		CustomerID:        customerID,
		PriceID:           price.StripePriceID,
		SuccessURL:        s.frontendURL("/subscription", "checkout", "success"),
		CancelURL:         s.frontendURL("/subscription", "checkout", "cancelled"),
		ClientReferenceID: orgIDStr,
		Metadata:          tags,
		// Renewal and cancellation events reference only the Subscription, so
		// it needs the org id too.
		SubscriptionMetadata: tags,
	})
	if err != nil {
		return "", s.stripeErr("create checkout session", err, organizationID)
	}

	metadata, _ := json.Marshal(map[string]string{
		"planId":   plan.ID.String(),
		"planName": plan.Name,
		"interval": interval,
	})
	s.audit.Record(ctx, auditlog.ActionBillingCheckoutStarted, &actorID, &organizationID, metadata)

	return sessionURL, nil
}

// Portal opens a Stripe Customer Portal session for organizationID and
// returns its hosted URL.
func (s *Service) Portal(ctx context.Context, organizationID, actorID uuid.UUID, actorEmail string) (string, error) {
	if s.stripe == nil {
		return "", apperror.New(apperror.BillingNotConfigured)
	}

	customerID, err := s.ensureCustomer(ctx, organizationID, actorEmail)
	if err != nil {
		return "", err
	}

	portalURL, err := s.stripe.CreatePortalSession(ctx, portalInput{
		CustomerID: customerID,
		ReturnURL:  s.frontendURL("/subscription", "", ""),
	})
	if err != nil {
		return "", s.stripeErr("create portal session", err, organizationID)
	}

	s.audit.Record(ctx, auditlog.ActionBillingPortalOpened, &actorID, &organizationID, nil)

	return portalURL, nil
}

// resolvePurchasablePlan loads planID. A malformed id, an unknown plan and a
// private plan all return NOT_FOUND, so callers cannot probe for private
// (negotiated) plans.
func (s *Service) resolvePurchasablePlan(ctx context.Context, planID string) (db.Plan, error) {
	id, err := uuid.Parse(planID)
	if err != nil {
		return db.Plan{}, apperror.New(apperror.NotFound)
	}

	plan, err := s.store.GetPlanByID(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return db.Plan{}, apperror.New(apperror.NotFound)
		}
		return db.Plan{}, err
	}
	if !plan.IsPublic {
		return db.Plan{}, apperror.New(apperror.NotFound)
	}
	return plan, nil
}

// ensureCustomer returns organizationID's Stripe Customer id, creating it on
// first use. Concurrent calls cannot produce two: the idempotency key makes
// Stripe return the same Customer, and the conditional claim lets Postgres
// record only one.
//
// Never insert an org_subscriptions row here to store the id. An org without
// a row is unlimited, so a billing click would silently tighten its limits.
// See docs/12-billing-and-metering.md.
func (s *Service) ensureCustomer(ctx context.Context, organizationID uuid.UUID, actorEmail string) (string, error) {
	ref, err := s.store.GetOrgBillingRef(ctx, organizationID)
	switch {
	case err == nil:
		if ref.StripeCustomerID != nil && *ref.StripeCustomerID != "" {
			return *ref.StripeCustomerID, nil
		}
	case errors.Is(err, pgx.ErrNoRows):
		// No subscription row yet: the claim below matches nothing, and the
		// webhook records the id when a subscription starts.
	default:
		return "", err
	}

	var orgName string
	if org, orgErr := s.store.GetOrganizationByID(ctx, organizationID); orgErr == nil {
		orgName = org.Name
	} else if !errors.Is(orgErr, pgx.ErrNoRows) {
		return "", orgErr
	}

	customerID, err := s.stripe.CreateCustomer(ctx, customerInput{
		OrganizationID: organizationID.String(),
		Name:           orgName,
		Email:          actorEmail,
		IdempotencyKey: customerIdempotencyKey(organizationID),
	})
	if err != nil {
		return "", s.stripeErr("create customer", err, organizationID)
	}

	claimed, err := s.store.ClaimOrgStripeCustomer(ctx, db.ClaimOrgStripeCustomerParams{
		OrganizationID:   organizationID,
		StripeCustomerID: customerID,
	})
	switch {
	case err == nil:
		if claimed != nil && *claimed != "" {
			return *claimed, nil
		}
		return customerID, nil
	case errors.Is(err, pgx.ErrNoRows):
		// No row to claim, or a concurrent request claimed it first. Re-read: a
		// recorded id wins over the one just created.
		if ref, readErr := s.store.GetOrgBillingRef(ctx, organizationID); readErr == nil &&
			ref.StripeCustomerID != nil && *ref.StripeCustomerID != "" {
			return *ref.StripeCustomerID, nil
		}
		return customerID, nil
	default:
		return "", err
	}
}

// customerIdempotencyKey must stay deterministic per organization: a random
// key would let two concurrent requests create two Customers.
func customerIdempotencyKey(organizationID uuid.UUID) string {
	return "sapanjai-org-customer-" + organizationID.String()
}

// frontendURL builds an absolute URL on the frontend origin, optionally with
// one query parameter. The success page must never grant entitlements; only
// the webhook does.
func (s *Service) frontendURL(path, queryKey, queryValue string) string {
	u := s.appPublicURL + path
	if queryKey != "" {
		u += "?" + url.QueryEscape(queryKey) + "=" + url.QueryEscape(queryValue)
	}
	return u
}

// stripeErr logs a Stripe failure and returns BILLING_PROVIDER_ERROR. The
// upstream message stays out of the response, because it can quote request
// parameters back.
func (s *Service) stripeErr(op string, err error, organizationID uuid.UUID) error {
	s.log.Error("stripe request failed",
		"op", op,
		"organization_id", organizationID.String(),
		"error", err,
	)
	return apperror.New(apperror.BillingProviderError)
}
