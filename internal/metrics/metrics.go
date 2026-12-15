package metrics

import (
	"regexp"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
)

var registerOnce sync.Once

// DBWriteCategory constants for use with DBWritesTotal.
const (
	DBWriteCategoryTaskRunInsert = "task_run_insert"
	DBWriteCategoryTaskRunStatus = "task_run_status"
	DBWriteCategoryEventInsert   = "event_insert"
	DBWriteCategoryLeaseRenewal  = "lease_renewal"
	DBWriteCategoryCallback      = "callback"
	DBWriteCategoryCommand       = "command"
	DBWriteCategoryCheckpoint    = "checkpoint"
)

var (
	DBBackups = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "caesium_db_backups_total", Help: "Manual socket exports and scheduled backup attempts by result.",
	}, []string{"mode", "result"})
	DBBackupLastSuccess = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "caesium_db_backup_last_success_timestamp_seconds", Help: "Unix time of the last successful backup on this process.",
	}, []string{"mode"})
	DBBackupBytes = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "caesium_db_backup_last_size_bytes", Help: "Size of the last successful encrypted backup.",
	}, []string{"mode"})
	DBBackupDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "caesium_db_backup_duration_seconds", Help: "Elapsed time for a backup attempt.", Buckets: prometheus.ExponentialBuckets(0.1, 4, 8),
	}, []string{"mode"})
	TaskOOMKillsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "caesium_task_oom_kills_total", Help: "Runtime-confirmed OOM-killed task attempts.",
	}, []string{"job_id", "task_id", "engine"})
	TaskMemoryPeakBytes = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "caesium_task_memory_peak_bytes", Help: "Observed task attempt memory peaks, including OOM lower bounds; sampling may miss brief spikes.",
		Buckets: prometheus.ExponentialBuckets(1024*1024, 4, 9),
	}, []string{"job_id", "task_id", "engine"})
	TaskCPUSecondsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "caesium_task_cpu_seconds_total", Help: "Observed CPU seconds across completed task attempts.",
	}, []string{"job_id", "task_id", "engine"})
	JobRunsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_job_runs_total",
			Help: "Total number of job runs by status.",
		},
		[]string{"job_id", "status"},
	)

	JobRunDurationSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "caesium_job_run_duration_seconds",
			Help:    "Duration of job runs in seconds.",
			Buckets: []float64{1, 5, 15, 30, 60, 120, 300, 600, 1800, 3600},
		},
		[]string{"job_id", "status"},
	)

	TaskRunsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_task_runs_total",
			Help: "Total number of task runs by status.",
		},
		[]string{"job_id", "task_id", "engine", "status"},
	)

	TaskRunDurationSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "caesium_task_run_duration_seconds",
			Help:    "Duration of task runs in seconds.",
			Buckets: []float64{0.5, 1, 5, 15, 30, 60, 120, 300, 600},
		},
		[]string{"job_id", "engine", "status"},
	)

	TaskRegisterBatchSize = prometheus.NewHistogram(
		prometheus.HistogramOpts{
			Name:    "caesium_task_register_batch_size",
			Help:    "Number of task registration inputs per RegisterTasks call.",
			Buckets: []float64{0, 1, 2, 5, 10, 25, 50, 100, 250, 500, 1000},
		},
	)

	JobsActive = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "caesium_jobs_active",
			Help: "Number of currently running jobs.",
		},
		[]string{"job_id"},
	)

	CallbackRunsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_callback_runs_total",
			Help: "Total number of callback executions by status.",
		},
		[]string{"job_id", "status"},
	)

	TriggerFiresTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_trigger_fires_total",
			Help: "Total number of trigger fires by type.",
		},
		[]string{"job_id", "trigger_type"},
	)

	WorkerClaimsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_worker_claims_total",
			Help: "Total number of tasks successfully claimed by worker node.",
		},
		[]string{"node_id"},
	)

	TaskPriorityClaimTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_task_priority_claim_total",
			Help: "Total number of tasks successfully claimed by priority.",
		},
		[]string{"priority"},
	)

	WorkerClaimContentionTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_worker_claim_contention_total",
			Help: "Total number of worker claim contention events.",
		},
		[]string{"node_id"},
	)

	DBBusyRetriesTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "caesium_db_busy_retries_total",
			Help: "Total number of database busy/locked retry attempts.",
		},
	)

	ReclaimDurationSeconds = prometheus.NewHistogram(
		prometheus.HistogramOpts{
			Name:    "caesium_reclaim_duration_seconds",
			Help:    "Duration of expired task lease reclaim attempts in seconds.",
			Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5},
		},
	)

	WorkerLeaseExpirationsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_worker_lease_expirations_total",
			Help: "Total number of expired worker task leases reclaimed by node.",
		},
		[]string{"node_id"},
	)

	TaskRetriesTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_task_retries_total",
			Help: "Total number of task retry attempts.",
		},
		[]string{"job_alias", "task_name", "attempt"},
	)

	BackfillRunsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_backfill_runs_total",
			Help: "Total number of runs spawned by backfills by status.",
		},
		[]string{"job_alias", "status"},
	)

	BackfillsActive = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "caesium_backfills_active",
			Help: "Number of currently running backfills.",
		},
		[]string{"job_alias"},
	)

	TaskCacheHitsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_task_cache_hits_total",
			Help: "Total number of task cache hits.",
		},
		[]string{"job_alias", "task_name"},
	)

	TaskCacheMissesTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_task_cache_misses_total",
			Help: "Total number of task cache misses.",
		},
		[]string{"job_alias", "task_name"},
	)

	// TaskCacheShortCircuitsTotal counts value-verified short-circuits (D2): a
	// task that re-executed because its own identity changed but produced
	// byte-identical output to a prior successful run, so it presented that
	// prior identity to downstream consumers and spared them a re-run.
	TaskCacheShortCircuitsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_task_cache_short_circuits_total",
			Help: "Total number of value-verified short-circuits (unchanged output despite a changed identity hash).",
		},
		[]string{"job_alias", "task_name"},
	)

	TaskCacheEntries = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Name: "caesium_task_cache_entries",
			Help: "Current number of task cache entries.",
		},
	)

	// The resource label is bounded by declared metadata.rateLimits resources,
	// not per-request free-form input.
	RateLimitAcquiredTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_rate_limit_acquired_total",
			Help: "Total rate-limit token acquisitions by declared resource.",
		},
		[]string{"resource"},
	)

	// The resource label is bounded by declared metadata.rateLimits resources,
	// not per-request free-form input.
	RateLimitRejectedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_rate_limit_rejected_total",
			Help: "Total rate-limit token rejections by declared resource.",
		},
		[]string{"resource"},
	)

	RunSkippedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_run_skipped_total",
			Help: "Total runs or run tasks skipped by scheduler control, by job and reason.",
		},
		[]string{"job_alias", "reason"},
	)

	RunReplacedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_run_replaced_total",
			Help: "Total running job runs cancelled and replaced by the run concurrency policy.",
		},
		[]string{"job_alias"},
	)

	RunQueueDepth = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "caesium_run_queue_depth",
			Help: "Current number of queued runs by job and priority.",
		},
		[]string{"job_alias", "priority"},
	)

	RunQueueWaitSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "caesium_run_queue_wait_seconds",
			Help:    "Time a queued run waited before being launched.",
			Buckets: []float64{0.5, 1, 5, 15, 30, 60, 120, 300, 600, 1800, 3600},
		},
		[]string{"job_alias"},
	)

	// NamespaceRunningRuns is the number of running job runs in each namespace
	// that carries quotas.maxConcurrentRuns (identity-and-access D1). The
	// leader's run-queue dequeuer refreshes it every tick from one grouped
	// count; other nodes export no series, so a sum across nodes is the cluster
	// value (on PostgreSQL every node drains, so each reports the cluster
	// count). Labels are only namespaces the access policy declares with a
	// quota, so the cardinality is bounded by the policy file.
	NamespaceRunningRuns = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "caesium_namespace_running_runs",
			Help: "Running job runs in each namespace that carries a concurrent-run quota (exported by the node draining the run queue).",
		},
		[]string{"namespace"},
	)

	// NamespaceQuotaDeferralsTotal counts starts a namespace run quota
	// deferred: a trigger start queued, a retry, partition retry or replay
	// refused, a backfill date that had to wait, and a queued row first found
	// waiting on the quota. The label only ever names a namespace the access
	// policy declares with a quota.
	NamespaceQuotaDeferralsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_namespace_quota_deferrals_total",
			Help: "Total run starts deferred by a namespace's concurrent-run quota.",
		},
		[]string{"namespace"},
	)

	DatasetStalenessSeconds = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "caesium_dataset_staleness_seconds",
			Help: "Most recently evaluated dataset staleness in seconds.",
		},
		[]string{"dataset"},
	)

	DatasetDerivationsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_dataset_derivations_total",
			Help: "Total freshness evaluator decisions by bounded decision enum.",
		},
		[]string{"dataset", "decision"},
	)

	FreshnessViolationsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_freshness_violations_total",
			Help: "Total freshness max-staleness violations by bounded status enum.",
		},
		[]string{"dataset", "status"},
	)

	// DataAssertionsTotal counts data-assertion verdicts by their applied
	// disposition. One sample is emitted per evaluated (task run, declared
	// dataset): `pass` when every declared assertion on that dataset held, and
	// otherwise one sample per RECORDED violation —
	//
	//   pass    — the dataset's declared contract held on this run.
	//   seeding — a cold-start `deltaFromBaseline` verdict (fewer than
	//             CAESIUM_BASELINE_MIN_SAMPLES clean samples): recorded,
	//             warn-only, never escalated whatever onViolation says.
	//   warn    — a violation recorded without failing the task
	//             (onViolation: warn).
	//   hold    — a violation that opened or appended to a DatasetHold
	//             (onViolation: hold). The task still SUCCEEDS; the dataset is
	//             what breaks.
	//   fail    — a violation escalated into a red run (onViolation: fail).
	//   unavailable — the metric could not be OBSERVED at all: the task log was
	//             unreadable, or the ##caesium::metrics scan overflowed its cap
	//             and dropped samples. An infrastructure verdict rather than a
	//             data one, so it is recorded and surfaced but never escalated
	//             and never opens a hold. A rise here means observations are
	//             being lost, not that a contract broke.
	DataAssertionsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_data_assertions_total",
			Help: "Total data-assertion verdicts by applied disposition (pass, seeding, warn, hold, fail, unavailable).",
		},
		[]string{"result"},
	)

	// DatasetHoldsTotal counts holds OPENED, by the bounded assertion kind that
	// opened them (min, max, deltaFromBaseline, maxLag, missing). Repeat
	// breaches of an already-held dataset append an occurrence and are
	// deliberately NOT counted here — this counter is the alert-once signal, so
	// it must move exactly once per hold.
	//
	// One label value is not an assertion kind: `open_failed` counts a breach
	// whose hold could not be written even after the store's contention-retry
	// budget. The task is failed fail-closed in that case and the dataset is
	// NOT held, so this series means "the breaker itself is broken" and is
	// page-worthy on its own.
	DatasetHoldsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_dataset_holds_total",
			Help: "Total dataset holds opened by the data circuit breaker, by violated assertion kind.",
		},
		[]string{"reason"},
	)

	// DatasetMetricsDroppedTotal counts self-reported dataset samples the
	// post-task seam refused to persist, by the bounded reason it refused them.
	//
	//   stale_claim — the worker that emitted them no longer holds the TaskRun
	//                 row's claim: its lease expired and the row was reclaimed
	//                 (ReclaimOwnerExpiredClaims) or reset by an owner takeover
	//                 (ResetInFlightTasks), and the re-executing worker owns the
	//                 attempt now. Persisting them anyway would leave one extra
	//                 sample set in the baseline for that (dataset, metric).
	//
	// A non-zero rate is normal on a lane that loses workers; a SUSTAINED one
	// means workers are being superseded routinely, which is worth looking at
	// for reasons that have nothing to do with data quality.
	DatasetMetricsDroppedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_dataset_metrics_dropped_total",
			Help: "Total self-reported dataset samples dropped before persistence, by bounded reason.",
		},
		[]string{"reason"},
	)

	// DatasetHoldsActive is the number of datasets currently held. It is a
	// gauge over persisted state rather than an in-process counter: it is Set()
	// from a COUNT of active dataset_holds rows after every open and release,
	// and re-synced at startup (metrics.SyncDatasetHoldsActive), so a restart,
	// a leader change, or a release performed by another node cannot leave it
	// stranded at a stale value.
	DatasetHoldsActive = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Name: "caesium_dataset_holds_active",
			Help: "Datasets currently held by the data circuit breaker.",
		},
	)

	// RunsHeldUpstreamTotal counts runs the admission gate refused because a
	// dataset the job declares under datasets.consumes is held. The dataset
	// label is bounded by declared dataset names, exactly like
	// DatasetStalenessSeconds.
	RunsHeldUpstreamTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_runs_held_upstream_total",
			Help: "Total runs admitted straight to skipped because a consumed dataset is held.",
		},
		[]string{"job_alias", "dataset"},
	)

	// RunsHoldParkedTotal counts runs parked in run_queue because a consumed
	// dataset is held and the job declares metadata.onUpstreamHold: park.
	RunsHoldParkedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_runs_hold_parked_total",
			Help: "Total runs parked in run_queue because a consumed dataset is held.",
		},
		[]string{"job_alias", "dataset"},
	)

	// RunsHoldDrainedTotal counts hold-parked runs promoted by the leader-gated
	// release drainer, by bounded outcome ("released" or "force_started").
	RunsHoldDrainedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_runs_hold_drained_total",
			Help: "Total hold-parked runs promoted by the leader-gated hold-release drainer.",
		},
		[]string{"job_alias", "outcome"},
	)

	ContractFindingsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_contract_findings_total",
			Help: "Total contract findings surfaced by read paths, by bounded verdict.",
		},
		[]string{"verdict"},
	)

	ContractBreaksBlockedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_contract_breaks_blocked_total",
			Help: "Total apply-time contract breaks blocked by dataset or output-key subject.",
		},
		[]string{"subject"},
	)

	// Auth metrics

	AuthRequestsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_auth_requests_total",
			Help: "Total authenticated API requests by outcome, role, method, and path.",
		},
		[]string{"outcome", "role", "method", "path"},
	)

	AuthFailuresTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_auth_failures_total",
			Help: "Total authentication failures by reason.",
		},
		[]string{"reason"},
	)

	AuthKeyAgeSeconds = prometheus.NewHistogram(
		prometheus.HistogramOpts{
			Name:    "caesium_auth_key_age_seconds",
			Help:    "Age of API keys at request time in seconds.",
			Buckets: []float64{3600, 86400, 604800, 2592000, 7776000, 15552000, 31536000},
		},
	)

	// AuthPolicyReloadFailuresTotal counts access policy reload attempts
	// that kept the last good revision. The poller counts a given bad file
	// once; every API reload attempt counts.
	AuthPolicyReloadFailuresTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_auth_policy_reload_failures_total",
			Help: "Access policy reload attempts rejected (invalid or unreadable file), by trigger (poll, api).",
		},
		[]string{"trigger"},
	)

	// AuthGroupRefreshTotal counts SSO group refresh attempts (identity-and-
	// access §11.1) by provider (oidc, ldap, other) and outcome (success,
	// groups_unknown, transient, uncertain, definitive, discarded_cas,
	// unusable_grant).
	AuthGroupRefreshTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_auth_group_refresh_total",
			Help: "SSO group refresh attempts by provider and outcome.",
		},
		[]string{"provider", "outcome"},
	)

	AuditLogEntriesTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_audit_log_entries_total",
			Help: "Total audit log entries by action and outcome.",
		},
		[]string{"action", "outcome"},
	)

	SSOLoginsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_sso_logins_total",
			Help: "Total SSO login attempts by provider and outcome.",
		},
		[]string{"provider", "outcome"},
	)

	SSOLoginDurationSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "caesium_sso_login_duration_seconds",
			Help:    "Duration of shared SSO login completion attempts in seconds.",
			Buckets: []float64{0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
		},
		[]string{"provider"},
	)

	SSOLogoutsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_sso_logouts_total",
			Help: "Total SSO logout attempts by outcome.",
		},
		[]string{"outcome"},
	)

	WebhookAuthFailuresTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_webhook_auth_failures_total",
			Help: "Total webhook authentication failures by trigger path and reason.",
		},
		[]string{"path", "reason"},
	)

	EventTriggerMatchesTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_event_trigger_matches_total",
			Help: "Total event trigger matches by configured trigger.",
		},
		[]string{"trigger_id"},
	)

	EventsIngestedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_events_ingested_total",
			Help: "Total events ingested by low-cardinality origin.",
		},
		[]string{"origin"},
	)

	EventBridgeFailuresTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_event_bridge_failures_total",
			Help: "Total event bridge routing failures by low-cardinality origin.",
		},
		[]string{"origin"},
	)

	EventBusDroppedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_event_bus_dropped_total",
			Help: "Total events dropped because an event bus subscriber buffer was full.",
		},
		[]string{"event_type"},
	)

	// RunCancelReconcileSweepsTotal counts ticks of the local cancel registry's
	// reconciliation sweep. It is the liveness signal for that loop: a server
	// whose sweep goroutine never started, or died, reports a flat counter, and
	// there is otherwise no way to tell the difference between "the sweep ran
	// and found nothing" and "the sweep is not running".
	RunCancelReconcileSweepsTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "caesium_run_cancel_reconcile_sweeps_total",
			Help: "Total reconciliation sweeps performed by the local run-cancel registry.",
		},
	)

	// RunCancelReconciledTotal counts run contexts cancelled by the
	// reconciliation sweep rather than by the run_cancelled event. Every
	// increment is one cancel the in-process event bus lost (or delivered too
	// late), so a non-zero value is a real signal about bus backpressure, not
	// routine bookkeeping.
	RunCancelReconciledTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "caesium_run_cancel_reconciled_total",
			Help: "Total in-process run contexts cancelled by reconciliation because the run_cancelled event never arrived.",
		},
	)

	TriggerChainDepth = prometheus.NewHistogram(
		prometheus.HistogramOpts{
			Name:    "caesium_trigger_chain_depth",
			Help:    "Observed trigger chain depth for lifecycle-event-triggered job runs.",
			Buckets: []float64{1, 2, 3, 4, 5, 10, 20, 50},
		},
	)

	TriggerChainRejectedTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "caesium_trigger_chain_rejected_total",
			Help: "Total event trigger fires rejected because trigger chain depth exceeded the configured maximum.",
		},
	)

	// DBWritesTotal counts durable database writes by category, measured in
	// rows touched (so a batched UPDATE/INSERT increments by the row count, not
	// by one). Use this for capacity-planning and "how much work is the DB
	// doing." For "how many round-trips" use DBStatementsTotal below.
	//
	// Categories:
	//   task_run_insert   – new task_runs row (RegisterTasks)
	//   task_run_status   – status UPDATE on task_runs (claim, start, complete, fail, skip, retry)
	//   event_insert      – new execution_events row
	//   lease_renewal     – UPDATE task_runs SET claim_expires_at (worker heartbeat)
	//   callback          – INSERT or UPDATE on callback_runs
	//   command           – reserved for future run_commands table writes
	//   checkpoint        – reserved for future run_checkpoints table writes
	DBWritesTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_db_writes_total",
			Help: "Total durable database writes by category, measured in rows touched.",
		},
		[]string{"category"},
	)

	// DBStatementsTotal counts distinct SQL statements executed by category —
	// each batched INSERT or UPDATE increments by 1 regardless of row count.
	// Pair with DBWritesTotal: rows/statements ratio quantifies batching
	// effectiveness. Phase 1.1 (event coalescing) and 1.4 (predecessor-counter
	// UPDATE batching) reduce statement count without changing row count.
	DBStatementsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_db_statements_total",
			Help: "Total distinct SQL statements executed by category. A batched UPDATE/INSERT increments by 1 regardless of row count; pair with caesium_db_writes_total to compute rows/statement (batching factor).",
		},
		[]string{"category"},
	)

	// CompleteRejectedTotal counts completions rejected by /internal/complete
	// due to fence violations.  The reason label distinguishes the specific
	// rejection cause so operators can diagnose stale owners, partition events,
	// or misconfigured workers.
	//
	// reason values:
	//   stale_generation  – owner_generation in the envelope != current lease generation
	//   wrong_worker      – worker_node != the node that received the original dispatch
	//   invalid_status    – status outside {succeeded, failed, cached} (esp. skipped)
	//   task_not_running  – task_runs.status != running at the time of the complete
	//   not_owner         – this node does not currently own the run
	//   missing_run       – run_id not found
	//   malformed         – JSON decode or validation failure
	CompleteRejectedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_complete_rejected_total",
			Help: "Total /internal/complete requests rejected by the run-owner fence, by reason.",
		},
		[]string{"reason"},
	)

	// RunLeaseRenewalsTotal counts batched run-lease renewal UPDATE statements.
	RunLeaseRenewalsTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "caesium_run_lease_renewals_total",
			Help: "Total batched run-lease renewal UPDATE statements issued by this node.",
		},
	)

	// RunLeasesOwned is the current number of run leases held by this node.
	RunLeasesOwned = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Name: "caesium_run_leases_owned",
			Help: "Current number of run leases owned by this node (run-owner mode).",
		},
	)

	// DispatchRejectedTotal counts owner-push dispatch attempts that were not
	// accepted by a worker, categorised by reason.
	//
	// reason values:
	//   network_error    – PostDispatch returned a non-nil error (network / timeout)
	//   no_capacity      – worker 409: no free execution slot (backpressure)
	//   task_not_running – worker 409: the row was not claimable (stale claim, done)
	//   wrong_worker /
	//   ambiguous_task /
	//   malformed        – worker 409: the dispatch envelope itself was wrong
	//   worker_rejected  – worker 409 with no reason code (peer predates them)
	//   no_peers         – peer discovery returned an empty list or failed
	DispatchRejectedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_dispatch_rejected_total",
			Help: "Total owner-push dispatch attempts rejected or failed, by reason.",
		},
		[]string{"reason"},
	)

	// DispatchStalledTotal counts tasks that passed the dispatch progress
	// deadline (CAESIUM_RUN_OWNER_DISPATCH_PROGRESS_DEADLINE) without a single
	// worker ever accepting them.  Unlike caesium_dispatch_rejected_total — which
	// is expected to be non-zero under ordinary backpressure — any increment here
	// means a ready task has been unable to start for the whole deadline window,
	// so it is the signal to alert on: the cluster is under-provisioned, or every
	// eligible worker is wedged.  Re-armed once per deadline window per task, so
	// one stuck task contributes at most one increment per window rather than one
	// per dispatch attempt.
	//
	// reason values: no_capacity — a task refused for a free worker slot for the
	// whole window.  Rejections that mean the dispatch itself was wrong are not
	// backed off and so never reach this counter.
	DispatchStalledTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_dispatch_stalled_total",
			Help: "Total tasks that exceeded the dispatch progress deadline without ever being accepted by a worker, by reason.",
		},
		[]string{"reason"},
	)

	// DispatchSentTotal counts dispatch attempts accepted by a worker (202 ACK).
	DispatchSentTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "caesium_dispatch_sent_total",
			Help: "Total owner-push dispatch requests accepted by a worker (202 ACK).",
		},
	)

	// DispatchIncompatibleWorkerTotal counts peers an owner skipped for a task
	// whose isolation context is non-default because the peer answered GET
	// /internal/capabilities without isolation_v1 (identity-and-access §10.1).
	// The task waits for a capable peer instead. Quarantined replays never count.
	DispatchIncompatibleWorkerTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "caesium_dispatch_incompatible_worker_total",
			Help: "Total peers skipped for an isolated task because they do not advertise the isolation_v1 capability.",
		},
	)

	// CompleteReportFailedTotal counts the worker-side failures to report a
	// dispatched task's completion back to the owner via /internal/complete.
	// This is the run-owner counterpart to a lost completion: the task ran but
	// the owner never heard about it, so the claim lease will expire and either
	// ClaimNext recovery (for an un-owned/expired run) or a re-dispatch picks it
	// up.  The reason label distinguishes a transport failure from an explicit
	// owner-side fence rejection so operators can tell a partition apart from a
	// stale-owner reject.
	//
	// reason values:
	//   post_error      – PostComplete returned a non-nil error (network/timeout)
	//   owner_rejected  – the owner returned {"accepted": false} (fence violation)
	CompleteReportFailedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_complete_report_failed_total",
			Help: "Total worker-side failures to report a dispatched task's completion to the owner, by reason.",
		},
		[]string{"reason"},
	)

	// CompleteRetryableTotal counts /internal/complete requests the owner could
	// not apply because of transient dqlite contention and answered with 503 so
	// the worker retries the same request.  Unlike CompleteRejectedTotal (a
	// terminal fence violation), a retryable answer is expected under burst load
	// and is not itself a lost completion — it only becomes one if the worker
	// exhausts its retries, which is tracked by
	// caesium_complete_report_failed_total{reason="owner_busy"}.
	//
	// reason values:
	//   contention – the apply (CompleteTaskClaimed/etc) returned a dqlite contention error
	CompleteRetryableTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_complete_retryable_total",
			Help: "Total /internal/complete requests answered 503 (retryable) due to transient contention, by reason.",
		},
		[]string{"reason"},
	)

	// IncidentsTotal counts incident lifecycle transitions by failure class and
	// resulting status. The class label is bounded by the classifier's fixed set
	// of failure classes and status by the incident status machine, so cardinality
	// is bounded (agent-in-the-loop remediation, Phase 0).
	IncidentsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_incidents_total",
			Help: "Total incident lifecycle transitions by failure class and status.",
		},
		[]string{"class", "status"},
	)

	// IncidentResolutionSeconds measures time from incident open to a terminal
	// disposition, labelled by failure class.
	IncidentResolutionSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "caesium_incident_resolution_seconds",
			Help:    "Time from incident open to terminal disposition in seconds, by failure class.",
			Buckets: []float64{1, 5, 30, 60, 300, 900, 1800, 3600, 14400, 86400},
		},
		[]string{"class"},
	)

	// AgentActionsTotal counts remediation actions recorded by the incident action
	// executor, by action type, tier, and actor (policy|agent|human). The type
	// label is bounded by the fixed typed-action catalog, tier by {0,1,2,3}, and
	// actor by the fixed actor set, so cardinality is bounded (agent-in-the-loop
	// remediation, Stream B).
	AgentActionsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_agent_actions_total",
			Help: "Total remediation actions recorded by the incident action executor, by action type, tier, and actor.",
		},
		[]string{"type", "tier", "actor"},
	)

	FanOutPartitionsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_fanout_partitions_total",
			Help: "Total fan-out instances materialized, by job alias and task name.",
		},
		[]string{"job", "task"},
	)

	FanOutGroupDurationSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "caesium_fanout_group_duration_seconds",
			Help:    "Wall-clock duration of a fan-out group from first instance start to group resolve.",
			Buckets: []float64{0.5, 1, 5, 15, 30, 60, 120, 300, 600, 1800, 3600},
		},
		[]string{"job", "task"},
	)

	DBQueryDurationSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "caesium_db_query_duration_seconds",
			Help:    "Duration of database pool statements in seconds, by pool role and SQL operation.",
			Buckets: []float64{0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5},
		},
		[]string{"pool", "op"},
	)

	DBPoolStatementsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "caesium_db_pool_statements_total",
			Help: "Total database pool statements issued, by pool role and SQL operation.",
		},
		[]string{"pool", "op"},
	)

	OwnerCompleteDurationSeconds = prometheus.NewHistogram(
		prometheus.HistogramOpts{
			Name:    "caesium_owner_complete_duration_seconds",
			Help:    "Duration of OwnerManager completion applications in seconds.",
			Buckets: []float64{0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5},
		},
	)

	OwnerDispatchTickDurationSeconds = prometheus.NewHistogram(
		prometheus.HistogramOpts{
			Name:    "caesium_owner_dispatch_tick_duration_seconds",
			Help:    "Duration of one owner dispatch loop tick in seconds.",
			Buckets: []float64{0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5},
		},
	)

	OwnerCheckpointDurationSeconds = prometheus.NewHistogram(
		prometheus.HistogramOpts{
			Name:    "caesium_owner_checkpoint_duration_seconds",
			Help:    "Duration of run-owner checkpoint writes in seconds.",
			Buckets: []float64{0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5},
		},
	)

	OwnerCheckpointBytes = prometheus.NewHistogram(
		prometheus.HistogramOpts{
			Name:    "caesium_owner_checkpoint_bytes",
			Help:    "Serialized size in bytes of persisted run-owner checkpoints.",
			Buckets: prometheus.ExponentialBuckets(512, 2, 14),
		},
	)

	OwnerRecoveryDurationSeconds = prometheus.NewHistogram(
		prometheus.HistogramOpts{
			Name:    "caesium_owner_recovery_duration_seconds",
			Help:    "Duration of run-owner state recovery on takeover in seconds.",
			Buckets: []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 15},
		},
	)

	EventBusSubscribers = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Name: "caesium_event_bus_subscribers",
			Help: "Current number of active subscribers on the in-process event bus.",
		},
	)

	DqliteRPCDurationSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "caesium_dqlite_rpc_duration_seconds",
			Help:    "Duration of dqlite control-plane RPC calls in seconds, by operation.",
			Buckets: []float64{0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5},
		},
		[]string{"op"},
	)
)

// DeleteJobMetrics removes job_id-scoped metric series after a job is deleted
// so churned job IDs do not accumulate in /metrics.
func DeleteJobMetrics(jobID string) {
	match := prometheus.Labels{"job_id": jobID}
	JobRunsTotal.DeletePartialMatch(match)
	JobRunDurationSeconds.DeletePartialMatch(match)
	TaskRunsTotal.DeletePartialMatch(match)
	TaskRunDurationSeconds.DeletePartialMatch(match)
	TaskOOMKillsTotal.DeletePartialMatch(match)
	TaskMemoryPeakBytes.DeletePartialMatch(match)
	TaskCPUSecondsTotal.DeletePartialMatch(match)
	JobsActive.DeletePartialMatch(match)
	CallbackRunsTotal.DeletePartialMatch(match)
	TriggerFiresTotal.DeletePartialMatch(match)
}

// Register registers all custom Caesium metrics with the default Prometheus registry.
func Register() {
	registerOnce.Do(func() {
		prometheus.MustRegister(
			DBBackups, DBBackupLastSuccess, DBBackupBytes, DBBackupDuration,
			TaskOOMKillsTotal, TaskMemoryPeakBytes, TaskCPUSecondsTotal,
			JobRunsTotal,
			JobRunDurationSeconds,
			TaskRunsTotal,
			TaskRunDurationSeconds,
			TaskRegisterBatchSize,
			JobsActive,
			CallbackRunsTotal,
			TriggerFiresTotal,
			WorkerClaimsTotal,
			TaskPriorityClaimTotal,
			WorkerClaimContentionTotal,
			DBBusyRetriesTotal,
			ReclaimDurationSeconds,
			WorkerLeaseExpirationsTotal,
			TaskRetriesTotal,
			BackfillRunsTotal,
			BackfillsActive,
			TaskCacheHitsTotal,
			TaskCacheMissesTotal,
			TaskCacheShortCircuitsTotal,
			TaskCacheEntries,
			RateLimitAcquiredTotal,
			RateLimitRejectedTotal,
			RunSkippedTotal,
			RunReplacedTotal,
			RunQueueDepth,
			RunQueueWaitSeconds,
			NamespaceRunningRuns,
			NamespaceQuotaDeferralsTotal,
			DatasetStalenessSeconds,
			DatasetDerivationsTotal,
			FreshnessViolationsTotal,
			DataAssertionsTotal,
			DatasetHoldsTotal,
			DatasetMetricsDroppedTotal,
			DatasetHoldsActive,
			RunsHeldUpstreamTotal,
			RunsHoldParkedTotal,
			RunsHoldDrainedTotal,
			ContractFindingsTotal,
			ContractBreaksBlockedTotal,
			AuthRequestsTotal,
			AuthFailuresTotal,
			AuthKeyAgeSeconds,
			AuthPolicyReloadFailuresTotal,
			AuthGroupRefreshTotal,
			AuditLogEntriesTotal,
			SSOLoginsTotal,
			SSOLoginDurationSeconds,
			SSOLogoutsTotal,
			WebhookAuthFailuresTotal,
			EventTriggerMatchesTotal,
			EventBusDroppedTotal,
			RunCancelReconcileSweepsTotal,
			RunCancelReconciledTotal,
			TriggerChainDepth,
			TriggerChainRejectedTotal,
			EventsIngestedTotal,
			EventBridgeFailuresTotal,
			DBWritesTotal,
			DBStatementsTotal,
			CompleteRejectedTotal,
			RunLeaseRenewalsTotal,
			RunLeasesOwned,
			DispatchRejectedTotal,
			DispatchStalledTotal,
			DispatchSentTotal,
			DispatchIncompatibleWorkerTotal,
			CompleteReportFailedTotal,
			CompleteRetryableTotal,
			IncidentsTotal,
			IncidentResolutionSeconds,
			AgentActionsTotal,
			FanOutPartitionsTotal,
			FanOutGroupDurationSeconds,
			DBQueryDurationSeconds,
			DBPoolStatementsTotal,
			OwnerCompleteDurationSeconds,
			OwnerDispatchTickDurationSeconds,
			OwnerCheckpointDurationSeconds,
			OwnerCheckpointBytes,
			OwnerRecoveryDurationSeconds,
			EventBusSubscribers,
			DqliteRPCDurationSeconds,
		)
		// Replace the default Go collector once, under the same registration
		// contract as the rest of the process metrics.
		prometheus.Unregister(collectors.NewGoCollector())
		prometheus.MustRegister(collectors.NewGoCollector(
			collectors.WithGoCollectorRuntimeMetrics(
				collectors.MetricsGC,
				collectors.MetricsMemory,
				collectors.MetricsScheduler,
				collectors.GoRuntimeMetricsRule{Matcher: regexp.MustCompile(`^/sync/mutex/wait/total:seconds$`)},
			),
		))
	})
}
