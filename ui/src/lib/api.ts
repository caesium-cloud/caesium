import { parseAllDocuments } from "yaml";
import { clearApiKey, withAuthHeaders } from "./auth";
import type { ConnectorConnections, ConnectorListQuery, ConnectorPageQuery, ConnectorOperationPage, ConnectorOperationResult, ExternalExecution, ExternalExecutionPage, ExternalHistoryPage, ExternalRelationshipsPage, RunExternalExecutions } from "@/features/connectors/types";

export interface Job {
  id: string;
  alias: string;
  /** Tenancy namespace; absent from older servers. */
  namespace?: string;
  trigger_id: string;
  labels: Record<string, unknown>;
  annotations: Record<string, unknown>;
  cache_config?: CacheConfigValue;
  max_parallel_tasks?: number;
  task_timeout?: number;
  run_timeout?: number;
  paused: boolean;
  created_at: string;
  updated_at: string;
  trigger?: Trigger;
  latest_run?: JobRun;
  last_runs?: JobLastRun[];
}

export interface JobLastRun {
  started_at: string;
  status: string;
  duration?: number | null;
}

export interface JobRun {
  id: string;
  job_id: string;
  /** The run's persisted tenancy namespace; absent from older servers. */
  namespace?: string;
  backfill_id?: string;
  job_alias?: string;
  trigger_type?: string;
  trigger_alias?: string;
  status: string;
  params?: Record<string, string>;
  error?: string;
  /**
   * Why a terminal `skipped` run never ran — today only
   * "dataset_hold:<namespace>/<name>" from the data circuit breaker's admission
   * gate. Empty on every other run. `status` is already `string`, so `skipped`
   * needed no type change; this is the reason beside it.
   */
  skip_reason?: string;
  started_at: string;
  completed_at?: string;
  created_at: string;
  updated_at: string;
  cache_hits?: number;
  executed_tasks?: number;
  total_tasks?: number;
  quarantine?: boolean;
  tasks?: TaskRun[];
  callbacks?: CallbackRun[];
}

export interface CallbackRun {
  id: string;
  callback_id: string;
  status: string;
  error?: string;
  /**
   * Status code the callback target answered with. Absent when the attempt
   * never got a response (connect/TLS failure, timeout) — which is what
   * separates a transient network failure from a permanent 4xx.
   */
  http_status?: number;
  /** Response body, truncated and secret-scrubbed server-side. */
  response_body?: string;
  /** Delivery attempts that preceded this one: 0 on the first dispatch. */
  retry_count?: number;
  started_at: string;
  completed_at?: string;
}

export interface Backfill {
  id: string;
  job_id: string;
  /** The backfill's persisted tenancy namespace; absent from older servers. */
  namespace?: string;
  status: "running" | "succeeded" | "failed" | "cancelled";
  start: string;
  end: string;
  max_concurrent: number;
  reprocess: "none" | "failed" | "all";
  total_runs: number;
  completed_runs: number;
  failed_runs: number;
  cancel_requested_at?: string;
  completed_at?: string;
  created_at: string;
  updated_at: string;
}

export interface CreateBackfillRequest {
  start: string;
  end: string;
  max_concurrent?: number;
  reprocess?: "none" | "failed" | "all";
}

export interface TaskApproval {
  gate_id: string;
  job_id: string;
  run_id: string;
  task_id: string;
  namespace: string;
  task_name: string;
  approvers: string[];
  expires_at: string;
  can_decide: boolean;
}

export interface TaskRun {
  gate_decision?: string;
  gate_actor?: string;
  gate_decided_at?: string;
  id: string;
  job_run_id: string;
  task_id: string;
  atom_id: string;
  engine: string;
  image: string;
  command: string | string[];
  runtime_id?: string;
  status: string;
  node_selector?: Record<string, unknown>;
  claimed_by?: string;
  claim_expires_at?: string;
  claim_attempt?: number;
  rate_limit_retry_after?: string;
  attempt?: number;
  max_attempts?: number;
  result?: string;
  output?: Record<string, string>;
  schema_violations?: Array<{ key: string; message: string }>;
  data_violations?: DataViolation[];
  branch_selections?: string[];
  cache_hit?: boolean;
  cache_origin_run_id?: string;
  cache_created_at?: string;
  cache_expires_at?: string;
  error?: string;
  outstanding_predecessors?: number;
  partition_value?: string;
  partition_index?: number;
  partition_count?: number;
  partition_fingerprint?: string;
  partition_depends_on?: string[];
  /**
   * Per-status instance counts for a fanned (grouped) task, e.g.
   * `{ succeeded: 2, running: 1 }`. Optional: only present once the backend
   * computes it for a collapsed group; absent for unfanned tasks and for
   * servers that predate this field. Consumers must render degrade
   * gracefully (badge-only) when it is missing.
   */
  partition_status_counts?: Record<string, number>;
  started_at?: string;
  completed_at?: string;
  created_at: string;
  updated_at: string;
}

/**
 * A queued run's claim state. A queued run is claimed by exactly one dequeuer
 * at a time and that claim is a lease: `claimed` is a live claim (normally
 * sub-second), while `stale` means the claimer died mid-drain and the row waits
 * on the leader's reaper rather than on capacity.
 */
export type RunQueueClaimState = "pending" | "claimed" | "stale";

export interface RunQueueItem {
  id: string;
  position: number;
  priority: number;
  params?: Record<string, string>;
  enqueued_at: string;
  /** Optional so a server older than the claim-state field still types. */
  claim_state?: RunQueueClaimState;
  stale?: boolean;
  claimed_by?: string;
  claimed_at?: string;
  blocked?: boolean;
  reason?: string;
  pending_reason?: string;
  wait_reason?: string;
  blocked_reason?: string;
  /** Why the run waits beyond the job's own policy: "namespace_quota" when its namespace is at its run quota. */
  held_reason?: string;
}

export interface Atom {
  id: string;
  engine: string;
  image: string;
  command: string;
  spec: Record<string, unknown>;
  created_at: string;
  updated_at: string;
}

export interface Trigger {
  id: string;
  alias: string;
  type: string;
  configuration: string;
  created_at: string;
  updated_at: string;
}

// JobTask mirrors internal/models.Task as GET /v1/jobs/:id/tasks serialises it.
// Every key is snake_case: the model carries explicit json tags, so no casing
// shim is needed on this side.
export interface JobTask {
  id: string;
  job_id: string;
  atom_id: string;
  name: string;
  // next_id is not a column on models.Task — the server never emits it. It is
  // kept for task objects that come from somewhere other than this endpoint.
  next_id?: string;
  // Omitted by the server when empty (`json:"node_selector,omitempty"` on the
  // model), hence optional.
  node_selector?: Record<string, unknown>;
  retries: number;
  retry_delay: number;
  retry_backoff: boolean;
  trigger_rule: string;
  cache_config?: CacheConfigValue;
  output_schema?: Record<string, unknown>;
  input_schema?: Record<string, Record<string, unknown>>;
  created_at: string;
  updated_at: string;
}

export type CacheConfigValue =
  | boolean
  | {
      enabled?: boolean;
      ttl?: string;
      version?: number;
    }
  | null;

export interface CacheEntry {
  hash: string;
  task_name: string;
  result: string;
  run_id: string;
  task_run_id: string;
  created_at: string;
  expires_at?: string;
}

export interface JobCacheResponse {
  entries: CacheEntry[];
}

export interface CachePruneResponse {
  pruned: number;
}

export interface DAGNode {
  id: string;
  atom_id: string;
  type?: string;
  next_id?: string;
  successors?: string[];
  output_schema?: Record<string, unknown>;
  input_schema?: Record<string, Record<string, unknown>>;
}

export interface DAGEdge {
  from: string;
  to: string;
  contract_defined?: boolean;
}

export interface JobDAGResponse {
  job_id: string;
  nodes: DAGNode[];
  edges: DAGEdge[];
}

export interface JobStats {
  total: number;
  recent_runs: number;
  success_rate: number;
  avg_duration_seconds: number;
}

export interface FailingJob {
  job_id: string;
  alias: string;
  failure_count: number;
  last_failure?: string;
}

export interface FailingAtom {
  job_id: string;
  alias: string;
  atom_name: string;
  failure_count: number;
}

export interface SlowestJob {
  job_id: string;
  alias: string;
  avg_duration_seconds: number;
}

export interface StatsResponse {
  jobs: JobStats;
  top_failing: FailingJob[];
  top_failing_atoms: FailingAtom[];
  slowest_jobs: SlowestJob[];
  success_rate_trend: DailyStats[];
}

export interface DailyStats {
  date: string;
  run_count: number;
  success_rate: number;
}

export const INCIDENT_STATUSES = [
  "open",
  "triaging",
  "awaiting_approval",
  "remediated",
  "escalated",
  "closed",
  "suppressed",
  "abandoned",
] as const;
export type KnownIncidentStatus = (typeof INCIDENT_STATUSES)[number];

/** API responses remain forward-compatible with new server states. */
export type IncidentStatus = KnownIncidentStatus | string;

export interface Incident {
  id: string;
  namespace?: string;
  job_id: string;
  run_id?: string;
  task_id?: string;
  task_name?: string;
  class: string;
  status: IncidentStatus;
  dedupe_key: string;
  occurrence_count: number;
  attempt: number;
  backfill_id?: string;
  remediation_target_run_id?: string;
  allowed_jobs?: unknown;
  last_error?: string;
  resolution_summary?: string;
  evidence?: unknown;
  opened_at: string;
  closed_at?: string;
  created_at: string;
  updated_at: string;
}

// `executing` is the claim an approved tier-3 action holds while it dispatches.
// A row left in it by a process death is a visible stuck state a human resolves —
// it is deliberately never auto-redriven (see internal/incident/redrive.go).
export const AGENT_ACTION_STATUSES = ["proposed", "approved", "rejected", "executing", "executed", "failed"] as const;
export type KnownAgentActionStatus = (typeof AGENT_ACTION_STATUSES)[number];
export type AgentActionStatus = KnownAgentActionStatus | string;
export type AgentActionActor = "policy" | "agent" | "human" | string;

export interface AgentAction {
  id: string;
  namespace?: string;
  incident_id: string;
  session_id?: string;
  type: string;
  params?: unknown;
  tier: number;
  status: AgentActionStatus;
  result?: unknown;
  actor: AgentActionActor;
  created_at: string;
  updated_at: string;
}

export type ApprovalDecision = "pending" | "approved" | "rejected" | "expired" | string;

export interface ApprovalRequest {
  id: string;
  namespace?: string;
  incident_id: string;
  action_id: string;
  approvers_hint?: string;
  decision: ApprovalDecision;
  decider?: string;
  reason?: string;
  expires_at?: string;
  decided_at?: string;
  created_at: string;
  updated_at: string;
}

export const AGENT_SESSION_STATES = ["pending", "running", "succeeded", "failed", "timed_out", "cancelled"] as const;
export type KnownAgentSessionState = (typeof AGENT_SESSION_STATES)[number];
export type AgentSessionState = KnownAgentSessionState | string;

export interface AgentSession {
  id: string;
  namespace?: string;
  incident_id: string;
  profile_id?: string;
  engine?: string;
  atom_id?: string;
  container_id?: string;
  token_id?: string;
  state: AgentSessionState;
  session_log?: string;
  actions_used: number;
  tokens_used: number;
  started_at?: string;
  completed_at?: string;
  created_at: string;
  updated_at: string;
  extra?: unknown;
}

export interface IncidentListParams {
  status?: string;
  class?: string;
  needs_approval?: boolean;
  job_id?: string;
  /** Narrows the feed to one namespace within the caller's own (view filter). */
  namespace?: string;
  limit?: number;
  offset?: number;
}

export interface IncidentList {
  incidents: Incident[];
  total: number;
  limit: number;
  offset: number;
}

export interface IncidentDetail {
  incident: Incident;
  actions: AgentAction[];
  approvals: ApprovalRequest[];
  sessions: AgentSession[];
}

export interface HealthCheckResult {
  status?: string;
  latency_ms?: number;
  count?: number;
}

/** Observed liveness of a cluster member. `unknown` is never healthy. */
export type Reachability = "reachable" | "unreachable" | "unknown";

/** Quorum availability, derived from probed voters — never from membership size. */
export type QuorumStatus = "available" | "degraded" | "unavailable" | "unknown";

export interface ClusterMember {
  address: string;
  id?: number;
  role: string;
  leader: boolean;
  reachability: Reachability;
  latency_ms?: number;
}

/**
 * Quorum separates configured membership (`total_voters`) from what actually
 * answered a probe (`reachable_voters`). Rendering the former as the latter is
 * what let a crashed replica display as "quorum 3/3" (issue #494).
 */
export interface Quorum {
  status: QuorumStatus;
  total_voters: number;
  reachable_voters: number;
  unreachable_voters: number;
  unknown_voters: number;
  required_voters: number;
  available: boolean;
  degraded: boolean;
  leader_address?: string;
}

/**
 * Liveness across EVERY member, including the standbys and spares that quorum
 * arithmetic deliberately ignores. A dead non-voter cannot cost the cluster its
 * majority, but it is still a dead node and must not read as operational.
 */
export interface NodeSummary {
  status: QuorumStatus;
  total: number;
  reachable: number;
  unreachable: number;
  unknown: number;
}

export interface ClusterCheck {
  status: string;
  clustered: boolean;
  quorum: Quorum;
  nodes?: NodeSummary;
  members: ClusterMember[];
  /** False until the first liveness probe completes; liveness is unknown until then. */
  observed: boolean;
  observed_at?: string;
  stale?: boolean;
}

export interface HealthResponse {
  status: string;
  uptime: number;
  checks?: {
    database?: HealthCheckResult;
    active_runs?: HealthCheckResult;
    triggers?: HealthCheckResult;
    nodes?: HealthCheckResult;
    cluster?: ClusterCheck;
  };
}

export interface Node {
  address: string;
  arch: string;
  role?: string;
  leader?: boolean;
  reachability?: Reachability;
  latency_ms?: number;
  /** Null when the server could not read the count within its budget. */
  workers_busy: number | null;
  workers_total: number;
}

export interface SystemFeatures {
  connectors_enabled?: boolean;
  connectors_ready?: boolean;
  database_console_enabled: boolean;
  log_console_enabled: boolean;
  agent_remediation_enabled: boolean;
  freshness_enabled: boolean;
  data_assertions_enabled?: boolean;
  contract_enforcement_enabled: boolean;
  external_url?: string;
}

export interface LintRequest {
  definitions: unknown[];
}

export interface LintMessage {
  message: string;
  line?: number;
}

export interface LintSummary {
  steps: number;
  contracts?: string;
}

export interface LintResponse {
  errors: LintMessage[];
  warnings: LintMessage[];
  summary: LintSummary;
}

export interface DiffJobSpec {
  alias: string;
  labels?: Record<string, string>;
  annotations?: Record<string, string>;
  trigger?: {
    type: string;
    configuration: Record<string, unknown>;
  };
  steps?: unknown[];
  contractFindings?: ContractDiffFinding[];
}

export interface DiffUpdate {
  alias: string;
  diff: string;
  contractFindings?: ContractDiffFinding[];
}

export interface DiffResponse {
  added: DiffJobSpec[];
  removed: DiffJobSpec[];
  modified: DiffUpdate[];
}

export interface AllowBreakingRequest {
  dataset: string;
  reason?: string;
}

export interface ContractWarning {
  type: string;
  message: string;
  subject: string;
  dataset?: string;
  output_key?: string;
  producer: string;
  consumer?: string;
  consumer_team?: string;
  edge_set_digest: string;
  acknowledgement_id: string;
  deprecation_until: string;
}

export interface ApplyJobDefResponse {
  applied: number;
  pruned?: number;
  contract_warnings?: ContractWarning[];
}

export interface TriggerRunRequest {
  params?: Record<string, string>;
}

export interface TriggerCreateRequest {
  alias: string;
  type: string;
  configuration: Record<string, unknown>;
}

export interface TriggerUpdateRequest {
  alias?: string;
  configuration?: Record<string, unknown>;
}

export interface DatabaseSchemaColumn {
  name: string;
  data_type: string;
  nullable: boolean;
  primary_key: boolean;
  default_value?: string;
}

export interface DatabaseSchemaTable {
  name: string;
  row_count?: number;
  columns: DatabaseSchemaColumn[];
}

export interface DatabaseSchemaResponse {
  dialect: string;
  version?: string;
  read_only: boolean;
  tables: DatabaseSchemaTable[];
}

export interface DatabaseQueryRequest {
  sql: string;
  limit?: number;
}

export interface DatabaseQueryColumn {
  name: string;
  data_type: string;
}

export interface DatabaseQueryResponse {
  dialect: string;
  read_only: boolean;
  statement_type: string;
  query: string;
  limit: number;
  duration_ms: number;
  row_count: number;
  truncated: boolean;
  columns: DatabaseQueryColumn[];
  rows: unknown[][];
}

export type ApiErrorKind =
  | "unknown"
  | "authentication_required"
  | "insufficient_access"
  | "replay_missing_idempotency_key"
  | "replay_bad_request"
  | "replay_target_not_found"
  | "replay_requires_distributed_execution"
  | "replay_conflict"
  | "replay_request_too_large"
  | "replay_safe_refusal"
  | "replay_refused"
  | "queue_cancel_conflict"
  | "run_cancel_conflict";

export interface FieldChange {
  field: string;
  /**
   * "excluded" marks an input that was deliberately kept OUT of the identity
   * hash (today: predecessor hashes under `cache.chain: values`). It is NOT a
   * field that differed, so counts and "what changed" pickers must skip it.
   */
  kind: "scalar" | "map_entry" | "structural" | "excluded" | string;
  before?: string;
  after?: string;
  added?: boolean;
  removed?: boolean;
  redacted?: boolean;
  /** Human-readable qualifier shown instead of a before/after comparison. */
  note?: string;
}

export interface WhyTrigger {
  type?: string;
  alias?: string;
  params?: Record<string, string>;
  firedAt?: string;
  hold?: WhyHoldDecision;
}

/**
 * WhyHoldDecision is the data circuit breaker's admission decision for the run
 * an explanation is about: the holds that gated it ("skipped") or that it was
 * run past under `onUpstreamHold: run` ("admitted"). Violations are absent for a
 * reader who may not see the breaching run's namespace (`detail: "withheld"`).
 */
export interface WhyHoldDecision {
  disposition: "skipped" | "admitted";
  holds: WhyHold[];
}

export interface WhyHold {
  holdId?: string;
  datasetNamespace: string;
  dataset: string;
  openedAt?: string;
  heldSinceRunId?: string;
  violations?: Array<{
    metric: string;
    assertion: string;
    observed?: number;
    bound?: number;
    boundWithheld?: boolean;
  }>;
  detail: "recorded" | "withheld" | "unrecorded";
}

export interface BlobDiff {
  hashEqual: boolean;
  subjectHash?: string;
  baselineHash?: string;
  changes?: FieldChange[];
  degraded?: string;
  /**
   * Qualifiers about how the key was computed rather than which input differed
   * — today, "predecessor hashes excluded (chain: values)". Rendering it is
   * required: a task that stayed cached while its predecessor visibly changed is
   * otherwise an unexplainable skip.
   */
  notes?: string[];
}

export type RunDiffVerdict = "WOULD_CACHE_HIT" | "RERAN" | "DEGRADED";

export interface RunDiffTask {
  taskName: string;
  leftTaskRunId: string;
  rightTaskRunId: string;
  leftTaskId: string;
  rightTaskId: string;
  leftStatus: string;
  rightStatus: string;
  leftAttempt: number;
  rightAttempt: number;
  leftHash?: string;
  rightHash?: string;
  verdict: RunDiffVerdict;
  hashEqual: boolean;
  changes?: FieldChange[];
  degraded?: string;
}

export interface RunDiff {
  jobId: string;
  leftRunId: string;
  rightRunId: string;
  leftStatus: string;
  rightStatus: string;
  leftTrigger: WhyTrigger;
  rightTrigger: WhyTrigger;
  triggerChanges?: FieldChange[];
  paramChanges?: FieldChange[];
  tasks: RunDiffTask[];
  tasksAdded?: string[];
  tasksRemoved?: string[];
  generatedAt: string;
}

export interface ReplayRequest {
  set?: Record<string, string>;
}

export interface ReplayResponse {
  run_id: string;
  status: string;
  quarantine: boolean;
}

export interface WhyBaseline {
  kind: string;
  runId?: string;
  taskRunId?: string;
  startedAt?: string;
}

export type WhyVerdict =
  | "CACHE_HIT"
  | "CACHE_MISS"
  | "CACHE_DISABLED"
  | "SKIPPED"
  | "UNKNOWN";

/**
 * WhyGroup is the aggregate answer the server returns for a FANNED step
 * addressed without a partition selector. Only the fields the Console reads are
 * typed; a group has N identity hashes and no `diff`, so `notes` is where its
 * key-construction qualifiers (the `chain: values` exclusion) live.
 */
export interface WhyGroup {
  partitionCount?: number;
  statusCounts?: Record<string, number>;
  cacheHits?: number;
  notes?: string[];
}

export interface WhyExplanation {
  runId: string;
  jobId: string;
  taskId: string;
  taskName: string;
  taskRunId: string;
  verdict: WhyVerdict;
  status: string;
  /** Why a SKIPPED task did not run (an unsatisfied trigger rule, a dataset hold, ...). */
  skipReason?: string;
  cacheEnabled: boolean;
  hash?: string;
  summary: string;
  trigger: WhyTrigger;
  baseline: WhyBaseline;
  diff?: BlobDiff;
  group?: WhyGroup;
}

export interface BlameOptions {
  from?: string;
  to?: string;
  task?: string;
}

export interface BlameTaskElement {
  name: string;
  image: string;
  command?: string[];
  behavior?: Record<string, unknown>;
}

export interface BlameTaskAttribution {
  element: BlameTaskElement;
  introducing_commit: string;
  snapshot_id: string;
  author?: string;
  ref?: string;
}

export interface BlameEdgeElement {
  from: string;
  to: string;
}

export interface BlameEdgeAttribution {
  element: BlameEdgeElement;
  introducing_commit: string;
  snapshot_id: string;
  author?: string;
  ref?: string;
  provenance_commit?: string;
}

export interface BlameResult {
  job_id: string;
  coverage: string;
  from_commit?: string;
  to_commit?: string;
  tasks: BlameTaskAttribution[];
  edges: BlameEdgeAttribution[];
}

export interface ReceiptTaskEntry {
  task_name: string;
  identity_hash: string;
  image: string;
  /** Argv JSON recorded on the run's task row. Absent on receipts committed before it was recorded. */
  command?: string;
  resolved_image_digest?: string;
  digest_pinned: boolean;
  degraded: boolean;
  degraded_reason?: string;
}

export interface Receipt {
  receipt_version: number;
  run_id: string;
  job_id: string;
  job_alias?: string;
  git_commit?: string;
  manifest_content_hash?: string;
  tasks: ReceiptTaskEntry[];
  degraded: boolean;
  degraded_tasks?: string[];
  receipt_digest: string;
}

export type ReceiptDriftKind =
  | "receipt_digest_mismatch"
  | "image_changed"
  | "command_changed"
  | "image_digest_mismatch"
  | "identity_hash_mismatch"
  | "manifest_changed"
  | "git_commit_changed"
  | "task_missing"
  | "task_added"
  | "receipt_version_mismatch";

export interface ReceiptDrift {
  kind: ReceiptDriftKind;
  task?: string;
  expected?: string;
  actual?: string;
  detail: string;
}

export interface VerifyResult {
  run_id: string;
  match: boolean;
  degraded: boolean;
  degraded_tasks?: string[];
  expected_digest: string;
  actual_digest: string;
  drifts?: ReceiptDrift[];
  rederived: Receipt | null;
}

export type DatasetStatus =
  | "unknown"
  | "fresh"
  | "stale"
  | "stale-upstream"
  | "violated"
  | "quarantined"
  | "held"
  | string;

export type DatasetDeclarationDirection =
  | "produces"
  | "consumes"
  | "source"
  | string;

export type DatasetDecision =
  | "derived"
  | "skipped_fresh"
  | "skipped_upstream"
  | "skipped_admission"
  | "skipped_active_run"
  | string;

export interface DataViolation {
  namespace?: string;
  dataset: string;
  metric: string;
  assertion: string;
  observed?: number;
  bound?: number;
  delta_from_baseline?: string;
  baseline_median?: number;
  baseline_samples?: number;
  seeding?: boolean;
  message: string;
}

/**
 * The evaluator's decision on one declared check of one task instance,
 * recorded when it was made. `outcome` is not just pass/fail: a check can also
 * decide nothing (`unavailable`, `undecided`), and a pass judged against a
 * baseline shorter than the cold-start floor carries `seeding`.
 */
export interface AssertionResult {
  namespace?: string;
  dataset: string;
  metric: string;
  /** min, max, deltaFromBaseline, maxLag, or missing / unavailable for a metric never judged. */
  assertion: string;
  outcome: "passed" | "violated" | "unavailable" | "undecided";
  /** Violated only: warn, hold, fail, or seeding (not enforced). */
  disposition?: "warn" | "hold" | "fail" | "seeding";
  observed?: number;
  bound?: number;
  /** The bound was withheld from this reader, as opposed to there being none. */
  bound_withheld?: boolean;
  delta_from_baseline?: string;
  baseline_median?: number;
  baseline_samples?: number;
  seeding?: boolean;
  /** Why an unavailable or undecided check decided nothing. */
  reason?: string;
  message?: string;
}

export type AssertionVerdict =
  | "passed"
  | "seeding"
  | "undecided"
  | "violated"
  | "not_evaluated"
  | "not_recorded";

export interface AssertionInstance {
  task_run_id: string;
  partition_value?: string;
  partition_index?: number;
  status: string;
  attempt: number;
  cache_hit: boolean;
  verdict: AssertionVerdict;
  /** Absent for a cache hit and for violations recorded before per-check results existed. */
  results?: AssertionResult[];
  /** This instance's own recorded violations when it predates per-check results. */
  violations?: DataViolation[];
}

export interface TaskAssertions {
  task_id: string;
  fanned: boolean;
  instance_count: number;
  verdict_counts: Partial<Record<AssertionVerdict, number>>;
  instances: AssertionInstance[];
  instances_truncated?: boolean;
}

export interface RunAssertions {
  run_id: string;
  job_id: string;
  tasks: TaskAssertions[];
}

export interface DatasetHoldSummary {
  id: string;
  status: "active" | "released";
  reason: string;
  opened_at: string;
  occurrence_count: number;
}

export interface DatasetHold extends DatasetHoldSummary {
  namespace: string;
  name: string;
  held_by_job_id: string;
  held_by_job_alias?: string;
  held_by_run_id?: string;
  held_by_step?: string;
  violations?: DataViolation[];
  impact?: ImpactResult;
  last_breach_at?: string;
  last_breach_run_id?: string;
  released_at?: string;
  released_by?: string;
  release_reason?: string;
  release_note?: string;
  release_run_id?: string;
  tolerances?: Record<string, string>;
}

export interface DatasetHoldsParams {
  status?: "active" | "released" | "all";
  namespace?: string;
  name?: string;
  limit?: number;
  offset?: number;
}
export interface DatasetHoldsResponse {
  holds: DatasetHold[];
  total: number;
  limit: number;
  offset: number;
}
export interface DatasetMetricsResponse {
  namespace: string;
  name: string;
  metric: string;
  series: Array<{
    id: string;
    task_run_id: string;
    value: number;
    created_at: string;
    violated: boolean;
    in_baseline: boolean;
  }>;
  total: number;
  limit: number;
  offset: number;
  baseline: {
    values?: number[];
    samples: number;
    median: number;
    p10: number;
    p90: number;
    as_of: string;
  } | null;
  window: number;
  min_samples: number;
  seeding: boolean;
}

export interface DatasetState {
  id: string;
  namespace?: string;
  name: string;
  watermark: string;
  watermark_run_at?: string;
  advanced_at?: string;
  verified_at?: string;
  status: DatasetStatus;
  reason?: string;
  last_run_id?: string;
  consumed_watermarks?: Record<string, string>;
  hold_status?: string;
  hold?: DatasetHoldSummary;
  created_at: string;
  updated_at: string;
}

export interface DatasetDeclaration {
  id: string;
  job_id: string;
  job_alias: string;
  step_name: string;
  namespace?: string;
  name: string;
  direction: DatasetDeclarationDirection;
  freshness?: string;
  max_staleness?: string;
  expected_every?: string;
  watermark_key?: string;
  external: boolean;
  arrival_binding?: unknown;
  created_at: string;
  updated_at: string;
}

export interface DatasetSLO {
  freshness?: string;
  max_staleness?: string;
  expected_every?: string;
}

export interface DatasetProducingJob {
  id: string;
  alias: string;
  step_name?: string;
}

export interface DatasetDerivation {
  id: string;
  namespace?: string;
  name: string;
  decision: DatasetDecision;
  reason?: string;
  consumed_watermarks?: Record<string, string>;
  run_id?: string;
  created_at: string;
}

export interface DatasetListParams {
  status?: string;
  limit?: number;
  offset?: number;
}

export interface DatasetListResponse {
  datasets: DatasetState[];
  total: number;
  limit: number;
  offset: number;
}

export interface DatasetDetail {
  hold_status?: string;
  hold?: DatasetHold;
  state: DatasetState;
  declaration?: DatasetDeclaration;
  slo?: DatasetSLO;
  producing_job?: DatasetProducingJob;
  last_decision?: DatasetDerivation;
}

export interface DatasetDerivationsParams {
  limit?: number;
  offset?: number;
}

export interface DatasetDerivationsResponse {
  derivations: DatasetDerivation[];
  total: number;
  limit: number;
  offset: number;
}

export interface RunDataset {
  namespace: string;
  name: string;
  direction: "input" | "output" | string;
  task_name?: string;
  task_run_id: string;
  observed_at: string;
}

export interface RunDatasets {
  run_id: string;
  job_id: string;
  datasets: RunDataset[];
}

export interface LineageImpactQuery {
  namespace: string;
  name: string;
  maxDepth?: number;
}

export interface ImpactNode {
  dataset_namespace: string;
  dataset_name: string;
  direction: string;
  producing_step?: string;
  job_id: string;
  job_alias: string;
  /** The job run that most recently wrote this dataset; absent on older servers. */
  run_id?: string;
  provenance_commit?: string;
  provenance_repo?: string;
  last_seen: string;
  depth: number;
}

/**
 * A downstream node another namespace owns, collapsed for a namespace-confined
 * caller (identity-and-access B5): only an opaque per-response id and the hop
 * depth remain.
 */
export interface ImpactExternalNode {
  id: string;
  kind: "external";
  depth: number;
}

export type ImpactDownstreamNode = ImpactNode | ImpactExternalNode;

export function isExternalImpactNode(node: ImpactDownstreamNode): node is ImpactExternalNode {
  return (node as ImpactExternalNode).kind === "external";
}

export interface ImpactResult {
  root_namespace: string;
  root_name: string;
  downstream: ImpactDownstreamNode[];
}

/** "external" is a node collapsed for a namespace-confined caller (B5). */
export type ContractNodeKind = "job" | "dataset" | "external";
export type ContractEdgeClass = "declared" | "inferred" | "evidence";
export type ContractVerdict = "breaking" | "compatible" | "unknown";

export interface ContractDatasetRef {
  namespace: string;
  name: string;
}

export interface ContractGraphNode {
  id: string;
  kind: ContractNodeKind;
  alias?: string;
  labels?: Record<string, string>;
  dataset?: ContractDatasetRef;
}

export interface ContractFinding {
  kind?: string;
  path?: string;
  detail?: string;
  key?: string;
  verdict: ContractVerdict;
}

export interface ContractDiffFinding extends ContractFinding {
  edgeId?: string;
  edgeClass?: ContractEdgeClass;
  from?: string;
  to?: string;
  dataset?: ContractDatasetRef;
  consumerTeam?: string;
  consumer_team?: string;
}

export interface ContractGraphEdge {
  id: string;
  from: string;
  to: string;
  /** Absent on an edge collapsed to its endpoints for a confined caller (B5). */
  class?: ContractEdgeClass;
  verdict?: ContractVerdict;
  findings?: ContractFinding[];
  dataset?: ContractDatasetRef;
  producerSchema?: Record<string, unknown>;
  previousProducerSchema?: Record<string, unknown>;
  consumerSchema?: Record<string, unknown>;
  lastSeen?: string;
}

export interface ContractGraphResponse {
  nodes: ContractGraphNode[];
  edges: ContractGraphEdge[];
}

export interface ContractGraphQuery {
  dataset?: string;
}

const API_BASE_URL = import.meta.env.VITE_API_BASE_URL || "/v1";

export class ApiError extends Error {
  public status: number;
  public kind: ApiErrorKind;
  constructor(status: number, message: string, kind: ApiErrorKind = "unknown") {
    super(message);
    this.status = status;
    this.kind = kind;
    this.name = "ApiError";
  }
}

type ErrorKindMapper = (status: number, message: string) => ApiErrorKind | undefined;

/**
 * Deadline for the health-polling surface.
 *
 * `fetch` has no timeout of its own: a stalled connection leaves the request
 * pending forever, React Query keeps serving the last successful response, and
 * the console would go on rendering a cluster snapshot taken before whatever
 * stalled the connection. Five seconds is comfortably longer than a healthy
 * response and far shorter than the 15s poll, so a stalled poll fails and
 * becomes visible instead of freezing the page on stale good news.
 */
export const HEALTH_REQUEST_TIMEOUT_MS = 5_000;

/** An abort signal that fires after ms, plus the cleanup for its timer. */
function timeoutSignal(ms: number): { signal: AbortSignal; done: () => void } {
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), ms);
  return { signal: controller.signal, done: () => clearTimeout(timer) };
}

async function request<T>(
  endpoint: string,
  options?: RequestInit,
  errorKindForStatus?: ErrorKindMapper,
): Promise<T> {
  const url = `${API_BASE_URL}${endpoint}`;
  return requestURL<T>(url, options, errorKindForStatus);
}

async function requestURL<T>(
  url: string,
  options?: RequestInit,
  errorKindForStatus?: ErrorKindMapper,
  acceptOperationConflict = false,
): Promise<T> {
  const headers = withAuthHeaders({
    "Content-Type": "application/json",
    ...(options?.headers as Record<string, string>),
  });

  const response = await fetch(url, {
    credentials: "include",
    ...options,
    headers,
  });

  if (response.status === 401) {
    clearApiKey();
    throw new ApiError(401, "Authentication required", "authentication_required");
  }

  if (!response.ok) {
    const body = await response.text();
    // Connector 409 responses may carry the winning durable receipt. Other
    // conflicts remain errors; a status alone must never imply a submission.
    if (acceptOperationConflict && response.status === 409) {
      try {
        const result = JSON.parse(body) as ConnectorOperationResult;
        if (result.conflict === true && typeof result.operation?.id === "string" && typeof result.operation?.execution_id === "string") return result as T;
      } catch { /* Ordinary HTTP conflict, handled below. */ }
    }
    const message = parseErrorMessage(body);
    throw new ApiError(response.status, message, classifyApiError(response.status, message, errorKindForStatus));
  }

  if (response.status === 204) {
    return undefined as T;
  }

  const text = await response.text();
  if (!text) {
    return undefined as T;
  }

  return JSON.parse(text) as T;
}

/**
 * Like `request`, but also returns the response headers — for the one class
 * of endpoint (today: GET /v1/jobs/:id/runs) that carries pagination
 * metadata on headers rather than in the JSON body, to keep the body
 * backward compatible for every caller that already decodes it as a bare
 * array/object.
 */
async function requestWithHeaders<T>(endpoint: string, signal?: AbortSignal): Promise<{ data: T; headers: Headers }> {
  const url = `${API_BASE_URL}${endpoint}`;
  const headers = withAuthHeaders({ "Content-Type": "application/json" });

  const response = await fetch(url, { credentials: "include", headers, signal });

  if (response.status === 401) {
    clearApiKey();
    throw new ApiError(401, "Authentication required", "authentication_required");
  }

  if (!response.ok) {
    const message = parseErrorMessage(await response.text());
    throw new ApiError(response.status, message, classifyApiError(response.status, message));
  }

  const text = await response.text();
  const data = (text ? JSON.parse(text) : undefined) as T;
  return { data, headers: response.headers };
}

// requestText fetches a non-JSON body verbatim. GET /v1/jobs/:id/manifest
// answers `application/yaml` — the same bytes the CLI writes to a file — so it
// must not go through request<T>'s JSON.parse.
async function requestText(endpoint: string, accept: string): Promise<string> {
  const headers = withAuthHeaders({ Accept: accept });

  const response = await fetch(`${API_BASE_URL}${endpoint}`, {
    credentials: "include",
    headers,
  });

  if (response.status === 401) {
    clearApiKey();
    throw new ApiError(401, "Authentication required", "authentication_required");
  }

  if (!response.ok) {
    const message = parseErrorMessage(await response.text());
    throw new ApiError(response.status, message, classifyApiError(response.status, message));
  }

  return response.text();
}

function parseErrorMessage(text: string): string {
  if (!text) {
    return "";
  }

  try {
    const body = JSON.parse(text) as unknown;
    // Guard: JSON.parse can yield null or a non-object primitive (e.g. body "null");
    // only index into it when it is actually an object.
    if (body && typeof body === "object") {
      const obj = body as { message?: unknown; error?: unknown };
      if (typeof obj.message === "string" && obj.message.trim() !== "") {
        return obj.message.trim();
      }
      if (typeof obj.error === "string" && obj.error.trim() !== "") {
        return obj.error.trim();
      }
    }
  } catch {
    // Non-JSON error bodies are common in older handlers; keep the raw text.
  }

  return text.trim();
}

function classifyApiError(
  status: number,
  message: string,
  errorKindForStatus?: ErrorKindMapper,
): ApiErrorKind {
  if (status === 403) {
    return "insufficient_access";
  }
  return errorKindForStatus?.(status, message) ?? "unknown";
}

// The replay controller overloads several status codes across distinct service
// errors (api/rest/controller/replay/replay.go), emitting err.Error() as the body.
// Classify by status AND a stable substring of that body so the UI does not assert
// a single cause for an overloaded code (e.g. 409 is also returned for a quarantined
// or non-terminal baseline, not only "requires distributed execution").
function replayErrorKind(status: number, message: string): ApiErrorKind | undefined {
  const body = message.toLowerCase();
  switch (status) {
    case 400:
      // Missing key emits a literal message; malformed ids / body-decode emit "bad request".
      return body.includes("idempotency-key")
        ? "replay_missing_idempotency_key"
        : "replay_bad_request";
    case 404:
      return "replay_target_not_found";
    case 409:
      // ErrReplayRequiresDistributedMode vs unavailable-proof / quarantined / not-terminal baseline.
      return body.includes("distributed execution mode")
        ? "replay_requires_distributed_execution"
        : "replay_conflict";
    case 413:
      return "replay_request_too_large";
    case 422:
      // ErrReplayUnsafe vs missing/unsupported descriptor or secret-identity refusal.
      return body.includes("not replay safe")
        ? "replay_safe_refusal"
        : "replay_refused";
    default:
      return undefined;
  }
}

function queueCancelErrorKind(status: number): ApiErrorKind | undefined {
  return status === 409 ? "queue_cancel_conflict" : undefined;
}

function runCancelErrorKind(status: number): ApiErrorKind | undefined {
  return status === 409 ? "run_cancel_conflict" : undefined;
}

function queryString(params: Record<string, string | number | boolean | undefined>): string {
  const query = new URLSearchParams();
  Object.entries(params).forEach(([key, value]) => {
    if (value !== undefined) {
      query.set(key, String(value));
    }
  });
  return query.toString();
}

function datasetPath(namespace: string | undefined, name: string): string {
  return `/datasets/${encodeURIComponent(namespace?.trim() || "_")}/${encodeURIComponent(name)}`;
}

function parseJobDefinitions(yaml: string) {
  const docs = parseAllDocuments(yaml);
  return docs
    .map((doc) => {
      if (doc.errors.length > 0) {
        throw new Error(doc.errors.map((err) => err.message).join("\n"));
      }
      return doc.toJS();
    })
    .filter((doc): doc is Record<string, unknown> => !!doc && typeof doc === "object");
}

export interface JobRunsQuery {
  limit?: number;
  offset?: number;
}

/**
 * One page of a job's run history, plus the pagination metadata the server
 * carries on `X-Caesium-Total-Count` / `X-Caesium-Next-Offset` response
 * headers rather than in the (backward-compatible, bare-array) body — see
 * api/rest/controller/job/run/list.go. A caller that needs the WHOLE history
 * must use `getAllJobRuns`; reading `runs` here as "the runs" for an
 * unparameterized job with more than the default page size is the same
 * truncation shape `getAllPartitions` exists to prevent.
 */
export interface JobRunsPage {
  runs: JobRun[];
  total: number;
  nextOffset: number | null;
}

/**
 * The result of walking a job's entire run history via `getAllJobRuns`.
 * `truncated` is true when the walk stopped at the client-side safety cap
 * (`jobRunsMaxRows`) with more history left on the server — a caller MUST
 * check it and say so rather than rendering `runs` as if it were complete.
 */
export interface AllJobRunsResult {
  runs: JobRun[];
  /** Total run count the server reported on the last page read. */
  total: number;
  truncated: boolean;
}

/** A user as the administration API returns it (never carries credentials). */
export interface AuthUser {
  id: string;
  issuer: string;
  subject: string;
  email: string;
  email_verified: boolean;
  display_name: string;
  groups: string[];
  last_login_role: string;
  created_at: string;
  last_login_at: string | null;
  disabled_at: string | null;
}

export interface AuthUsersPage {
  users: AuthUser[];
  total: number | null;
  nextOffset: number | null;
}

export const AUTH_USERS_PAGE_SIZE = 50;

/** Body of POST /v1/auth/users/:id/{disable,enable}. */
export interface AuthUserChange {
  user: AuthUser;
  changed: boolean;
  sessions_revoked: number;
}

/** Body of POST /v1/auth/users/:id/sessions/revoke. */
export interface AuthSessionsRevoked {
  user_id: string;
  sessions_revoked: number;
}

export interface AuthReloadAttempt {
  at: string;
  trigger: string;
  ok: boolean;
  changed: boolean;
  revision?: string;
  error?: string;
}

/** Body of GET /v1/auth/policy (cluster admin). Only the fields the Console reads. */
export interface AuthPolicy {
  source: string;
  path?: string;
  revision: string;
  loaded_at: string;
  warnings: string[];
  last_reload: AuthReloadAttempt | null;
}

export interface AuthNamespace {
  name: string;
  kubernetes?: { namespace?: string; serviceAccountName?: string };
  /** null means every secret is allowed. */
  secrets: { allow: string[] } | null;
  quotas?: { maxConcurrentRuns?: number };
}

/** Body of GET /v1/auth/namespaces (cluster viewer). */
export interface AuthNamespaces {
  source: string;
  revision: string;
  loaded_at: string;
  last_reload: AuthReloadAttempt | null;
  namespaces: AuthNamespace[];
}

export const api = {
  getConnectorOperations: (connectionId: string, executionId: string, params: ConnectorPageQuery = {}, signal?: AbortSignal) =>
    request<ConnectorOperationPage>(`/connectors/${encodeURIComponent(connectionId)}/executions/${encodeURIComponent(executionId)}/operations?${queryString({ ...params })}`, { signal }),
  getConnectorOperation: (connectionId: string, operationId: string, signal?: AbortSignal) =>
    request<ConnectorOperationResult>(`/connectors/${encodeURIComponent(connectionId)}/operations/${encodeURIComponent(operationId)}`, { signal }),
  submitConnectorAction: (connectionId: string, executionId: string, actionId: string, body: { binding_name: string; binding_version: string; input: Record<string, unknown> }, idempotencyKey: string) =>
    requestURL<ConnectorOperationResult>(`${API_BASE_URL}/connectors/${encodeURIComponent(connectionId)}/executions/${encodeURIComponent(executionId)}/actions/${encodeURIComponent(actionId)}`, { method: "POST", headers: { "Idempotency-Key": idempotencyKey }, body: JSON.stringify(body) }, undefined, true),
  resubmitConnectorOperation: (connectionId: string, operationId: string, revision: number) =>
    requestURL<ConnectorOperationResult>(`${API_BASE_URL}/connectors/${encodeURIComponent(connectionId)}/operations/${encodeURIComponent(operationId)}/resubmit`, { method: "POST", body: JSON.stringify({ confirmed: true, revision }) }, undefined, true),
  getConnectorConnections: (signal?: AbortSignal) => request<ConnectorConnections>("/connectors", { signal }),
  getConnectorExecutions: (connectionId: string, params: ConnectorListQuery = {}, signal?: AbortSignal) =>
    request<ExternalExecutionPage>(`/connectors/${encodeURIComponent(connectionId)}/executions?${queryString({ ...params })}`, { signal }),
  getConnectorExecution: (connectionId: string, executionId: string, signal?: AbortSignal) =>
    request<ExternalExecution>(`/connectors/${encodeURIComponent(connectionId)}/executions/${encodeURIComponent(executionId)}`, { signal }),
  getConnectorHistory: (connectionId: string, executionId: string, params: ConnectorPageQuery = {}, signal?: AbortSignal) =>
    request<ExternalHistoryPage>(`/connectors/${encodeURIComponent(connectionId)}/executions/${encodeURIComponent(executionId)}/history?${queryString({ ...params })}`, { signal }),
  getConnectorRelationships: (connectionId: string, executionId: string, params: ConnectorPageQuery = {}, signal?: AbortSignal) =>
    request<ExternalRelationshipsPage>(`/connectors/${encodeURIComponent(connectionId)}/executions/${encodeURIComponent(executionId)}/relationships?${queryString({ ...params })}`, { signal }),
  getRunExternalExecutions: (jobId: string, runId: string, signal?: AbortSignal) =>
    request<RunExternalExecutions>(`/jobs/${encodeURIComponent(jobId)}/runs/${encodeURIComponent(runId)}/external-executions`, { signal }),
  /** `namespace` narrows the list server-side within the caller's own namespaces (view filter). */
  getJobs: (namespace?: string) => request<Job[]>(`/jobs${namespace ? `?${queryString({ namespace })}` : ""}`),
  getJob: (id: string) => request<Job>(`/jobs/${id}`),
  /** One page of a job's runs. See `JobRunsPage`; use `getAllJobRuns` for the whole history. */
  getJobRuns: (jobId: string, query?: JobRunsQuery): Promise<JobRunsPage> => fetchJobRunsPage(jobId, query),
  /**
   * Every run for a job, assembled by following the endpoint's
   * `X-Caesium-Next-Offset` cursor to the end of the list — the header
   * counterpart of `getAllPartitions`. Use this (not `getJobRuns`) wherever
   * the console previously relied on the endpoint being unbounded, e.g. the
   * job detail page's Runs tab.
   *
   * The underlying list is offset-paginated over a NEWEST-FIRST order that
   * can mutate between requests: a run created while this walk is in flight
   * shifts every older run's offset by one, so the next page can re-return
   * an entry the previous page already returned. Rows are deduplicated by id
   * as they're collected rather than dropped, at the cost of the walk not
   * being a perfectly consistent point-in-time snapshot — the server has no
   * keyset/cursor contract to make it one, and re-seeing a run you already
   * have is a far smaller correctness problem than silently losing one.
   *
   * `jobRunsMaxRows` is a deliberate cap, not a bug — the same safety valve
   * `getAllPartitions` applies to a fan-out group, so one console tab can
   * never trigger an unbounded number of requests against a job with
   * pathological history. `truncated` on the result says so explicitly
   * instead of quietly rendering a partial list as complete.
   */
  getAllJobRuns: async (jobId: string, signal?: AbortSignal): Promise<AllJobRunsResult> => {
    const runs: JobRun[] = [];
    const seenIDs = new Set<string>();
    let offset = 0;
    let total: number;
    let truncated = false;

    for (;;) {
      signal?.throwIfAborted();
      const page = await fetchJobRunsPage(jobId, { limit: jobRunsPageSize, offset: offset || undefined }, signal);
      total = page.total;
      for (const run of page.runs) {
        if (seenIDs.has(run.id)) continue;
        seenIDs.add(run.id);
        runs.push(run);
      }

      const next = page.nextOffset;
      // null is the end of the list — and is also what a server that
      // predates pagination sends (no header at all), which correctly
      // degrades to a single read.
      if (next === null) break;
      // A cursor that fails to advance would spin forever; stop and let the
      // total-vs-collected gap be visible instead.
      if (next <= offset) break;
      offset = next;
      if (runs.length >= jobRunsMaxRows) {
        truncated = true;
        break;
      }
    }

    return { runs, total, truncated };
  },
  getJobQueue: (jobId: string) => request<RunQueueItem[]>(`/jobs/${encodeURIComponent(jobId)}/queue`),
  cancelQueuedRun: (jobId: string, queueId: string) =>
    request<void>(
      `/jobs/${encodeURIComponent(jobId)}/queue/${encodeURIComponent(queueId)}`,
      { method: "DELETE" },
      queueCancelErrorKind,
    ),
  cancelRun: (jobId: string, runId: string) =>
    request<JobRun>(
      `/jobs/${encodeURIComponent(jobId)}/runs/${encodeURIComponent(runId)}/cancel`,
      { method: "POST" },
      runCancelErrorKind,
    ),
  getTaskApprovals: () => request<TaskApproval[]>("/task-approvals"),
  decideTaskApproval: (gate: TaskApproval, decision: "approve" | "reject") =>
    request<void>(
      `/jobs/${encodeURIComponent(gate.job_id)}/runs/${encodeURIComponent(gate.run_id)}/tasks/${encodeURIComponent(gate.task_id)}/${decision}`,
      { method: "POST", body: JSON.stringify({ gate_id: gate.gate_id }) },
    ),
  getJobRun: (jobId: string, runId: string) => request<JobRun>(`/jobs/${jobId}/runs/${runId}`),
  getRunDiff: (jobId: string, left: string, right: string) =>
    request<RunDiff>(
      `/jobs/${encodeURIComponent(jobId)}/runs/diff?${queryString({ left, right })}`,
    ),
  postReplay: (jobId: string, runId: string, body: ReplayRequest, idempotencyKey: string) =>
    request<ReplayResponse>(
      `/jobs/${encodeURIComponent(jobId)}/runs/${encodeURIComponent(runId)}/replay`,
      {
        method: "POST",
        headers: { "Idempotency-Key": idempotencyKey },
        body: JSON.stringify(body),
      },
      replayErrorKind,
    ),
  getTaskWhy: (jobId: string, runId: string, taskName: string) =>
    request<WhyExplanation>(
      `/jobs/${encodeURIComponent(jobId)}/runs/${encodeURIComponent(runId)}/why?${queryString({ task: taskName })}`,
    ),
  getBlame: (jobId: string, options: BlameOptions = {}) => {
    const query = queryString({ from: options.from, to: options.to, task: options.task });
    return request<BlameResult>(`/jobs/${encodeURIComponent(jobId)}/blame${query ? `?${query}` : ""}`);
  },
  getReceipt: (jobId: string, runId: string) =>
    request<Receipt>(`/jobs/${encodeURIComponent(jobId)}/runs/${encodeURIComponent(runId)}/receipt`),
  postVerify: (committedReceiptBody: Receipt) =>
    request<VerifyResult>(
      `/jobs/${encodeURIComponent(committedReceiptBody.job_id)}/runs/${encodeURIComponent(committedReceiptBody.run_id)}/receipt/verify`,
      {
        method: "POST",
        body: JSON.stringify(committedReceiptBody),
      },
    ),
  getJobDAG: (jobId: string) => request<JobDAGResponse>(`/jobs/${jobId}/dag`),
  // The server reconstructs the authoring manifest from the stored job (the
  // inverse of the apply importer), so the YAML tab renders exactly what
  // `caesium job export` writes instead of rebuilding it in the browser.
  getJobManifest: (jobId: string) =>
    requestText(`/jobs/${encodeURIComponent(jobId)}/manifest`, "application/yaml"),
  getJobTasks: (jobId: string) => request<JobTask[]>(`/jobs/${jobId}/tasks`),
  getJobCache: (jobId: string) => request<JobCacheResponse>(`/jobs/${jobId}/cache`),
  deleteJobCache: (jobId: string) => request<void>(`/jobs/${jobId}/cache`, { method: "DELETE" }),
  deleteTaskCache: (jobId: string, taskName: string) =>
    request<void>(`/jobs/${jobId}/cache/${encodeURIComponent(taskName)}`, { method: "DELETE" }),
  pruneCache: () => request<CachePruneResponse>("/cache/prune", { method: "POST" }),
  getDatasets: (params: DatasetListParams = {}) => {
    const query = queryString({
      status: params.status,
      limit: params.limit,
      offset: params.offset,
    });
    return request<DatasetListResponse>(`/datasets${query ? `?${query}` : ""}`);
  },
  getDataset: (
    namespace: string | undefined,
    name: string,
    options: { includeHold?: boolean } = {},
  ) => {
    const query = queryString({ include_hold: options.includeHold });
    return request<DatasetDetail>(`${datasetPath(namespace, name)}${query ? `?${query}` : ""}`);
  },
  getDatasetHolds: (params: DatasetHoldsParams = {}) => {
    const query = queryString({ ...params });
    return request<DatasetHoldsResponse>(`/datasets/holds${query ? `?${query}` : ""}`);
  },
  getRunAssertions: (jobId: string, runId: string, signal?: AbortSignal) =>
    request<RunAssertions>(`/jobs/${encodeURIComponent(jobId)}/runs/${encodeURIComponent(runId)}/assertions`, { signal }),
  getDatasetMetrics: (namespace: string, name: string, metric: string) =>
    request<DatasetMetricsResponse>(`${datasetPath(namespace, name)}/metrics?${queryString({ metric, limit: 200 })}`),
  releaseDatasetHold: (holdId: string, reason: string, tolerate: Record<string, string>) =>
    request<{ hold: DatasetHold }>(`/datasets/holds/${encodeURIComponent(holdId)}/release`, {
      method: "POST",
      body: JSON.stringify({ reason, tolerate }),
    }),
  getDatasetDerivations: (
    namespace: string | undefined,
    name: string,
    params: DatasetDerivationsParams = {},
  ) => {
    const query = queryString({ limit: params.limit, offset: params.offset });
    return request<DatasetDerivationsResponse>(
      `${datasetPath(namespace, name)}/derivations${query ? `?${query}` : ""}`,
    );
  },
  getSystemNodes: async (): Promise<Node[]> => {
    // Bounded for the same reason as the health poll: this endpoint is
    // authenticated, and its key lookup is a leader-dependent read, so it is
    // the request most likely to stall during a cluster outage.
    const deadline = timeoutSignal(HEALTH_REQUEST_TIMEOUT_MS);
    try {
      return await request<Node[]>("/system/nodes", { signal: deadline.signal });
    } finally {
      deadline.done();
    }
  },
  getSystemFeatures: () => request<SystemFeatures>("/system/features"),
  getContractGraph: (query: ContractGraphQuery = {}) => {
    const params = queryString({ dataset: query.dataset });
    return request<ContractGraphResponse>(`/contracts/graph${params ? `?${params}` : ""}`);
  },
  getIncidents: (params: IncidentListParams = {}) => {
    const query = queryString({
      status: params.status,
      class: params.class,
      needs_approval: params.needs_approval,
      job_id: params.job_id,
      namespace: params.namespace,
      limit: params.limit,
      offset: params.offset,
    });
    return request<IncidentList>(`/incidents${query ? `?${query}` : ""}`);
  },
  getIncident: (id: string) =>
    request<IncidentDetail>(`/incidents/${encodeURIComponent(id)}`),
  approveIncident: (id: string, approvalId: string, reason?: string) =>
    request<ApprovalRequest>(
      `/incidents/${encodeURIComponent(id)}/approvals/${encodeURIComponent(approvalId)}/approve`,
      {
        method: "POST",
        body: JSON.stringify({ reason }),
      },
    ),
  rejectIncident: (id: string, approvalId: string, reason?: string) =>
    request<ApprovalRequest>(
      `/incidents/${encodeURIComponent(id)}/approvals/${encodeURIComponent(approvalId)}/reject`,
      {
        method: "POST",
        body: JSON.stringify({ reason }),
      },
    ),
  lintJobDef: (yaml: string) =>
    request<LintResponse>("/jobdefs/lint", {
      method: "POST",
      body: JSON.stringify({ definitions: parseJobDefinitions(yaml) }),
    }),
  diffJobDef: (yaml: string) =>
    request<DiffResponse>("/jobdefs/diff", {
      method: "POST",
      body: JSON.stringify({ definitions: parseJobDefinitions(yaml) }),
    }),
  triggerJob: (jobId: string, body?: TriggerRunRequest) =>
    request<JobRun | undefined>(`/jobs/${encodeURIComponent(jobId)}/run`, {
      method: "POST",
      body: body ? JSON.stringify(body) : undefined,
    }),
  pauseJob: (jobId: string) => request<Job>(`/jobs/${jobId}/pause`, { method: "PUT" }),
  unpauseJob: (jobId: string) => request<Job>(`/jobs/${jobId}/unpause`, { method: "PUT" }),
  /** One page of users (cluster admin); pagination rides on response headers. */
  getAuthUsers: async (offset = 0, limit = AUTH_USERS_PAGE_SIZE): Promise<AuthUsersPage> => {
    const { data, headers } = await requestWithHeaders<AuthUser[]>(
      `/auth/users?limit=${limit}&offset=${offset}`,
    );
    const total = Number(headers.get("X-Caesium-Total-Count"));
    const next = headers.get("X-Caesium-Next-Offset");
    const nextOffset = next !== null && next !== "" && Number.isFinite(Number(next)) ? Number(next) : null;
    return {
      users: Array.isArray(data) ? data : [],
      total: Number.isFinite(total) && headers.get("X-Caesium-Total-Count") !== null ? total : null,
      nextOffset,
    };
  },
  disableAuthUser: (id: string) =>
    request<AuthUserChange>(`/auth/users/${encodeURIComponent(id)}/disable`, { method: "POST" }),
  enableAuthUser: (id: string) =>
    request<AuthUserChange>(`/auth/users/${encodeURIComponent(id)}/enable`, { method: "POST" }),
  revokeAuthUserSessions: (id: string) =>
    request<AuthSessionsRevoked>(`/auth/users/${encodeURIComponent(id)}/sessions/revoke`, { method: "POST" }),
  /** The effective access policy including bindings (cluster admin). */
  getAuthPolicy: () => request<AuthPolicy>("/auth/policy"),
  /** Declared namespaces and their settings, never bindings (cluster viewer). */
  getAuthNamespaces: () => request<AuthNamespaces>("/auth/namespaces"),
  getTriggers: (namespace?: string) =>
    request<Trigger[]>(`/triggers${namespace ? `?${queryString({ namespace })}` : ""}`),
  getTrigger: (id: string) => request<Trigger>(`/triggers/${id}`),
  createTrigger: (body: TriggerCreateRequest) =>
    request<Trigger>("/triggers", {
      method: "POST",
      body: JSON.stringify(body),
    }),
  updateTrigger: (id: string, body: TriggerUpdateRequest) =>
    request<Trigger>(`/triggers/${id}`, {
      method: "PATCH",
      body: JSON.stringify(body),
    }),
  fireTrigger: (id: string, body?: TriggerRunRequest) =>
    request<void>(`/triggers/${id}/fire`, {
      method: "POST",
      body: body ? JSON.stringify(body) : undefined,
    }),
  getAtoms: () => request<Atom[]>("/atoms"),
  getAtom: (id: string) => request<Atom>(`/atoms/${id}`),
  deleteAtom: (id: string) => request<void>(`/atoms/${id}`, { method: "DELETE" }),
  getStats: () => request<StatsResponse>("/stats"),
  getStatsSummary: (window: string = "7d") => request<StatsResponse>(`/stats/summary?window=${window}`),
  getRunDatasets: (jobId: string, runId: string) =>
    request<RunDatasets>(`/jobs/${encodeURIComponent(jobId)}/runs/${encodeURIComponent(runId)}/datasets`),
  getLineageImpact: (query: LineageImpactQuery) =>
    request<ImpactResult>(
      `/lineage/impact?${queryString({
        namespace: query.namespace,
        name: query.name,
        max_depth: query.maxDepth,
      })}`,
    ),
  getHealth: () => requestURL<HealthResponse>("/health"),
  /**
   * Like `getHealth` but reads the response body on any non-401 status code.
   * The server returns HTTP 503 for degraded/incident states, which causes
   * `requestURL` (and therefore `getHealth`) to throw — making those states
   * unobservable. This variant is used by `useClusterHealth` so the sidebar
   * can display degraded and incident states rather than falling back to
   * `unknown` on every non-2xx response.
   */
  getHealthStatus: async (): Promise<HealthResponse> => {
    const headers = withAuthHeaders({ "Content-Type": "application/json" });
    const deadline = timeoutSignal(HEALTH_REQUEST_TIMEOUT_MS);
    try {
      const response = await fetch("/health", {
        credentials: "include",
        headers,
        signal: deadline.signal,
      });
      if (response.status === 401) {
        clearApiKey();
        throw new ApiError(401, "Authentication required", "authentication_required");
      }
      const text = await response.text();
      if (!text) throw new ApiError(response.status, "Empty health response");
      return JSON.parse(text) as HealthResponse;
    } finally {
      deadline.done();
    }
  },
  getDatabaseSchema: () => request<DatabaseSchemaResponse>("/database/schema"),
  queryDatabase: (body: DatabaseQueryRequest) =>
    request<DatabaseQueryResponse>("/database/query", {
      method: "POST",
      body: JSON.stringify(body),
    }),
  getLogLevel: () => request<{ level: string }>("/logs/level"),
  setLogLevel: (body: { level: string }) =>
    request<{ level: string }>("/logs/level", {
      method: "PUT",
      body: JSON.stringify(body),
    }),
  applyJobDef: (yaml: string, allowBreaking?: AllowBreakingRequest) =>
    request<ApplyJobDefResponse>("/jobdefs/apply", {
      method: "POST",
      body: JSON.stringify({
        definitions: parseJobDefinitions(yaml),
        ...(allowBreaking ? { allow_breaking: allowBreaking } : {}),
      }),
    }),
  getBackfills: (jobId: string) =>
    request<Backfill[]>(`/jobs/${jobId}/backfills`),
  getBackfill: (jobId: string, backfillId: string) =>
    request<Backfill>(`/jobs/${jobId}/backfills/${backfillId}`),
  createBackfill: (jobId: string, body: CreateBackfillRequest) =>
    request<Backfill>(`/jobs/${jobId}/backfill`, {
      method: "POST",
      body: JSON.stringify(body),
    }),
  cancelBackfill: (jobId: string, backfillId: string) =>
    request<Backfill>(`/jobs/${jobId}/backfills/${backfillId}/cancel`, {
      method: "PUT",
    }),
  /**
   * One page of a fanned task's instances. The endpoint is paginated (server
   * default 100, hard cap 1000), so a caller that needs the WHOLE group must
   * use `getAllPartitions` — reading this response as "the partitions" is the
   * truncation bug this replaced.
   */
  getPartitions: fetchPartitionPage,

  /**
   * Every instance of a fanned task, assembled by following the endpoint's
   * `next_offset` cursor to the end of the list.
   *
   * `total` and `status_counts` come from the LAST page read. They describe
   * different sets, deliberately: `total` counts the FILTERED set being paged
   * (so total/limit/offset compose correctly), while `status_counts` is the
   * histogram of the whole unfiltered group — which is what lets a filtered view
   * still say "3 of 12 failed".
   */
  getAllPartitions: async (
    jobId: string,
    runId: string,
    taskId: string,
    status?: string,
  ): Promise<PartitionListResponse> => {
    const partitions: PartitionInstance[] = [];
    let offset = 0;
    let page: PartitionListResponse | undefined;

    for (;;) {
      page = await fetchPartitionPage(jobId, runId, taskId, {
        status,
        limit: partitionPageSize,
        offset,
      });
      partitions.push(...(page.partitions ?? []));

      const next = page.next_offset;
      // null/undefined is the end of the list — and is also what a server that
      // predates pagination sends, which correctly degrades to a single read.
      if (next === null || next === undefined) break;
      // A cursor that fails to advance would spin forever; stop and let the
      // total-vs-collected gap be visible instead.
      if (next <= offset) break;
      offset = next;
      if (partitions.length >= partitionMaxRows) break;
    }

    return {
      ...page,
      partitions,
      total: page?.total ?? partitions.length,
    };
  },

  retryPartition: (jobId: string, runId: string, taskId: string, index: number) =>
    request<{ retried: boolean; index: number; value: string }>(
      `/jobs/${jobId}/runs/${runId}/tasks/${taskId}/partitions/${index}/retry`,
      { method: "POST" },
    ),
};

/** One page of a job's runs. See `api.getJobRuns` / `api.getAllJobRuns`. */
async function fetchJobRunsPage(jobId: string, query?: JobRunsQuery, signal?: AbortSignal): Promise<JobRunsPage> {
  const params = queryString({ limit: query?.limit, offset: query?.offset });
  const suffix = params ? `?${params}` : "";
  const { data, headers } = await requestWithHeaders<JobRun[]>(`/jobs/${jobId}/runs${suffix}`, signal);
  const totalHeader = headers.get("X-Caesium-Total-Count");
  const nextHeader = headers.get("X-Caesium-Next-Offset");
  const runs = data ?? [];
  return {
    runs,
    total: totalHeader !== null ? Number(totalHeader) : runs.length,
    nextOffset: nextHeader !== null ? Number(nextHeader) : null,
  };
}

/**
 * Per-request page size for `getAllJobRuns`. The server caps `limit` at 1000;
 * 500 stays well inside that while halving the round trips of the server
 * default (mirrors `partitionPageSize`'s reasoning).
 */
const jobRunsPageSize = 500;

/**
 * Hard stop for `getAllJobRuns`'s page walk, matching `partitionMaxRows`: a
 * runaway walk following a cursor that never terminates stops here instead of
 * fetching forever.
 */
const jobRunsMaxRows = 10_000;

/** One page of a fanned task's instances. See `api.getPartitions`. */
function fetchPartitionPage(
  jobId: string,
  runId: string,
  taskId: string,
  options?: { status?: string; limit?: number; offset?: number },
): Promise<PartitionListResponse> {
  const query = new URLSearchParams();
  if (options?.status) query.set("status", options.status);
  if (options?.limit !== undefined) query.set("limit", String(options.limit));
  if (options?.offset) query.set("offset", String(options.offset));
  const suffix = query.toString() ? `?${query}` : "";
  return request<PartitionListResponse>(
    `/jobs/${jobId}/runs/${runId}/tasks/${taskId}/partitions${suffix}`,
  );
}

/**
 * Per-request page size for `getAllPartitions`. The server caps `limit` at 1000;
 * 500 stays well inside that while halving the round trips of the server default.
 */
const partitionPageSize = 500;

/**
 * Hard stop for the page walk. A fan-out group is capped at 10k instances, so a
 * walk past that is following a server whose cursor never terminates.
 */
const partitionMaxRows = 10_000;

/**
 * URL of one task's log stream.
 *
 * A FANNED task has N containers behind one catalog `task_id`, so `task_id`
 * alone does not name a log stream: the backend answers 400 with the instance
 * list unless the caller selects one with `task_run_id` (the TaskRun primary
 * key, authoritative) or `partition` (the partition value). Unfanned tasks
 * ignore both.
 */
export function taskLogsURL(
  jobId: string,
  runId: string,
  taskId: string,
  selector?: { taskRunId?: string; partition?: string },
): string {
  const query = new URLSearchParams({ task_id: taskId });
  if (selector?.taskRunId) query.set("task_run_id", selector.taskRunId);
  else if (selector?.partition) query.set("partition", selector.partition);
  return `/v1/jobs/${jobId}/runs/${runId}/logs?${query}`;
}

/**
 * The paginated envelope returned by the partitions endpoint. `total` counts the
 * FILTERED set being paged; `status_counts` is the per-status histogram of the
 * whole unfiltered group, so a filtered view can still report group totals.
 *
 * `next_offset` is the cursor for the next page and is `null` on the last one.
 * All of these are optional so a server that predates pagination still decodes.
 */
export interface PartitionListResponse {
  partitions: PartitionInstance[];
  total?: number;
  limit?: number;
  offset?: number;
  next_offset?: number | null;
  status_counts?: Record<string, number>;
}

export interface PartitionInstance {
  value: string;
  index: number;
  status: string;
  attempt: number;
  cache_hit: boolean;
  duration?: string;
  error?: string;
  fingerprint?: string;
  depends_on?: string[];
  task_run_id: string;
}
