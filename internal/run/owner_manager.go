package run

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/caesium-cloud/caesium/internal/metrics"
	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/caesium-cloud/caesium/pkg/log"
	pkgtask "github.com/caesium-cloud/caesium/pkg/task"
	"github.com/google/uuid"
)

// OwnerManager holds the authoritative in-memory RunState for the runs this node
// owns (run-owner in-memory mode, CAESIUM_RUN_OWNER_IN_MEMORY=true).  It is the
// integration seam the dispatch loop and the /internal/complete handler call:
//
//   - Adopt(runID)   — seed a fresh RunState for a run this node just created.
//   - Recover(runID) — rebuild a run's state from checkpoint + terminal tail on
//     lease takeover.
//   - Ready(runID)   — the ready queue the dispatch loop pulls from.
//   - MarkDispatched — record a task pushed to a worker.
//   - Complete(...)  — apply a worker completion: advance the DAG in memory,
//     durably write only terminal rows, and checkpoint.
//   - Drop(runID)    — release a run on completion or lease loss.
//
// Concurrency: the global mu guards only the runs map (brief lookups / inserts /
// deletes).  All per-run work — RunState mutation and the run's DB operations —
// is serialized by that run's own ownedRun.mu, so different runs proceed
// concurrently and a slow DB call for one run never blocks the others.  DB work
// done while building a run (Adopt/Recover) runs before the run is published
// into the map, so it holds no manager lock at all.
type OwnerManager struct {
	store     *Store
	cfg       CheckpointConfig
	ownerNode string
	// reclaimInterval bounds how often a run re-queries the durable rows for
	// expired worker claims when its own bookkeeping shows nothing overdue.
	reclaimInterval time.Duration

	mu   sync.Mutex
	runs map[uuid.UUID]*ownedRun
	// epochs stamps each run whose cached state has been INVALIDATED (Release)
	// while a rebuild might have been in flight.
	//
	// Adopt and Recover do all their DB work OUTSIDE the manager lock, by
	// design, so an invalidation can land in the middle of one: the store
	// reopens a completed run, Release forgets it, and a rebuild that started
	// before the retry committed then publishes its pre-retry (complete)
	// snapshot on top — put is the last word, nothing drops it again, and the
	// reopened run never dispatches. Snapshotting the stamp before the rebuild
	// and refusing a put whose stamp has moved turns that race into one more
	// rebuild off the current rows.
	//
	// The stamps come from epochSeq, a manager-wide monotonic counter, NOT a
	// per-run count. A per-run count is ABA-prone: put deletes the entry on a
	// successful publish, so the next invalidation would restart at 1 and a
	// rebuild holding a stale snapshot of 1 would be accepted. A monotonic
	// stamp is strictly greater than every snapshot ever taken, so a recreated
	// entry can never match an older one.
	//
	// Drop deliberately does NOT stamp. Drop is the owner letting go of a run
	// whose state it has just checkpointed, not a statement that the rows moved
	// underneath it — a rebuild racing a Drop reads the same rows and is
	// correct. Stamping there would (a) make ordinary completion churn force
	// spurious rebuild retries, and rebuild is not free (it issues
	// ResetInFlightTasks plus three scans), and (b) leave an entry for every run
	// the process ever owned. As written, entries exist only between a retry's
	// invalidation, and stamps are never cleared, so a run that has been retried
	// keeps its (monotonically increasing) stamp for the life of the process.
	epochs   map[uuid.UUID]uint64
	epochSeq uint64

	// dropMidpoint and recoverAfterPublish are unexported TEST SEAMS, nil in
	// production, in the same spirit as job.beforeComplete.
	//
	// Both of the orderings this file depends on are windows between two
	// statements: Drop's checkpoint and its forget, and Recover's publish and
	// its checkpoint. A store-side invalidation landing inside either window is
	// exactly the D1(a) hang, and a test that merely calls the two statements in
	// sequence cannot tell a correct order from a broken one. These hooks let a
	// test put the retry INSIDE the window, so reverting either ordering makes
	// the test fail.
	dropMidpoint        func(uuid.UUID)
	recoverAfterReplay  func(uuid.UUID)
	recoverAfterPublish func(uuid.UUID)
}

// putOutcome reports what happened to a rebuilt run state offered to put.
type putOutcome int

const (
	// putPublished: the state is now the manager's copy for this run.
	putPublished putOutcome = iota
	// putAlreadyTracked: another goroutine published first. Its copy is at
	// least as fresh as this one, so this rebuild is discarded silently.
	putAlreadyTracked
	// putStale: the run was invalidated while this state was being built.
	putStale
)

// maxRecoverAttempts bounds the invalidated-mid-rebuild retry. Two invalidations
// racing one recovery is already pathological; more than this is a caller in a
// loop, and the dispatch loop's next tick is a better place to try again than a
// spin here.
const maxRecoverAttempts = 3

// defaultOwnerReclaimInterval is the floor between owner-side expired-claim
// queries for one run.  The owner's in-memory lease bookkeeping triggers a reap
// immediately when it already knows a lease has lapsed, so this interval only
// governs the safety-net sweep that catches leases the owner cannot see expire
// (a worker renews claim_expires_at without telling its owner).
const defaultOwnerReclaimInterval = 15 * time.Second

type ownedRun struct {
	mu     sync.Mutex
	state  *RunState
	writer *CheckpointWriter
	gen    int64
	// lastReap is when this run last ran the owner-side expired-claim query.
	// It bounds that query to one per reclaimInterval per run in the common case
	// where nothing has gone wrong (see OwnerManager.ReclaimExpiredClaims).
	lastReap time.Time
	// stale is set (under mu) by Release: the state is known to predate a
	// per-partition retry the store refused to let this owner complete over,
	// so no writer may checkpoint it again — a completion that captured this
	// pointer before the release included.
	stale bool
}

// checkpointMaybe is the cadence checkpoint; mu must be held.
func (or *ownedRun) checkpointMaybe() {
	if or.stale {
		return
	}
	_ = or.writer.Maybe(or.state, or.gen)
}

// checkpointForce is the unconditional checkpoint taken when the run is
// dropped; mu must be held.
func (or *ownedRun) checkpointForce() {
	if or.stale {
		return
	}
	_ = or.writer.Force(or.state, or.gen)
}

// NewOwnerManager builds a manager backed by store, using cfg for checkpoint
// cadence and retention.
func NewOwnerManager(store *Store, cfg CheckpointConfig) *OwnerManager {
	m := &OwnerManager{
		store:           store,
		cfg:             cfg,
		reclaimInterval: defaultOwnerReclaimInterval,
		runs:            make(map[uuid.UUID]*ownedRun),
		epochs:          make(map[uuid.UUID]uint64),
	}
	// This manager is a CACHE of the store's task_runs rows, so the store has to
	// be able to invalidate it. Registering here rather than in the server
	// bootstrap keeps the two halves of the contract in one place: a retry that
	// re-opens a run must not leave a snapshot behind that still calls it
	// complete (Store.invalidateRunState).
	store.SetRunStateCache(m)
	return m
}

// WithOwnerNode records this node's lease-owner identity so recovered run
// finalization can fence its terminal job_runs write against the live
// run_leases row for (owner_node, generation).
func (m *OwnerManager) WithOwnerNode(node string) *OwnerManager {
	if m != nil {
		m.ownerNode = node
	}
	return m
}

// get returns the ownedRun for a run, holding the map lock only briefly.
func (m *OwnerManager) get(runID uuid.UUID) (*ownedRun, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	or, ok := m.runs[runID]
	return or, ok
}

// invalidationEpoch snapshots a run's invalidation stamp (0 when it has none).
// Take it BEFORE building a state and hand it back to put, which refuses a
// state built across an invalidation.
func (m *OwnerManager) invalidationEpoch(runID uuid.UUID) uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.epochs[runID]
}

// stampInvalidationLocked marks a run invalidated with a fresh monotonic stamp.
// m.mu must be held.
func (m *OwnerManager) stampInvalidationLocked(runID uuid.UUID) {
	m.epochSeq++
	m.epochs[runID] = m.epochSeq
}

// forget removes a run from the map WITHOUT stamping it as invalidated — the
// rows did not change, this owner is simply letting go. mu must NOT be held.
func (m *OwnerManager) forget(runID uuid.UUID) (*ownedRun, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	or, ok := m.runs[runID]
	delete(m.runs, runID)
	return or, ok
}

// put publishes a freshly-built ownedRun into the map, unless the run was
// invalidated after epoch was taken or another goroutine already published the
// same or a newer generation.  A higher lease generation replaces an older
// tracked entry (e.g., this node lost the lease to a peer and later took it
// back at a higher generation), marking the superseded copy stale so no
// in-flight goroutine can checkpoint it.
func (m *OwnerManager) put(runID uuid.UUID, or *ownedRun, epoch uint64) putOutcome {
	m.mu.Lock()
	if m.epochs[runID] != epoch {
		m.mu.Unlock()
		return putStale
	}
	var replaced *ownedRun
	if existing, ok := m.runs[runID]; ok {
		if existing.gen >= or.gen {
			m.mu.Unlock()
			return putAlreadyTracked
		}
		replaced = existing
	}
	m.runs[runID] = or
	m.mu.Unlock()
	if replaced != nil {
		replaced.mu.Lock()
		replaced.stale = true
		replaced.mu.Unlock()
	}
	// The stamp is deliberately KEPT. Deleting it here would reset the run to
	// the "never invalidated" value of 0, and a rebuild that snapshotted 0
	// before the first invalidation would then match again after an
	// invalidate → publish → Drop cycle. Keeping it costs a map entry per
	// RETRIED run — Drop does not stamp, so this is not one entry per run the
	// process has owned — and makes the stamp strictly monotonic per run as
	// well as manager-wide.
	return putPublished
}

// Adopt seeds a fresh in-memory state for a run this node created and owns at
// the given generation.  Topology is loaded from the catalog (outside any lock).
// Idempotent: a second Adopt for an already-tracked run at the same or newer
// generation is a no-op.
func (m *OwnerManager) Adopt(runID uuid.UUID, generation int64) error {
	for attempt := 1; ; attempt++ {
		if existing, ok := m.get(runID); ok && existing.gen >= generation {
			return nil
		}
		epoch := m.invalidationEpoch(runID)
		topo, err := m.store.LoadRunTopology(runID)
		if err != nil {
			return err
		}
		outcome := m.put(runID, &ownedRun{
			state:  NewRunState(topo, 0),
			writer: NewCheckpointWriter(m.store, runID, m.cfg),
			gen:    generation,
		}, epoch)
		if outcome != putStale {
			return nil
		}
		// Effectively unreachable: only a partition retry stamps a run, and a
		// run being adopted was created moments ago and has nothing to retry.
		// The loop exists so Adopt and Recover answer a stamp the same way
		// rather than one of them silently publishing across it.
		if attempt >= maxRecoverAttempts {
			return fmt.Errorf("run owner: run %s was invalidated during %d adoption attempts", runID, attempt)
		}
	}
}

// Recover rebuilds a run's in-memory state after a lease takeover: it loads the
// topology, the latest checkpoint, and the post-checkpoint terminal rows, then
// reconstructs RunState.  All of this runs outside any manager lock (the run is
// not yet published).  The RecoveryResult tells the caller which tasks are ready
// and which running tasks were re-queued for dispatch.
//
// Because the rebuild holds no lock, a store-side invalidation (a partition
// retry reopening this run) can land in the middle of it. The epoch snapshot
// taken here is what stops the rebuild from publishing its now-obsolete view
// over the top: put refuses it, and the loop rebuilds off the current rows.
// The generation checkpoint is written only AFTER a successful publish, so a
// refused rebuild leaves nothing durable behind either.
func (m *OwnerManager) Recover(runID uuid.UUID, generation int64) (RecoveryResult, error) {
	return m.RecoverForOwner(runID, m.ownerNode, generation)
}

// RecoverForOwner is Recover with an explicit lease-owner node identity so
// recovered run finalization fences its terminal write to the live lease row
// for (ownerNode, generation).
func (m *OwnerManager) RecoverForOwner(runID uuid.UUID, ownerNode string, generation int64) (RecoveryResult, error) {
	start := time.Now()
	defer func() {
		metrics.OwnerRecoveryDurationSeconds.Observe(time.Since(start).Seconds())
	}()
	if ownerNode == "" {
		ownerNode = m.ownerNode
	}
	for attempt := 1; ; attempt++ {
		epoch := m.invalidationEpoch(runID)
		res, or, needsFinalize, finalizeErr, err := m.rebuild(runID, generation)
		if err != nil {
			return RecoveryResult{}, err
		}
		// Validate the invalidation epoch before attempting a terminal write:
		// a local retry that reopened this run while rebuild was replaying rows
		// makes the rebuilt snapshot obsolete.
		if m.invalidationEpoch(runID) != epoch {
			if attempt >= maxRecoverAttempts {
				return RecoveryResult{}, fmt.Errorf(
					"run owner: run %s was invalidated during %d recovery attempts", runID, attempt)
			}
			log.Info("run owner: discarding a rebuild invalidated before finalization",
				"run_id", runID, "attempt", attempt)
			continue
		}
		if needsFinalize {
			if _, cErr := m.store.CompleteForRecoveredOwner(runID, ownerNode, generation, finalizeErr); cErr != nil {
				if errors.Is(cErr, ErrRunHasPendingWork) {
					if rErr := m.store.InvalidateRunCheckpoints(runID); rErr != nil {
						log.Warn("owner manager: failed to invalidate checkpoints after recovered finalize refusal",
							"run_id", runID, "error", rErr)
					}
					if attempt < maxRecoverAttempts {
						log.Info("run owner: recovered finalize observed runnable work; rebuilding",
							"run_id", runID, "generation", generation, "attempt", attempt)
						continue
					}
				}
				return RecoveryResult{}, fmt.Errorf("run owner: finalize recovered run %s: %w", runID, cErr)
			}
		}
		switch m.put(runID, or, epoch) {
		case putStale:
			if attempt >= maxRecoverAttempts {
				return RecoveryResult{}, fmt.Errorf(
					"run owner: run %s was invalidated during %d recovery attempts", runID, attempt)
			}
			log.Info("run owner: discarding a rebuild the store invalidated mid-flight",
				"run_id", runID, "attempt", attempt)
			continue
		case putAlreadyTracked:
			// Someone published first; their copy is at least as fresh.
			return res, nil
		}
		// checkpointForce, NOT writer.Force: the epoch fences the in-memory
		// half, but between the put above and this write a retry can Release
		// this very run — marking it stale and deleting its checkpoints. A raw
		// writer.Force ignores `stale` and would put a pre-retry "run is
		// complete" snapshot back on disk AFTER the invalidation deleted it,
		// which is the D1(a) hang again by a different road. checkpointForce is
		// the writer that honours the flag (or.state is rs and or.gen is
		// generation, so the arguments are the same).
		if m.recoverAfterPublish != nil {
			m.recoverAfterPublish(runID)
		}
		or.mu.Lock()
		or.checkpointForce()
		or.mu.Unlock()
		log.Info("run owner: recovered run on takeover", "run_id", runID, "generation", generation,
			"ready", len(res.Ready), "redispatch", len(res.ReDispatch), "complete", res.Complete)
		return res, nil
	}
}

// rebuild reconstructs a run's state from the durable rows without publishing
// it. Split out of Recover so the publish decision — and the retry when an
// invalidation races the rebuild — reads as one thing.
func (m *OwnerManager) rebuild(runID uuid.UUID, generation int64) (RecoveryResult, *ownedRun, bool, error, error) {
	topo, err := m.store.LoadRunTopology(runID)
	if err != nil {
		return RecoveryResult{}, nil, false, nil, err
	}
	checkpoint, err := m.store.LatestFullCheckpoint(runID)
	if err != nil {
		return RecoveryResult{}, nil, false, nil, err
	}
	// Decide whether the checkpoint is usable BEFORE the tail query, not after.
	// The tail is filtered by the checkpoint's sequence_high; RecoverRunState
	// then falls back to a from-scratch replay (replay start zero) if Restore
	// rejects the blob — but the rows in hand would still be only the
	// post-checkpoint tail, so every terminal transition at or below
	// sequence_high vanished and the recovered owner re-dispatched work that had
	// already completed.  Validating here lets the fallback drop the sequence
	// filter in the same breath it drops the checkpoint.  ValidateCheckpointBlob
	// is the same acceptance test Restore applies, so the two cannot disagree.
	var restored *RunState
	if checkpoint != nil {
		var vErr error
		restored, vErr = Restore(topo, checkpoint.StateBlob)
		if vErr != nil {
			log.Warn("owner manager: unusable checkpoint; replaying every terminal row",
				"run_id", runID, "sequence_high", checkpoint.SequenceHigh, "error", vErr)
			checkpoint = nil
			restored = nil
		}
	}
	var afterSeq int64
	if checkpoint != nil {
		afterSeq = checkpoint.SequenceHigh
	}
	rows, err := m.store.TerminalTaskRunsSince(runID, afterSeq)
	if err != nil {
		return RecoveryResult{}, nil, false, nil, err
	}
	var allRows []models.TaskRun
	var catalog []models.Task
	var jobRun models.JobRun
	if m.store != nil && m.store.DB() != nil {
		if err := m.store.DB().Where("job_run_id = ?", runID).Find(&allRows).Error; err != nil {
			return RecoveryResult{}, nil, false, nil, err
		}
		// The catalog rows carry fanOut (maxParallel, step name), which the
		// checkpoint deliberately does not snapshot: two copies of one graph can
		// disagree after a partial write, so the catalog stays authoritative.
		// Without them a takeover drops the group's in-flight cap for the rest
		// of the run.
		//
		// Returning the job_runs read error (instead of ignoring it) is also
		// required for recovered finalization: a transient contention failure
		// must abort recovery so the next tick retries rather than leaving
		// jobRun.Status empty and publishing an unfinalized complete state.
		if err := m.store.DB().Select("job_id", "status").First(&jobRun, "id = ?", runID).Error; err != nil {
			return RecoveryResult{}, nil, false, nil, fmt.Errorf("run owner: load job run %s: %w", runID, err)
		}
		if err := m.store.DB().Where("job_id = ?", jobRun.JobID).Find(&catalog).Error; err != nil {
			return RecoveryResult{}, nil, false, nil, err
		}
	}
	if restored == nil {
		restored = NewRunState(topo, 0)
	}
	rs, res, err := recoverRunStateFromBase(restored, afterSeq, rows, allRows, catalog)
	if err != nil {
		return RecoveryResult{}, nil, false, nil, err
	}
	if m.recoverAfterReplay != nil {
		m.recoverAfterReplay(runID)
	}
	// Reset every DB row the dead owner left running back to pending (clearing
	// the stale claim) so the new owner can re-dispatch+claim them.  Always run
	// this, not just when RunState re-queued tasks: the checkpoint can lag the
	// DB (the dead owner dispatched a task after its last checkpoint), so a row
	// may be "running" in the DB while the recovered in-memory state shows it
	// "ready". A failed reset must abort recovery before publishing that ready
	// state: otherwise the loop skips recovery on every later tick and retries
	// dispatch forever against rows that still hold the dead worker's claim.
	recovered, rErr := m.store.ResetOwnerInFlightTasks(runID, generation)
	if rErr != nil {
		return RecoveryResult{}, nil, false, nil, fmt.Errorf("run owner: reset in-flight tasks for %s: %w", runID, rErr)
	}
	// The dead owner's attempts are fenced out by the reset; stop their pods so
	// the re-dispatch does not run beside an orphan. The reset's stop list
	// skips a row that already finished; reap deletes that leftover pod too.
	StopRecoveredRuntimes("owner_takeover", recovered)
	m.store.ReapAbandonedKubernetesPods(runID)
	// If every task already reached a terminal row (e.g., the prior owner
	// crashed or hit transient contention between CompleteTaskOwner and
	// store.Complete), ask RecoverForOwner to finalize job_runs (fenced to the
	// live lease owner/generation and current runnable task state) before
	// publishing the completed state.
	//
	// Match finalizeFoldedRun's contract for abandoned partition retries: a
	// failure-free completion carrying a row marked PartitionRetryAbandoned (or
	// a legacy rolling-upgrade skip written by an older node whose error carries
	// PartitionRetryAbandonedReasonPrefix) belongs to the caller that abandoned
	// the retry so Complete(nil) cannot race ahead of the caller's abandon
	// failure reason. Ordinary branch or trigger-rule skips on fanned instances
	// match neither and are finalized normally.
	var needsFinalize bool
	var finalizeErr error
	if res.Complete && jobRun.Status != "" && !slices.Contains(terminalRunStatuses(), jobRun.Status) {
		abandonedPartition := false
		if !rs.HasFailures() {
			for i := range allRows {
				if isAbandonedPartitionRetryRow(&allRows[i]) {
					abandonedPartition = true
					break
				}
			}
		}
		if !abandonedPartition {
			needsFinalize = true
			if rs.HasFailures() {
				finalizeErr = fmt.Errorf("run %s completed with failed task(s)", runID)
			}
		}
	}
	or := &ownedRun{
		state:  rs,
		writer: NewCheckpointWriter(m.store, runID, m.cfg),
		gen:    generation,
	}
	return res, or, needsFinalize, finalizeErr, nil
}

// Owns reports whether this node is tracking in-memory state for the run.
func (m *OwnerManager) Owns(runID uuid.UUID) bool {
	_, ok := m.get(runID)
	return ok
}

// OwnsGeneration reports whether this node is tracking in-memory state for
// runID at the exact lease generation. A stale generation (e.g., this node lost
// the lease to a peer and later took it back at a higher generation) returns
// false so the dispatch loop rebuilds state and resets the prior owner's
// in-flight tasks.
func (m *OwnerManager) OwnsGeneration(runID uuid.UUID, generation int64) bool {
	or, ok := m.get(runID)
	if !ok {
		return false
	}
	return or.gen == generation
}

// HeldRunIDs returns the runs this process is tracking in memory.  The dispatch
// loop passes the set to AcquireOwnExpiredLeases so a restarted process, which
// holds nothing, can reclaim its own expired leases, and a live owner does not
// bump the generation of a run it is still driving.
func (m *OwnerManager) HeldRunIDs() []uuid.UUID {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.runs) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, 0, len(m.runs))
	for id := range m.runs {
		ids = append(ids, id)
	}
	return ids
}

// ApplyTerminalRows folds terminal task_runs rows the STORE resolved into this
// owner's in-memory state — the runStateInvalidator half the halt sweep needs.
//
// Every other terminal transition on the in-memory lane originates HERE
// (CompleteInstance stages it, persists it, then publishes it), so the state
// and the rows never disagree. Two writers go the other way: the halt sweep,
// and partition-retry abandonment. Both resolve rows in SQL, and this state
// consumes neither task_skipped events nor the row scalar. Without this fold
// the resolved step stayed on the ready queue (every dispatch of it refused,
// the row already skipped) — the halt sweep's cleanup never entered the queue,
// and an abandoned retry was re-posted until the suite timed out.
//
// Rows are applied in terminal_sequence order through ApplyTerminalRow, the
// same transition recovery replays persisted terminal rows with: the stored
// sequence is adopted (not re-stamped), successors whose rule is now satisfied
// are pushed ready, and unsatisfied ones are left alone because the sweep
// persisted their skips as rows of their own, which arrive in this same
// batch. If the fold completes the DAG and any task failed, the run is
// finalized exactly as a completion that completes it would be, then dropped.
// A failure-free completion is left to the caller. Abandonment skips the last
// pending instance after its failed attempt was reset, so this state holds a
// skip rather than a failure, and the engine then fails the run with the
// abandon reason — Complete(nil) here would make that write a no-op. A run
// this node does not own is a no-op: a takeover rebuilds from the rows, which
// already carry the sweep.
func (m *OwnerManager) ApplyTerminalRows(runID uuid.UUID, rows []models.TaskRun) {
	if len(rows) == 0 {
		return
	}
	or, ok := m.get(runID)
	if !ok {
		return
	}
	or.mu.Lock()
	applied, complete, hasFailures := m.foldTerminalRows(or, rows)
	or.mu.Unlock()
	m.finalizeFoldedRun(runID, applied, complete, hasFailures)
}

// LockRun runs fn while this run's owner lock is held — the same lock
// CompleteInstance holds across its in-memory stamp, durable write, and
// checkpoint. apply folds rows and checkpoints before that lock is released,
// so a completion cannot stamp the sequence the store just allocated or
// checkpoint a snapshot that still has the row pending. A run this node does
// not own runs fn with a no-op apply; recovery rebuilds from the rows.
func (m *OwnerManager) LockRun(runID uuid.UUID, fn func(apply func(rows []models.TaskRun))) {
	if fn == nil {
		return
	}
	or, ok := m.get(runID)
	if !ok {
		fn(func([]models.TaskRun) {})
		return
	}
	or.mu.Lock()
	var applied int
	var complete, hasFailures bool
	fn(func(rows []models.TaskRun) {
		if len(rows) == 0 {
			return
		}
		applied, complete, hasFailures = m.foldTerminalRows(or, rows)
	})
	or.mu.Unlock()
	m.finalizeFoldedRun(runID, applied, complete, hasFailures)
}

// foldTerminalRows applies store-resolved terminal rows. or.mu must be held.
func (m *OwnerManager) foldTerminalRows(or *ownedRun, rows []models.TaskRun) (applied int, complete, hasFailures bool) {
	for i := range rows {
		row := &rows[i]
		if !IsTerminal(TaskStatus(row.Status)) {
			continue
		}
		// Same identity rule as recovery: a fanned instance is keyed by its
		// row, an unfanned step by its catalog task.
		id := row.TaskID
		if row.ID != uuid.Nil && (row.PartitionCount > 0 || row.PartitionValue != "") {
			id = row.ID
		}
		if ts, known := or.state.TaskState(id); !known || IsTerminal(ts.Status) {
			continue
		}
		or.state.applyTerminalRow(id, TaskStatus(row.Status), row.TerminalSequence, false)
		applied++
	}
	if applied == 0 {
		return 0, false, false
	}
	or.checkpointMaybe()
	return applied, or.state.IsComplete(), or.state.HasFailures()
}

func (m *OwnerManager) finalizeFoldedRun(runID uuid.UUID, applied int, complete, hasFailures bool) {
	if applied == 0 {
		return
	}
	log.Info("owner manager: folded store-resolved terminal rows into run state",
		"run_id", runID, "rows", applied, "complete", complete)

	if !complete || !hasFailures {
		// The ready queue already dropped the folded rows. Finalize only when
		// the DAG is finished and a task failed (the halt sweep). A
		// failure-free completion — abandonment of the last pending instance,
		// whose failed attempt was reset before the skip — belongs to the
		// caller: Complete(nil) here would record a success ahead of the
		// engine's abandon reason, and that later write is a no-op.
		return
	}
	runErr := fmt.Errorf("run %s completed with failed task(s)", runID)
	if cErr := m.store.Complete(runID, runErr); errors.Is(cErr, ErrRunHasPendingWork) {
		// Same reasoning as CompleteInstance: a partition retry reopened
		// work this state never saw, so release without a checkpoint and
		// let recovery rebuild from the rows.
		if rErr := m.Release(runID); rErr != nil {
			log.Error("owner manager: failed to discard checkpoints after a refused completion", "run_id", runID, "error", rErr)
		}
		return
	} else if cErr != nil {
		log.Error("owner manager: run finalize failed", "run_id", runID, "error", cErr)
	}
	m.Drop(runID)
}

// Ready returns the run's current ready queue in dispatch order, or nil if the
// run is not owned by this node.
func (m *OwnerManager) Ready(runID uuid.UUID) []uuid.UUID {
	or, ok := m.get(runID)
	if !ok {
		return nil
	}
	or.mu.Lock()
	defer or.mu.Unlock()
	return or.state.ReadyTasks()
}

// DispatchableTask is a ready task plus the attempt number to stamp on its
// dispatch (1 for a first run, incremented for a re-dispatch after recovery).
//
// The two identities are deliberately separate and both load-bearing.  TaskID is
// always the *catalog* task, which is what rate-limit rules, trigger rules, and
// every other catalog lookup are keyed by.  TaskRunID names the specific
// instance row to execute and to fence its completion against; it is uuid.Nil
// for an unfanned task, where the (run, task) pair still names exactly one row.
// Collapsing the two — sending an instance id as the task id — makes every
// catalog lookup silently miss.
type DispatchableTask struct {
	TaskID    uuid.UUID
	TaskRunID uuid.UUID
	Attempt   int
}

// ExecutionRef is the identity a dispatched task's row-level operations address:
// the instance when the task is fanned, the catalog task otherwise (which
// loadTaskRunByIDOrUnique resolves to the run's single row).
func (d DispatchableTask) ExecutionRef() uuid.UUID {
	if d.TaskRunID != uuid.Nil {
		return d.TaskRunID
	}
	return d.TaskID
}

// ReadyForDispatch returns the run's ready tasks paired with their current
// attempt, for the dispatch loop to push.  Nil if the run is not owned here.
func (m *OwnerManager) ReadyForDispatch(runID uuid.UUID) []DispatchableTask {
	or, ok := m.get(runID)
	if !ok {
		return nil
	}
	or.mu.Lock()
	defer or.mu.Unlock()
	ready := or.state.ReadyTasks()
	out := make([]DispatchableTask, 0, len(ready))
	for _, id := range ready {
		attempt := 1
		if st, ok := or.state.TaskState(id); ok && st.Attempt > 0 {
			attempt = st.Attempt
		}
		dt := DispatchableTask{TaskID: id, Attempt: attempt}
		if catalogID, isInstance := or.state.CatalogTaskID(id); isInstance {
			dt.TaskID = catalogID
			dt.TaskRunID = id
		}
		out = append(out, dt)
	}
	return out
}

// Dispatchable reports whether taskID (an execution ref: the instance id for a
// fanned task, the catalog task id otherwise) is still worth pushing to a
// worker — the run is owned here and the task exists and has not reached a
// terminal state.
//
// The dispatch loop snapshots the ready queue once per tick and then posts each
// task from a bounded pool of goroutines, so a task can go terminal (a cancel, a
// fail-fast skip propagated from a sibling, a completion applied out of band)
// between the snapshot and its own POST.  Re-asking here, immediately before the
// POST, is what keeps that window from putting a resolved task back on the wire.
// It also answers false for a catalog id whose group has since been expanded,
// which is the one dispatch the worker can only reject as ambiguous.
func (m *OwnerManager) Dispatchable(runID, taskID uuid.UUID) bool {
	or, ok := m.get(runID)
	if !ok {
		return false
	}
	or.mu.Lock()
	defer or.mu.Unlock()
	st, ok := or.state.TaskState(taskID)
	if !ok {
		return false
	}
	return !IsTerminal(st.Status)
}

// MarkDispatched records that a ready task was pushed to a worker.
func (m *OwnerManager) MarkDispatched(runID, taskID uuid.UUID, worker string, attempt int, leaseExpiresAtMs int64) {
	or, ok := m.get(runID)
	if !ok {
		return
	}
	or.mu.Lock()
	defer or.mu.Unlock()
	or.state.MarkDispatched(taskID, worker, attempt, leaseExpiresAtMs)
}

// ErrTerminalSequenceExhausted fails a completion whose run's terminal_sequence
// is already math.MaxInt64, which only a corrupted row or checkpoint produces.
// The completion is neither persisted nor acknowledged.
var ErrTerminalSequenceExhausted = errors.New("run: terminal_sequence exhausted")

// CompleteResult reports the outcome of applying a worker completion.
type CompleteResult struct {
	Ready    []uuid.UUID // tasks that newly became ready to dispatch
	Complete bool        // the run reached a terminal state
	Owned    bool        // false if this node does not own the run (caller should fall back)
}

// Complete applies a worker-reported terminal outcome to the owned run: it
// resolves any branch skips, advances the in-memory DAG, durably writes the
// terminal rows (completed task + skips) via CompleteTaskOwner, and checkpoints
// on cadence.  Returns the newly-ready tasks and whether the run is complete.
// Owned is false when this node does not own the run, signalling the caller to
// fall back to the SQL path.
//
// Completions can be delivered more than once — a worker re-POSTs the identical
// envelope when this handler answers 503 for transient dqlite contention, and by
// then the DAG has already advanced in memory even though the durable write did
// not land.  ApplyCompletion replays what that first delivery decided, so the
// retry re-persists the same terminal rows at the same sequences.  The write is
// gated on CompletionResult.Durable: a result with nothing this owner stamped
// must never be persisted, because CompleteTaskOwner would write
// terminal_sequence = 0 and recovery reads the terminal tail with
// `terminal_sequence > ?`, making the row invisible after a takeover.
//
// All run work is serialized by the run's own lock; finalize/drop run after that
// lock is released, so the brief map lock is never held during a DB call.
func (m *OwnerManager) Complete(runID, taskID uuid.UUID, status TaskStatus, result, errMsg, claimedBy string, output map[string]string, branchSelections []string) (CompleteResult, error) {
	return m.CompleteInstance(runID, taskID, uuid.Nil, status, result, errMsg, claimedBy, output, branchSelections, nil)
}

func (m *OwnerManager) CompleteInstance(runID, taskID, taskRunID uuid.UUID, status TaskStatus, result, errMsg, claimedBy string, output map[string]string, branchSelections []string, partitions []pkgtask.Partition) (CompleteResult, error) {
	return m.CompleteInstanceForGeneration(runID, taskID, taskRunID, 0, status, result, errMsg, claimedBy, output, branchSelections, partitions)
}

// CompleteInstanceForGeneration is CompleteInstance fenced to ownerGeneration
// when ownerGeneration > 0. If this manager still holds an older generation
// (re-acquired lease not yet recovered by the dispatch loop) or a superseded
// entry, it reports Owned: false so /internal/complete answers 503
// owner_not_ready and the worker retries once recovery publishes the new
// generation.
func (m *OwnerManager) CompleteInstanceForGeneration(runID, taskID, taskRunID uuid.UUID, ownerGeneration int64, status TaskStatus, result, errMsg, claimedBy string, output map[string]string, branchSelections []string, partitions []pkgtask.Partition) (CompleteResult, error) {
	start := time.Now()
	defer func() {
		metrics.OwnerCompleteDurationSeconds.Observe(time.Since(start).Seconds())
	}()
	or, ok := m.get(runID)
	if !ok || (ownerGeneration > 0 && or.gen != ownerGeneration) {
		return CompleteResult{Owned: false}, nil
	}

	// A container that exits non-zero is NOT reported as a failure: the worker
	// treats "the container ran and told us its result" as a completion and calls
	// sink.Succeeded, so this arrives as status=succeeded carrying result
	// "failure" (internal/worker/completion_sink.go). The SQL lane re-derives the
	// real status from the result string inside completeTask; taking the reported
	// status at face value here recorded the task SUCCEEDED in memory, so the
	// fail_fast branch never ran and every pending sibling of a failed partition
	// kept going. The durable row still went failed, but only on the LATER
	// sink.Failed delivery — after the DAG had advanced — so the row and the
	// owner's state disagreed. One reported outcome, one status, both lanes.
	status = effectiveTerminalStatus(status, result)

	or.mu.Lock()
	if or.stale {
		or.mu.Unlock()
		return CompleteResult{Owned: false}, nil
	}

	// Every transition below is staged on a CLONE and published only after the
	// durable write commits.  Applying to the authoritative state first and
	// writing second meant a failed transaction left the two disagreeing in the
	// one direction that cannot heal: the producer was already terminal in
	// memory, so the worker's redelivery took ApplyCompletion's already-terminal
	// branch, skipped expansion re-planning, and re-persisted the completion with
	// expansion = nil — while this owner's ready queue held instance ids that
	// exist in no row and dispatched them, forever, against a missing row.
	// Staging makes the pair atomic in the only sense that matters: either the
	// rows and the state both advanced, or neither did and the retry replans from
	// scratch.
	staged := or.state.Clone()

	// The worker stamps a TaskRunID on EVERY completion, but this state keys an
	// unfanned task by its catalog id — so ask the state which of the two it
	// stored rather than assuming. See RunState.CompletionIdentity.
	identity := staged.CompletionIdentity(taskID, taskRunID)

	// Skips are owner decisions. A worker can report a gate timeout, but
	// cannot authorize the skip without the matching durable decision.
	if status == TaskStatusFailed && errMsg == GateSkipReason {
		row, err := loadTaskRunByIDOrUnique(m.store.DB(), runID, identity)
		if err != nil {
			or.mu.Unlock()
			return CompleteResult{Owned: true}, err
		}
		if row.GateDecision == GateSkipped {
			status = TaskStatusSkipped
		}
	}
	var branchSkips []uuid.UUID
	if len(branchSelections) > 0 {
		skips, err := m.store.ResolveBranchSkips(runID, taskID, branchSelections)
		if err != nil {
			or.mu.Unlock()
			return CompleteResult{Owned: true}, err
		}
		branchSkips = skips
	}

	var expansion *FanOutExpansion
	var expansionSkipped []SkippedTask
	if status == TaskStatusSucceeded || status == TaskStatusCached {
		if ts, ok := staged.TaskState(identity); !ok || !IsTerminal(ts.Status) {
			// Both identities: the catalog task carries the fanOut wiring, while
			// `identity` names the row that ran. A fanned instance's catalog id
			// resolves to N rows, and the resulting ErrAmbiguousTaskRun would be
			// read below as the task having failed.
			// Planning reads sit outside CompleteTaskOwner's retried transaction.
			// A transient "checkpoint in progress" here used to be copied into
			// the terminal error and committed, so the task and run failed
			// with no fault. Retry the plan on the shared contention budget.
			// A blip that outlasts it fails the completion write (the worker
			// re-sends); it is not the task's result. Any other planning
			// error still fails the task — hiding it would record success.
			var exp *FanOutExpansion
			planErr := withStoreBusyRetry(func() error {
				planned, err := m.store.PlanFanOutExpansionForRow(runID, taskID, identity, partitions)
				if err != nil {
					return err
				}
				exp = planned
				return nil
			})
			switch {
			case planErr == nil:
				if exp != nil && len(exp.Groups) > 0 {
					expansion = exp
					expansionSkipped = staged.ApplyExpansion(exp)
					m.seedFanOutPolicies(staged, exp)
				}
			case errors.Is(planErr, ErrAmbiguousTaskRun):
				// The successor group already has N rows, so the planner cannot
				// find a unique template.  That means a previous delivery's write
				// DID land even though this owner saw it fail (a commit the client
				// never got the ack for) and then rolled its staged state back.
				// Failing the producer here would kill a group that is already
				// materialized; adopt the durable rows instead, which is the same
				// reconstruction recovery performs on takeover.
				log.Warn("owner manager: fan-out group already expanded durably; adopting persisted rows",
					"run_id", runID, "task_id", taskID, "error", planErr)
				if err := m.adoptPersistedExpansion(staged, runID); err != nil {
					or.mu.Unlock()
					return CompleteResult{Owned: true}, err
				}
			default:
				if isStoreContentionErr(planErr) {
					or.mu.Unlock()
					return CompleteResult{Owned: true}, planErr
				}
				status = TaskStatusFailed
				if errMsg == "" {
					errMsg = planErr.Error()
				}
			}
		}
	}

	if status == TaskStatusFailed {
		// fail_fast is about to decide which siblings it can still cancel, and
		// that turns on which of them have actually STARTED — a distinction this
		// state cannot make on its own, because a dispatch is recorded when a
		// peer accepts the push, not when its worker creates the container.
		// Refresh it from the durable rows first; runtime_id is the marker both
		// lanes use (see taskRunStarted). Best effort: a read failure leaves the
		// flags as they were, which can only make the cancel more conservative.
		if catalogID, isInstance := staged.CatalogTaskID(identity); isInstance {
			if rows, rErr := m.store.TaskRunsForTask(runID, catalogID); rErr == nil {
				staged.SyncStartedFromRows(rows)
			} else {
				log.Warn("owner manager: could not refresh fan-out group start state",
					"run_id", runID, "task_id", catalogID, "error", rErr)
			}
		}
	}

	res := staged.ApplyCompletion(identity, status, branchSkips)
	if len(expansionSkipped) > 0 {
		res.Skipped = append(expansionSkipped, res.Skipped...)
		staged.prependCompletionSkips(identity, expansionSkipped)
	}
	if staged.SequenceExhausted() {
		// A transition could not be stamped, so the result is not Durable and
		// the block below would persist nothing yet still report success.
		// Discard the staged state and fail the completion like a failed write.
		or.mu.Unlock()
		return CompleteResult{Owned: true}, fmt.Errorf("%w: run %s", ErrTerminalSequenceExhausted, runID)
	}
	if !res.Applied {
		// The DAG had already advanced for this task when this completion arrived
		// — most often a worker re-delivering the identical envelope after this
		// handler answered 503 for transient contention.  Logged rather than
		// swallowed: a re-delivery means the first delivery's durable write may
		// never have landed.
		log.Warn("owner manager: completion re-delivered for an already-terminal task",
			"run_id", runID, "task_id", taskID, "status", status,
			"terminal_sequence", res.TerminalSequence, "repersisting", res.Durable())
	}

	// Persist only what this owner actually stamped.  A re-delivery replays the
	// first delivery's sequence and skips, so the retry re-writes the same
	// terminal rows and repairs a write that never landed.  A result with nothing
	// stamped must never be written: CompleteTaskOwner would set
	// terminal_sequence = 0, and recovery reads the terminal tail with
	// `terminal_sequence > ?`, so the row would be invisible to a future takeover.
	if res.Durable() {
		if err := m.store.CompleteTaskOwner(runID, identity, status, result, errMsg, claimedBy, output, branchSelections, res.TerminalSequence, or.gen, res.Skipped, expansion); err != nil {
			// The staged state is dropped on the floor: nothing was published, so
			// the authoritative state still shows this task in flight and the
			// worker's retry re-plans the expansion and re-stamps the same
			// sequence from an unchanged cursor.  Publishing here is what created
			// instance ids with no rows behind them.
			or.mu.Unlock()
			return CompleteResult{Owned: true}, err
		}
		// The write landed — publish the staged transition.
		or.state = staged

		// Checkpoint on cadence (best-effort: a failed checkpoint is recoverable
		// from the durable terminal rows, so it must not fail the completion).
		or.checkpointMaybe()
	}
	// A result with nothing durable is a no-op replay (or a completion for a task
	// this state never tracked); its staged copy is discarded for the same reason
	// a failed commit's is — nothing was written, so nothing may be published.

	complete := or.state.IsComplete()
	hasFailures := or.state.HasFailures()
	// A fan-out group's duration is measured from its first instance's dispatch
	// to the completion that made its last instance terminal — the transition
	// this call just applied. Taken inside the run lock (it mutates the
	// already-reported set), observed outside it.
	resolvedGroups := or.state.TakeResolvedGroups()
	or.mu.Unlock()

	if len(resolvedGroups) > 0 {
		alias := m.jobAliasForRun(runID)
		for _, g := range resolvedGroups {
			if g.Duration <= 0 {
				// Start unknown (the group's first dispatch predates this
				// owner's takeover); reporting a bogus duration is worse than
				// reporting none.
				continue
			}
			name := g.TaskName
			if name == "" {
				name = g.TaskID.String()
			}
			metrics.FanOutGroupDurationSeconds.WithLabelValues(alias, name).Observe(g.Duration.Seconds())
		}
	}

	// When the DAG is complete, finalize the run.  This makes the owner the
	// authoritative finalizer, which is essential after a takeover (the original
	// node's waitForRunCompletion is gone); in the normal case the triggering
	// node's waitForRunCompletion also calls store.Complete, which is an
	// idempotent no-op once we have set the terminal status.  Done after the run
	// lock is released so the finalize DB call doesn't extend the critical
	// section.
	if complete {
		var runErr error
		if hasFailures {
			runErr = fmt.Errorf("run %s completed with failed task(s)", runID)
		}
		if cErr := m.store.Complete(runID, runErr); errors.Is(cErr, ErrRunHasPendingWork) {
			// A per-partition retry was accepted into this run after the owner
			// saw it drain. RetryPartition dropped the run's checkpoints so a
			// recovering owner replays the rows from scratch and finds the
			// reset instance; every snapshot THIS owner holds predates the
			// retry and says the run is complete. Dropping with a forced
			// checkpoint (or keeping the one written on cadence moments ago)
			// would hand recovery exactly that stale state: it would replay
			// only the terminal rows after it, never see the pending retry,
			// and leave the run running forever. Release without a checkpoint
			// and discard any written since the retry, so recovery rebuilds
			// from the post-retry truth.
			log.Error("owner manager: run left running for a pending partition retry the owner cannot execute; releasing it for recovery", "run_id", runID, "error", cErr)
			if rErr := m.Release(runID); rErr != nil {
				log.Error("owner manager: failed to discard checkpoints after a refused completion", "run_id", runID, "error", rErr)
			}
			return CompleteResult{Ready: res.Ready, Complete: complete, Owned: true}, nil
		} else if cErr != nil {
			log.Error("owner manager: run finalize failed", "run_id", runID, "error", cErr)
		}
		m.Drop(runID)
	}

	return CompleteResult{Ready: res.Ready, Complete: complete, Owned: true}, nil
}

// WithReclaimInterval overrides the floor between owner-side expired-claim
// queries for one run.  Zero or negative restores the default.
func (m *OwnerManager) WithReclaimInterval(d time.Duration) *OwnerManager {
	if d <= 0 {
		d = defaultOwnerReclaimInterval
	}
	m.reclaimInterval = d
	return m
}

// ReclaimExpiredClaims returns this run's in-flight tasks whose worker claim
// lease has lapsed to the ready queue, and reports which it re-queued.
//
// It closes the one hole the two existing reapers leave between them.  A worker
// that dies mid-task leaves its row `running` with a dead claim_expires_at.
// Claimer.ReclaimExpired will not touch it — its live-lease guard deliberately
// skips rows belonging to a run whose owner is alive, so the reaper can never
// race the owner's dispatch loop.  The owner, meanwhile, only ever re-queued
// in-flight work on TAKEOVER (Recover → requeueRunning); for a run whose owner
// is perfectly healthy, the instance stayed `running` in memory forever,
// consuming a fanOut.maxParallel slot and blocking the run from ever completing.
//
// The durable claim_expires_at is authoritative, not the owner's own
// LeaseExpiresAtMs: a worker renews its claim lease directly and never tells the
// owner, so the in-memory copy is only a filter (see RunState.AnyLeaseOverdue) —
// it can over-report, never under-report, and the query settles it.
//
// The reset and the re-queue happen under the run's own lock, so this cannot
// race the dispatch it feeds.  Returns nil for a run this node does not own.
func (m *OwnerManager) ReclaimExpiredClaims(runID uuid.UUID) []uuid.UUID {
	or, ok := m.get(runID)
	if !ok {
		return nil
	}
	or.mu.Lock()
	stale := or.stale
	or.mu.Unlock()
	if stale {
		// Only retry Release when this stale entry is still the map's active
		// entry (a failed checkpoint-invalidation Release kept it there). A
		// superseded entry replaced by a newer generation is already out of
		// m.runs and must not release the new generation.
		if current, ok := m.get(runID); ok && current == or {
			if err := m.Release(runID); err != nil {
				log.Warn("owner manager: stale run release still failing; will retry", "run_id", runID, "error", err)
			}
		}
		return nil
	}
	or.mu.Lock()
	defer or.mu.Unlock()
	if or.stale {
		return nil
	}

	now := time.Now()
	// Two cheap gates before the query, in order of cost: nothing in flight whose
	// lease looks overdue, or a reap already run recently for this run.  Together
	// they keep the steady state at zero queries and the worst case at one per
	// run per interval, even for a task that legitimately outlives the owner's
	// (never-renewed) copy of its lease.
	if !or.state.AnyLeaseOverdue(now.UnixMilli()) {
		return nil
	}
	if now.Sub(or.lastReap) < m.reclaimInterval {
		return nil
	}
	or.lastReap = now

	rows, err := m.store.ReclaimOwnerExpiredClaims(runID, or.gen)
	if err != nil {
		log.Warn("owner manager: expired-claim reap failed", "run_id", runID, "error", err)
		return nil
	}
	requeued := or.state.RequeueExpiredRows(rows)
	if len(requeued) > 0 {
		log.Warn("run owner: re-queued tasks whose worker claim lease expired",
			"run_id", runID, "generation", or.gen, "count", len(requeued))
	}
	return requeued
}

// adoptPersistedExpansion rebuilds a fan-out group's in-memory nodes from the
// run's durable instance rows.  It is the "reload from rows" arm of the staged
// completion path: when the planner reports the successor template is ambiguous,
// the group is already materialized in the DB and the owner must adopt it rather
// than fail the producer. Row acquisition or malformed dependency lists abort
// the staged completion; catalog scheduling metadata remains best-effort.
func (m *OwnerManager) adoptPersistedExpansion(state *RunState, runID uuid.UUID) error {
	if state == nil || m.store == nil || m.store.DB() == nil {
		return nil
	}
	var rows []models.TaskRun
	if err := m.store.DB().Where("job_run_id = ?", runID).Find(&rows).Error; err != nil {
		log.Warn("owner manager: could not load rows to adopt persisted expansion",
			"run_id", runID, "error", err)
		return fmt.Errorf("adopt persisted fan-out rows: %w", err)
	}
	var catalog []models.Task
	var jobRun models.JobRun
	if err := m.store.DB().Select("job_id").First(&jobRun, "id = ?", runID).Error; err == nil {
		if err := m.store.DB().Where("job_id = ?", jobRun.JobID).Find(&catalog).Error; err != nil {
			log.Warn("owner manager: could not load catalog to adopt persisted expansion",
				"run_id", runID, "error", err)
		}
	}
	return state.RehydrateInGroupEdges(rows, catalog)
}

// seedFanOutPolicies records each freshly-expanded group's fanOut.failurePolicy
// on the run state.  It is read from the catalog Task rows rather than carried
// on the expansion payload so there is exactly one source of truth for fanOut
// config, shared with the recovery path (RehydrateInGroupEdges).  A lookup
// failure leaves the policy unset, which normalizes to the schema default
// (fail_fast) rather than silently switching the group to `continue`.
func (m *OwnerManager) seedFanOutPolicies(state *RunState, exp *FanOutExpansion) {
	if state == nil || exp == nil || len(exp.Groups) == 0 || m.store == nil || m.store.DB() == nil {
		return
	}
	ids := make([]uuid.UUID, 0, len(exp.Groups))
	for _, g := range exp.Groups {
		if g.TaskID != uuid.Nil {
			ids = append(ids, g.TaskID)
		}
	}
	if len(ids) == 0 {
		return
	}
	var tasks []models.Task
	if err := m.store.DB().Select("id", "fan_out_config").Where("id IN ?", ids).Find(&tasks).Error; err != nil {
		log.Warn("owner manager: fan-out policy lookup failed", "error", err)
		return
	}
	for i := range tasks {
		fo, err := decodeFanOutConfig(tasks[i].FanOutConfig)
		if err != nil || fo == nil {
			continue
		}
		state.SetGroupFailurePolicy(tasks[i].ID, fo.FailurePolicy)
	}
}

// jobAliasForRun resolves the run's job alias for metric labelling.  Metric
// labels must be bounded and stable, so an unresolvable alias falls back to
// "unknown" rather than a per-run UUID.
func (m *OwnerManager) jobAliasForRun(runID uuid.UUID) string {
	if m.store == nil || m.store.DB() == nil {
		return "unknown"
	}
	var row struct{ Alias string }
	err := m.store.DB().
		Table("job_runs").
		Select("jobs.alias AS alias").
		Joins("join jobs on jobs.id = job_runs.job_id").
		Where("job_runs.id = ?", runID).
		Take(&row).Error
	if err == nil && row.Alias != "" {
		return row.Alias
	}
	return "unknown"
}

// Drop releases the run's in-memory state (on completion or lease loss).  A
// final checkpoint is forced so a subsequent takeover replays the least tail.
//
// The checkpoint is written BEFORE the run is forgotten, and that order is
// load-bearing against a concurrent partition retry. Forgetting first leaves a
// window in which Release finds the run untracked, returns without marking it
// stale and without deleting its checkpoints — and then this forced "run is
// complete" snapshot lands after the store's DeleteCheckpoints and survives,
// so the next recovery restores a complete run and never dispatches the reset
// instance. Writing first means Release either still sees the run (marks it
// stale, so this write is a no-op) or runs afterwards and deletes what was
// written.
func (m *OwnerManager) Drop(runID uuid.UUID) {
	or, ok := m.get(runID)
	if !ok {
		return
	}
	or.mu.Lock()
	or.checkpointForce()
	or.mu.Unlock()
	if m.dropMidpoint != nil {
		m.dropMidpoint(runID)
	}
	m.forget(runID)
}

// Release forgets a run WITHOUT checkpointing its in-memory state and discards
// every checkpoint it has on disk. It is for the case where that state is
// known to be stale — the store refused the owner's completion because a
// per-partition retry reopened work the state never saw — and a recovering
// owner must rebuild from the rows instead.
//
// The order is load-bearing. The run is marked stale under its own lock
// first, so a completion that captured the pointer cannot checkpoint it
// afterwards; then the checkpoints are deleted while this owner still holds
// the run; only then is the run forgotten. Forgetting it first would open a
// window in which a recovery tick restores a checkpoint the invalidation has
// not reached yet, into a fresh owner that would never see the reset row.
func (m *OwnerManager) Release(runID uuid.UUID) error {
	m.mu.Lock()
	or, ok := m.runs[runID]
	// Stamp the invalidation even when the run is NOT tracked. That case is
	// not "nothing to do": a run that just completed was already dropped, and
	// the dispatch loop's next tick is rebuilding it from the rows right now.
	// That rebuild started before the reopen committed, so its view is the
	// stale one and put has to refuse it.
	m.stampInvalidationLocked(runID)
	m.mu.Unlock()
	if !ok {
		return nil
	}
	or.mu.Lock()
	or.stale = true
	or.mu.Unlock()
	if err := m.store.InvalidateRunCheckpoints(runID); err != nil {
		// The stale snapshot is still on disk. Keep the run (stale, so it
		// never checkpoints again) rather than let a recovery tick restore
		// it; the caller reports the error.
		return err
	}
	// Already stamped above, so this only removes the entry.
	m.forget(runID)
	return nil
}
