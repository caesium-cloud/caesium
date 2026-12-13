package models

import (
	"time"

	"github.com/caesium-cloud/caesium/internal/atom"
	"github.com/caesium-cloud/caesium/pkg/container"
	pkgtask "github.com/caesium-cloud/caesium/pkg/task"
	"github.com/google/uuid"
	"gorm.io/datatypes"
)

const (
	JobRunStatusCancelled = "cancelled"
	// JobRunStatusSkipped is a run that was created directly in a terminal
	// state because admission refused it for a reason worth recording — today
	// only the data circuit breaker's upstream-hold gate
	// (data-circuit-breaker C2). It is deliberately NOT used by the
	// concurrency skip strategy, which creates no row at all.
	JobRunStatusSkipped    = "skipped"
	TaskRunStatusCancelled = "cancelled"
)

type JobRun struct {
	Namespace    string     `gorm:"type:text;not null;default:'default';index" json:"namespace"`
	ID           uuid.UUID  `gorm:"type:uuid;primaryKey" json:"id"`
	JobID        uuid.UUID  `gorm:"type:uuid;index;not null" json:"job_id"`
	Job          Job        `gorm:"constraint:OnDelete:CASCADE" json:"-"`
	BackfillID   *uuid.UUID `gorm:"type:uuid;index" json:"backfill_id,omitempty"`
	Backfill     *Backfill  `gorm:"constraint:OnDelete:SET NULL" json:"-"`
	TriggerID    uuid.UUID  `gorm:"type:uuid;index" json:"trigger_id"`
	TriggerType  string     `gorm:"type:text" json:"trigger_type"`
	TriggerAlias string     `gorm:"type:text" json:"trigger_alias"`
	Status       string     `gorm:"type:text;index;not null" json:"status"`
	Priority     int        `gorm:"not null;default:2" json:"priority"`
	Error        string     `json:"error,omitempty"`
	// SkipReason explains a run created directly in terminal `skipped` status.
	// Today the only writer is the data circuit breaker's admission gate, which
	// records "dataset_hold:<namespace>/<name>" — so run history answers *why*
	// nothing ran instead of showing an absence. It is empty on every other run.
	//
	// The concurrency `skip` strategy deliberately does NOT write here: it
	// creates no JobRun row at all (insertRunIfSlotTx simply does not insert),
	// and that behaviour is unchanged.
	SkipReason string `gorm:"type:text;not null;default:''" json:"skip_reason,omitempty"`
	// HoldDecision snapshots, at the moment admission decided it, which active
	// dataset holds gated this run (a hold-skipped run) or were run past by
	// metadata.onUpstreamHold: run (an admitted one): each hold's id, dataset,
	// opener, latest breach and verdicts as they stood then. `caesium why`
	// reads it instead of the hold row, which a repeat breach rewrites and a
	// release closes, so an old run keeps the reason it was actually given. It
	// also records the tenancy namespace of the runs that produced the verdicts,
	// which is what decides what a confined reader of the explanation may see.
	//
	// json:"-": it names assertions and values owned by the producer's tenant,
	// so no run endpoint serves it raw. NULL on every run that no hold touched
	// and on a hold-skipped run recorded before the column existed.
	HoldDecision datatypes.JSON `gorm:"type:json" json:"-"`
	Params       datatypes.JSON `gorm:"type:json" json:"params,omitempty"`
	Quarantine   bool           `gorm:"not null;default:false;index" json:"quarantine"`
	// ReplayFingerprint is the scoped, server-derived idempotency fingerprint
	// for quarantined replay creation. It is nullable so ordinary runs do not
	// participate in the unique index.
	ReplayFingerprint *string        `gorm:"type:text;uniqueIndex:idx_job_runs_replay_fingerprint" json:"replay_fingerprint,omitempty"`
	ReplayOverrides   datatypes.JSON `gorm:"type:json" json:"replay_overrides,omitempty"`
	// SchemaGateOverride records an APPROVED tier-3 `override_schema_gate` action
	// for this ONE run (docs/design/agent-in-the-loop.md action catalog). While set,
	// ValidateTaskOutputSchema / ValidateTaskOutputSchemaInstance skip output
	// schema enforcement for the run's tasks and say so in the log.
	//
	// It lives on the run rather than in Params deliberately: run params feed
	// cache identity (HashInput), so stamping the bypass as a param would re-key
	// the DAG and silently change what the run computes. A column is inert to
	// hashing, which is what "bypass the gate, change nothing else" requires. It
	// is never set by a job definition — only by the approval executor.
	SchemaGateOverride bool      `gorm:"not null;default:false" json:"schema_gate_override,omitempty"`
	StartedAt          time.Time `gorm:"not null" json:"started_at"`
	// TimeoutStartedAt anchors metadata.runTimeout for the current execution
	// window. Unlike StartedAt (the historical creation time), an explicit run
	// retry advances this field so the retried work receives a fresh timeout
	// budget without rewriting run history. Existing rows fall back to
	// StartedAt when this nullable migration field is absent.
	TimeoutStartedAt *time.Time `json:"-"`
	// DriverHeartbeatAt is when the process driving this run last proved it was
	// alive (internal/run/run_driver.go). Always UTC: recovery compares it in
	// SQL, which updated_at cannot support because GORM writes that one in the
	// host's zone. NULL on a row from before the column means no heartbeat.
	DriverHeartbeatAt *time.Time `json:"-"`
	CompletedAt       *time.Time `json:"completed_at,omitempty"`
	CreatedAt         time.Time  `gorm:"not null" json:"created_at"`
	UpdatedAt         time.Time  `gorm:"not null" json:"updated_at"`
	Tasks             []*TaskRun `gorm:"foreignKey:JobRunID;constraint:OnDelete:CASCADE" json:"tasks,omitempty"`
	CacheHits         int        `gorm:"-" json:"cache_hits"`
	ExecutedTasks     int        `gorm:"-" json:"executed_tasks"`
	TotalTasks        int        `gorm:"-" json:"total_tasks"`
}

// DescriptorTombstone retains only the identity of an explicitly pruned task run.
type DescriptorTombstone struct {
	JobRunID uuid.UUID `gorm:"type:uuid;primaryKey"`
	JobRun   JobRun    `gorm:"constraint:OnDelete:CASCADE" json:"-"`
	TaskID   uuid.UUID `gorm:"type:uuid;primaryKey"`
	TaskName string    `gorm:"not null"`
	PrunedAt time.Time `gorm:"not null"`
}

type TaskRun struct {
	ID       uuid.UUID  `gorm:"type:uuid;primaryKey" json:"id"`
	JobRunID uuid.UUID  `gorm:"type:uuid;uniqueIndex:idx_taskrun_jobrun_task;index;index:idx_taskrun_terminal_seq,priority:1;not null" json:"job_run_id"`
	JobRun   JobRun     `gorm:"constraint:OnDelete:CASCADE" json:"-"`
	TaskID   uuid.UUID  `gorm:"type:uuid;uniqueIndex:idx_taskrun_jobrun_task;index;not null" json:"task_id"`
	Task     Task       `gorm:"constraint:OnDelete:CASCADE" json:"-"`
	AtomID   uuid.UUID  `gorm:"type:uuid;index;not null" json:"atom_id"`
	Engine   AtomEngine `gorm:"type:text;not null" json:"engine"`
	Image    string     `gorm:"not null" json:"image"`
	Command  string     `gorm:"not null" json:"command"`
	Status   string     `gorm:"type:text;index;index:idx_taskrun_claim_priority,priority:1;not null" json:"status"`
	// GateConfig is frozen at registration. Approval is a substate of pending
	// (local scheduler) or running (leased worker) so cancellation, failover
	// and claim renewal retain their existing ownership predicates.
	GateConfig     datatypes.JSON `gorm:"type:json" json:"-"`
	GateID         *uuid.UUID     `gorm:"type:uuid;index" json:"gate_id,omitempty"`
	GateExpiresAt  *time.Time     `gorm:"index" json:"gate_expires_at,omitempty"`
	GateDecision   string         `gorm:"not null;default:''" json:"gate_decision,omitempty"`
	GateActor      string         `json:"gate_actor,omitempty"`
	GateDecidedAt  *time.Time     `json:"gate_decided_at,omitempty"`
	ClaimedBy      string         `gorm:"type:text;index;index:idx_taskrun_claim_priority,priority:5;not null;default:''" json:"claimed_by"`
	ClaimExpiresAt *time.Time     `gorm:"index" json:"claim_expires_at,omitempty"`
	ClaimAttempt   int            `gorm:"not null;default:0" json:"claim_attempt"`
	// RateLimitRetryAfter keeps over-limit tasks pending without letting worker
	// claims or owner dispatch pick them back up before the current window rolls.
	RateLimitRetryAfter *time.Time        `gorm:"index" json:"rate_limit_retry_after,omitempty"`
	Attempt             int               `gorm:"not null;default:1" json:"attempt"`
	MaxAttempts         int               `gorm:"not null;default:1" json:"max_attempts"`
	Priority            int               `gorm:"not null;default:2;index:idx_taskrun_claim_priority,priority:3,sort:desc" json:"priority"`
	NodeSelector        datatypes.JSONMap `gorm:"type:json" json:"node_selector,omitempty"`
	Hash                string            `gorm:"type:text;index" json:"-"`
	// EffectiveHash is the identity this task presents to its DOWNSTREAM
	// consumers when a value-verified short-circuit was proven (design Component
	// 5 / D2). Nullable: empty means "use Hash" — the common case. When this
	// task re-executed because its OWN identity changed (Hash != a prior run's)
	// but it produced byte-identical output to a prior successful run, this is
	// set to that prior run's identity hash. Downstream PredecessorHashes reads
	// COALESCE(effective_hash, hash), so a downstream task whose only changed
	// input was this step sees an UNCHANGED predecessor and cache-hits — proven,
	// not heuristic. Hash itself is left untouched so this task's own receipt /
	// `caesium why` still reflect its true identity. See
	// cache.EquivalentPriorHash for the proof and its default-to-rerun guards.
	EffectiveHash    string         `gorm:"type:text" json:"-"`
	Result           string         `json:"result,omitempty"`
	Output           datatypes.JSON `gorm:"type:json" json:"output,omitempty"`
	BranchSelections datatypes.JSON `gorm:"type:json" json:"branch_selections,omitempty"`
	Quarantine       bool           `gorm:"not null;default:false;index" json:"quarantine"`
	CacheHit         bool           `gorm:"not null;default:false" json:"cache_hit"`
	CacheEnabled     bool           `gorm:"not null;default:false" json:"-"`
	CacheTTL         time.Duration  `gorm:"not null;default:0" json:"-"`
	CacheVersion     int            `gorm:"not null;default:0" json:"-"`
	// ReplaySafe snapshots the effective job/step replaySafe mark when this
	// task run is materialized. Replay authorization reads this baseline value,
	// not the mutable live job definition.
	ReplaySafe bool `gorm:"not null;default:false" json:"replay_safe"`
	// CachePinDigests snapshots whether image-digest pinning is in effect for
	// this task. Like CacheEnabled/CacheTTL/CacheVersion it is scheduler-set on
	// the row so distributed workers behave identically to local execution
	// without reloading the job definition.
	CachePinDigests bool `gorm:"not null;default:false" json:"-"`
	// CacheDigestTTL snapshots how long a resolved tag->digest mapping may be
	// reused before re-resolution (0 = re-resolve every check). Scheduler-set so
	// distributed workers apply the same freshness window as local execution.
	CacheDigestTTL time.Duration `gorm:"not null;default:0" json:"-"`
	// CacheChain snapshots the resolved cache.chain mode ("transitive" default,
	// or "values"). Scheduler-set beside CachePinDigests so a distributed worker
	// builds the same identity key as local execution without reloading the job
	// definition. Empty means transitive — that is what every row written before
	// this column existed carries, and it is the mode whose hash is unchanged.
	CacheChain string `gorm:"type:text" json:"-"`
	// CacheTTLNever snapshots the literal `cache.ttl: never`, which suppresses
	// the cache entry's expiry entirely (nil ExpiresAt) regardless of any
	// inherited TTL default. It is distinct from CacheTTL == 0, which means "no
	// explicit TTL" and still inherits CAESIUM_CACHE_TTL.
	CacheTTLNever bool `gorm:"not null;default:false" json:"-"`
	// ResolvedImageDigest records the content digest (sha256:...) the image tag
	// resolved to when pinning is on. Nullable: empty/unset when pinning is off
	// or the digest could not be resolved (in which case requested pinning
	// bypasses cache with an execution-specific unresolved identity).
	ResolvedImageDigest string `gorm:"type:text" json:"resolved_image_digest,omitempty"`
	// HashInputBlob is the canonical, secret-redacted, field-by-field JSON
	// decomposition of the HashInput that produced Hash. Nullable: written only
	// when caching is enabled and the hash was computed, left null otherwise.
	// It lets `caesium why` report *which* input changed between two runs
	// instead of only "the hashes differ". Env values are redacted in the blob;
	// see cache.HashInput.CanonicalJSON.
	HashInputBlob    datatypes.JSON `gorm:"type:json" json:"-"`
	CacheOriginRunID *uuid.UUID     `gorm:"type:uuid;index" json:"cache_origin_run_id,omitempty"`
	CacheCreatedAt   *time.Time     `json:"cache_created_at,omitempty"`
	CacheExpiresAt   *time.Time     `gorm:"index" json:"cache_expires_at,omitempty"`
	// OutputSchema snapshots the task's declared runtime output schema onto the task run.
	OutputSchema datatypes.JSON `gorm:"type:json" json:"-"`
	// SchemaValidation snapshots the job's schema validation mode onto the task run.
	SchemaValidation string `gorm:"type:text;not null;default:''" json:"-"`
	// SchemaViolations stores any output schema violations detected at runtime.
	SchemaViolations datatypes.JSON `gorm:"type:json" json:"schema_violations,omitempty"`
	// DataViolations stores any data-assertion violations the post-task
	// evaluator recorded for this instance (run.DataViolation entries — the
	// declared bound, the observed value and the baseline snapshot it was
	// judged against). It is the data-quality parallel of SchemaViolations and,
	// like it, is reset by retryResetColumns so a retried attempt never carries
	// the previous attempt's verdicts. Struct tags are the schema; no migration.
	DataViolations datatypes.JSON `gorm:"type:json" json:"data_violations,omitempty"`
	// DataAssertionResults is what the post-task evaluator decided on EVERY
	// declared check of this instance (run.AssertionResult entries), the ones
	// that held as well as the ones that broke, recorded at evaluation time.
	// Nullable: written only for an instance whose step declares assertions,
	// so a task without a contract, a cache hit and every row recorded before
	// this column existed carry NULL — which reads as "no record", never as
	// "everything passed". Reset by retryResetColumns with data_violations so
	// each attempt owns its own results, and deleted with the row. Not
	// serialised (json:"-"): it is served through its own read, which shapes it
	// for the reader, not by the task payloads and events that embed rows.
	DataAssertionResults datatypes.JSON `gorm:"type:json" json:"-"`
	// ExitCode is the raw process exit code the container/pod reported at task
	// completion. Every engine folds this code into an atom.Result and discards
	// it today; this column preserves it so the incident classifier can map
	// exit-code + log-tail patterns to a failure_class (design Phase 0). Nullable:
	// unset (NULL) when the task never produced an exit code (engine wait error,
	// startup failure before a code was assigned). A value of 0 is a real,
	// captured success code — distinct from NULL "never captured".
	ExitCode *int `gorm:"type:integer" json:"exit_code,omitempty"`
	// Resource observations belong to this task instance's latest attempt.
	// Nil measurements mean unavailable, never an observed zero. StatsSource is
	// empty when collection was disabled, otherwise sampled, oom_inferred or none.
	PeakMemoryBytes     *int64         `gorm:"type:bigint" json:"peak_memory_bytes,omitempty"`
	CPUSeconds          *float64       `json:"cpu_seconds,omitempty"`
	StatsSource         string         `gorm:"not null;default:''" json:"stats_source,omitempty"`
	OOMKnown            bool           `gorm:"not null;default:false" json:"oom_known,omitempty"`
	OOMKilled           bool           `gorm:"not null;default:false" json:"oom_killed,omitempty"`
	AppliedResources    datatypes.JSON `gorm:"type:json" json:"applied_resources,omitempty"`
	EscalationLevel     int            `gorm:"not null;default:0" json:"escalation_level,omitempty"`
	ExecutionDescriptor datatypes.JSON `gorm:"type:json" json:"-"`
	LogText             string         `gorm:"type:text" json:"-"`
	LogTruncated        bool           `gorm:"not null;default:false" json:"-"`
	// LogScrubbed marks output that must be served only from the executor's
	// sanitized snapshot, never from the runtime's raw log stream. It is a
	// property of the frozen task spec and therefore survives attempt retries.
	LogScrubbed bool `gorm:"not null;default:false" json:"-"`
	// LogGeneration is a per-runtime UUID. Sanitized snapshot writes carry it
	// in their ownership predicate so a collector from an invalidated runtime
	// cannot write into a replacement that happens to reuse the same attempt.
	LogGeneration string `gorm:"type:text;not null;default:''" json:"-"`
	Error         string `json:"error,omitempty"`
	RuntimeID     string `json:"runtime_id,omitempty"`
	// ReapedRuntimeID is the runtime id whose Kubernetes pod has already been
	// deleted by recovery. When it equals RuntimeID the reclaim scan skips the
	// row, so a finished attempt's history leaves the candidate set while
	// RuntimeID stays as the record of which pod ran. A later attempt that
	// writes a different RuntimeID no longer matches and is eligible again.
	// Empty on every row written before this column existed, which is what
	// makes those rows candidates exactly once.
	ReapedRuntimeID         string `gorm:"type:text;not null;default:''" json:"-"`
	OutstandingPredecessors int    `gorm:"not null;index:idx_taskrun_claim_priority,priority:2" json:"outstanding_predecessors"`
	// OwnerGeneration is set to the RunLease.Generation of the owning node when
	// run-owner mode is active.  Every coordination write by the owner
	// includes AND (owner_generation = ? OR owner_generation = 0) in its WHERE
	// clause — the OR = 0 keeps legacy rows (and flag-off rows) mutable by any
	// node so the migration path stays gradual.  Defaults to 0.
	OwnerGeneration int64 `gorm:"not null;default:0" json:"owner_generation,omitempty"`
	// TerminalSequence is the per-run monotonic, dense sequence number stamped on
	// a task_runs row when it reaches a terminal status under run-owner mode.  It
	// shares a number space with run_checkpoints.sequence_high so failure
	// recovery can replay "terminal rows since the last checkpoint" in a
	// deterministic order (NOT wall-clock, which is skew-prone).  0 means
	// "never stamped" (non-owner mode, or not yet terminal).  The composite index
	// (job_run_id, terminal_sequence) makes the post-checkpoint tail scan cheap.
	TerminalSequence int64      `gorm:"not null;default:0;index:idx_taskrun_terminal_seq,priority:2" json:"terminal_sequence,omitempty"`
	StartedAt        *time.Time `json:"started_at,omitempty"`
	CompletedAt      *time.Time `json:"completed_at,omitempty"`
	CreatedAt        time.Time  `gorm:"not null;index:idx_taskrun_claim_priority,priority:4,sort:asc" json:"created_at"`
	UpdatedAt        time.Time  `gorm:"not null" json:"updated_at"`

	// PartitionValue is empty for an unfanned task. For a fanned instance it is
	// the partition key (the value injected as CAESIUM_PARTITION).
	PartitionValue string `gorm:"type:text;not null;default:''" json:"partition_value,omitempty"`
	// PartitionRetryPending marks an operator-requested per-partition retry that
	// has not reached a terminal outcome yet. Store.Complete uses this durable
	// provenance marker to distinguish a retry that landed in the local
	// engine's shutdown window from an ordinary never-dispatched fan-out row.
	// It is set only by RetryPartition and cleared by every terminal transition.
	PartitionRetryPending bool `gorm:"not null;default:false" json:"-"`
	// PartitionRetryAbandoned marks an operator-requested per-partition retry
	// that AbandonPartitionRetries resolved as skipped because no replacement
	// engine could dispatch it. Owner recovery uses this durable provenance
	// marker to distinguish an abandoned retry (whose caller finalizes the run
	// with its abandon failure reason) from an ordinary branch or trigger-rule
	// skip on a fanned instance. Set only by AbandonPartitionRetries and cleared
	// by retryResetColumns and ordinary skip writes.
	PartitionRetryAbandoned bool `gorm:"not null;default:false" json:"-"`
	// PartitionIndex is emission order (never topological order). Unfanned and
	// the rewritten template row are 0. Unique with (job_run_id, task_id).
	//
	// The composite index kept its pre-fan-out NAME (idx_taskrun_jobrun_task)
	// while changing shape from a non-unique two-column index to a UNIQUE
	// three-column one. GORM's AutoMigrate matches indexes by name only and
	// leaves an existing one untouched, so these tags alone would give a fresh
	// database the correct index and every existing deployment the old one, with
	// the uniqueness invariant silently unenforced. The explicit migration in
	// pkg/db/migrations.go (MigrateTaskRunUniquePartitionIndex) drops the stale
	// index before AutoMigrate runs. Do not rename or re-shape this index without
	// updating that migration.
	PartitionIndex int `gorm:"not null;default:0;uniqueIndex:idx_taskrun_jobrun_task" json:"partition_index"`
	// PartitionCount is 0 for unfanned tasks and N for every instance of a
	// fanned group.
	PartitionCount int `gorm:"not null;default:0" json:"partition_count"`
	// PartitionFingerprint is the optional per-unit content address
	// (sha256:<64 hex>). Empty when the producer emitted a string-form partition.
	PartitionFingerprint string `gorm:"type:text;not null;default:''" json:"partition_fingerprint,omitempty"`
	// PartitionAttributes is the JSON object of scalar attributes from a
	// structured partition (omit-when-empty).
	PartitionAttributes datatypes.JSON `gorm:"type:json" json:"partition_attributes,omitempty"`
	// PartitionDependsOn is the JSON array of sibling keys this instance waits
	// on. Empty for string-form partitions and for instances with no in-group
	// edges.
	PartitionDependsOn datatypes.JSON `gorm:"type:json" json:"partition_depends_on,omitempty"`
	// Partitions is the normalized emitted list, persisted on the *producer's*
	// row for observability/why/replay. Empty on consumer instances.
	Partitions datatypes.JSON `gorm:"type:json" json:"partitions,omitempty"`
}

const TaskExecutionDescriptorSchemaVersion = 1

// TaskExecutionDescriptor is the immutable, per-TaskRun runtime envelope used
// by quarantined replay. Secret values are never stored; secret refs are
// recorded with provider identity metadata. Large object/reference capture is
// out of scope for descriptor schema v1 and must be added explicitly in a later
// schema version before replay can depend on those refs.
type TaskExecutionDescriptor struct {
	SchemaVersion int       `json:"schemaVersion"`
	CapturedAt    time.Time `json:"capturedAt"`

	Baseline TaskExecutionBaseline `json:"baseline"`
	DAG      TaskExecutionDAG      `json:"dag"`
	Run      TaskExecutionRun      `json:"run"`
	Runtime  TaskExecutionRuntime  `json:"runtime"`
	Timing   TaskExecutionTiming   `json:"timing"`
	Cache    TaskExecutionCache    `json:"cache"`
	Schema   TaskExecutionSchema   `json:"schema"`
	Job      TaskExecutionJob      `json:"job"`

	ContainerSpec  container.Spec            `json:"containerSpec"`
	KubernetesSpec *container.KubernetesSpec `json:"kubernetesSpec,omitempty"`
	SecretRefs     []TaskExecutionSecretRef  `json:"secretRefs,omitempty"`

	// FanOut is present only on a fan-out PRODUCER's descriptor, and only once
	// that producer's execution has determined its partition list. Absent
	// everywhere else, so every descriptor written before this field existed
	// stays byte-identical.
	FanOut *TaskExecutionFanOut `json:"fanOut,omitempty"`
}

// TaskExecutionFanOut is the producer-side fan-out record: the normalized
// partition list one producer emitted, plus the fanned successor steps that
// list expanded.
//
// It exists so quarantined replay can re-materialize a fanned group WITHOUT
// re-running the producer. A group's instance set is a runtime property of the
// producer's output, and replay reconstructs a run from frozen per-TaskRun
// descriptors — so with nothing recorded there, replay had exactly two options,
// both wrong (re-expand from a re-executed producer, which reproduces a
// DIFFERENT run; or resolve one arbitrary sibling), and took the third:
// refusing fanned baselines outright. This field is the recorded list that
// refusal was waiting on.
//
// It duplicates TaskRun.Partitions on purpose. That column is live run state,
// rewritten whenever the producer's row is re-completed; the descriptor is the
// immutable envelope replay is contractually built from, and is the only one of
// the two that travels with a descriptor served standalone over
// /tasks/:task/descriptor.
type TaskExecutionFanOut struct {
	// Partitions is the normalized list (key + fingerprint + dependsOn +
	// scalar attributes), in emission order. Encoded with the struct's own JSON
	// tags rather than pkgtask.EncodePartitions, because this field exists to be
	// read back: the canonical wire form flattens attributes to top-level keys,
	// and unmarshalling that back into a Partition silently drops them (the same
	// asymmetry cache.entryToModel documents).
	Partitions []pkgtask.Partition `json:"partitions,omitempty"`
	// PartitionsRecorded distinguishes "this producer ran and determined an
	// EMPTY list" from "no list was ever recorded here" — a descriptor written
	// before this field existed, or a task that is not a producer at all. A nil
	// slice cannot carry that distinction through JSON (omitempty erases the
	// difference between nil and []), and replay must fail closed on the second
	// case while accepting the first, so the discriminator is explicit.
	PartitionsRecorded bool `json:"partitionsRecorded,omitempty"`
	// Groups names the fanned successor steps this producer expanded, by catalog
	// task id. It is what lets replay attribute a group of N instance rows back
	// to the one producer whose list it must re-expand from, without re-deriving
	// fanOut.from against a job definition that may have changed since.
	Groups []TaskExecutionFanOutGroup `json:"groups,omitempty"`
}

// TaskExecutionFanOutGroup is one fanned successor step a producer expanded.
type TaskExecutionFanOutGroup struct {
	TaskID   uuid.UUID `json:"taskId"`
	TaskName string    `json:"taskName,omitempty"`
	// Skipped records that the group resolved as skipped instead of expanding,
	// which is what `onEmpty: skip` does for an empty partition list.
	Skipped bool `json:"skipped,omitempty"`
}

type TaskExecutionBaseline struct {
	Namespace           string    `json:"namespace,omitempty"`
	JobID               uuid.UUID `json:"jobId"`
	JobAlias            string    `json:"jobAlias"`
	TaskID              uuid.UUID `json:"taskId"`
	TaskName            string    `json:"taskName"`
	AtomID              uuid.UUID `json:"atomId"`
	BaselineRunID       uuid.UUID `json:"baselineRunId"`
	TriggerID           uuid.UUID `json:"triggerId,omitempty"`
	TriggerType         string    `json:"triggerType,omitempty"`
	TriggerAlias        string    `json:"triggerAlias,omitempty"`
	ReplaySafe          bool      `json:"replaySafe"`
	Quarantine          bool      `json:"quarantine"`
	ComputedHash        string    `json:"computedHash,omitempty"`
	EffectiveHash       string    `json:"effectiveHash,omitempty"`
	HashInputBlobStored bool      `json:"hashInputBlobStored,omitempty"`
}

type TaskExecutionDAG struct {
	MatchFrom                  string                          `json:"matchFrom,omitempty"`
	Predecessors               []TaskExecutionEdgeRef          `json:"predecessors,omitempty"`
	Successors                 []TaskExecutionEdgeRef          `json:"successors,omitempty"`
	TriggerRule                string                          `json:"triggerRule,omitempty"`
	BranchBehavior             string                          `json:"branchBehavior,omitempty"`
	EdgeMode                   string                          `json:"edgeMode,omitempty"`
	TaskPosition               int                             `json:"taskPosition"`
	OutstandingPredecessors    int                             `json:"outstandingPredecessors"`
	PredecessorOutputs         map[uuid.UUID]map[string]string `json:"predecessorOutputs,omitempty"`
	PredecessorEffectiveHashes map[uuid.UUID]string            `json:"predecessorEffectiveHashes,omitempty"`
}

type TaskExecutionEdgeRef struct {
	TaskID   uuid.UUID `json:"taskId"`
	TaskName string    `json:"taskName,omitempty"`
}

type TaskExecutionRun struct {
	Params map[string]string `json:"params,omitempty"`
	// Nil denotes a legacy or incomplete freeze and requires conservative checks.
	ImageIdentityChecksRequired *bool `json:"imageIdentityChecksRequired,omitempty"`
}

type TaskExecutionRuntime struct {
	Engine              AtomEngine `json:"engine"`
	Image               string     `json:"image"`
	ResolvedImageDigest string     `json:"resolvedImageDigest,omitempty"`
	// ParamEnvInterpolation records whether ${CAESIUM_PARAM_*} references in
	// ContainerSpec.Env were expanded for this execution. It is an additive
	// schema-v1 capability bit: descriptors captured before interpolation was
	// introduced omit it and therefore retain their historical literal-env
	// semantics during replay and reproduce.
	ParamEnvInterpolation bool              `json:"paramEnvInterpolation,omitempty"`
	Command               []string          `json:"command,omitempty"`
	CommandRaw            string            `json:"commandRaw,omitempty"`
	WorkDir               string            `json:"workdir,omitempty"`
	TaskType              string            `json:"taskType,omitempty"`
	NodeSelector          map[string]string `json:"nodeSelector,omitempty"`
	RetryCount            int               `json:"retryCount"`
	RetryDelay            time.Duration     `json:"retryDelay"`
	RetryBackoff          bool              `json:"retryBackoff"`
	// KubernetesTarget is the run namespace's Kubernetes mapping the execution
	// resolved before its cache identity (identity-and-access §10.1): the pod
	// namespace and default service account, which also set where relative
	// secret://k8s references read. Absent without a mapping, so unmapped
	// descriptors are unchanged; a replay compares it with the current mapping.
	KubernetesTarget *atom.KubeTarget `json:"kubernetesTarget,omitempty"`
}

type TaskExecutionTiming struct {
	TaskTimeout time.Duration `json:"taskTimeout"`
	RunTimeout  time.Duration `json:"runTimeout"`
}

type TaskExecutionCache struct {
	Enabled    bool          `json:"enabled"`
	TTL        time.Duration `json:"ttl"`
	Version    int           `json:"version"`
	PinDigests bool          `json:"pinDigests"`
	DigestTTL  time.Duration `json:"digestTTL"`
	// Chain is the resolved cache.chain mode. Recorded on the descriptor so
	// replay and reproduce rebuild the SAME key: without it a values-mode step
	// replayed from its descriptor would fold predecessor hashes back in and
	// miss on every entry it should have hit. Omitempty keeps descriptors
	// written before this field byte-identical.
	Chain string `json:"chain,omitempty"`
	// TTLNever is the resolved `cache.ttl: never`, carried for the same reason.
	TTLNever            bool   `json:"ttlNever,omitempty"`
	ComputedHash        string `json:"computedHash,omitempty"`
	EffectiveHash       string `json:"effectiveHash,omitempty"`
	HashInputBlobStored bool   `json:"hashInputBlobStored,omitempty"`
}

type TaskExecutionSchema struct {
	InputSchema  datatypes.JSON `json:"inputSchema,omitempty"`
	OutputSchema datatypes.JSON `json:"outputSchema,omitempty"`
	// ValidationMode fully determines violation behavior in descriptor schema v1.
	ValidationMode string `json:"validationMode,omitempty"`
}

type TaskExecutionJob struct {
	MaxParallelTasks int               `json:"maxParallelTasks"`
	Labels           map[string]string `json:"labels,omitempty"`
	Annotations      map[string]string `json:"annotations,omitempty"`
	SLA              datatypes.JSON    `json:"sla,omitempty"`
	CacheDefaults    datatypes.JSON    `json:"cacheDefaults,omitempty"`
	TriggerConfig    datatypes.JSONMap `json:"triggerConfig,omitempty"`
}

type TaskExecutionSecretRef struct {
	Ref                string            `json:"ref"`
	EnvKey             string            `json:"envKey,omitempty"`
	Provider           string            `json:"provider,omitempty"`
	Identity           datatypes.JSONMap `json:"identity,omitempty"`
	Verifiable         bool              `json:"verifiable"`
	UnverifiableReason string            `json:"unverifiableReason,omitempty"`
	IdentityCapturedAt *time.Time        `json:"identityCapturedAt,omitempty"`
}

// TaskCache stores cached task results keyed by identity hash.
type TaskCache struct {
	Hash             string         `gorm:"primaryKey;type:text"`
	JobID            uuid.UUID      `gorm:"type:uuid;not null;index:idx_task_cache_job"`
	TaskName         string         `gorm:"type:text;not null"`
	Result           string         `gorm:"type:text;not null"`
	Output           datatypes.JSON `gorm:"type:json"`
	BranchSelections datatypes.JSON `gorm:"type:json"`
	RunID            uuid.UUID      `gorm:"type:uuid;not null"`
	TaskRunID        uuid.UUID      `gorm:"type:uuid;not null"`
	// ResolvedImageDigest records the content digest folded into Hash when the
	// originating task ran with digest pinning on. Nullable: empty when pinning
	// was off. Stored so a cache hit can attest which image content it covers.
	ResolvedImageDigest string `gorm:"type:text"`
	// HashInputBlob is the canonical, secret-redacted decomposition of the
	// HashInput that produced Hash, mirrored from the originating TaskRun so a
	// cache *hit* can also be explained field-by-field. Nullable.
	HashInputBlob datatypes.JSON `gorm:"type:json"`
	// Partitions is the normalized partition list a fan-out PRODUCER emitted,
	// mirrored from its TaskRun so a cache hit on the producer can still expand
	// the downstream group. Without it a warm run replays the producer's result
	// but has nothing to fan out from, and the group collapses to its single
	// template row. Nullable: unset for every non-producer task and for every
	// entry written before this column existed — cache.Entry's entryToModel
	// writes a literal "[]" (not NULL/unset) whenever the ORIGINATING run
	// determined its producer's list, even when that list came out empty
	// (pkg/task/partition.go's partitionAccumulator.finish returns a non-nil
	// []Partition{} for an explicit `##caesium::partitions []`, the documented
	// way to declare zero work). So an unset column distinguishes "no list was
	// ever recorded" from a written "[]" ("recorded, and it was empty") once
	// read back into cache.Entry.Partitions (nil vs a non-nil empty slice,
	// respectively) — the state run.Store.HasFanOutSuccessor's cache-hit gate
	// depends on to tell a legacy entry apart from a legitimately empty one.
	Partitions datatypes.JSON `gorm:"type:json"`
	CreatedAt  time.Time
	ExpiresAt  *time.Time `gorm:"index:idx_task_cache_expires"`
}
