package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/caesium-cloud/caesium/pkg/env"
	"github.com/caesium-cloud/caesium/pkg/jobdef"
	"github.com/caesium-cloud/caesium/pkg/log"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

const (
	// DefaultHoldParkForceStartBuffer is the safety margin subtracted alongside
	// the job's historical p95 duration when deriving forceStartAt for a
	// hold-parked run (deadline - p95 - buffer).
	DefaultHoldParkForceStartBuffer = 10 * time.Minute

	// DefaultHoldParkP95Samples is the default number of recent succeeded,
	// non-quarantined runs sampled when estimating p95 duration.
	DefaultHoldParkP95Samples = 20

	// StartQueueReasonDatasetHold is the reason reported on a queued
	// StartResult when metadata.onUpstreamHold: park parked the start in
	// run_queue. It equals the run_queue row's held_reason.
	StartQueueReasonDatasetHold = models.RunQueueHeldReasonDatasetHold
)

var (
	// ErrRunParkedByHold is returned when a job declaring
	// metadata.onUpstreamHold: park is triggered while a consumed dataset is
	// held. It wraps ErrRunQueued so every existing caller that treats queued
	// starts as accepted-and-deferred continues to work unchanged.
	ErrRunParkedByHold = fmt.Errorf("%w: parked by an active upstream dataset hold", ErrRunQueued)

	// ErrRunStillHeldUpstream is returned internally when a queued/parked run
	// attempts promotion (without forceStart) and finds an active dataset hold
	// inside the admission transaction. The drainer keeps the row parked rather
	// than skipping or duplicating it.
	ErrRunStillHeldUpstream = errors.New("run: a consumed dataset is still held")
)

// HoldParkForceStartBuffer returns the configured safety margin for hold-park
// SLA force-starts, falling back to DefaultHoldParkForceStartBuffer when unset
// or negative. Note that a zero value configured explicitly in tests via struct
// config is honoured by HoldDrainer; here <= 0 falls back to the default.
func HoldParkForceStartBuffer() time.Duration {
	if buf := env.Variables().HoldParkForceStartBuffer; buf > 0 {
		return buf
	}
	return DefaultHoldParkForceStartBuffer
}

// HoldParkP95Samples returns the configured sample count for the hold-park p95
// duration estimator, falling back to DefaultHoldParkP95Samples when <= 0.
func HoldParkP95Samples() int {
	if n := env.Variables().HoldParkP95Samples; n > 0 {
		return n
	}
	return DefaultHoldParkP95Samples
}

// ResolveNextSLADeadline parses a job's persisted metadata.sla JSON and returns
// the next UTC wall-clock completion deadline strictly after now (derived from
// completedBy in "HH:MM" UTC). Returns nil when no completedBy SLA is set or
// when the value cannot be parsed.
func ResolveNextSLADeadline(raw datatypes.JSON, now time.Time) *time.Time {
	if len(raw) == 0 {
		return nil
	}
	var cfg jobdef.SLAConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil
	}
	completedBy := strings.TrimSpace(cfg.CompletedBy)
	if completedBy == "" {
		return nil
	}
	hour, min, ok := parseHHMM(completedBy)
	if !ok {
		return nil
	}
	ref := now.UTC()
	y, m, d := ref.Date()
	deadline := time.Date(y, m, d, hour, min, 0, 0, time.UTC)
	if !deadline.After(ref) {
		deadline = deadline.Add(24 * time.Hour)
	}
	return &deadline
}

func parseHHMM(hhmm string) (int, int, bool) {
	hourStr, minStr, ok := strings.Cut(hhmm, ":")
	if !ok || strings.Contains(minStr, ":") {
		return 0, 0, false
	}
	hour, err := strconv.Atoi(strings.TrimSpace(hourStr))
	if err != nil || hour < 0 || hour > 23 {
		return 0, 0, false
	}
	min, err := strconv.Atoi(strings.TrimSpace(minStr))
	if err != nil || min < 0 || min > 59 {
		return 0, 0, false
	}
	return hour, min, true
}

// ComputeHoldParkForceStart returns the latest safe start instant for a
// hold-parked run: deadline - p95 - buffer. Negative p95 or buffer values are
// clamped to zero.
func ComputeHoldParkForceStart(deadline time.Time, p95, buffer time.Duration) time.Time {
	if p95 < 0 {
		p95 = 0
	}
	if buffer < 0 {
		buffer = 0
	}
	return deadline.UTC().Add(-p95 - buffer)
}

// JobDurationP95Tx computes the 95th-percentile run duration of jobID over its
// last maxSamples succeeded, non-quarantined runs inside tx.
//
// Cold start: when no completed succeeded runs exist yet, fallbackTimeout (the
// job's metadata.runTimeout, when > 0) is returned as a conservative upper
// bound; otherwise 0 is returned so force-start falls back to deadline - buffer.
func JobDurationP95Tx(tx *gorm.DB, jobID uuid.UUID, fallbackTimeout time.Duration, maxSamples int) (time.Duration, error) {
	if tx == nil {
		return 0, errors.New("run: duration p95 requires a database connection")
	}
	if maxSamples <= 0 {
		maxSamples = DefaultHoldParkP95Samples
	}
	var rows []struct {
		StartedAt   time.Time
		CompletedAt *time.Time
	}
	if err := tx.Model(&models.JobRun{}).
		Select("started_at, completed_at").
		Where("job_id = ? AND status = ? AND quarantine = ? AND completed_at IS NOT NULL",
			jobID, string(StatusSucceeded), false).
		Order("completed_at DESC").
		Limit(maxSamples).
		Find(&rows).Error; err != nil {
		return 0, err
	}
	if len(rows) == 0 {
		if fallbackTimeout > 0 {
			return fallbackTimeout, nil
		}
		return 0, nil
	}
	seconds := make([]float64, 0, len(rows))
	for _, row := range rows {
		if row.CompletedAt == nil {
			continue
		}
		d := row.CompletedAt.Sub(row.StartedAt).Seconds()
		if d < 0 {
			d = 0
		}
		seconds = append(seconds, d)
	}
	if len(seconds) == 0 {
		if fallbackTimeout > 0 {
			return fallbackTimeout, nil
		}
		return 0, nil
	}
	sort.Float64s(seconds)
	p95Sec := percentile(seconds, 0.95)
	return time.Duration(p95Sec * float64(time.Second)), nil
}

// JobDurationP95 computes the 95th-percentile run duration for jobID.
func (s *Store) JobDurationP95(ctx context.Context, jobID uuid.UUID, fallbackTimeout time.Duration, maxSamples int) (time.Duration, error) {
	if s == nil || s.db == nil {
		return 0, errors.New("run: duration p95 requires a store")
	}
	return JobDurationP95Tx(s.db.WithContext(ctx), jobID, fallbackTimeout, maxSamples)
}

// HasHoldParkedRuns reports whether run_queue holds any row parked by an
// upstream dataset hold. Checked once at startup when CAESIUM_DATA_ASSERTIONS_ENABLED
// is off so previously parked runs are never stranded across a config toggle.
func (s *Store) HasHoldParkedRuns(ctx context.Context) (bool, error) {
	var ids []uuid.UUID
	if err := s.db.WithContext(ctx).Model(&models.RunQueue{}).
		Where("held_reason = ?", models.RunQueueHeldReasonDatasetHold).
		Limit(1).
		Pluck("id", &ids).Error; err != nil {
		return false, err
	}
	return len(ids) > 0, nil
}

// ActiveHoldsForJob returns every active DatasetHold on a dataset declared
// under jobID's datasets.consumes, oldest first. Returns nil when the data
// circuit breaker is disabled so leftover parked rows can drain.
func (s *Store) ActiveHoldsForJob(ctx context.Context, jobID uuid.UUID) ([]models.DatasetHold, error) {
	if !DataAssertionsEnabled() {
		return nil, nil
	}
	return activeHoldsForConsumerTx(s.db.WithContext(ctx), jobID)
}

// ClaimHoldParkedRun atomically claims one specific unclaimed hold-parked
// run_queue row for the leader-gated hold-release drainer. Returns (nil, nil)
// when the row is already claimed, deleted, or not hold-parked.
func (s *Store) ClaimHoldParkedRun(ctx context.Context, queueID uuid.UUID, claimedBy string, now time.Time) (*models.RunQueue, error) {
	claimedBy = strings.TrimSpace(claimedBy)
	if claimedBy == "" {
		claimedBy = uuid.NewString()
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	result := s.db.WithContext(ctx).
		Model(&models.RunQueue{}).
		Where("id = ? AND claimed_by = '' AND held_reason = ?", queueID, models.RunQueueHeldReasonDatasetHold).
		Updates(map[string]any{
			"claimed_by": claimedBy,
			"claimed_at": now,
		})
	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected == 0 {
		return nil, nil
	}
	var queued models.RunQueue
	if err := s.db.WithContext(ctx).
		Where("id = ? AND claimed_by = ?", queueID, claimedBy).
		Take(&queued).Error; err != nil {
		return nil, err
	}
	if err := s.observeRunQueueDepth(queued.JobID); err != nil {
		log.Warn("run queue: failed to observe depth after hold claim", "job_id", queued.JobID, "error", err)
	}
	return &queued, nil
}

// StartHoldParkedRun promotes a claimed hold-parked run_queue row through the
// store's admission transaction.
//
// When forceStart is false (normal release-drain), admission re-verifies inside
// the transaction that no consumed dataset is still held; if a hold reopened in
// the meantime, it returns ErrRunStillHeldUpstream without consuming the row.
// When forceStart is true (SLA deadline force-start), admission proceeds past
// active holds and records HoldDispositionForced on the created run's
// HoldDecision so `caesium why` explains why the run ran on held data.
func (s *Store) StartHoldParkedRun(ctx context.Context, queued *models.RunQueue, forceStart bool) (*JobRun, error) {
	if queued == nil {
		return nil, errors.New("run: hold-parked run is nil")
	}
	started, err := s.startRun(startRunRequest{
		ctx:                ctx,
		jobID:              queued.JobID,
		params:             decodeRunParams(queued.Params),
		priorityOverride:   PriorityLabel(queued.Priority),
		fromQueue:          true,
		queueID:            &queued.ID,
		queueClaim:         queued.ClaimedBy,
		queuedNamespace:    queued.Namespace,
		queueHeldReason:    models.RunQueueHeldReasonDatasetHold,
		forceStartOnHold:   forceStart,
		queuedSLADeadline:  queued.SLADeadline,
		queuedForceStartAt: queued.ForceStartAt,
	})
	_, committed := CommittedRunID(err)
	if (err == nil && started != nil) || committed || errors.Is(err, ErrRunSkipped) {
		s.observeQueuedRunRemoved(queued, true)
	}
	return started, err
}

// UpdateHoldParkForceStart persists a recomputed force_start_at timestamp on an
// unclaimed hold-parked row so queue inspection reflects the latest p95 estimate.
func (s *Store) UpdateHoldParkForceStart(ctx context.Context, queueID uuid.UUID, forceStartAt time.Time) error {
	ts := forceStartAt.UTC()
	return s.db.WithContext(ctx).
		Model(&models.RunQueue{}).
		Where("id = ? AND claimed_by = '' AND held_reason = ?", queueID, models.RunQueueHeldReasonDatasetHold).
		Update("force_start_at", ts).Error
}

// ReleaseQueuedRunParkedByHold releases a concurrency- or quota-queued row
// whose promotion met an active dataset hold on a job declaring
// metadata.onUpstreamHold: park, transitioning it to held_reason=dataset_hold
// with its SLA deadline and force-start metadata so the leader-gated
// hold-release drainer owns it from here on.
func (s *Store) ReleaseQueuedRunParkedByHold(ctx context.Context, queued *models.RunQueue, claimedBy string, now time.Time) (bool, error) {
	if queued == nil {
		return false, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	var job models.Job
	var slaDeadline, forceStartAt *time.Time
	if err := s.db.WithContext(ctx).Select("sla", "run_timeout").First(&job, "id = ?", queued.JobID).Error; err == nil {
		slaDeadline = ResolveNextSLADeadline(job.SLA, now)
		if slaDeadline != nil {
			p95, p95Err := JobDurationP95Tx(s.db.WithContext(ctx), queued.JobID, job.RunTimeout, HoldParkP95Samples())
			if p95Err != nil {
				log.Warn("hold park: failed to compute p95 while transitioning queued run; falling back to buffer",
					"job_id", queued.JobID, "queue_id", queued.ID, "error", p95Err)
			}
			forceAt := ComputeHoldParkForceStart(*slaDeadline, p95, HoldParkForceStartBuffer())
			forceStartAt = &forceAt
		}
	}
	updates := map[string]any{
		"claimed_by":     "",
		"claimed_at":     nil,
		"held_reason":    models.RunQueueHeldReasonDatasetHold,
		"sla_deadline":   slaDeadline,
		"force_start_at": forceStartAt,
	}
	result := s.db.WithContext(ctx).
		Model(&models.RunQueue{}).
		Where("id = ? AND claimed_by = ?", queued.ID, claimedBy).
		Updates(updates)
	if result.Error != nil {
		return false, result.Error
	}
	if err := s.observeRunQueueDepth(queued.JobID); err != nil {
		log.Warn("run queue: failed to observe depth after hold park release", "job_id", queued.JobID, "error", err)
	}
	return result.RowsAffected > 0, nil
}

// enqueueHoldParkedRunTx inserts a durable dataset_hold row in run_queue with
// its frozen SLA deadline and initial force-start timestamp, enforcing maxDepth
// independently of ordinary concurrency-queued rows.
func (s *Store) enqueueHoldParkedRunTx(
	tx *gorm.DB,
	jobID uuid.UUID,
	namespace string,
	params datatypes.JSON,
	priority, maxDepth int,
	slaDeadline, forceStartAt *time.Time,
) (uuid.UUID, error) {
	if priority <= 0 {
		priority = PriorityNormalValue
	}
	if maxDepth <= 0 {
		maxDepth = 100
	}
	now := time.Now().UTC()
	owner := models.NamespaceOrDefault(strings.TrimSpace(namespace))
	heldReason := models.RunQueueHeldReasonDatasetHold
	row := &models.RunQueue{
		ID:           uuid.New(),
		JobID:        jobID,
		Params:       append(datatypes.JSON(nil), params...),
		Priority:     priority,
		ClaimedBy:    "",
		CreatedAt:    now,
		Namespace:    &owner,
		HeldReason:   &heldReason,
		SLADeadline:  slaDeadline,
		ForceStartAt: forceStartAt,
	}
	if err := tx.Create(row).Error; err != nil {
		return uuid.Nil, err
	}
	var depth int64
	if err := tx.Model(&models.RunQueue{}).
		Where("job_id = ? AND claimed_by = '' AND held_reason = ?", jobID, models.RunQueueHeldReasonDatasetHold).
		Count(&depth).Error; err != nil {
		return uuid.Nil, err
	}
	if overflow := int(depth) - maxDepth; overflow > 0 {
		if err := tx.Exec(`
DELETE FROM run_queue
WHERE id IN (
	SELECT id
	FROM run_queue
	WHERE job_id = ? AND claimed_by = '' AND held_reason = ?
	ORDER BY created_at ASC
	LIMIT ?
)
AND claimed_by = '' AND held_reason = ?`, jobID, models.RunQueueHeldReasonDatasetHold, overflow, models.RunQueueHeldReasonDatasetHold).Error; err != nil {
			return uuid.Nil, err
		}
	}
	return row.ID, nil
}
