package billing

import (
	"io"
	"net/http"

	"github.com/labstack/echo/v4"

	appmw "github.com/sapanjai/backend/internal/middleware"
	"github.com/sapanjai/backend/internal/shared/httpx"
)

// PermissionWrite gates checkout and portal. Never downgrade either to
// RequireOrg: that checks membership only, so any member could change what the
// org pays for. The portal can cancel the subscription, so it needs the same
// guard as checkout.
const PermissionWrite = "billing:write"

// PermissionRead gates GET /billing/usage. It is separate so someone can watch
// usage without being able to change what the org pays for.
const PermissionRead = "billing:read"

// Handler implements the /billing routes.
type Handler struct {
	service *Service
}

// NewHandler builds a billing Handler.
func NewHandler(service *Service) *Handler {
	return &Handler{service: service}
}

// Register mounts the permission-guarded /billing routes. The webhook is
// mounted separately by RegisterWebhook.
func (h *Handler) Register(g *echo.Group, guards *appmw.Guards) {
	g.POST("/checkout", h.checkout, guards.RequirePermission(PermissionWrite))
	g.POST("/portal", h.portal, guards.RequirePermission(PermissionWrite))
	g.GET("/usage", h.usage, guards.RequirePermission(PermissionRead))
}

// checkout starts a Stripe Checkout Session for the active organization. The
// organization comes from the guard-verified header, never the body.
// @Summary  Start a subscription checkout
// @Tags     billing
// @Security BearerAuth
// @Accept   json
// @Produce  json
// @Param    x-organization-id  header    string           true  "Active organization ID"
// @Param    body               body      CheckoutRequest  true  "Checkout payload"
// @Success  200                {object}  RedirectResponse
// @Failure  400                {object}  httpx.ErrorResponse  "Missing x-organization-id header / Invalid request body"
// @Failure  403                {object}  httpx.ErrorResponse  "Missing permission: billing:write"
// @Failure  404                {object}  httpx.ErrorResponse  "NOT_FOUND (unknown or non-public plan)"
// @Failure  409                {object}  httpx.ErrorResponse  "PLAN_NOT_PURCHASABLE"
// @Failure  422                {object}  httpx.ErrorResponse  "Validation failed"
// @Failure  501                {object}  httpx.ErrorResponse  "BILLING_NOT_CONFIGURED"
// @Failure  502                {object}  httpx.ErrorResponse  "BILLING_PROVIDER_ERROR"
// @Router   /billing/checkout [post]
func (h *Handler) checkout(c echo.Context) error {
	var req CheckoutRequest
	if err := httpx.BindAndValidate(c, &req); err != nil {
		return err
	}

	url, err := h.service.Checkout(c.Request().Context(),
		appmw.OrgID(c), appmw.UserID(c), appmw.UserEmail(c), req.PlanID, req.Interval)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, RedirectResponse{URL: url})
}

// portal opens a Stripe Customer Portal session for the active organization.
// @Summary  Open the billing portal
// @Tags     billing
// @Security BearerAuth
// @Produce  json
// @Param    x-organization-id  header    string  true  "Active organization ID"
// @Success  200                {object}  RedirectResponse
// @Failure  400                {object}  httpx.ErrorResponse  "Missing x-organization-id header"
// @Failure  403                {object}  httpx.ErrorResponse  "Missing permission: billing:write"
// @Failure  501                {object}  httpx.ErrorResponse  "BILLING_NOT_CONFIGURED"
// @Failure  502                {object}  httpx.ErrorResponse  "BILLING_PROVIDER_ERROR"
// @Router   /billing/portal [post]
func (h *Handler) portal(c echo.Context) error {
	url, err := h.service.Portal(c.Request().Context(),
		appmw.OrgID(c), appmw.UserID(c), appmw.UserEmail(c))
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, RedirectResponse{URL: url})
}

// usage returns the active organization's tool-call usage for the current UTC
// calendar month.
// @Summary  Get the organization's current tool-call usage
// @Tags     billing
// @Security BearerAuth
// @Produce  json
// @Param    x-organization-id  header    string  true  "Active organization ID"
// @Success  200                {object}  UsageResponse
// @Failure  400                {object}  httpx.ErrorResponse  "Missing x-organization-id header"
// @Failure  403                {object}  httpx.ErrorResponse  "Missing permission: billing:read"
// @Router   /billing/usage [get]
func (h *Handler) usage(c echo.Context) error {
	resp, err := h.service.Usage(c.Request().Context(), appmw.OrgID(c))
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, resp)
}

// WebhookPath is exported so the integration tests use the same path.
const WebhookPath = "/billing/webhook"

// maxWebhookBodyBytes caps the webhook body. The route is unauthenticated, so
// an unbounded read would let anyone exhaust memory.
const maxWebhookBodyBytes = 1 << 20 // 1 MiB

// RegisterWebhook mounts POST /billing/webhook with no auth guard: Stripe
// sends no JWT, and the Stripe-Signature check authenticates it instead.
//
// Do not mount it through a second e.Group("/billing", ...): a group with
// middleware also registers catch-all 404 routes for its prefix, which would
// affect the guarded routes.
func (h *Handler) RegisterWebhook(e *echo.Echo, middleware ...echo.MiddlewareFunc) {
	e.POST(WebhookPath, h.webhook, middleware...)
}

// webhook verifies and reconciles one Stripe event. The signature covers the
// exact bytes sent, so never call c.Bind here or add global middleware that
// reads the body: see docs/12-billing-and-metering.md.
// @Summary  Stripe webhook receiver
// @Tags     billing
// @Accept   json
// @Produce  json
// @Param    Stripe-Signature  header    string  true  "Stripe webhook signature"
// @Success  200               {object}  WebhookResponse
// @Failure  400               {object}  httpx.ErrorResponse  "WEBHOOK_SIGNATURE_INVALID / Invalid request body"
// @Failure  404               {object}  httpx.ErrorResponse  "Route not found (caller outside STRIPE_WEBHOOK_IP_ALLOWLIST)"
// @Failure  501               {object}  httpx.ErrorResponse  "BILLING_NOT_CONFIGURED"
// @Router   /billing/webhook [post]
func (h *Handler) webhook(c echo.Context) error {
	req := c.Request()

	payload, err := io.ReadAll(http.MaxBytesReader(c.Response(), req.Body, maxWebhookBodyBytes))
	if err != nil {
		// Keep the read error out of the response: the caller is anonymous.
		return echo.NewHTTPError(http.StatusBadRequest, "Invalid request body")
	}

	if err := h.service.HandleWebhook(req.Context(), payload, req.Header.Get("Stripe-Signature")); err != nil {
		return err
	}

	return c.JSON(http.StatusOK, WebhookResponse{Received: true})
}
