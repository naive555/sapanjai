// Package server wires the Echo instance: middleware, error handling, and
// route registration for the full API.
package server

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v4"
	echomw "github.com/labstack/echo/v4/middleware"
	"github.com/redis/go-redis/v9"
	echoSwagger "github.com/swaggo/echo-swagger"

	_ "github.com/sapanjai/backend/docs" // generated OpenAPI spec
	"github.com/sapanjai/backend/internal/adapter/googlesheets"
	"github.com/sapanjai/backend/internal/config"
	"github.com/sapanjai/backend/internal/infra/database"
	appredis "github.com/sapanjai/backend/internal/infra/redis"
	appmw "github.com/sapanjai/backend/internal/middleware"
	"github.com/sapanjai/backend/internal/module/admin"
	"github.com/sapanjai/backend/internal/module/auditlog"
	"github.com/sapanjai/backend/internal/module/auth"
	"github.com/sapanjai/backend/internal/module/billing"
	"github.com/sapanjai/backend/internal/module/connector"
	"github.com/sapanjai/backend/internal/module/health"
	"github.com/sapanjai/backend/internal/module/mcp"
	"github.com/sapanjai/backend/internal/module/mcpkey"
	"github.com/sapanjai/backend/internal/module/organization"
	"github.com/sapanjai/backend/internal/module/rbac"
	"github.com/sapanjai/backend/internal/module/subscription"
	"github.com/sapanjai/backend/internal/shared/apperror"
	"github.com/sapanjai/backend/internal/shared/email"
	"github.com/sapanjai/backend/internal/shared/envelope"
	"github.com/sapanjai/backend/internal/shared/httpx"
	"github.com/sapanjai/backend/internal/shared/logger"
	"github.com/sapanjai/backend/internal/shared/password"
)

// New builds a fully configured Echo instance: middleware stack, custom
// error handler, infra-backed module wiring, and route registration. It
// returns an error when wiring that depends on validated-but-fallible
// configuration fails (today: the connector master key).
func New(cfg *config.Config, log *slog.Logger, pool *pgxpool.Pool, rdb *redis.Client) (*echo.Echo, error) {
	e := echo.New()
	e.HideBanner = true
	e.HidePort = true

	// Echo's default trusts any X-Forwarded-For, which would let a caller forge
	// audit IPs and pass ADMIN_IP_ALLOWLIST. Trusting only loopback and private
	// hops is safe because the frontend proxy (route.ts) strips inbound
	// forwarding headers. For proxied traffic c.RealIP() is therefore the
	// frontend's own address, not the user's: see docs/09-railway-deploy.md.
	e.IPExtractor = echo.ExtractIPFromXFFHeader(echo.TrustLoopback(true), echo.TrustPrivateNet(true))

	e.HTTPErrorHandler = newErrorHandler(log)
	e.Validator = newRequestValidator()

	e.Use(echomw.Recover())
	e.Use(appmw.RequestID())
	e.Use(requestLogger(log))

	health.NewHandler().Register(e)

	e.GET("/swagger", func(c echo.Context) error {
		return c.Redirect(http.StatusMovedPermanently, "/swagger/index.html")
	})
	e.GET("/swagger/*", echoSwagger.WrapHandler)

	store := database.NewStore(pool)
	redisAuth := appredis.NewAuth(rdb, cfg.RedisKeyPrefix)
	redisEmail := appredis.NewEmail(rdb, cfg.RedisKeyPrefix)
	tokenSvc := auth.NewTokenService(cfg)
	auditSvc := auditlog.NewService(store, log)

	// The API only enqueues mail; the worker sends it. Templates are parsed here
	// so a malformed one fails startup, not the first registration.
	renderer, err := email.NewRenderer()
	if err != nil {
		return nil, fmt.Errorf("email renderer: %w", err)
	}

	rbacSvc := rbac.NewService(store)
	guards := appmw.NewGuards(tokenSvc, redisAuth, store, rbacSvc)

	if err := password.Configure(cfg.PasswordHashing); err != nil {
		return nil, fmt.Errorf("password hashing: %w", err)
	}
	ph := cfg.PasswordHashing
	log.Info("password hashing configured",
		slog.Uint64("memory_kib", uint64(ph.MemoryKiB)),
		slog.Uint64("iterations", uint64(ph.Iterations)),
		slog.Int("parallelism", int(ph.Parallelism)),
		slog.Int("max_concurrent", ph.MaxConcurrent),
		slog.Uint64("peak_memory_mib", uint64(ph.MemoryKiB)*uint64(ph.MaxConcurrent)/1024))

	authSvc := auth.NewService(store, redisAuth, auditSvc, redisEmail, renderer, cfg.AppPublicURL, log)
	authHandler := auth.NewHandler(authSvc, tokenSvc, store, redisAuth, cfg.JWTRefreshExpiresIn)
	authHandler.Register(e.Group("/auth"), guards)

	subSvc := subscription.NewService(store)
	orgSvc := organization.NewService(store, auditSvc, subSvc)
	orgHandler := organization.NewHandler(orgSvc)
	orgHandler.Register(e.Group("/organizations"), guards)

	rbac.NewHandler(rbacSvc).Register(e.Group("/rbac"), guards)
	subHandler := subscription.NewHandler(subSvc)
	subHandler.Register(e.Group("/subscription"), guards)
	subHandler.RegisterPlans(e.Group("/plans"), guards)
	auditlog.NewHandler(auditSvc).Register(e.Group("/audit-logs"), guards)

	keyProvider, err := envelope.NewEnvKeyProvider(cfg.ConnectorMasterKey, cfg.ConnectorMasterKeysRetired...)
	if err != nil {
		return nil, fmt.Errorf("connector master key: %w", err)
	}
	// Shared with adminSvc: TOTP secrets are sealed under the same master key as
	// connector config, so key rotation covers both.
	crypto := envelope.New(keyProvider)
	// Connector types without a registered Checker answer 501
	// HEALTH_CHECK_UNSUPPORTED.
	connectorSvc := connector.NewService(store, crypto, auditSvc, subSvc, connector.NewRegistry(googlesheets.NewChecker()), log)
	connector.NewHandler(connectorSvc).Register(e.Group("/connectors"), guards)

	mcpKeySvc := mcpkey.NewService(store, log)
	mcpkey.NewHandler(mcpKeySvc).Register(e.Group("/mcp-keys"), guards)

	// MCP routes authenticate with a long-lived key, not a JWT. The caller's RBAC
	// grant is re-resolved on every request, then narrowed by the key's scopes.
	// Composed here because middleware cannot import rbac (import cycle).
	resolveMCPPrincipal := func(ctx context.Context, userID, organizationID uuid.UUID, scopes []string) (any, error) {
		principal, err := rbacSvc.Authorize(ctx, userID, organizationID)
		if err != nil {
			return nil, err
		}
		return principal.Narrow(scopes), nil
	}
	mcpLimiter := appredis.NewRateLimiter(rdb, cfg.MCPRateLimitPerMin, cfg.RedisKeyPrefix)
	mcpSvc := mcp.NewService(connectorSvc, mcpLimiter, auditSvc, store, subSvc, log, cfg.ConnectorMasterKey)
	mcp.NewHandler(mcpSvc, log).Register(e.Group("/mcp"), appmw.RequireMCPKey(store, resolveMCPPrincipal, log))

	// Mounted even when STRIPE_SECRET_KEY is unset (routes then answer 501), so
	// every environment has the same route surface and a missing guard cannot hide
	// behind a missing route. subSvc is passed twice on purpose: once to assign
	// plans, once to read limits. See docs/12-billing-and-metering.md.
	billingSvc := billing.NewService(
		store,
		billing.NewStripeClient(cfg.StripeSecretKey),
		billing.NewStripeWebhooks(cfg.StripeWebhookSecret),
		subSvc,
		subSvc,
		auditSvc,
		cfg.AppPublicURL,
		log,
	)
	billingHandler := billing.NewHandler(billingSvc)
	billingHandler.Register(e.Group("/billing"), guards)

	// The webhook sits outside the guarded group because Stripe sends no JWT; the
	// Stripe-Signature HMAC over the raw body authenticates it. Never add global
	// middleware that reads the request body: it would break every signature
	// check. The IP allowlist is extra defence, not a substitute.
	billingHandler.RegisterWebhook(e, appmw.IPAllowlist(cfg.StripeWebhookIPAllowlist))

	// The admin console crosses the tenant boundary, so it is guarded by
	// RequirePlatformRole (docs/11-admin-panel.md). It must share tokenSvc:
	// impersonation tokens are ordinary access tokens the guards verify with the
	// same secret.
	adminCache := appredis.NewAdminCount(rdb, cfg.RedisKeyPrefix)
	adminSvc := admin.NewService(store, adminCache, auditSvc, subSvc, redisAuth, tokenSvc, crypto, log)
	// A setter, not a NewGuards parameter: see Guards.adminRequire2FA.
	guards.SetAdminRequire2FA(cfg.AdminRequire2FA)
	// Group middleware, so an off-network request gets its 404 before any auth
	// or 2FA check runs.
	admin.NewHandler(adminSvc).Register(e.Group("/admin", appmw.IPAllowlist(cfg.AdminIPAllowlist)), guards)

	return e, nil
}

// newErrorHandler returns Echo's global error handler. It maps:
//   - *apperror.Error   -> apperror.Resolve(code)
//   - *echo.HTTPError    -> its status/message (404 normalized to "Route not found";
//     handlers use httpx.BindAndValidate to produce 400 "Invalid request body" /
//     422 "Validation failed" as *echo.HTTPError)
//   - anything else      -> logged at error level, 500 "Internal server error"
func newErrorHandler(log *slog.Logger) echo.HTTPErrorHandler {
	return func(err error, c echo.Context) {
		if c.Response().Committed {
			return
		}

		status := http.StatusInternalServerError
		message := "Internal server error"

		var appErr *apperror.Error
		var httpErr *echo.HTTPError

		switch {
		case asAppError(err, &appErr):
			status, message = apperror.Resolve(appErr.Code)

		case asHTTPError(err, &httpErr):
			status = httpErr.Code
			if status == http.StatusNotFound {
				message = "Route not found"
			} else if msg, ok := httpErr.Message.(string); ok {
				message = msg
			}

		default:
			log.Error("unhandled error", "error", err, "path", c.Request().URL.Path)
		}

		if status >= 500 {
			log.Error("request failed", "error", err, "status", status, "path", c.Request().URL.Path)
		}

		if writeErr := c.JSON(status, httpx.ErrorResponse{Message: message}); writeErr != nil {
			log.Error("failed to write error response", "error", writeErr)
		}
	}
}

func asAppError(err error, target **apperror.Error) bool {
	if e, ok := err.(*apperror.Error); ok {
		*target = e
		return true
	}
	return false
}

func asHTTPError(err error, target **echo.HTTPError) bool {
	if e, ok := err.(*echo.HTTPError); ok {
		*target = e
		return true
	}
	return false
}

// requestLogger logs each request at info level via slog. The URI is passed
// through logger.SanitizeURI so a secret smuggled in as a query parameter is
// censored; headers and bodies are never logged at all.
func requestLogger(log *slog.Logger) echo.MiddlewareFunc {
	return requestLoggerWithSink(log, nil)
}

// requestLoggerWithSink is requestLogger with a test hook receiving the same
// status and sanitized URI that reach the log line.
func requestLoggerWithSink(log *slog.Logger, sink func(status int, uri string)) echo.MiddlewareFunc {
	return echomw.RequestLoggerWithConfig(echomw.RequestLoggerConfig{
		LogStatus:       true,
		LogURI:          true,
		LogMethod:       true,
		LogLatency:      true,
		LogRequestID:    true,
		LogRoutePath:    true,
		LogResponseSize: true,
		LogError:        true,
		// Deliberately absent: LogHeaders, LogQueryParams, LogFormValues. The
		// centralized redaction in internal/shared/logger matches attribute
		// keys, so an Authorization header nested inside a map value would
		// reach the log untouched.
		//
		// Required for an accurate status: without it the middleware reads
		// res.Status before the error handler has run (so every errored
		// request logs 200), and its only fallback unwraps *echo.HTTPError —
		// which misses the *apperror.Error that every service returns.
		HandleError: true,
		LogValuesFunc: func(c echo.Context, v echomw.RequestLoggerValues) error {
			uri := logger.SanitizeURI(v.URI)
			attrs := []any{
				"method", v.Method,
				"uri", uri,
				// The matched pattern (/connectors/:id), not the filled path —
				// uri is unique per request and cannot be grouped or alerted on.
				"route", v.RoutePath,
				"status", v.Status,
				"latency", v.Latency.String(),
				// Alongside the string, not instead of it: "7.221966ms" cannot
				// be sorted or thresholded by a log backend.
				"latency_ms", float64(v.Latency.Nanoseconds()) / 1e6,
				"request_id", v.RequestID,
				"bytes_out", v.ResponseSize,
			}

			// Absent on unauthenticated routes; the getters are comma-ok and
			// return the zero uuid rather than panicking.
			if userID := appmw.UserID(c); userID != uuid.Nil {
				attrs = append(attrs, "user_id", userID.String())
			}
			if orgID := appmw.OrgID(c); orgID != uuid.Nil {
				attrs = append(attrs, "org_id", orgID.String())
			}
			if appmw.IsImpersonated(c) {
				attrs = append(attrs, "impersonated", true, "actor_id", appmw.ActorID(c).String())
			}

			if v.Error != nil {
				var appErr *apperror.Error
				if asAppError(v.Error, &appErr) {
					attrs = append(attrs, "error_code", appErr.Code)
				}
				// The message only above 500, where the code is absent or
				// generic and the cause lives solely in the wrapped error.
				// A 4xx is already named by its code, and an infra error's
				// message can quote credential-adjacent upstream detail.
				if v.Status >= 500 {
					attrs = append(attrs, "error", v.Error.Error())
				}
			}

			log.Info("request", attrs...)
			if sink != nil {
				sink(v.Status, uri)
			}
			return nil
		},
	})
}

// Shutdown gracefully stops the server and closes infrastructure clients.
func Shutdown(ctx context.Context, e *echo.Echo, pool *pgxpool.Pool, rdb *redis.Client) error {
	if err := e.Shutdown(ctx); err != nil {
		return fmt.Errorf("shutdown echo: %w", err)
	}
	pool.Close()
	if err := rdb.Close(); err != nil {
		return fmt.Errorf("close redis: %w", err)
	}
	return nil
}
