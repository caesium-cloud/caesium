package models

import (
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
)

// Claim states of a queued run, as reported by the queue view.
//
// A queued run is claimed by exactly one dequeuer at a time, and that claim is
// a LEASE: the dequeuer stamps `claimed_by`/`claimed_at`, then starts or
// releases the row within the same drain. A claim still standing after the
// lease expires means its claimer died mid-drain, and the leader's reaper will
// release the row on its next pass — until then the row is stuck, so the queue
// view says so instead of hiding it.
const (
	// RunQueueClaimStatePending is an unclaimed row: it is genuinely waiting
	// for a run slot.
	RunQueueClaimStatePending = "pending"
	// RunQueueClaimStateClaimed is a live claim — a dequeuer is starting the
	// row right now. Normally a sub-second state.
	RunQueueClaimStateClaimed = "claimed"
	// RunQueueClaimStateStale is a claim past its lease: nobody is working the
	// row, and it waits for the reaper rather than for capacity.
	RunQueueClaimStateStale = "stale"
)

// DefaultRunQueueClaimStaleAfter is the claim lease used when
// CAESIUM_RUN_QUEUE_CLAIM_STALE_AFTER is unset or non-positive. The reaper and
// the queue view share it so a row can never be stale to one and live to the
// other.
const DefaultRunQueueClaimStaleAfter = 2 * time.Minute

// RunQueueStaleCutoff is the instant before which a claim counts as expired.
func RunQueueStaleCutoff(now time.Time, staleAfter time.Duration) time.Time {
	if staleAfter <= 0 {
		staleAfter = DefaultRunQueueClaimStaleAfter
	}
	return now.UTC().Add(-staleAfter)
}

// RunQueueHeldReasonNamespaceQuota is the held_reason of a queued run that
// waits on its namespace's quotas.maxConcurrentRuns (identity-and-access D1).
// A row the job's own concurrency policy queued carries no reason (NULL).
const RunQueueHeldReasonNamespaceQuota = "namespace_quota"

// RunQueueHeldReasonDatasetHold is the held_reason of a queued run parked by
// the data circuit breaker (metadata.onUpstreamHold: park). These rows are
// owned by the leader-gated hold-release drainer rather than the concurrency
// dequeuer: they drain when all blocking dataset holds release, or force-start
// near the job's SLA deadline (deadline - p95 - buffer).
const RunQueueHeldReasonDatasetHold = "dataset_hold"

func (RunQueue) TableName() string { return "run_queue" }

type RunQueue struct {
	ID        uuid.UUID      `gorm:"type:uuid;primaryKey" json:"id"`
	JobID     uuid.UUID      `gorm:"type:uuid;not null;index:idx_run_queue_job_priority_created,priority:1" json:"job_id"`
	Job       Job            `gorm:"constraint:OnDelete:CASCADE" json:"-"`
	Params    datatypes.JSON `gorm:"type:json" json:"params,omitempty"`
	Priority  int            `gorm:"not null;default:2;index:idx_run_queue_job_priority_created,priority:2,sort:desc" json:"priority"`
	ClaimedBy string         `gorm:"type:text;not null;default:'';index" json:"claimed_by"`
	ClaimedAt *time.Time     `gorm:"index" json:"claimed_at,omitempty"`
	CreatedAt time.Time      `gorm:"not null;index:idx_run_queue_job_priority_created,priority:3,sort:asc" json:"created_at"`
	// Namespace is the namespace admission froze when the row was enqueued:
	// the request belongs to that namespace's owner. A row is never promoted
	// into a different namespace after its job moved, and confined readers see
	// only rows of namespaces they may read. NULL on rows queued before the
	// column existed. Nullable with no default tag on purpose (dqlite
	// AutoMigrate; see the identity-and-access plan's W2/W3 records).
	Namespace *string `gorm:"type:text" json:"namespace,omitempty"`
	// HeldReason says why the row waits beyond the job's own policy:
	// RunQueueHeldReasonNamespaceQuota, RunQueueHeldReasonDatasetHold, or NULL.
	// Indexed for the quota-only dequeuer, the hold-release drainer, and the
	// server's startup checks for leftover held rows.
	HeldReason *string `gorm:"type:text;index" json:"held_reason,omitempty"`
	// SLADeadline is the resolved UTC completion deadline (from
	// metadata.sla.completedBy) frozen when a run was parked by an upstream
	// dataset hold. NULL when the job declares no completedBy SLA or on
	// non-hold queue rows. Nullable with no default tag (dqlite AutoMigrate).
	SLADeadline *time.Time `gorm:"index" json:"sla_deadline,omitempty"`
	// ForceStartAt is the latest safe start instant (SLADeadline - p95 - buffer)
	// derived for a hold-parked row. Recomputed from live p95 history by the
	// hold-release drainer; once now >= ForceStartAt the leader force-starts the
	// run even if upstream holds remain active. Nullable with no default tag.
	ForceStartAt *time.Time `gorm:"index" json:"force_start_at,omitempty"`
}

// IsQuotaHeld reports whether the row waits on its namespace's run quota.
func (r RunQueue) IsQuotaHeld() bool {
	return r.HeldReason != nil && *r.HeldReason == RunQueueHeldReasonNamespaceQuota
}

// IsDatasetHoldParked reports whether the row was parked by an upstream
// dataset hold (metadata.onUpstreamHold: park).
func (r RunQueue) IsDatasetHoldParked() bool {
	return r.HeldReason != nil && *r.HeldReason == RunQueueHeldReasonDatasetHold
}

// ClaimState classifies the row's claim against staleCutoff, which callers get
// from RunQueueStaleCutoff. The predicate is character-for-character the
// reaper's own (`claimed_at IS NULL OR claimed_at < cutoff`), so the view and
// the reaper cannot disagree about which rows are stuck.
func (r RunQueue) ClaimState(staleCutoff time.Time) string {
	if strings.TrimSpace(r.ClaimedBy) == "" {
		return RunQueueClaimStatePending
	}
	if r.ClaimedAt == nil || r.ClaimedAt.Before(staleCutoff) {
		return RunQueueClaimStateStale
	}
	return RunQueueClaimStateClaimed
}
