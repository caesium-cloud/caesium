package bind

import (
	authmw "github.com/caesium-cloud/caesium/api/middleware"
	agentctrl "github.com/caesium-cloud/caesium/api/rest/controller/agent"
	agentprofilectrl "github.com/caesium-cloud/caesium/api/rest/controller/agentprofile"
	"github.com/caesium-cloud/caesium/api/rest/controller/atom"
	authctrl "github.com/caesium-cloud/caesium/api/rest/controller/auth"
	"github.com/caesium-cloud/caesium/api/rest/controller/backfill"
	blamectrl "github.com/caesium-cloud/caesium/api/rest/controller/blame"
	connectorctrl "github.com/caesium-cloud/caesium/api/rest/controller/connector"
	contractctrl "github.com/caesium-cloud/caesium/api/rest/controller/contract"
	"github.com/caesium-cloud/caesium/api/rest/controller/database"
	datasetctrl "github.com/caesium-cloud/caesium/api/rest/controller/dataset"
	"github.com/caesium-cloud/caesium/api/rest/controller/event"
	incidentctrl "github.com/caesium-cloud/caesium/api/rest/controller/incident"
	"github.com/caesium-cloud/caesium/api/rest/controller/job"
	jobcache "github.com/caesium-cloud/caesium/api/rest/controller/job/cache"
	jobqueue "github.com/caesium-cloud/caesium/api/rest/controller/job/queue"
	"github.com/caesium-cloud/caesium/api/rest/controller/job/run"
	jobdef "github.com/caesium-cloud/caesium/api/rest/controller/jobdef"
	lineagectrl "github.com/caesium-cloud/caesium/api/rest/controller/lineage"
	"github.com/caesium-cloud/caesium/api/rest/controller/logs"
	"github.com/caesium-cloud/caesium/api/rest/controller/node"
	notifctrl "github.com/caesium-cloud/caesium/api/rest/controller/notification"
	receiptctrl "github.com/caesium-cloud/caesium/api/rest/controller/receipt"
	replayctrl "github.com/caesium-cloud/caesium/api/rest/controller/replay"
	reproducectrl "github.com/caesium-cloud/caesium/api/rest/controller/reproduce"
	rundiffctrl "github.com/caesium-cloud/caesium/api/rest/controller/rundiff"
	"github.com/caesium-cloud/caesium/api/rest/controller/stats"
	"github.com/caesium-cloud/caesium/api/rest/controller/system"
	"github.com/caesium-cloud/caesium/api/rest/controller/topology"
	"github.com/caesium-cloud/caesium/api/rest/controller/trigger"
	"github.com/caesium-cloud/caesium/api/rest/controller/webhook"
	whyctrl "github.com/caesium-cloud/caesium/api/rest/controller/why"
	connectorsvc "github.com/caesium-cloud/caesium/api/rest/service/connector"
	contractsvc "github.com/caesium-cloud/caesium/api/rest/service/contract"
	"github.com/caesium-cloud/caesium/internal/auth"
	internal_event "github.com/caesium-cloud/caesium/internal/event"
	"github.com/caesium-cloud/caesium/pkg/env"
	"github.com/labstack/echo/v5"
)

// All binds all routes to the given group, optionally with auth middleware.
func All(g *echo.Group, bus internal_event.Bus, authSvc *auth.Service, auditor *auth.AuditLogger, limiter *auth.RateLimiter, sessions *auth.SessionStore, connectors ...*connectorsvc.Runtime) {
	bindWebhooks(g, auditor)

	protected := g.Group("")
	vars := env.Variables()
	// The static shared secrets are deprecated (identity-and-access A6):
	// warn once per process, naming the replacement, never the value.
	auth.WarnLegacySharedSecrets(vars.ManualTriggerAPIKey, vars.EventIngestAPIKey)
	if vars.AuthMode == "api-key" || vars.SSOEnabled() {
		protected.Use(authmw.Auth(authmw.AuthDeps{
			Service:    authSvc,
			Auditor:    auditor,
			Limiter:    limiter,
			Sessions:   sessions,
			CookieName: vars.AuthSessionCookieName,
		}))
		if authSvc != nil {
			bindAuth(protected, authctrl.New(authSvc, auditor))
			if admin := auth.NewUserAdmin(sessions); admin != nil {
				bindUserAdmin(protected, authctrl.NewUserAdmin(admin, auditor))
			}
		}
	}

	Protected(protected, bus, auditor, connectors...)
}

func Protected(g *echo.Group, bus internal_event.Bus, auditor *auth.AuditLogger, connectors ...*connectorsvc.Runtime) {
	var connectorRuntime *connectorsvc.Runtime
	if len(connectors) > 0 {
		connectorRuntime = connectors[0]
	}
	if env.Variables().ConnectorsEnabled {
		cc := connectorctrl.New(connectorRuntime)
		g.GET("/connectors", cc.Connections)
		g.GET("/connectors/:connection_id/executions", cc.List)
		g.GET("/connectors/:connection_id/executions/:execution_id", cc.Detail)
		g.GET("/connectors/:connection_id/executions/:execution_id/history", cc.History)
		g.GET("/connectors/:connection_id/executions/:execution_id/relationships", cc.Relationships)
		g.POST("/connectors/:connection_id/executions/:execution_id/queries/:query_id", cc.Query)
		g.POST("/connectors/:connection_id/executions/:execution_id/actions/:action_id", cc.Submit)
		g.GET("/connectors/:connection_id/executions/:execution_id/operations", cc.Operations)
		g.GET("/connectors/:connection_id/operations/:operation_id", cc.Lookup)
		g.POST("/connectors/:connection_id/operations/:operation_id/resubmit", cc.Resubmit)
		g.GET("/jobs/:id/runs/:run_id/external-executions", cc.RunLinks)
	}
	// events
	{
		ctrl := event.New(bus).WithAuditor(auditor)
		g.GET("/events", ctrl.Stream)
		g.POST("/events", ctrl.Ingest)
		g.GET("/events/ingested", ctrl.ListIngested)
	}

	// atoms
	{
		g.GET("/atoms", atom.List)
		g.GET("/atoms/:id", atom.Get)
		g.POST("/atoms", atom.Post)
		g.DELETE("/atoms/:id", atom.Delete)
	}

	// jobs
	{
		g.GET("/jobs", job.List)
		g.GET("/jobs/:id", job.Get)
		g.GET("/jobs/:id/tasks", job.Tasks)
		g.GET("/jobs/:id/dag", job.DAG)
		// Round-trip a live job back to its authoring manifest (YAML by
		// default, ?format=json for API callers). Read-only, so it reuses the
		// viewer role GET /v1/jobs/:id sits at.
		g.GET("/jobs/:id/manifest", job.Manifest)
		g.GET("/jobs/:id/queue", jobqueue.List)
		g.DELETE("/jobs/:id/queue/:queue_id", jobqueue.Delete)
		g.GET("/jobs/:id/runs", run.List)
		g.GET("/jobs/:id/runs/diff", rundiffctrl.Get)
		g.GET("/jobs/:id/runs/:run_id", run.Get)
		g.GET("/jobs/:id/runs/:run_id/logs", run.Logs)
		// causal explainer (data-plane-memory A3): why a task ran/hit cache/re-ran
		g.GET("/jobs/:id/runs/:run_id/why", whyctrl.Get)
		g.GET("/jobs/:id/runs/:run_id/tasks/:task/descriptor", reproducectrl.Get)
		g.DELETE("/jobs/:id/runs/:run_id/tasks/:task/descriptor", reproducectrl.Prune)
		g.POST("/jobs/:id/runs/:run_id/callbacks/retry", run.RetryCallbacks)
		g.POST("/jobs/:id/runs/:run_id/replay", replayctrl.Post)
		g.POST("/jobs/:id/runs/:run_id/retry", run.Retry)
		g.POST("/jobs/:id/runs/:run_id/cancel", run.Cancel)
		g.GET("/task-approvals", run.ListApprovals)
		g.POST("/jobs/:id/runs/:run_id/tasks/:task_id/approve", run.ApproveTask)
		g.POST("/jobs/:id/runs/:run_id/tasks/:task_id/reject", run.RejectTask)
		g.GET("/jobs/:id/runs/:run_id/tasks/:task_id/partitions", run.ListPartitions)
		g.POST("/jobs/:id/runs/:run_id/tasks/:task_id/partitions/:index/retry", run.RetryPartition)
		g.POST("/jobs/:id/run", run.Post)
		g.POST("/jobs", job.Post)
		g.PUT("/jobs/:id/pause", job.Pause)
		g.PUT("/jobs/:id/unpause", job.Unpause)
		g.DELETE("/jobs/:id", job.Delete)

		// historical DAG topology (data-plane-memory B2)
		g.GET("/jobs/:id/topology", topology.Get)
		g.GET("/jobs/:id/topology/history", topology.History)

		// DAG element attribution (data-plane-memory C2)
		g.GET("/jobs/:id/blame", blamectrl.Get)

		// reproducibility receipt + verify (data-plane-memory A4)
		g.GET("/jobs/:id/runs/:run_id/receipt", receiptctrl.Get)
		g.POST("/jobs/:id/runs/:run_id/receipt/verify", receiptctrl.Verify)

		// job cache management
		g.GET("/jobs/:id/cache", jobcache.List)
		g.DELETE("/jobs/:id/cache", jobcache.DeleteJob)
		g.DELETE("/jobs/:id/cache/:task_name", jobcache.DeleteTask)

		// backfills
		g.POST("/jobs/:id/backfill", backfill.Post)
		g.GET("/jobs/:id/backfills", backfill.List)
		g.GET("/jobs/:id/backfills/:backfill_id", backfill.Get)
		g.PUT("/jobs/:id/backfills/:backfill_id/cancel", backfill.Cancel)
	}

	// global cache management
	{
		g.POST("/cache/prune", jobcache.Prune)
	}

	// job definitions
	{
		g.POST("/jobdefs/apply", jobdef.Apply)
		g.POST("/jobdefs/lint", jobdef.Lint)
		g.POST("/jobdefs/diff", jobdef.Diff)
	}

	// contracts
	if contractsvc.Enabled() {
		g.GET("/contracts/graph", contractctrl.Graph)
	}

	// datasets
	{
		dc := datasetctrl.New()
		g.GET("/datasets", dc.List)
		g.GET("/datasets/:ns/:name", dc.Get)
		g.GET("/datasets/:ns/:name/derivations", dc.Derivations)
		g.POST("/datasets/:ns/:name/advance", dc.Advance)

		// The data circuit breaker's reads and human ack. Off means NO ROUTE: with
		// CAESIUM_DATA_ASSERTIONS_ENABLED unset there are no holds to release,
		// so the endpoint must not exist rather than 404 on every id. (The bare
		// block above is the older, unconditional freshness surface; this
		// follows the `if contractsvc.Enabled()` shape instead.)
		if env.Variables().DataAssertionsEnabled {
			g.GET("/datasets/holds", dc.Holds)
			g.GET("/datasets/:ns/:name/metrics", dc.Metrics)
			g.POST("/datasets/holds/:id/release", dc.Release)
			// A run's per-assertion results, passes included.
			g.GET("/jobs/:id/runs/:run_id/assertions", run.Assertions)
		}
	}

	// triggers
	{
		g.GET("/triggers", trigger.List)
		g.POST("/triggers", trigger.Post)
		g.GET("/triggers/:id/events", trigger.Events)
		g.GET("/triggers/:id", trigger.Get)
		g.PATCH("/triggers/:id", trigger.Patch)
		g.POST("/triggers/:id/fire", trigger.FireWith(auditor))
	}

	// stats
	{
		g.GET("/stats", stats.Get)
		g.GET("/stats/summary", stats.Summary)
	}

	// system
	{
		g.GET("/system/nodes", system.Nodes)
		g.GET("/system/features", system.FeaturesWithConnectors(connectorRuntime))
		// Admin-only removal of the stale raft entry a disk-loss replacement
		// leaves behind (#582 follow-up). pkg/dqlite refuses everything but a
		// non-voting member that no longer answers.
		g.DELETE("/system/nodes/:id", system.RemoveNode)
	}

	// server logs
	if env.Variables().LogConsoleEnabled {
		g.GET("/logs/stream", logs.Stream)
		g.GET("/logs/level", logs.GetLevel)
		g.PUT("/logs/level", logs.SetLevel)
	}

	// database
	if env.Variables().DatabaseConsoleEnabled {
		g.GET("/database/schema", database.Schema)
		g.POST("/database/query", database.Query)
	}

	// notification channels + policies. Channel/policy create/update/delete
	// are audited (issue #413): the controller threads the same
	// *auth.AuditLogger the auth-key routes use.
	{
		nc := notifctrl.New(auditor)
		g.GET("/notifications/channels", nc.ListChannels)
		g.GET("/notifications/channels/:id", nc.GetChannel)
		g.POST("/notifications/channels", nc.CreateChannel)
		g.PATCH("/notifications/channels/:id", nc.UpdateChannel)
		g.DELETE("/notifications/channels/:id", nc.DeleteChannel)

		g.GET("/notifications/policies", nc.ListPolicies)
		g.GET("/notifications/policies/:id", nc.GetPolicy)
		g.POST("/notifications/policies", nc.CreatePolicy)
		g.PATCH("/notifications/policies/:id", nc.UpdatePolicy)
		g.DELETE("/notifications/policies/:id", nc.DeletePolicy)
	}

	// agent profiles (agent-in-the-loop-remediation E2): the AgentProfile
	// server-side resource metadata.remediation.profile references.
	{
		g.GET("/agentprofiles", agentprofilectrl.List)
		g.GET("/agentprofiles/:id", agentprofilectrl.Get)
		g.POST("/agentprofiles", agentprofilectrl.Create)
		g.PATCH("/agentprofiles/:id", agentprofilectrl.Update)
		g.DELETE("/agentprofiles/:id", agentprofilectrl.Delete)
	}

	// nodes
	{
		g.GET("/nodes/:address/workers", node.Workers)
	}

	// lineage impact (data-plane-memory C2)
	{
		g.GET("/lineage/impact", lineagectrl.Impact)
		g.GET("/jobs/:id/runs/:run_id/datasets", lineagectrl.RunDatasets)
	}

	// incidents — operator read API + tier-3 approval decisions
	// (agent-in-the-loop D1/D2). Bound ONLY when the remediation feature is
	// enabled; pkg/env validate() guarantees an active auth mode in that case, so
	// the approval routes are never reachable unauthenticated. Agent session
	// tokens are additionally rejected on the approval routes in authorizeScope.
	if env.Variables().AgentRemediationEnabled {
		ic := incidentctrl.New(bus)
		g.GET("/incidents", ic.List)
		g.GET("/incidents/:id", ic.Get)
		g.POST("/incidents/:id/approvals/:approval_id/approve", ic.Approve)
		g.POST("/incidents/:id/approvals/:approval_id/reject", ic.Reject)
	}

	// agent tool surface (agent-in-the-loop-remediation Stream C). All routes are
	// gated by the auth middleware's agent-scope switch, which restricts an
	// agent-session token to exactly its own incident's /v1/agent/* routes.
	{
		g.GET("/agent/incidents/:id/bundle", agentctrl.Bundle)
		g.GET("/agent/incidents/:id/context/*", agentctrl.Context)
		g.POST("/agent/incidents/:id/actions", agentctrl.Actions)
		g.POST("/agent/incidents/:id/notes", agentctrl.Notes)
		g.POST("/agent/incidents/:id/mcp", agentctrl.MCP)
	}
}

var webhookHandlerFactory = webhook.ReceiveWith

func bindWebhooks(g *echo.Group, auditor *auth.AuditLogger) {
	g.POST("/hooks/*", webhookHandlerFactory(auditor))
}

func bindAuth(g *echo.Group, controller *authctrl.Controller) {
	g.GET("/auth/keys", controller.ListKeys)
	g.POST("/auth/keys", controller.CreateKey)
	g.POST("/auth/keys/:id/revoke", controller.RevokeKey)
	g.POST("/auth/keys/:id/rotate", controller.RotateKey)
	g.GET("/auth/audit", controller.QueryAudit)
	g.GET("/auth/policy", controller.GetPolicy)
	g.POST("/auth/policy/reload", controller.ReloadPolicy)
	g.GET("/auth/namespaces", controller.GetNamespaces)
}

// bindUserAdmin mounts user and session administration (identity-and-access
// E3); every route is cluster-admin only (internal/auth/rbac.go).
func bindUserAdmin(g *echo.Group, controller *authctrl.UserAdminController) {
	g.GET("/auth/users", controller.ListUsers)
	g.GET("/auth/users/:id", controller.GetUser)
	g.POST("/auth/users/:id/disable", controller.DisableUser)
	g.POST("/auth/users/:id/enable", controller.EnableUser)
	g.POST("/auth/users/:id/sessions/revoke", controller.RevokeUserSessions)
	g.GET("/auth/sessions", controller.ListSessions)
}
