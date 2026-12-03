package models

// All lists every model for AutoMigrate. Order matters: parent tables
// must appear before children so that foreign-key constraints can
// reference them.
var All = []any{
	&Atom{},
	&Trigger{},
	&Job{},
	&RunQueue{},
	&RunStartIdempotency{},
	&IngestedEvent{},
	&WebhookEvent{},
	&Task{},
	&TaskEdge{},
	&Callback{},
	&Backfill{},
	&JobRun{},
	&TaskRun{},
	&DescriptorTombstone{},
	&LineageDataset{},
	&ContractAck{},
	&TaskCache{},
	&CallbackRun{},
	&ExecutionEvent{},
	&EventTriggerMatch{},
	&APIKey{},
	&AuditLog{},
	&User{},
	&Session{},
	&SAMLAssertionReplay{},
	&NotificationChannel{},
	&NotificationPolicy{},
	&RateLimitToken{},
	&NamespaceRateLimitToken{},
	// Phase 2 run-owner coordination tables (catalog DB, cross-run, low-volume).
	&RunLease{},
	&InternalCAGeneration{},
	&InternalNodeEnrollment{},
	// run_checkpoints is per-run and lives with task_runs (catalog when
	// unsharded, hot shard when sharded — see hotPathModels), so it is listed
	// here for the unsharded case and in hotPathModels for the sharded case.
	&RunCheckpoint{},
	// dag_snapshots is append-only topology history (data-plane-memory B1).
	// Must follow Job (FK parent) so AutoMigrate creates the parent table first.
	&DagSnapshot{},
	// dataset_declarations is the declared dataset graph (freshness A2). Must
	// follow Job (FK parent). Rebuilt from the manifest on every apply; not a
	// hot per-run table.
	&DatasetDeclaration{},
	// dataset_states / dataset_derivations are the freshness state substrate
	// (freshness B1). DatasetState carries a soft last_run_id reference so it
	// follows Job/JobRun; DatasetDerivation follows it. Neither is a hot per-run
	// table (written at run completion + by the evaluator, not on the hot path),
	// so both are deliberately absent from hotPathModels()/hotTables.
	&DatasetState{},
	&DatasetDerivation{},
	// dataset_metrics is the self-reported metric history the data circuit
	// breaker asserts against (data-circuit-breaker A2). It hangs off TaskRun
	// (FK parent, listed far above) and is an observability/catalog table
	// written once at task completion — deliberately absent from
	// hotPathModels()/hotTables, like LineageDataset.
	&DatasetMetric{},
	// dataset_holds is the circuit breaker's state (data-circuit-breaker C1):
	// at most one ACTIVE hold per dataset, enforced by the nullable
	// active_key unique index. Like DatasetMetric it is a low-volume catalog
	// table — written at most once per dataset break — so it is absent from
	// hotPathModels()/hotTables. It carries only soft job/run/task references
	// (no FK constraints, matching Incident), so its position here is for
	// readability rather than for AutoMigrate's FK ordering.
	&DatasetHold{},
	// Agent-in-the-loop remediation (Phase 0) incident substrate. These are
	// append-mostly, low-volume catalog tables — NOT hot per-run tables, so they
	// are deliberately absent from hotPathModels()/hotTables. Parents precede
	// children so AutoMigrate can build FK constraints: Incident and AgentProfile
	// first, then AgentSession (FK incident+profile), AgentAction (FK
	// incident+session), ApprovalRequest (FK action), RemediationTimer (FK incident).
	&Incident{},
	&AgentProfile{},
	&AgentSession{},
	&AgentAction{},
	&ApprovalRequest{},
	&RemediationTimer{},
	// Execution-connector catalog (execution connectors A2): identities, direct
	// snapshots, relation evidence, action receipts, and the configuration
	// epoch. Low-volume catalog metadata — not hot per-run tables — so they
	// are deliberately absent from hotPathModels()/hotTables, like DatasetHold
	// and DatasetMetric. No foreign keys to job_runs or task_runs. Execution
	// primary keys are opaque digests, not workflow ids. external_executions
	// precedes snapshots and relations so a later reader sees the identity
	// table first; none of these rows are created from a list page.
	&ExternalExecution{},
	&ExternalExecutionSnapshot{},
	&ExternalExecutionRelation{},
	&ExternalExecutionCorrelation{},
	&ConnectorOperation{},
	&ConnectorConfiguration{},
	// cli_login_transactions holds `caesium login` attempts (identity-and-access
	// E5): short-lived, low-volume catalog rows with no foreign keys.
	&CLILoginTransaction{},
}
