package runqueue

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/caesium-cloud/caesium/internal/callback"
	"github.com/caesium-cloud/caesium/internal/event"
	jobexec "github.com/caesium-cloud/caesium/internal/job"
	"github.com/caesium-cloud/caesium/internal/metrics"
	"github.com/caesium-cloud/caesium/internal/models"
	runstorage "github.com/caesium-cloud/caesium/internal/run"
	jobdefschema "github.com/caesium-cloud/caesium/pkg/jobdef"
	"github.com/caesium-cloud/caesium/pkg/log"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	holdDrainOutcomeReleased     = "released"
	holdDrainOutcomeForceStarted = "force_started"
)

// HoldDrainerConfig configures the leader-gated release-drain loop for
// run_queue rows parked by metadata.onUpstreamHold: park.
type HoldDrainerConfig struct {
	DB                  *gorm.DB
	Store               *runstorage.Store
	Bus                 event.Bus
	NodeID              string
	Interval            time.Duration
	StaleClaimThreshold time.Duration
	// ForceStartBuffer is the safety margin subtracted alongside p95 when
	// evaluating forceAt = deadline - p95 - buffer. Zero uses
	// runstorage.HoldParkForceStartBuffer() (default 10m).
	ForceStartBuffer time.Duration
	// P95Samples bounds how many recent succeeded non-quarantined runs feed
	// the p95 duration estimate. Zero uses runstorage.HoldParkP95Samples()
	// (default 20).
	P95Samples  int
	LeaderCheck LeaderCheck
	LaunchRun   LaunchFunc
	// DispatchRunCallbacks dispatches completion callbacks for a promoted run
	// this drainer had to finalize itself (nil: callback.Default().Dispatch).
	DispatchRunCallbacks func(ctx context.Context, jobID, runID uuid.UUID, runErr error) error
	// Now overrides the wall clock for deterministic unit tests (nil: time.Now).
	Now func() time.Time
}

// HoldDrainer owns the leader-gated release-drain path for run_queue rows
// parked by the data circuit breaker (held_reason = 'dataset_hold').
//
// It runs independently of the concurrency-driven Dequeuer and of the
// CAESIUM_RUN_QUEUE_ENABLED / CAESIUM_RUN_QUEUE_DEQUEUER_ENABLED flags: a job
// declaring metadata.onUpstreamHold: park does not need a concurrency policy to
// park and drain. Each tick (and reactively on dataset_released bus events),
// the leader reclaims stale dataset_hold claims and promotes any parked row
// whose blocking upstream holds have cleared OR whose SLA force-start time
// (deadline - p95 - buffer) has arrived.
type HoldDrainer struct {
	db                  *gorm.DB
	store               *runstorage.Store
	bus                 event.Bus
	nodeID              string
	interval            time.Duration
	staleClaimThreshold time.Duration
	forceStartBuffer    time.Duration
	p95Samples          int
	leaderCheck         LeaderCheck
	launchRun           LaunchFunc
	dispatchCallbacks   func(ctx context.Context, jobID, runID uuid.UUID, runErr error) error
	now                 func() time.Time
}

// NewHoldDrainer builds a leader-gated HoldDrainer from cfg.
func NewHoldDrainer(cfg HoldDrainerConfig) *HoldDrainer {
	if cfg.DB == nil {
		panic("hold drainer requires database connection")
	}
	store := cfg.Store
	if store == nil {
		store = runstorage.NewStore(cfg.DB)
	}
	nodeID := strings.TrimSpace(cfg.NodeID)
	if nodeID == "" {
		nodeID = "hold-drainer"
	}
	interval := cfg.Interval
	if interval <= 0 {
		interval = time.Second
	}
	staleClaimThreshold := cfg.StaleClaimThreshold
	if staleClaimThreshold <= 0 {
		staleClaimThreshold = models.DefaultRunQueueClaimStaleAfter
	}
	forceStartBuffer := cfg.ForceStartBuffer
	if forceStartBuffer <= 0 {
		forceStartBuffer = runstorage.HoldParkForceStartBuffer()
	}
	p95Samples := cfg.P95Samples
	if p95Samples <= 0 {
		p95Samples = runstorage.HoldParkP95Samples()
	}
	dispatchCallbacks := cfg.DispatchRunCallbacks
	if dispatchCallbacks == nil {
		dispatchCallbacks = func(ctx context.Context, jobID, runID uuid.UUID, runErr error) error {
			return callback.Default().Dispatch(ctx, jobID, runID, runErr)
		}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &HoldDrainer{
		db:                  cfg.DB,
		store:               store,
		bus:                 cfg.Bus,
		nodeID:              nodeID,
		interval:            interval,
		staleClaimThreshold: staleClaimThreshold,
		forceStartBuffer:    forceStartBuffer,
		p95Samples:          p95Samples,
		leaderCheck:         cfg.LeaderCheck,
		launchRun:           cfg.LaunchRun,
		dispatchCallbacks:   dispatchCallbacks,
		now:                 nowFn,
	}
}

// Run executes the hold-release drain loop until ctx is cancelled. When a bus
// is configured, dataset_released events trigger an immediate drain pass in
// addition to the periodic ticker (which handles SLA deadline force-starts,
// failover recovery, and any dropped bus event).
func (d *HoldDrainer) Run(ctx context.Context) {
	if err := d.DrainOnce(ctx); err != nil && ctx.Err() == nil {
		log.Error("hold drainer drain failed", "error", err)
	}

	var releasedCh <-chan event.Event
	if d.bus != nil {
		ch, err := d.bus.Subscribe(ctx, event.Filter{
			Types: []event.Type{event.TypeDatasetReleased},
		})
		if err != nil {
			log.Warn("hold drainer could not subscribe to dataset_released; relying on ticker", "error", err)
		} else {
			releasedCh = ch
		}
	}

	ticker := time.NewTicker(d.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := d.DrainOnce(ctx); err != nil && ctx.Err() == nil {
				log.Error("hold drainer drain failed", "error", err)
			}
		case _, ok := <-releasedCh:
			if !ok {
				releasedCh = nil
				continue
			}
			// Coalesce burst releases already buffered on the channel.
		drainBurst:
			for {
				select {
				case _, ok := <-releasedCh:
					if !ok {
						releasedCh = nil
						break drainBurst
					}
				default:
					break drainBurst
				}
			}
			if err := d.DrainOnce(ctx); err != nil && ctx.Err() == nil {
				log.Error("hold drainer reactive drain failed", "error", err)
			}
		}
	}
}

type holdParkedJobState struct {
	alias          string
	onUpstreamHold string
	runTimeout     time.Duration
	holds          []models.DatasetHold
	p95Loaded      bool
	p95            time.Duration
}

// DrainOnce runs one leader-gated pass over hold-parked run_queue rows.
func (d *HoldDrainer) DrainOnce(ctx context.Context) error {
	if runstorage.NamespacePolicyPending() {
		return nil
	}
	if d.leaderCheck != nil {
		leader, err := d.leaderCheck(ctx)
		if err != nil {
			return err
		}
		if !leader {
			return nil
		}
	}

	now := d.now().UTC()
	if err := d.reclaimStaleClaims(ctx, now); err != nil {
		return err
	}

	rows, err := d.listHoldParkedRows(ctx)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}

	jobStates := make(map[uuid.UUID]*holdParkedJobState)
	for i := range rows {
		row := &rows[i]
		state, ok := jobStates[row.JobID]
		if !ok {
			loaded, err := d.loadJobState(ctx, row.JobID)
			if err != nil {
				return err
			}
			state = loaded
			jobStates[row.JobID] = state
		}

		eligible, forceStart, err := d.evaluateRow(ctx, row, state, now)
		if err != nil {
			return err
		}
		if !eligible {
			continue
		}
		if err := d.promoteParkedRow(ctx, row, state.alias, forceStart, now); err != nil {
			return err
		}
	}
	return nil
}

func (d *HoldDrainer) reclaimStaleClaims(ctx context.Context, now time.Time) error {
	cutoff := models.RunQueueStaleCutoff(now, d.staleClaimThreshold)
	stale := func() *gorm.DB {
		return d.db.WithContext(ctx).
			Model(&models.RunQueue{}).
			Where("held_reason = ?", models.RunQueueHeldReasonDatasetHold).
			Where("claimed_by <> '' AND (claimed_at IS NULL OR claimed_at < ?)", cutoff)
	}
	// Stay read-only while idle (same discipline as quota-only mode).
	var count int64
	if err := stale().Count(&count).Error; err != nil {
		return err
	}
	if count == 0 {
		return nil
	}
	result := stale().Updates(map[string]any{
		"claimed_by": "",
		"claimed_at": nil,
	})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected > 0 {
		log.Warn("hold drainer reclaimed stale dataset_hold claims", "count", result.RowsAffected, "cutoff", cutoff)
	}
	return nil
}

func (d *HoldDrainer) listHoldParkedRows(ctx context.Context) ([]models.RunQueue, error) {
	var rows []models.RunQueue
	err := d.db.WithContext(ctx).
		Table("run_queue").
		Select("run_queue.*").
		Joins("JOIN jobs ON jobs.id = run_queue.job_id AND jobs.deleted_at IS NULL").
		Where("run_queue.claimed_by = ''").
		Where("run_queue.held_reason = ?", models.RunQueueHeldReasonDatasetHold).
		Order("run_queue.priority DESC, run_queue.created_at ASC").
		Find(&rows).Error
	return rows, err
}

func (d *HoldDrainer) loadJobState(ctx context.Context, jobID uuid.UUID) (*holdParkedJobState, error) {
	var job models.Job
	if err := d.db.WithContext(ctx).
		Select("id", "alias", "on_upstream_hold", "run_timeout").
		Where("id = ?", jobID).
		Take(&job).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	holds, err := d.store.ActiveHoldsForJob(ctx, jobID)
	if err != nil {
		return nil, err
	}
	return &holdParkedJobState{
		alias:          job.Alias,
		onUpstreamHold: strings.TrimSpace(job.OnUpstreamHold),
		runTimeout:     job.RunTimeout,
		holds:          holds,
	}, nil
}

func (d *HoldDrainer) evaluateRow(
	ctx context.Context,
	row *models.RunQueue,
	state *holdParkedJobState,
	now time.Time,
) (eligible bool, forceStart bool, err error) {
	// Release-drain path: all blocking holds have cleared (or the operator
	// explicitly flipped the job to metadata.onUpstreamHold: run).
	if len(state.holds) == 0 || state.onUpstreamHold == jobdefschema.OnUpstreamHoldRun {
		return true, false, nil
	}

	// SLA force-start path: recompute forceAt = deadline - p95 - buffer from
	// live history so a growing p95 pulls the force-start earlier (regression
	// guard).
	if row.SLADeadline != nil {
		if !state.p95Loaded {
			p95, p95Err := d.store.JobDurationP95(ctx, row.JobID, state.runTimeout, d.p95Samples)
			if p95Err != nil {
				return false, false, p95Err
			}
			state.p95 = p95
			state.p95Loaded = true
		}
		forceAt := runstorage.ComputeHoldParkForceStart(*row.SLADeadline, state.p95, d.forceStartBuffer)
		if row.ForceStartAt == nil || !row.ForceStartAt.UTC().Equal(forceAt) {
			if updateErr := d.store.UpdateHoldParkForceStart(ctx, row.ID, forceAt); updateErr != nil {
				log.Warn("hold drainer could not refresh force_start_at", "queue_id", row.ID, "job_id", row.JobID, "error", updateErr)
			} else {
				row.ForceStartAt = &forceAt
			}
		}
		if !now.Before(forceAt) {
			return true, true, nil
		}
		return false, false, nil
	}

	// Explicit ForceStartAt without SLADeadline (e.g. legacy or directly stamped row).
	if row.ForceStartAt != nil && !now.Before(row.ForceStartAt.UTC()) {
		return true, true, nil
	}
	return false, false, nil
}

func (d *HoldDrainer) promoteParkedRow(
	ctx context.Context,
	row *models.RunQueue,
	jobAlias string,
	forceStart bool,
	now time.Time,
) error {
	claim := fmt.Sprintf("%s/%s", d.nodeID, uuid.NewString())
	claimed, err := d.store.ClaimHoldParkedRun(ctx, row.ID, claim, now)
	if err != nil {
		return err
	}
	if claimed == nil {
		return nil
	}
	started, err := d.store.StartHoldParkedRun(ctx, claimed, forceStart)
	if _, committed := runstorage.CommittedRunID(err); committed {
		rec, recoverErr := d.store.RecoverCommittedRun(ctx, err, committedRunReadBackoffs)
		if recoverErr != nil {
			log.Error("hold drainer could not read back a promoted run",
				"queue_id", claimed.ID, "job_id", claimed.JobID, "error", recoverErr)
			if rec.DispatchCallbacks() {
				d.dispatchFinalizedCallbacks(ctx, rec.JobID, rec.RunID, rec.Cause)
			}
			return nil
		}
		started, err = rec.Run, nil
	}
	if err != nil {
		switch {
		case errors.Is(err, runstorage.ErrQueuedRunClaimLost):
			log.Warn("hold drainer lost its claim on a parked run before promoting it",
				"queue_id", claimed.ID, "job_id", claimed.JobID, "claim", claim)
			return nil
		case errors.Is(err, runstorage.ErrRunStillHeldUpstream):
			// A hold reopened between our pre-check and the admission
			// transaction: release the claim and leave the row parked.
			d.release(ctx, claimed, claim, "still_held")
			return nil
		case errors.Is(err, runstorage.ErrRunSkipped):
			// Admission consumed the row with a skipped outcome (e.g. job's
			// own concurrency strategy is skip).
			return nil
		case errors.Is(err, runstorage.ErrQueuedRunNamespaceMoved), errors.Is(err, runstorage.ErrNamespaceUndeclared):
			reason := runstorage.QueueDropReasonNamespaceMoved
			if errors.Is(err, runstorage.ErrNamespaceUndeclared) {
				reason = runstorage.QueueDropReasonNamespaceUndeclared
			}
			if dropErr := d.store.DropQueuedRun(ctx, claimed, reason); dropErr != nil {
				if errors.Is(dropErr, runstorage.ErrQueuedRunClaimLost) {
					log.Warn("hold drainer lost its claim on a parked run before dropping it",
						"queue_id", claimed.ID, "job_id", claimed.JobID, "claim", claim)
					return nil
				}
				d.release(ctx, claimed, claim, "dropped")
				return dropErr
			}
			log.Warn("hold drainer dropped a parked run that may not start in its job's namespace",
				"queue_id", claimed.ID, "job_id", claimed.JobID, "reason", reason, "error", err)
			return nil
		case errors.Is(err, runstorage.ErrNamespaceQuota),
			errors.Is(err, runstorage.ErrMaxConcurrentRunsReached),
			errors.Is(err, runstorage.ErrRunQueued):
			// Capacity is temporarily full; keep the row parked under
			// dataset_hold so the next tick retries once capacity frees.
			d.release(ctx, claimed, claim, "capacity_full")
			return nil
		}
		d.release(ctx, claimed, claim, "refused")
		return err
	}
	if started == nil {
		d.release(ctx, claimed, claim, "empty")
		return nil
	}

	outcome := holdDrainOutcomeReleased
	if forceStart {
		outcome = holdDrainOutcomeForceStarted
	}
	jobLabel := strings.TrimSpace(jobAlias)
	if jobLabel == "" {
		jobLabel = started.JobID.String()
	}
	metrics.RunsHoldDrainedTotal.WithLabelValues(jobLabel, outcome).Inc()

	if err := d.launch(ctx, started); err != nil {
		cause := fmt.Errorf("hold drainer could not launch the promoted run: %w", err)
		finalized, completeErr := d.store.CompleteIfActive(started.ID, cause)
		if completeErr != nil {
			log.Error("hold drainer could not launch or finalize a promoted run", "run_id", started.ID, "error", completeErr)
		} else if finalized && !started.Quarantine {
			d.dispatchFinalizedCallbacks(ctx, started.JobID, started.ID, cause)
		}
		return err
	}
	return nil
}

func (d *HoldDrainer) dispatchFinalizedCallbacks(ctx context.Context, jobID, runID uuid.UUID, cause error) {
	if err := d.dispatchCallbacks(context.WithoutCancel(ctx), jobID, runID, cause); err != nil {
		log.Error("hold drainer callback dispatch failure", "job_id", jobID, "run_id", runID, "error", err)
	}
}

func (d *HoldDrainer) release(ctx context.Context, queued *models.RunQueue, claim, why string) {
	if err := d.store.ReleaseQueuedRun(ctx, queued.ID, claim); err != nil {
		log.Warn("hold drainer failed to release parked run", "queue_id", queued.ID, "after", why, "error", err)
	}
}

func (d *HoldDrainer) launch(ctx context.Context, started *runstorage.JobRun) error {
	if started == nil {
		return nil
	}
	var jobModel models.Job
	if err := d.db.WithContext(ctx).First(&jobModel, "id = ?", started.JobID).Error; err != nil {
		return err
	}
	if d.launchRun != nil {
		d.launchRun(ctx, &jobModel, started)
		return nil
	}
	go func() {
		runCtx := runstorage.WithContext(context.WithoutCancel(ctx), started.ID)
		if err := jobexec.New(
			&jobModel,
			jobexec.WithRunStoreFactory(func() *runstorage.Store { return d.store }),
			jobexec.WithParams(started.Params),
		).Run(runCtx); err != nil {
			log.Error("hold drainer job run failure", "job_id", started.JobID, "run_id", started.ID, "error", err)
		}
	}()
	return nil
}
