// Package auditlog records best-effort audit trail entries and serves the
// audit-log query endpoint.
package auditlog

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/sapanjai/backend/internal/infra/database/db"
)

// Recorded audit actions. ActionOrgMemberRemoved, ActionRoleCreated and
// ActionRoleAssigned are defined but not written yet.
const (
	ActionUserLogin                  = "user.login"
	ActionUserRegister               = "user.register"
	ActionUserEmailVerified          = "user.email_verified"
	ActionUserPasswordResetRequested = "user.password_reset_requested"
	ActionUserPasswordReset          = "user.password_reset"
	ActionOrgCreated                 = "org.created"
	ActionOrgMemberInvited           = "org.member.invited"
	ActionOrgMemberRemoved           = "org.member.removed"
	ActionRoleCreated                = "role.created"
	ActionRoleAssigned               = "role.assigned"

	ActionConnectorCreated = "connector.created"
	ActionConnectorUpdated = "connector.updated"
	ActionConnectorDeleted = "connector.deleted"

	// MCP gateway actions. Metadata never carries the bearer token, decrypted
	// connector config, filter values or file contents, and never a whole
	// tool-argument struct: pick fields one by one, as docs/02-api-contract.md
	// lists them.
	ActionMCPSessionStarted = "mcp.session.started"
	ActionMCPToolCalled     = "mcp.tool.called"
	ActionMCPToolDenied     = "mcp.tool.denied"

	ActionMCPRateLimitHit = "mcp.ratelimit.hit"

	// Separate from a rate-limit hit, which clears within a minute or so: this
	// one lasts until the next billing month or a plan upgrade.
	ActionMCPQuotaExceeded = "mcp.quota.exceeded"

	// Written once a download has streamed. The signed link is the only
	// credential, so the actor is the user it was minted for.
	ActionMCPFileDownloaded = "mcp.file.downloaded"

	// Admin console mutations. ActionAdminOrgDeleted is written before the
	// DELETE: if it were written after and failed, nothing would show who
	// deleted the org.
	ActionAdminPlanAssigned        = "admin.plan.assigned"
	ActionAdminLimitsSet           = "admin.limits.set"
	ActionAdminOrgDeleted          = "admin.org.deleted"
	ActionAdminPlatformRoleChanged = "admin.platform_role.changed"
	ActionAdminUserBanned          = "admin.user.banned"
	ActionAdminUserUnbanned        = "admin.user.unbanned"
	ActionAdminPlanCreated         = "admin.plan.created"
	ActionAdminPlanUpdated         = "admin.plan.updated"
	ActionAdminPlanDeleted         = "admin.plan.deleted"

	// Activated and Deactivated are separate so "who stopped selling Pro" can be
	// answered by filtering on the action alone.
	ActionAdminPlanPriceCreated     = "admin.plan_price.created"
	ActionAdminPlanPriceActivated   = "admin.plan_price.activated"
	ActionAdminPlanPriceDeactivated = "admin.plan_price.deactivated"

	// ActionAdminImpersonationStarted is written by admin.Service when staff
	// mint an impersonation token.
	ActionAdminImpersonationStarted = "admin.impersonation.started"

	// Billing actions never record amounts or Stripe customer/subscription ids:
	// Stripe is the billing record and audit_logs must not become a second one.
	// "Checkout started" does not mean the org was charged or changed plan; only
	// the webhook changes entitlements.
	ActionBillingCheckoutStarted = "billing.checkout.started"
	ActionBillingPortalOpened    = "billing.portal.opened"

	// Written after the webhook's transaction commits, so a failed audit write
	// cannot roll it back. It has no user id, because the actor is Stripe.
	ActionBillingSubscriptionSynced = "billing.subscription.synced"
)

// Service records and queries audit log entries.
type Service struct {
	q   db.Querier
	log *slog.Logger
}

// NewService builds a Service. q may be a *database.Store or a tx-bound
// *db.Queries.
func NewService(q db.Querier, log *slog.Logger) *Service {
	return &Service{q: q, log: log}
}

// Record inserts one audit row. userID, organizationID and metadata are
// optional. Errors are logged, not returned: auditing must never fail the
// caller's request.
func (s *Service) Record(ctx context.Context, action string, userID, organizationID *uuid.UUID, metadata []byte) {
	err := s.q.CreateAuditLog(ctx, db.CreateAuditLogParams{
		OrganizationID: toPgUUID(organizationID),
		UserID:         toPgUUID(userID),
		Action:         action,
		Metadata:       metadata,
	})
	if err != nil {
		s.log.Error("failed to record audit log", "error", err, "action", action)
	}
}

// Query returns organizationID's audit logs newest-first, capped at limit.
// Pass nil actions, not an empty slice, for no action filter: nil encodes as
// NULL and matches everything, an empty array matches nothing. since must be
// UTC, because audit_logs.created_at has no time zone.
func (s *Service) Query(ctx context.Context, organizationID uuid.UUID, userID *uuid.UUID, actions []string, since *time.Time, limit int32) ([]db.AuditLog, error) {
	return s.q.QueryAuditLogs(ctx, db.QueryAuditLogsParams{
		OrganizationID: toPgUUID(&organizationID),
		UserID:         toPgUUID(userID),
		Actions:        actions,
		Since:          toPgTimestamp(since),
		Lim:            limit,
	})
}

// toPgTimestamp converts an optional time, already in UTC, for the
// zone-less audit_logs.created_at column.
func toPgTimestamp(t *time.Time) pgtype.Timestamp {
	if t == nil {
		return pgtype.Timestamp{}
	}
	return pgtype.Timestamp{Time: *t, Valid: true}
}

func toPgUUID(id *uuid.UUID) pgtype.UUID {
	if id == nil {
		return pgtype.UUID{}
	}
	return pgtype.UUID{Bytes: *id, Valid: true}
}

// fromPgUUID is the inverse of toPgUUID, used when serializing a row read
// back from the database: an invalid (null) column becomes a nil pointer.
func fromPgUUID(id pgtype.UUID) *uuid.UUID {
	if !id.Valid {
		return nil
	}
	u := uuid.UUID(id.Bytes)
	return &u
}

// nonEmptyJSON turns an empty jsonb value into nil, which marshals as null;
// json.Marshal rejects a non-nil empty json.RawMessage.
func nonEmptyJSON(b []byte) json.RawMessage {
	if len(b) == 0 {
		return nil
	}
	return b
}
