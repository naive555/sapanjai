package billing

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/sapanjai/backend/internal/infra/database/db"
	"github.com/sapanjai/backend/internal/module/subscription"
)

// maxToolCallsPerMonthLimitKey must match the constant of the same name in
// package mcp. It is duplicated so billing and mcp never import each other.
const maxToolCallsPerMonthLimitKey = "max_tool_calls_per_month"

// currentUsagePeriod returns the current UTC calendar month as [start, end).
// It must match mcp's currentBillingPeriodStart and usagerollup's monthly
// bucket, or the meter disagrees with the enforced cap. The duplication is
// intentional: see docs/12-billing-and-metering.md.
func currentUsagePeriod() (start, end time.Time) {
	now := time.Now().UTC()
	start = time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	end = start.AddDate(0, 1, 0)
	return start, end
}

// limitResolver is the subset of *subscription.Service that Usage needs to
// resolve the monthly cap.
type limitResolver interface {
	GetLimit(ctx context.Context, organizationID uuid.UUID, key string) (*float64, error)
}

var _ limitResolver = (*subscription.Service)(nil)

// Usage returns organizationID's live call count, monthly cap and per-tool
// breakdown. It reads only Postgres, so it works while Stripe is down.
func (s *Service) Usage(ctx context.Context, organizationID uuid.UUID) (UsageResponse, error) {
	periodStart, periodEnd := currentUsagePeriod()

	count, err := s.store.CountUsageEventsForOrgSince(ctx, db.CountUsageEventsForOrgSinceParams{
		OrganizationID: organizationID,
		Since:          periodStart,
	})
	if err != nil {
		return UsageResponse{}, err
	}

	limit, err := s.limits.GetLimit(ctx, organizationID, maxToolCallsPerMonthLimitKey)
	if err != nil {
		return UsageResponse{}, err
	}

	rollups, err := s.store.ListUsageRollupsForOrgPeriod(ctx, db.ListUsageRollupsForOrgPeriodParams{
		OrganizationID: organizationID,
		PeriodStart:    periodStart,
	})
	if err != nil {
		return UsageResponse{}, err
	}

	byTool := make([]ToolUsageResponse, len(rollups))
	for i, r := range rollups {
		byTool[i] = ToolUsageResponse{Tool: r.Tool, CallCount: r.CallCount}
	}

	resp := UsageResponse{
		PeriodStart: periodStart,
		PeriodEnd:   periodEnd,
		CallCount:   count,
		ByTool:      byTool,
	}
	// Both "no limit" cases, -1 and nil, are reported as null.
	if limit != nil && *limit != -1 {
		l := int64(*limit)
		resp.Limit = &l
	}
	return resp, nil
}
