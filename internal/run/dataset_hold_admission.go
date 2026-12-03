package run

import (
	"errors"
	"strings"
	"time"

	"github.com/caesium-cloud/caesium/internal/event"
	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/caesium-cloud/caesium/pkg/env"
	"github.com/caesium-cloud/caesium/pkg/jobdef"
	"github.com/caesium-cloud/caesium/pkg/log"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// admitDataHoldTx is the data circuit breaker's DOWNSTREAM gate, called from
// Store.admit inside the transaction that would otherwise insert the run.
//
// It answers one question: does this job declare, under `datasets.consumes`, a
// dataset that is currently HELD? If so the default disposition is
// skip-with-reason — the run is created directly in terminal `skipped` with
// SkipReason "dataset_hold:<ns>/<name>" and a full set of skipped task rows,
// because an invisible non-run would be silent poison's evil twin: run history
// must say why nothing happened.
//
// Returns (nil, nil) when the gate does not apply — the flag is off, the job
// consumes nothing held, or the job opted out with metadata.onUpstreamHold:
// run — and the caller proceeds to ordinary concurrency admission.
//
// Cost: nothing at all on a deployment with the feature off; one indexed join
// per admission with it on; a second single-row read only on a hit.
//
// BACKFILLS ARE GATED TOO. The gate sits ahead of admit's backfill
// early-return: a backfill of a consumer over held upstream data would produce
// exactly the bad output the breaker exists to stop, and each refused backfill
// run leaves a visible skipped row saying so.
//
// LIMITATION (v1, deliberate): the check happens at ADMISSION only. A hold
// opened while a run is already in flight does not stop that run's remaining
// tasks — mid-run task starts do not re-check holds. The run that was admitted
// under clean upstream data finishes under it.
// holdForceStartContext carries the job and primary active hold for a
// force-started run so Store.startRun can persist the forced run_held_upstream
// event ONLY after concurrency admission actually creates the JobRun row.
type holdForceStartContext struct {
	job  models.Job
	hold *models.DatasetHold
}

func (s *Store) admitDataHoldTx(tx *gorm.DB, model *models.JobRun, req startRunRequest) (*admissionResult, *holdForceStartContext, error) {
	// startRun retries the whole transaction on contention, and a previous
	// attempt may have stamped this model terminal before its commit failed.
	// If the hold was released in between, the gate now declines and the model
	// would go on to be inserted as a `skipped` run that nobody skipped. Reset
	// first, unconditionally: the fresh-run shape is what every other admission
	// path expects to receive.
	model.Status = string(StatusRunning)
	model.SkipReason = ""
	model.HoldDecision = nil
	model.CompletedAt = nil

	if !DataAssertionsEnabled() {
		return nil, nil, nil
	}

	holds, err := activeHoldsForConsumerTx(tx, model.JobID)
	if err != nil {
		return nil, nil, err
	}
	if len(holds) == 0 {
		return nil, nil, nil
	}
	hold := &holds[0]

	var job models.Job
	jobFound := true
	jobSelectCols := append([]string{"sla", "run_timeout"}, registerTasksJobColumns...)
	if err := tx.Select("on_upstream_hold", toAnySlice(jobSelectCols)...).
		First(&job, "id = ?", model.JobID).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, err
		}
		jobFound = false
	}

	// Leader-gated SLA force-start of a hold-parked run: the drainer confirmed
	// now >= deadline - p95 - buffer while upstream holds remain active. Record
	// HoldDispositionForced on the run so `caesium why` explains why it ran on
	// held data, and defer persisting the forced run_held_upstream event until
	// concurrency admission has actually created the JobRun row in this tx.
	if req.forceStartOnHold {
		log.Warn("force-starting hold-parked run near SLA deadline despite active upstream hold",
			"job_id", model.JobID, "job_alias", job.Alias, "dataset", hold.Name, "hold_id", hold.ID)
		decision, err := holdDecisionTx(tx, HoldDispositionForced, holds)
		if err != nil {
			return nil, nil, err
		}
		model.HoldDecision = decision
		return nil, &holdForceStartContext{job: job, hold: hold}, nil
	}

	// metadata.onUpstreamHold is read off the PERSISTED scalar column, written
	// when the jobdef was applied — never by re-parsing the stored definition,
	// which is not something an admission transaction can afford. Empty is the
	// documented "skip" default.
	switch strings.TrimSpace(job.OnUpstreamHold) {
	case jobdef.OnUpstreamHoldRun:
		log.Warn("job runs on held upstream data by declaration (metadata.onUpstreamHold: run)",
			"job_id", model.JobID, "job_alias", job.Alias, "dataset", hold.Name, "hold_id", hold.ID)
		// The run goes on to be inserted by the ordinary admission path; what
		// it ran past is recorded on it so `caesium why` can say so.
		decision, err := holdDecisionTx(tx, HoldDispositionAdmitted, holds)
		if err != nil {
			return nil, nil, err
		}
		model.HoldDecision = decision
		return nil, nil, nil

	case jobdef.OnUpstreamHoldPark:
		// Backfill runs carry backfill_id (which run_queue does not persist)
		// and are governed by their own backfill driver, so they fall through
		// to skip-with-reason rather than parking in run_queue.
		if model.BackfillID != nil {
			break
		}
		// A queued/parked promotion that meets an active hold (e.g. a hold
		// reopened between the drainer's pre-check and admission, or a
		// concurrency-queued row promoted after a hold opened) must neither
		// insert a duplicate queue row nor skip-consume itself. Signal the
		// caller so the row stays (or becomes) hold-parked.
		if req.fromQueue {
			return nil, nil, ErrRunStillHeldUpstream
		}

		now := time.Now().UTC()
		slaDeadline := ResolveNextSLADeadline(job.SLA, now)
		var forceStartAt *time.Time
		if slaDeadline != nil {
			p95, err := JobDurationP95Tx(tx, model.JobID, job.RunTimeout, HoldParkP95Samples())
			if err != nil {
				return nil, nil, err
			}
			forceAt := ComputeHoldParkForceStart(*slaDeadline, p95, HoldParkForceStartBuffer())
			forceStartAt = &forceAt
		}
		queueID, err := s.enqueueHoldParkedRunTx(
			tx,
			model.JobID,
			model.Namespace,
			model.Params,
			model.Priority,
			env.Variables().RunQueueMaxDepth,
			slaDeadline,
			forceStartAt,
		)
		if err != nil {
			return nil, nil, err
		}
		var events []event.Event
		if evt, err := s.appendRunHoldParkedEventTx(tx, model.JobID, job, hold, queueID, slaDeadline, forceStartAt); err != nil {
			return nil, nil, err
		} else if evt != nil {
			events = append(events, *evt)
		}
		parked := &admissionResult{
			decision:   admissionQueued,
			jobAlias:   job.Alias,
			namespace:  model.Namespace,
			queueID:    queueID,
			heldReason: models.RunQueueHeldReasonDatasetHold,
			heldBy:     hold,
			heldEvents: events,
		}
		log.Info("dataset hold parked a downstream run in run_queue",
			"job_id", model.JobID, "queue_id", queueID, "dataset", hold.Name,
			"hold_id", hold.ID, "sla_deadline", slaDeadline, "force_start_at", forceStartAt)
		return parked, nil, nil
	}

	// policyOnly (AdmitRun) is deliberately NOT honoured here. That flag means
	// "only act if a concurrency policy has something to say"; the breaker
	// always has something to say, and its answer is a real, recorded decision
	// rather than a policy probe.
	events, skipped, err := s.insertHeldRunTx(tx, model, job, jobFound, holds)
	if err != nil {
		return nil, nil, err
	}

	held := &admissionResult{
		decision:   admissionHeld,
		jobAlias:   job.Alias,
		skipReason: DatasetHoldSkipReason(hold.Namespace, hold.Name),
		heldBy:     hold,
		heldEvents: events,
	}
	log.Info("dataset hold gated a downstream run",
		"job_id", model.JobID, "run_id", model.ID, "dataset", hold.Name,
		"hold_id", hold.ID, "skipped_tasks", skipped)
	return held, nil, nil
}

// insertHeldRunTx writes the whole terminal run — the JobRun row, one TaskRun
// row per catalog task, each flipped to `skipped`, and the events — in the
// caller's transaction.
//
// Why the task rows exist. A run with no tasks is a shape no reader tolerates:
// the DAG view, run history and the task-scoped `caesium why` all expect rows.
// For a normal run the LOCAL EXECUTOR registers them after start; this run never
// reaches an executor, so admission has to do it, which is why registerTasksTx
// was factored out of RegisterTasks.
//
// Fan-out shape. A fanned step is registered exactly as a fresh run registers it
// before its producer has emitted: ONE unexpanded template row at PartitionIndex
// 0 with PartitionCount 0. No per-partition instances are synthesised, because
// the producer never ran and the partition list never existed — the same shape a
// fanned group already has whenever its producer does not run, which every
// reader already knows how to render.
//
// The task rows carry OutstandingPredecessors 0 and emit no task_ready: they are
// terminal before this transaction commits, so no worker or dispatcher can ever
// observe them pending, and announcing readiness for work that will never be
// claimed would be a lie in the event stream.
//
// COST, stated rather than discovered later: this is the most expensive refusal
// in the store. registerTasksTx builds a full execution descriptor per catalog
// task (a trigger read plus taskDescriptorEdgesTx each), and each row then costs
// a nextTerminalSequenceTx and a task_skipped event insert — so a held consumer
// with a 40-step DAG runs on the order of a hundred statements per refused
// trigger, inside the transaction dqlite serialises. It is accepted because a
// refusal is rare (it needs an active hold) and because the alternative — a run
// with no task rows — is a shape no reader tolerates. If a deployment ever holds
// a dataset feeding a large, frequently-triggered DAG, the cheaper shape is a
// leaner descriptor for terminal-on-arrival rows, not fewer rows.
func (s *Store) insertHeldRunTx(
	tx *gorm.DB,
	model *models.JobRun,
	job models.Job,
	jobFound bool,
	holds []models.DatasetHold,
) ([]event.Event, int, error) {
	hold := &holds[0]
	decision, err := holdDecisionTx(tx, HoldDispositionSkipped, holds)
	if err != nil {
		return nil, 0, err
	}
	now := time.Now().UTC()
	model.Status = string(StatusSkipped)
	model.SkipReason = DatasetHoldSkipReason(hold.Namespace, hold.Name)
	model.HoldDecision = decision
	model.CompletedAt = &now
	model.UpdatedAt = now

	// A plain INSERT, not insertRunIfSlotTx: a run that is terminal on arrival
	// occupies no concurrency slot, so gating it on one would make the breaker's
	// verdict depend on how busy the job happens to be.
	if err := tx.Create(model).Error; err != nil {
		return nil, 0, err
	}

	inputs, err := catalogRegisterInputsTx(tx, model.JobID)
	if err != nil {
		return nil, 0, err
	}

	var events []event.Event
	evt, err := s.appendRunHeldUpstreamEventTx(tx, model, job, hold, len(inputs))
	if err != nil {
		return nil, 0, err
	}
	if evt != nil {
		events = append(events, *evt)
	}

	if len(inputs) == 0 {
		// A job with no catalog tasks (retired steps, or a definition still
		// being applied) still gets its run row and its reason.
		return events, 0, nil
	}

	// The dbWriteCounts instrumentation is deliberately not accumulated on this
	// path: it is committed by the caller of RegisterTasks after ITS retry
	// budget resolves, and this write lives inside somebody else's transaction.
	var counts dbWriteCounts
	_, rows, err := s.registerTasksTx(tx, model.ID, *model, job, jobFound, inputs, false, &counts)
	if err != nil {
		return nil, 0, err
	}

	reason := datasetHoldTaskSkipReason(hold)
	skipped := 0
	for i := range rows {
		marked, err := s.markInstanceSkippedWhereTx(tx, model.ID, &rows[i], reason,
			"status IN ?", []any{[]string{string(TaskStatusPending)}}, nil, &events, &counts)
		if err != nil {
			return nil, 0, err
		}
		if marked {
			skipped++
		}
	}
	return events, skipped, nil
}

// catalogRegisterInputsTx loads a job's catalog tasks and their atoms as
// RegisterTaskInputs, inside the caller's transaction.
//
// Every input is at PartitionIndex 0 with OutstandingPredecessors 0 — the DAG's
// edges are irrelevant to a run in which nothing will execute, and reading them
// would only add queries to a path whose whole point is to end quickly.
func catalogRegisterInputsTx(tx *gorm.DB, jobID uuid.UUID) ([]RegisterTaskInput, error) {
	var tasks []models.Task
	if err := tx.Where("job_id = ?", jobID).Order("created_at ASC").Find(&tasks).Error; err != nil {
		return nil, err
	}
	if len(tasks) == 0 {
		return nil, nil
	}

	atomIDs := make([]uuid.UUID, 0, len(tasks))
	for i := range tasks {
		atomIDs = append(atomIDs, tasks[i].AtomID)
	}
	var atoms []models.Atom
	if err := tx.Where("id IN ?", atomIDs).Find(&atoms).Error; err != nil {
		return nil, err
	}
	byID := make(map[uuid.UUID]*models.Atom, len(atoms))
	for i := range atoms {
		byID[atoms[i].ID] = &atoms[i]
	}

	inputs := make([]RegisterTaskInput, 0, len(tasks))
	for i := range tasks {
		atom, ok := byID[tasks[i].AtomID]
		if !ok {
			// A step whose atom is gone cannot be materialised; the rest of the
			// run's history is still worth writing.
			log.Warn("skipping a catalog task with no atom while recording a hold-skipped run",
				"job_id", jobID, "task_id", tasks[i].ID)
			continue
		}
		inputs = append(inputs, RegisterTaskInput{
			Task:                    &tasks[i],
			Atom:                    atom,
			OutstandingPredecessors: 0,
		})
	}
	return inputs, nil
}

// appendRunHeldUpstreamEventTx persists run_held_upstream for a gated run.
func (s *Store) appendRunHeldUpstreamEventTx(
	tx *gorm.DB,
	model *models.JobRun,
	job models.Job,
	hold *models.DatasetHold,
	tasks int,
) (*event.Event, error) {
	if s.eventStore == nil {
		return nil, nil
	}
	payload, err := encodeEventPayload(RunHeldUpstreamEvent{
		HoldID:       hold.ID,
		Namespace:    hold.Namespace,
		Dataset:      hold.Name,
		SkipReason:   model.SkipReason,
		JobAlias:     job.Alias,
		SkippedTasks: tasks,
	})
	if err != nil {
		return nil, err
	}
	evt := &event.Event{
		Type:      event.TypeRunHeldUpstream,
		JobID:     model.JobID,
		RunID:     model.ID,
		Timestamp: time.Now().UTC(),
		Payload:   payload,
	}
	if err := s.eventStore.AppendTx(tx, evt); err != nil {
		return nil, err
	}
	return evt, nil
}

// appendRunHoldParkedEventTx persists run_held_upstream with disposition "park"
// when metadata.onUpstreamHold: park parks a run in run_queue.
func (s *Store) appendRunHoldParkedEventTx(
	tx *gorm.DB,
	jobID uuid.UUID,
	job models.Job,
	hold *models.DatasetHold,
	queueID uuid.UUID,
	slaDeadline, forceStartAt *time.Time,
) (*event.Event, error) {
	if s.eventStore == nil {
		return nil, nil
	}
	payload, err := encodeEventPayload(RunHeldUpstreamEvent{
		HoldID:       hold.ID,
		Namespace:    hold.Namespace,
		Dataset:      hold.Name,
		Disposition:  jobdef.OnUpstreamHoldPark,
		QueueID:      &queueID,
		SLADeadline:  slaDeadline,
		ForceStartAt: forceStartAt,
		JobAlias:     job.Alias,
	})
	if err != nil {
		return nil, err
	}
	evt := &event.Event{
		Type:      event.TypeRunHeldUpstream,
		JobID:     jobID,
		Timestamp: time.Now().UTC(),
		Payload:   payload,
	}
	if err := s.eventStore.AppendTx(tx, evt); err != nil {
		return nil, err
	}
	return evt, nil
}

// appendRunHeldForceStartedEventTx persists run_held_upstream with disposition
// "forced" when the leader-gated release drainer force-starts a hold-parked run
// near its SLA deadline while an upstream hold is still active.
func (s *Store) appendRunHeldForceStartedEventTx(
	tx *gorm.DB,
	model *models.JobRun,
	job models.Job,
	hold *models.DatasetHold,
	queueID *uuid.UUID,
	slaDeadline, forceStartAt *time.Time,
) (*event.Event, error) {
	if s.eventStore == nil {
		return nil, nil
	}
	payload, err := encodeEventPayload(RunHeldUpstreamEvent{
		HoldID:       hold.ID,
		Namespace:    hold.Namespace,
		Dataset:      hold.Name,
		Disposition:  HoldDispositionForced,
		QueueID:      queueID,
		SLADeadline:  slaDeadline,
		ForceStartAt: forceStartAt,
		JobAlias:     job.Alias,
	})
	if err != nil {
		return nil, err
	}
	evt := &event.Event{
		Type:      event.TypeRunHeldUpstream,
		JobID:     model.JobID,
		RunID:     model.ID,
		Timestamp: time.Now().UTC(),
		Payload:   payload,
	}
	if err := s.eventStore.AppendTx(tx, evt); err != nil {
		return nil, err
	}
	return evt, nil
}
