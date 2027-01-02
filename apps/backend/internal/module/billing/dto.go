package billing

import "time"

// CheckoutRequest is the POST /billing/checkout body. Interval defaults to
// "month". Never add a currency, coupon, trial, quantity or price id: each
// would let a tenant influence what it is charged.
type CheckoutRequest struct {
	PlanID   string `json:"planId" validate:"required,uuid"`
	Interval string `json:"interval" validate:"omitempty,oneof=month year"`
}

// RedirectResponse carries the hosted Stripe URL to send the browser to, for
// both checkout and portal.
type RedirectResponse struct {
	URL string `json:"url"`
}

// WebhookResponse is POST /billing/webhook's 200 body. It says nothing about
// what the event did, because the route is public.
type WebhookResponse struct {
	Received bool `json:"received"`
}

// UsageResponse is GET /billing/usage's body: the active organization's
// tool-call usage for the current UTC calendar month.
type UsageResponse struct {
	// PeriodStart and PeriodEnd bound the month as [start, end), in UTC.
	// Clients must use these rather than derive the month in local time.
	PeriodStart time.Time `json:"periodStart"`
	PeriodEnd   time.Time `json:"periodEnd"`

	// CallCount is the live count the quota check enforces against, not a
	// usage_rollups sum, which can lag by up to USAGE_ROLLUP_INTERVAL.
	CallCount int64 `json:"callCount"`

	// Limit is the resolved max_tool_calls_per_month. Null means unlimited:
	// the limit is -1, the plan omits it, or the org has no subscription.
	Limit *int64 `json:"limit"`

	// ByTool comes from usage_rollups, so it can lag CallCount. Empty, never
	// null, until the first rollup of the month.
	ByTool []ToolUsageResponse `json:"byTool"`
}

// ToolUsageResponse is one tool's call count for the current period.
type ToolUsageResponse struct {
	Tool      string `json:"tool"`
	CallCount int32  `json:"callCount"`
}
