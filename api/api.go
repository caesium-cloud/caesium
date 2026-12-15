package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	authmw "github.com/caesium-cloud/caesium/api/middleware"
	"github.com/caesium-cloud/caesium/api/rest/bind"
	authctrl "github.com/caesium-cloud/caesium/api/rest/controller/auth"
	connectorsvc "github.com/caesium-cloud/caesium/api/rest/service/connector"
	"github.com/caesium-cloud/caesium/api/streaming"
	"github.com/caesium-cloud/caesium/internal/auth"
	"github.com/caesium-cloud/caesium/internal/event"
	"github.com/caesium-cloud/caesium/internal/metrics"
	"github.com/caesium-cloud/caesium/internal/runlife"
	"github.com/caesium-cloud/caesium/pkg/env"
	"github.com/caesium-cloud/caesium/pkg/log"
	"github.com/labstack/echo-contrib/v5/echoprometheus"
	"github.com/labstack/echo/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

var httpRequestDurationBuckets = []float64{
	0.0005, 0.001, 0.002, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10,
}

type InternalWakeupHandler func(ctx context.Context, id string, ttl int)

// SSOProviders holds SSO providers that are mounted by the API.
type SSOProviders struct {
	OIDC auth.RedirectAuthenticator
	SAML auth.RedirectAuthenticator
	LDAP auth.CredentialAuthenticator
}

var apiServer struct {
	sync.Mutex
	srv          *http.Server
	owner        *runlife.Supervisor
	privateOwner bool
}

// Start launches Caesium's API.
//
// The run-owner coordination endpoints (/internal/dispatch, /internal/complete)
// are deliberately NOT served here — they live on a dedicated mutually
// authenticated TLS listener (see dispatch.InternalServer) so the public API
// can remain plain HTTP behind the operator's proxy.
func Start(ctx context.Context, bus event.Bus, authSvc *auth.Service, auditor *auth.AuditLogger, limiter *auth.RateLimiter, sessions *auth.SessionStore, sso *auth.SSOService, providers SSOProviders, wakeupHandler InternalWakeupHandler, connectors ...*connectorsvc.Runtime) error {
	// Echo 5.3 registers implicit 404 handlers on groups (v4-style). Keep the
	// previous v5.0 behavior: unknown /v1 paths are not synthetic routes that
	// inherit group middleware (and therefore RBAC).
	e := echo.NewWithConfig(echo.Config{NoGroupAutoRegister404Routes: true})
	vars := env.Variables()
	configureIPExtractor(e, vars)

	// health. The probes are split on purpose: readiness answers "can this
	// replica serve?" and liveness answers "is this process running?", because
	// a replica that cannot reach a raft leader must leave the Service
	// endpoints without being restart-looped. See api/health.go.
	e.GET("/health", Health)
	e.GET("/health/ready", HealthReady)
	e.GET("/health/live", HealthLive)
	e.GET("/auth/status", authStatus(vars))
	registerSSORoutes(e, vars, authSvc, auditor, limiter, sessions, sso, providers)
	registerInternalWakeup(e, vars, wakeupHandler)

	// metrics
	e.Use(newMetricsMiddleware())
	registerMetrics(e, vars, authSvc, auditor, limiter, sessions)

	// REST
	bind.All(e.Group("/v1"), bus, authSvc, auditor, limiter, sessions, connectors...)

	// Embedded web UI
	RegisterUI(e)

	owner := runlife.FromContext(ctx)
	privateOwner := owner == nil
	if privateOwner {
		owner = runlife.New(context.WithoutCancel(ctx))
	}
	// Request drain is independent of process cancellation. Reservations carry
	// request values but are cancelled through the owner after HTTP drain.
	requestBase := runlife.WithSupervisor(context.WithoutCancel(ctx), owner)
	srv := &http.Server{
		BaseContext:       func(net.Listener) context.Context { return requestBase },
		Addr:              fmt.Sprintf(":%v", vars.Port),
		Handler:           e,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      streaming.WriteTimeout,
	}
	apiServer.Lock()
	apiServer.srv = srv
	apiServer.owner = owner
	apiServer.privateOwner = privateOwner
	apiServer.Unlock()
	defer func() {
		apiServer.Lock()
		if apiServer.srv == srv {
			apiServer.srv = nil
		}
		apiServer.Unlock()
	}()

	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", srv.Addr)
	if err != nil {
		if privateOwner {
			return errors.Join(err, closePrivateOwner(owner, vars.ShutdownGracePeriod))
		}
		return err
	}

	defer func() { _ = ln.Close() }()
	log.Info("api listener started", "addr", ln.Addr().String())
	if err := serveAPI(srv, ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		if privateOwner {
			return errors.Join(err, closePrivateOwner(owner, vars.ShutdownGracePeriod))
		}
		return err
	}
	return nil
}

type internalWakeupRequest struct {
	ID  string `json:"id,omitempty"`
	TTL int    `json:"ttl,omitempty"`
}

func registerInternalWakeup(e *echo.Echo, vars env.Environment, handler InternalWakeupHandler) {
	token := strings.TrimSpace(vars.InternalWakeupToken)
	if token == "" || handler == nil {
		return
	}

	e.POST("/internal/wakeup", func(c *echo.Context) error {
		if !authorizedInternalWakeup(c.Request(), token) {
			return echo.NewHTTPError(http.StatusUnauthorized, "unauthorized")
		}

		var req internalWakeupRequest
		if c.Request().Body != nil {
			err := json.NewDecoder(c.Request().Body).Decode(&req)
			if err != nil && err != io.EOF {
				return echo.NewHTTPError(http.StatusBadRequest, "bad request").Wrap(err)
			}
		}
		if req.TTL < 0 {
			req.TTL = 0
		}
		if req.TTL > 8 {
			req.TTL = 8
		}

		handler(c.Request().Context(), req.ID, req.TTL)
		return c.NoContent(http.StatusNoContent)
	})
}

func authorizedInternalWakeup(req *http.Request, token string) bool {
	if token == "" {
		return false
	}

	if constantTimeEqual(req.Header.Get("X-Caesium-Wakeup-Token"), token) {
		return true
	}

	auth := strings.TrimSpace(req.Header.Get("Authorization"))
	if len(auth) > len("Bearer ") && strings.EqualFold(auth[:len("Bearer ")], "Bearer ") {
		return constantTimeEqual(strings.TrimSpace(auth[len("Bearer "):]), token)
	}
	return false
}

func constantTimeEqual(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func authStatus(vars env.Environment) echo.HandlerFunc {
	return func(c *echo.Context) error {
		methods := make([]map[string]string, 0, 4)
		if vars.AuthMode == "api-key" {
			methods = append(methods, map[string]string{"type": "api-key"})
		}
		if vars.AuthOIDCEnabled {
			methods = append(methods, map[string]string{
				"type":     "oidc",
				"id":       "oidc",
				"label":    "Sign in with OIDC",
				"loginUrl": "/auth/sso/oidc/login",
				"mode":     "redirect",
			})
		}
		if vars.AuthSAMLEnabled {
			methods = append(methods, map[string]string{
				"type":     "saml",
				"id":       "saml",
				"label":    "Sign in with SAML",
				"loginUrl": "/auth/sso/saml/login",
				"mode":     "redirect",
			})
		}
		if vars.AuthLDAPEnabled {
			methods = append(methods, map[string]string{
				"type":     "ldap",
				"id":       "ldap",
				"label":    "Sign in with LDAP",
				"loginUrl": "/auth/sso/ldap/login",
				"mode":     "credential",
			})
		}
		return c.JSON(http.StatusOK, map[string]any{
			"enabled": vars.AuthMode == "api-key" || vars.SSOEnabled(),
			"methods": methods,
		})
	}
}

func registerSSORoutes(e *echo.Echo, vars env.Environment, authSvc *auth.Service, auditor *auth.AuditLogger, limiter *auth.RateLimiter, sessions *auth.SessionStore, sso *auth.SSOService, providers SSOProviders) {
	if sessions == nil {
		return
	}
	controller := authctrl.NewSSO(sessions, sso, vars.AuthSessionCookieName, authmw.ParseTrustedProxyRanges(vars.TrustedProxies)...)
	controller.SetAuditLogger(auditor)
	controller.SetOIDCProvider(providers.OIDC)
	controller.SetSAMLProvider(providers.SAML)
	controller.SetLDAPProvider(providers.LDAP)
	authMiddleware := authmw.Auth(authmw.AuthDeps{
		Service:    authSvc,
		Auditor:    auditor,
		Limiter:    limiter,
		Sessions:   sessions,
		CookieName: vars.AuthSessionCookieName,
	})
	e.GET("/auth/whoami", controller.Whoami, authMiddleware)
	e.POST("/auth/logout", controller.Logout, authMiddleware)
	registerCLILoginRoutes(e, vars, controller, authSvc, limiter, authMiddleware, providers)
	if vars.AuthOIDCEnabled && providers.OIDC != nil {
		e.GET("/auth/sso/oidc/login", controller.OIDCLogin)
		e.GET("/auth/sso/oidc/callback", controller.OIDCCallback)
	}
	if vars.AuthSAMLEnabled && providers.SAML != nil {
		e.GET("/auth/sso/saml/login", controller.SAMLLogin)
		e.POST("/auth/sso/saml/acs", controller.SAMLACS)
		e.GET("/auth/sso/saml/metadata", controller.SAMLMetadata)
	}
	if vars.AuthLDAPEnabled && providers.LDAP != nil {
		middleware := []echo.MiddlewareFunc(nil)
		if limiter != nil {
			middleware = append(middleware, credentialLoginRateLimit(limiter))
		}
		e.POST("/auth/sso/ldap/login", controller.LDAPLogin, middleware...)
	}
}

// registerCLILoginRoutes mounts `caesium login`'s routes (identity-and-access
// E5, design §13.1). start and exchange are public and go through the IP
// limiter (a limited address is refused before any work; an exchange refusal
// and a start over the pending cap count as failures); finish and authorize
// are identity routes behind the auth middleware, which requires the session
// cookie's CSRF token on authorize.
func registerCLILoginRoutes(e *echo.Echo, vars env.Environment, controller *authctrl.SSOController, authSvc *auth.Service, limiter *auth.RateLimiter, authMiddleware echo.MiddlewareFunc, providers SSOProviders) {
	if authSvc == nil {
		return
	}
	controller.SetKeyService(authSvc)
	var methods []authctrl.CLISignInMethod
	if vars.AuthOIDCEnabled && providers.OIDC != nil {
		methods = append(methods, authctrl.CLISignInMethod{Label: "Sign in with OIDC", LoginURL: "/auth/sso/oidc/login"})
	}
	if vars.AuthSAMLEnabled && providers.SAML != nil {
		methods = append(methods, authctrl.CLISignInMethod{Label: "Sign in with SAML", LoginURL: "/auth/sso/saml/login"})
	}
	if vars.AuthLDAPEnabled && providers.LDAP != nil {
		methods = append(methods, authctrl.CLISignInMethod{Label: "Sign in with LDAP"})
	}
	controller.SetCLISignInMethods(methods)

	startMiddleware := []echo.MiddlewareFunc(nil)
	exchangeMiddleware := []echo.MiddlewareFunc(nil)
	if limiter != nil {
		startMiddleware = append(startMiddleware, ipRateLimit(limiter, cliStartRefused))
		exchangeMiddleware = append(exchangeMiddleware, credentialLoginRateLimit(limiter))
	}
	e.GET("/auth/cli/start", controller.CLIStart, startMiddleware...)
	e.GET("/auth/cli/finish", controller.CLIFinish, controller.CLISignInFallback, authMiddleware)
	e.POST("/auth/cli/authorize", controller.CLIAuthorize, authMiddleware)
	e.POST("/auth/cli/exchange", controller.CLIExchange, exchangeMiddleware...)
}

// cliStartRefused counts a start refused over the per-IP pending cap or for
// reusing a state as an authentication failure.
func cliStartRefused(err error, status int) bool {
	if he, ok := errors.AsType[*echo.HTTPError](err); ok {
		status = he.Code
	}
	return status == http.StatusTooManyRequests || status == http.StatusConflict
}

func credentialLoginRateLimit(limiter *auth.RateLimiter) echo.MiddlewareFunc {
	return ipRateLimit(limiter, credentialLoginFailed)
}

// ipRateLimit refuses an address the auth-failure limiter has limited, and
// records a failure for every response failed reports.
func ipRateLimit(limiter *auth.RateLimiter, failed func(err error, status int) bool) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			ip := c.RealIP()
			if limiter.IsLimited(ip) {
				retryAfter := limiter.RetryAfter(ip)
				c.Response().Header().Set("Retry-After", fmt.Sprintf("%d", retryAfter))
				return echo.NewHTTPError(http.StatusTooManyRequests, "too many failed authentication attempts")
			}

			err := next(c)
			status := 0
			if resp, unwrapErr := echo.UnwrapResponse(c.Response()); unwrapErr == nil {
				status = resp.Status
			}
			if failed(err, status) && limiter.RecordFailure(ip) {
				retryAfter := limiter.RetryAfter(ip)
				c.Response().Header().Set("Retry-After", fmt.Sprintf("%d", retryAfter))
				return echo.NewHTTPError(http.StatusTooManyRequests, "too many failed authentication attempts")
			}
			return err
		}
	}
}

func credentialLoginFailed(err error, status int) bool {
	if err != nil {
		if he, ok := errors.AsType[*echo.HTTPError](err); ok {
			return he.Code == http.StatusUnauthorized || he.Code == http.StatusForbidden
		}
		return false
	}
	return status == http.StatusUnauthorized || status == http.StatusForbidden
}

func newMetricsMiddleware() echo.MiddlewareFunc {
	return echoprometheus.NewMiddlewareWithConfig(echoprometheus.MiddlewareConfig{
		Subsystem:                 "caesium",
		DoNotUseRequestPathFor404: true,
		Skipper:                   shouldSkipHTTPMetrics,
		LabelFuncs: map[string]echoprometheus.LabelValueFunc{
			// Collapse the unvalidated Host header so spoofed headers cannot
			// multiply HTTP metric series.
			"host": func(*echo.Context, error) string { return "" },
		},
		HistogramOptsFunc: func(opts prometheus.HistogramOpts) prometheus.HistogramOpts {
			if opts.Name == "request_duration_seconds" {
				opts.Buckets = httpRequestDurationBuckets
			}
			return opts
		},
	})
}

func shouldSkipHTTPMetrics(c *echo.Context) bool {
	req := c.Request()
	route := c.Path()
	rawPath := req.URL.Path
	if route == "/metrics" || rawPath == "/metrics" {
		return true
	}
	if req.Method == http.MethodGet && (route == "/v1/events" || rawPath == "/v1/events") {
		return true
	}
	if route == "/v1/logs/stream" || rawPath == "/v1/logs/stream" {
		return true
	}
	if route == "/v1/jobs/:id/runs/:run_id/logs" {
		return true
	}
	return false
}

func registerMetrics(e *echo.Echo, vars env.Environment, authSvc *auth.Service, auditor *auth.AuditLogger, limiter *auth.RateLimiter, sessions *auth.SessionStore) {
	metrics.Register()

	handler := echo.WrapHandler(promhttp.HandlerFor(prometheus.DefaultGatherer, promhttp.HandlerOpts{}))
	if (vars.AuthMode == "api-key" || vars.SSOEnabled()) && authSvc != nil {
		e.GET("/metrics", handler, authmw.Auth(authmw.AuthDeps{
			Service:    authSvc,
			Auditor:    auditor,
			Limiter:    limiter,
			Sessions:   sessions,
			CookieName: vars.AuthSessionCookieName,
		}))
		return
	}

	e.GET("/metrics", handler)
}

func configureIPExtractor(e *echo.Echo, vars env.Environment) {
	trusted := authmw.ParseTrustedProxyRanges(vars.TrustedProxies)
	if len(trusted) == 0 {
		e.IPExtractor = echo.ExtractIPDirect()
		return
	}

	options := []echo.TrustOption{
		echo.TrustLoopback(false),
		echo.TrustLinkLocal(false),
		echo.TrustPrivateNet(false),
	}
	for _, ipNet := range trusted {
		options = append(options, echo.TrustIPRange(ipNet))
	}
	e.IPExtractor = echo.ExtractIPFromXFFHeader(options...)
}

var serveAPI = func(srv *http.Server, ln net.Listener) error { return srv.Serve(ln) }

func clearPrivateOwner(owner *runlife.Supervisor) {
	apiServer.Lock()
	defer apiServer.Unlock()
	if apiServer.owner == owner && apiServer.privateOwner {
		apiServer.owner = nil
		apiServer.privateOwner = false
	}
}

func closePrivateOwner(owner *runlife.Supervisor, bound time.Duration) error {
	if bound <= 0 {
		bound = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), bound)
	defer cancel()
	owner.CloseAndCancel()
	err := owner.Wait(ctx)
	if err == nil {
		clearPrivateOwner(owner)
	}
	return err
}

func Shutdown(ctx context.Context) error {
	apiServer.Lock()
	srv, owner, privateOwner := apiServer.srv, apiServer.owner, apiServer.privateOwner
	apiServer.Unlock()
	var drainErr error
	if srv != nil {
		drainErr = srv.Shutdown(ctx)
	}
	if !privateOwner || owner == nil {
		return drainErr
	}
	owner.CloseAndCancel()
	joinErr := owner.Wait(ctx)
	if joinErr == nil {
		clearPrivateOwner(owner)
	}
	return errors.Join(drainErr, joinErr)
}
