package billing

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/sapanjai/backend/internal/infra/database/db"
	"github.com/sapanjai/backend/internal/module/auditlog"
	"github.com/sapanjai/backend/internal/module/subscription"
	"github.com/sapanjai/backend/internal/shared/apperror"
)

// freePlanName is the plan a cancelled subscription falls back to, as created
// by cmd/seed. If it is missing, the org keeps its current plan and an error is
// logged.
const freePlanName = "free"

// handledEventTypes lists the events the webhook acts on. Others get a 200 and
// are not recorded: Stripe retries a non-2xx for days, then disables the
// endpoint.
var handledEventTypes = map[string]struct{}{
	eventCheckoutSessionCompleted: {},
	eventSubscriptionCreated:      {},
	eventSubscriptionUpdated:      {},
	eventSubscriptionDeleted:      {},
	eventInvoicePaid:              {},
	eventInvoicePaymentFailed:     {},
}

// planAssigner is the subset of *subscription.Service the webhook needs. It
// takes a writer so the plan change joins the webhook's transaction.
type planAssigner interface {
	AssignPlanTx(ctx context.Context, w subscription.PlanWriter, organizationID, planID uuid.UUID) error
}

var _ planAssigner = (*subscription.Service)(nil)

// HandleWebhook verifies and reconciles one Stripe delivery. payload must be
// the exact bytes Stripe sent. Nothing is written before the signature is
// verified, and any later error becomes a 500 so that Stripe retries.
func (s *Service) HandleWebhook(ctx context.Context, payload []byte, signature string) error {
	if s.webhooks == nil {
		return apperror.New(apperror.BillingNotConfigured)
	}

	event, err := s.webhooks.ConstructEvent(payload, signature)
	if err != nil {
		// Never log the payload, the signature header or the secret.
		s.log.Warn("stripe webhook rejected", "error", err)
		return apperror.New(apperror.WebhookSignatureInvalid)
	}

	return s.reconcile(ctx, event)
}

// reconcile claims the event and applies it in one transaction. If the claim
// committed first and processing then failed, Stripe's retry would look like a
// duplicate and the change would be lost silently.
func (s *Service) reconcile(ctx context.Context, event webhookEvent) error {
	if _, ok := handledEventTypes[event.Type]; !ok {
		// Not an error and not recorded: nothing here will ever act on it,
		// so a row in stripe_events would be landfill.
		s.log.Debug("stripe webhook ignored: unhandled event type",
			"event_id", event.ID, "event_type", event.Type)
		return nil
	}

	var applied *appliedEvent
	err := s.store.WithTx(ctx, func(q db.Querier) error {
		if _, err := q.ClaimStripeEvent(ctx, db.ClaimStripeEventParams{ID: event.ID, Type: event.Type}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				// Already processed: commit without changing anything.
				s.log.Info("stripe webhook replay ignored",
					"event_id", event.ID, "event_type", event.Type)
				return nil
			}
			return err
		}

		var applyErr error
		applied, applyErr = s.applyEvent(ctx, q, event)
		return applyErr
	})
	if err != nil {
		return err
	}

	// Audit after the commit, outside the transaction: a failed audit write must
	// not roll back the reconciliation, and taking a second connection while
	// holding the row lock can deadlock a full pool.
	if applied != nil {
		metadata, _ := json.Marshal(map[string]string{
			"eventType": event.Type,
			"planId":    applied.PlanID,
			"status":    applied.Status,
		})
		orgID := applied.OrganizationID
		s.audit.Record(ctx, auditlog.ActionBillingSubscriptionSynced, nil, &orgID, metadata)
	}
	return nil
}

// appliedEvent is what gets audited. It omits Stripe ids on purpose: audit_logs
// is not a billing record.
type appliedEvent struct {
	OrganizationID uuid.UUID
	PlanID         string
	Status         string
}

// applyEvent reconciles one claimed event inside the caller's transaction.
// (nil, nil) means there is nothing to do and a retry would not help, so the
// event stays claimed.
func (s *Service) applyEvent(ctx context.Context, q db.Querier, event webhookEvent) (*appliedEvent, error) {
	state := event.State

	organizationID, err := s.resolveOrganization(ctx, q, state)
	if err != nil {
		return nil, err
	}
	if organizationID == uuid.Nil {
		// A retry cannot fix this, so log it and drop the event.
		s.log.Error("stripe webhook could not be mapped to an organization",
			"event_id", event.ID, "event_type", event.Type)
		return nil, nil
	}

	current, err := q.GetOrgBillingSyncForUpdate(ctx, organizationID)
	hasRow := true
	switch {
	case err == nil:
		// A stale event has its own id, so stripe_events does not stop it.
		// Reject only strictly older ones: Stripe timestamps are whole seconds,
		// so on a tie the last writer wins.
		if current.StripeEventAt.Valid && event.Created.Before(current.StripeEventAt.Time) {
			s.log.Info("stripe webhook ignored as stale",
				"event_id", event.ID, "event_type", event.Type,
				"organization_id", organizationID.String())
			return nil, nil
		}
	case errors.Is(err, pgx.ErrNoRows):
		// Normal for an org never assigned a plan; AssignPlanTx creates the row.
		hasRow = false
	default:
		return nil, err
	}

	planID, err := s.resolvePlan(ctx, q, state)
	if err != nil {
		return nil, err
	}
	if planID != uuid.Nil {
		// The only entitlement write. It leaves custom_limits alone, so an admin
		// override survives a billing event.
		if err := s.subs.AssignPlanTx(ctx, q, organizationID, planID); err != nil {
			return nil, err
		}
		hasRow = true
	}
	if !hasRow {
		// Do not create a row just to store Stripe columns: it would also set
		// the org's entitlement.
		s.log.Error("stripe webhook has no plan and no subscription row to update",
			"event_id", event.ID, "event_type", event.Type,
			"organization_id", organizationID.String())
		return nil, nil
	}

	if err := q.UpdateOrgStripeSubscription(ctx, s.updateParams(organizationID, event)); err != nil {
		return nil, err
	}

	return &appliedEvent{
		OrganizationID: organizationID,
		PlanID:         uuidOrEmpty(planID),
		Status:         state.Status,
	}, nil
}

// updateParams maps the event onto the Stripe columns. A nil field keeps the
// stored value, because each event type carries only some of them.
func (s *Service) updateParams(organizationID uuid.UUID, event webhookEvent) db.UpdateOrgStripeSubscriptionParams {
	state := event.State
	params := db.UpdateOrgStripeSubscriptionParams{
		OrganizationID: organizationID,
		// Advance on every applied event, so later stragglers are compared with
		// the newest one.
		StripeEventAt:     event.Created,
		ClearSubscription: state.Cancelled,
	}

	if state.CustomerID != "" {
		customerID := state.CustomerID
		params.StripeCustomerID = &customerID
	}

	if state.Cancelled {
		// A NULL stripe_subscription_id means "not paying", so cancelling clears
		// it (ClearSubscription above). The Customer is kept for a later return.
		status, cancelAtPeriodEnd := statusCanceled, false
		params.Status = &status
		params.CancelAtPeriodEnd = &cancelAtPeriodEnd
		return params
	}

	if state.SubscriptionID != "" {
		subscriptionID := state.SubscriptionID
		params.StripeSubscriptionID = &subscriptionID
	}
	if state.Status != "" {
		status := state.Status
		params.Status = &status
	}
	if state.CurrentPeriodEnd != nil {
		params.CurrentPeriodEnd = pgtype.Timestamp{Time: *state.CurrentPeriodEnd, Valid: true}
	}
	if state.CancelAtPeriodEnd != nil {
		params.CancelAtPeriodEnd = state.CancelAtPeriodEnd
	}
	return params
}

// resolveOrganization maps an event to a tenant. Recorded Stripe ids come
// first: they are unique per organization, so one org's event cannot land on
// another's row. Metadata can be edited in the Stripe dashboard, so it is only
// the fallback, needed for a new subscription's first event.
func (s *Service) resolveOrganization(ctx context.Context, q db.Querier, state subscriptionState) (uuid.UUID, error) {
	var recorded uuid.UUID

	if state.SubscriptionID != "" {
		id, err := q.FindOrgByStripeSubscriptionID(ctx, state.SubscriptionID)
		switch {
		case err == nil:
			recorded = id
		case errors.Is(err, pgx.ErrNoRows):
		default:
			return uuid.Nil, err
		}
	}
	if recorded == uuid.Nil && state.CustomerID != "" {
		id, err := q.FindOrgByStripeCustomerID(ctx, state.CustomerID)
		switch {
		case err == nil:
			recorded = id
		case errors.Is(err, pgx.ErrNoRows):
		default:
			return uuid.Nil, err
		}
	}

	var fromMetadata uuid.UUID
	if state.OrganizationID != "" {
		if id, err := uuid.Parse(state.OrganizationID); err == nil {
			fromMetadata = id
		}
	}

	if recorded != uuid.Nil {
		if fromMetadata != uuid.Nil && fromMetadata != recorded {
			s.log.Warn("stripe webhook metadata names a different organization than the recorded Stripe linkage; using the recorded one",
				"recorded_organization_id", recorded.String(),
				"metadata_organization_id", fromMetadata.String())
		}
		return recorded, nil
	}
	return fromMetadata, nil
}

// resolvePlan returns the plan the event puts the org on, or uuid.Nil to leave
// plan_id alone. The Price must win over metadata: a plan switch in the
// Customer Portal changes only the Price, so trusting metadata would bill for
// the new plan and grant the old one.
func (s *Service) resolvePlan(ctx context.Context, q db.Querier, state subscriptionState) (uuid.UUID, error) {
	if state.Cancelled {
		plan, err := q.GetPlanByName(ctx, freePlanName)
		switch {
		case err == nil:
			return plan.ID, nil
		case errors.Is(err, pgx.ErrNoRows):
			s.log.Error("cancelled subscription cannot be downgraded: no plan named " + freePlanName)
			return uuid.Nil, nil
		default:
			return uuid.Nil, err
		}
	}

	if state.PriceID != "" {
		plan, err := q.GetPlanByStripePriceID(ctx, state.PriceID)
		switch {
		case err == nil:
			return plan.ID, nil
		case errors.Is(err, pgx.ErrNoRows):
			// Someone is being charged for a Price we do not know. Log it, then
			// try the metadata below.
			s.log.Error("stripe price is not in the plan_prices catalogue",
				"stripe_price_id", state.PriceID)
		default:
			return uuid.Nil, err
		}
	}

	if state.PlanID == "" {
		return uuid.Nil, nil
	}
	planID, err := uuid.Parse(state.PlanID)
	if err != nil {
		s.log.Error("stripe metadata plan_id is not a uuid")
		return uuid.Nil, nil
	}
	// Metadata can be edited in the Stripe dashboard, so check that the plan
	// exists rather than fail on the foreign key.
	switch _, err := q.GetPlanByID(ctx, planID); {
	case err == nil:
		return planID, nil
	case errors.Is(err, pgx.ErrNoRows):
		s.log.Error("stripe metadata plan_id names no plan", "plan_id", planID.String())
		return uuid.Nil, nil
	default:
		return uuid.Nil, err
	}
}

func uuidOrEmpty(id uuid.UUID) string {
	if id == uuid.Nil {
		return ""
	}
	return id.String()
}
