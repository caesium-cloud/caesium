package run

import (
	"math"
	"sync"
	"testing"
	"time"

	"github.com/caesium-cloud/caesium/internal/jobdef/testutil"
	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// seedTwoTaskRun creates a job with tasks a -> b (edge) and pending task_runs,
// returning the run ID and the two task IDs.  Task a is claimed by claimedBy.
func seedTwoTaskRun(t *testing.T, db *gorm.DB, store *Store, claimedBy string) (uuid.UUID, uuid.UUID, uuid.UUID) {
	t.Helper()
	now := time.Now().UTC()
	trigger := &models.Trigger{ID: uuid.New(), Alias: "om-trig-" + uuid.NewString()[:8], Type: models.TriggerTypeCron, CreatedAt: now, UpdatedAt: now}
	require.NoError(t, db.Create(trigger).Error)
	job := &models.Job{ID: uuid.New(), Alias: "om-job-" + uuid.NewString()[:8], TriggerID: trigger.ID, CreatedAt: now, UpdatedAt: now}
	require.NoError(t, db.Create(job).Error)
	runRecord, err := store.Start(job.ID, &trigger.ID)
	require.NoError(t, err)
	atom := &models.Atom{ID: uuid.New(), Engine: models.AtomEngineDocker, Image: "alpine:3.23", Command: `["echo","x"]`, CreatedAt: now, UpdatedAt: now}
	require.NoError(t, db.Create(atom).Error)

	a := &models.Task{ID: uuid.New(), JobID: job.ID, AtomID: atom.ID, Name: "a", Position: 0, CreatedAt: now, UpdatedAt: now}
	b := &models.Task{ID: uuid.New(), JobID: job.ID, AtomID: atom.ID, Name: "b", Position: 1, CreatedAt: now, UpdatedAt: now}
	require.NoError(t, db.Create([]*models.Task{a, b}).Error)
	require.NoError(t, db.Create(&models.TaskEdge{ID: uuid.New(), JobID: job.ID, FromTaskID: a.ID, ToTaskID: b.ID, CreatedAt: now}).Error)

	mk := func(task *models.Task, claimed string, outstanding int) {
		require.NoError(t, db.Create(&models.TaskRun{
			ID: uuid.New(), JobRunID: runRecord.ID, TaskID: task.ID, AtomID: atom.ID,
			Engine: atom.Engine, Image: atom.Image, Command: atom.Command,
			Status: string(TaskStatusPending), ClaimedBy: claimed, Attempt: 1, MaxAttempts: 1,
			OutstandingPredecessors: outstanding, CreatedAt: now, UpdatedAt: now,
		}).Error)
	}
	mk(a, claimedBy, 0)
	mk(b, "", 1)
	return runRecord.ID, a.ID, b.ID
}

func TestOwnerManager_AdoptCompleteAdvancesAndCheckpoints(t *testing.T) {
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	store := NewStore(db)
	runID, taskA, taskB := seedTwoTaskRun(t, db, store, "node-1")

	// Events:1 so every completion triggers a checkpoint (easy to assert).
	mgr := NewOwnerManager(store, CheckpointConfig{Events: 1, Interval: time.Hour, KeepFulls: 3})
	require.NoError(t, mgr.Adopt(runID, 1))

	ready := mgr.Ready(runID)
	require.Equal(t, []uuid.UUID{taskA}, ready, "root task a should be ready after adopt")

	res, err := mgr.Complete(runID, taskA, TaskStatusSucceeded, "success", "", "node-1", nil, nil)
	require.NoError(t, err)
	require.True(t, res.Owned)
	require.False(t, res.Complete)
	require.Equal(t, []uuid.UUID{taskB}, res.Ready, "completing a should ready b")

	// a's terminal row is durably written with terminal_sequence stamped.
	var aRow models.TaskRun
	require.NoError(t, db.Where("job_run_id = ? AND task_id = ?", runID, taskA).First(&aRow).Error)
	require.Equal(t, string(TaskStatusSucceeded), aRow.Status)
	require.Equal(t, int64(1), aRow.TerminalSequence)

	// A checkpoint was written (Events:1 cadence).
	cp, err := store.LatestFullCheckpoint(runID)
	require.NoError(t, err)
	require.NotNil(t, cp, "a checkpoint should have been written")

	// Completing b finishes the run.
	res, err = mgr.Complete(runID, taskB, TaskStatusSucceeded, "success", "", "", nil, nil)
	require.NoError(t, err)
	require.True(t, res.Complete, "run should be complete after b")
}

// TestOwnerManager_RecoverThenLoopFlow mimics the live wiring exactly: the
// dispatch loop Recovers an owned run (not Adopt), pulls ReadyForDispatch,
// MarkDispatched, then a completion arrives via Complete.  This reproduces the
// production path to catch wiring/persistence bugs the Adopt-based test misses.
func TestOwnerManager_RecoverThenLoopFlow(t *testing.T) {
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	store := NewStore(db)
	runID, taskA, taskB := seedTwoTaskRun(t, db, store, "node-1")

	mgr := NewOwnerManager(store, CheckpointConfig{Events: 1, Interval: time.Hour, KeepFulls: 3})

	// Loop tick 1: not owned yet → Recover, then dispatch the ready root.
	require.False(t, mgr.Owns(runID))
	_, err := mgr.Recover(runID, 1)
	require.NoError(t, err)
	require.True(t, mgr.Owns(runID), "Recover must persist the run in the manager")

	ready := mgr.ReadyForDispatch(runID)
	require.Len(t, ready, 1)
	require.Equal(t, taskA, ready[0].TaskID, "root a should be ready after recover")

	mgr.MarkDispatched(runID, taskA, "node-1", 1, 0)
	require.Empty(t, mgr.ReadyForDispatch(runID), "dispatched root must leave the ready queue")

	// Loop tick 2: still owned → must NOT re-Recover (which would discard state).
	require.True(t, mgr.Owns(runID), "run must stay owned across ticks")

	// Completion arrives at HandleComplete → Complete.
	res, err := mgr.Complete(runID, taskA, TaskStatusSucceeded, "success", "", "node-1", nil, nil)
	require.NoError(t, err)
	require.True(t, res.Owned, "the run is owned, completion must take the in-memory path")
	require.Equal(t, []uuid.UUID{taskB}, res.Ready, "completing a must advance and ready b")

	var aRow models.TaskRun
	require.NoError(t, db.Where("job_run_id = ? AND task_id = ?", runID, taskA).First(&aRow).Error)
	require.Equal(t, string(TaskStatusSucceeded), aRow.Status)
	require.Greater(t, aRow.TerminalSequence, int64(0), "owner completion must stamp a terminal_sequence > 0")
}

// A recovered owner whose terminal_sequence is already math.MaxInt64 (a
// corrupted row) used to wrap B's stamp to math.MinInt64. The result was not
// Durable, so Complete wrote nothing yet answered Owned with no error and the
// dispatch handler acknowledged the completion with 200.
func TestOwnerManager_ExhaustedSequenceFailsCompletion(t *testing.T) {
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	store := NewStore(db)
	runID, taskA, taskB := seedTwoTaskRun(t, db, store, "")
	require.NoError(t, db.Model(&models.TaskRun{}).
		Where("job_run_id = ? AND task_id = ?", runID, taskA).
		Updates(map[string]any{"status": string(TaskStatusSucceeded), "terminal_sequence": int64(math.MaxInt64)}).Error)

	mgr := NewOwnerManager(store, CheckpointConfig{Events: 1, Interval: time.Hour, KeepFulls: 3})
	_, err := mgr.Recover(runID, 1)
	require.NoError(t, err)
	ready := mgr.ReadyForDispatch(runID)
	require.Len(t, ready, 1)
	require.Equal(t, taskB, ready[0].TaskID)
	mgr.MarkDispatched(runID, taskB, "node-1", 1, 0)
	require.NoError(t, db.Model(&models.TaskRun{}).
		Where("job_run_id = ? AND task_id = ?", runID, taskB).
		Updates(map[string]any{"status": string(TaskStatusRunning), "claimed_by": "node-1"}).Error)

	res, err := mgr.Complete(runID, taskB, TaskStatusSucceeded, "success", "", "node-1", nil, nil)
	require.ErrorIs(t, err, ErrTerminalSequenceExhausted)
	require.True(t, res.Owned)

	var bRow models.TaskRun
	require.NoError(t, db.Where("job_run_id = ? AND task_id = ?", runID, taskB).First(&bRow).Error)
	require.Equal(t, string(TaskStatusRunning), bRow.Status, "an unstamped completion must not be written")
	or, ok := mgr.get(runID)
	require.True(t, ok)
	bState, known := or.state.TaskState(taskB)
	require.True(t, known)
	require.False(t, IsTerminal(bState.Status), "an unstamped completion must not be published")
	require.Equal(t, int64(math.MaxInt64), or.state.Sequence(), "the cursor must not wrap")
}

// A failed reset must leave recovery unpublished. Otherwise a checkpoint that
// predates dispatch makes the task ready in memory while its durable row still
// holds the dead worker's claim, and every replacement dispatch is rejected.
func TestOwnerManager_RecoverRetriesFailedClaimReset(t *testing.T) {
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	store := NewStore(db)
	runID, taskA, taskB := seedTwoTaskRun(t, db, store, "")
	cfg := CheckpointConfig{Events: 1, Interval: time.Hour, KeepFulls: 3}
	previous := NewOwnerManager(store, cfg)
	require.NoError(t, previous.Adopt(runID, 1))
	previous.Drop(runID) // Persist the checkpoint before the worker claims a.
	checkpoint, err := store.LatestFullCheckpoint(runID)
	require.NoError(t, err)
	require.NotNil(t, checkpoint)
	require.NoError(t, store.ClaimTaskForDispatch(runID, taskA, "dead-worker", 1, time.Minute, true))
	var before models.TaskRun
	require.NoError(t, db.Where("job_run_id = ? AND task_id = ?", runID, taskA).First(&before).Error)

	armed := failNextUpdate(t, db)
	armed.Store(true)
	mgr := NewOwnerManager(store, cfg)
	_, err = mgr.Recover(runID, 2)
	require.ErrorContains(t, err, "injected durable write failure")
	require.False(t, armed.Load(), "the reset must actually hit the failed UPDATE")
	require.False(t, mgr.Owns(runID), "a failed reset must not publish ownership")
	require.Empty(t, mgr.ReadyForDispatch(runID))
	afterCheckpoint, err := store.LatestFullCheckpoint(runID)
	require.NoError(t, err)
	require.Equal(t, checkpoint, afterCheckpoint, "failed recovery must not write a generation checkpoint")
	var after models.TaskRun
	require.NoError(t, db.First(&after, "id = ?", before.ID).Error)
	require.Equal(t, before.Status, after.Status)
	require.Equal(t, before.ClaimedBy, after.ClaimedBy)
	require.Equal(t, before.ClaimExpiresAt, after.ClaimExpiresAt)

	// The next dispatch tick recovers again, clears the claim, and can execute
	// both the lost root and its successor through the normal owner path.
	_, err = mgr.Recover(runID, 2)
	require.NoError(t, err)
	require.True(t, mgr.Owns(runID))
	for index, taskID := range []uuid.UUID{taskA, taskB} {
		ready := mgr.ReadyForDispatch(runID)
		require.Len(t, ready, 1)
		require.Equal(t, taskID, ready[0].TaskID)
		require.NoError(t, store.ClaimTaskForDispatch(runID, taskID, "replacement-worker", 2, time.Minute, true))
		mgr.MarkDispatched(runID, ready[0].ExecutionRef(), "replacement-worker", ready[0].Attempt, 0)
		result, err := mgr.Complete(runID, ready[0].ExecutionRef(), TaskStatusSucceeded, "success", "", "replacement-worker", nil, nil)
		require.NoError(t, err)
		require.Equal(t, index == 1, result.Complete)
	}
}

// TestOwnerManager_RedeliveredCompletionKeepsTerminalSequence covers the worker
// re-delivering an identical completion (it re-POSTs /internal/complete when the
// owner answers 503 for transient dqlite contention).  The second delivery must
// not stamp terminal_sequence = 0 over the sequence the first one wrote:
// recovery reads the terminal tail with `terminal_sequence > ?`, so a zeroed row
// is invisible to replay and the task is re-dispatched after a takeover.
func TestOwnerManager_RedeliveredCompletionKeepsTerminalSequence(t *testing.T) {
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	store := NewStore(db)
	runID, taskA, _ := seedTwoTaskRun(t, db, store, "node-1")

	mgr := NewOwnerManager(store, CheckpointConfig{Events: 1, Interval: time.Hour, KeepFulls: 3})
	require.NoError(t, mgr.Adopt(runID, 1))

	_, err := mgr.Complete(runID, taskA, TaskStatusSucceeded, "success", "", "node-1", nil, nil)
	require.NoError(t, err)

	var row models.TaskRun
	require.NoError(t, db.Where("job_run_id = ? AND task_id = ?", runID, taskA).First(&row).Error)
	stamped := row.TerminalSequence
	require.Greater(t, stamped, int64(0), "first completion must stamp a terminal_sequence > 0")

	// The worker re-POSTs the identical envelope.
	_, err = mgr.Complete(runID, taskA, TaskStatusSucceeded, "success", "", "node-1", nil, nil)
	require.NoError(t, err)

	require.NoError(t, db.Where("job_run_id = ? AND task_id = ?", runID, taskA).First(&row).Error)
	require.Equal(t, stamped, row.TerminalSequence,
		"a re-delivered completion must not overwrite the stamped terminal_sequence")
	require.Equal(t, string(TaskStatusSucceeded), row.Status)

	// The row is still visible to recovery replay.
	rows, err := store.TerminalTaskRunsSince(runID, 0)
	require.NoError(t, err)
	require.Len(t, rows, 1, "the terminal row must remain visible to recovery replay")
	require.Equal(t, taskA, rows[0].TaskID)
}

// A final worker attempt reports its runtime result, then the retry loop may
// report the returned error. That second envelope must preserve the first one.
func TestOwnerManager_GenericFailurePreservesRuntimeOutcome(t *testing.T) {
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	store := NewStore(db)
	runID, taskA, _ := seedTwoTaskRun(t, db, store, "node-1")
	mgr := NewOwnerManager(store, CheckpointConfig{Events: 1, Interval: time.Hour, KeepFulls: 3})
	require.NoError(t, mgr.Adopt(runID, 1))
	_, err := mgr.Complete(runID, taskA, TaskStatusFailed, "resource_failure", "runtime OOM", "node-1", nil, nil)
	require.NoError(t, err)
	var before models.TaskRun
	require.NoError(t, db.Where("job_run_id = ? AND task_id = ?", runID, taskA).First(&before).Error)
	_, err = mgr.Complete(runID, taskA, TaskStatusFailed, "", "attempts exhausted", "node-1", nil, nil)
	require.NoError(t, err)
	var after models.TaskRun
	require.NoError(t, db.First(&after, "id = ?", before.ID).Error)
	require.Equal(t, "resource_failure", after.Result)
	require.Equal(t, before.Error, after.Error)
	require.Equal(t, before.CompletedAt, after.CompletedAt)
	require.Equal(t, before.TerminalSequence, after.TerminalSequence)
}

// TestOwnerManager_RedeliveryAfterFailedPersistWritesTerminalRows models the
// case that makes the re-delivery live: the first delivery advanced the DAG in
// memory and then its durable write failed (transient contention → 503), so the
// worker retried.  The retry must write the terminal rows the first delivery
// decided — the completed task at its stamped sequence, and every skip it
// produced — rather than dropping them because the state is already terminal.
//
// The failed persist is modelled by advancing the owner's in-memory state
// directly (exactly what Complete does before calling CompleteTaskOwner) and
// then delivering the completion through Complete.
func TestOwnerManager_RedeliveryAfterFailedPersistWritesTerminalRows(t *testing.T) {
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	store := NewStore(db)
	runID, taskA, taskB := seedTwoTaskRun(t, db, store, "node-1")

	mgr := NewOwnerManager(store, CheckpointConfig{Events: 1, Interval: time.Hour, KeepFulls: 3})
	require.NoError(t, mgr.Adopt(runID, 1))

	// Delivery 1: DAG advances in memory (b is branch-skipped), durable write fails.
	or, ok := mgr.get(runID)
	require.True(t, ok)
	first := or.state.ApplyCompletion(taskA, TaskStatusSucceeded, []uuid.UUID{taskB})
	require.True(t, first.Applied)
	require.Len(t, first.Skipped, 1)

	var aRow models.TaskRun
	require.NoError(t, db.Where("job_run_id = ? AND task_id = ?", runID, taskA).First(&aRow).Error)
	require.Equal(t, string(TaskStatusPending), aRow.Status, "the failed persist wrote nothing")

	// Delivery 2: the worker retries the identical envelope.
	res, err := mgr.Complete(runID, taskA, TaskStatusSucceeded, "success", "", "node-1", nil, []string{"selected"})
	require.NoError(t, err)
	require.True(t, res.Owned)

	require.NoError(t, db.Where("job_run_id = ? AND task_id = ?", runID, taskA).First(&aRow).Error)
	require.Equal(t, string(TaskStatusSucceeded), aRow.Status)
	require.Equal(t, first.TerminalSequence, aRow.TerminalSequence,
		"the retry must persist the sequence the first delivery stamped")

	var bRow models.TaskRun
	require.NoError(t, db.Where("job_run_id = ? AND task_id = ?", runID, taskB).First(&bRow).Error)
	require.Equal(t, string(TaskStatusSkipped), bRow.Status,
		"the retry must persist the skip the first delivery decided")
	require.Equal(t, first.Skipped[0].TerminalSequence, bRow.TerminalSequence)

	// Both terminal rows replay in sequence order after a takeover.
	rows, err := store.TerminalTaskRunsSince(runID, 0)
	require.NoError(t, err)
	require.Len(t, rows, 2, "both terminal rows must be visible to recovery replay")
}

// TestOwnerManager_ConcurrentRunsNoDeadlock exercises several runs through the
// manager concurrently (adopt, ready, dispatch, complete) to validate the
// per-run-mutex design: independent runs must proceed in parallel without
// deadlock or data race (run with -race).
func TestOwnerManager_ConcurrentRunsNoDeadlock(t *testing.T) {
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	store := NewStore(db)
	mgr := NewOwnerManager(store, CheckpointConfig{Events: 1, Interval: time.Hour, KeepFulls: 3})

	const runs = 8
	type runInfo struct {
		runID, a, b uuid.UUID
	}
	infos := make([]runInfo, runs)
	for i := range infos {
		rid, a, b := seedTwoTaskRun(t, db, store, "node-1")
		// Simulate both tasks having been claimed by this node (HandleDispatch
		// does this in the real flow) so the owner-completion claim fence passes.
		require.NoError(t, db.Model(&models.TaskRun{}).Where("job_run_id = ?", rid).Update("claimed_by", "node-1").Error)
		infos[i] = runInfo{rid, a, b}
		require.NoError(t, mgr.Adopt(rid, 1))
	}

	var wg sync.WaitGroup
	for _, info := range infos {
		wg.Add(1)
		go func(info runInfo) {
			defer wg.Done()
			// Drive the run to completion through the manager API concurrently.
			_ = mgr.ReadyForDispatch(info.runID)
			mgr.MarkDispatched(info.runID, info.a, "node-1", 1, 0)
			if _, err := mgr.Complete(info.runID, info.a, TaskStatusSucceeded, "success", "", "node-1", nil, nil); err != nil {
				t.Errorf("complete a: %v", err)
			}
			mgr.MarkDispatched(info.runID, info.b, "node-1", 1, 0)
			if _, err := mgr.Complete(info.runID, info.b, TaskStatusSucceeded, "success", "", "node-1", nil, nil); err != nil {
				t.Errorf("complete b: %v", err)
			}
		}(info)
	}

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("concurrent run operations deadlocked")
	}

	// Every run finished and was dropped on completion.
	for _, info := range infos {
		require.False(t, mgr.Owns(info.runID), "completed run should be dropped: %s", info.runID)
	}
}

func TestOwnerManager_CompleteUnownedRunFallsBack(t *testing.T) {
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	store := NewStore(db)
	mgr := NewOwnerManager(store, CheckpointConfig{})

	res, err := mgr.Complete(uuid.New(), uuid.New(), TaskStatusSucceeded, "success", "", "n", nil, nil)
	require.NoError(t, err)
	require.False(t, res.Owned, "an unowned run must report Owned=false so the caller falls back")
}

// TestOwnerManager_ReacquiringRunAtHigherGenerationReplacesStaleState pins the
// lease-loss + re-acquisition path: if node A owned a run at gen 1, lost it to
// node B (gen 2), and took it back at gen 3, OwnsGeneration must report false
// for gen 3, CompleteInstanceForGeneration must not apply gen-3 completions to
// stale gen-1 state, and Recover(runID, 3) must replace the stale entry, reset
// gen-2 in-flight tasks, and finish the run at gen 3.
func TestOwnerManager_ReacquiringRunAtHigherGenerationReplacesStaleState(t *testing.T) {
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	store := NewStore(db)
	runID, taskA, taskB := seedTwoTaskRun(t, db, store, "")
	cfg := CheckpointConfig{Events: 1, Interval: time.Hour, KeepFulls: 3}

	mgrA := NewOwnerManager(store, cfg)
	require.NoError(t, mgrA.Adopt(runID, 1))
	require.NoError(t, store.ClaimTaskForDispatch(runID, taskA, "worker-gen1", 1, time.Minute, true))
	mgrA.MarkDispatched(runID, taskA, "worker-gen1", 1, time.Now().Add(time.Minute).UnixMilli())

	// Peer B takes over at generation 2, resets gen-1's task, and claims taskA
	// on a different worker at owner_generation = 2.
	_, err := store.ResetOwnerInFlightTasks(runID, 2)
	require.NoError(t, err)
	require.NoError(t, store.ClaimTaskForDispatch(runID, taskA, "dead-worker-gen2", 2, time.Minute, true))

	// Node A re-acquires the lease at generation 3 while still holding stale
	// gen-1 state in memory.
	require.True(t, mgrA.Owns(runID))
	require.True(t, mgrA.OwnsGeneration(runID, 1))
	require.False(t, mgrA.OwnsGeneration(runID, 3))

	// A completion arriving for generation 3 before recovery must not be
	// applied against the stale generation-1 state.
	unready, err := mgrA.CompleteInstanceForGeneration(runID, taskA, uuid.Nil, 3, TaskStatusSucceeded, "success", "", "worker-gen3", nil, nil, nil)
	require.NoError(t, err)
	require.False(t, unready.Owned)

	// Recover at generation 3 replaces the stale gen-1 entry and resets gen-2's
	// in-flight task back to pending.
	rec, err := mgrA.Recover(runID, 3)
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{taskA}, rec.Ready)
	require.True(t, mgrA.OwnsGeneration(runID, 3))
	require.False(t, mgrA.OwnsGeneration(runID, 1))

	var rowA models.TaskRun
	require.NoError(t, db.Where("job_run_id = ? AND task_id = ?", runID, taskA).First(&rowA).Error)
	require.Equal(t, string(TaskStatusPending), rowA.Status)
	require.Empty(t, rowA.ClaimedBy)

	// Re-dispatch and complete both tasks at generation 3.
	for idx, tid := range []uuid.UUID{taskA, taskB} {
		ready := mgrA.ReadyForDispatch(runID)
		require.Len(t, ready, 1)
		require.Equal(t, tid, ready[0].TaskID)
		require.NoError(t, store.ClaimTaskForDispatch(runID, tid, "worker-gen3", 3, time.Minute, true))
		mgrA.MarkDispatched(runID, ready[0].ExecutionRef(), "worker-gen3", ready[0].Attempt, time.Now().Add(time.Minute).UnixMilli())
		res, cErr := mgrA.CompleteInstanceForGeneration(runID, tid, uuid.Nil, 3, TaskStatusSucceeded, "success", "", "worker-gen3", nil, nil, nil)
		require.NoError(t, cErr)
		require.True(t, res.Owned)
		require.Equal(t, idx == 1, res.Complete)
	}

	var completedA models.TaskRun
	require.NoError(t, db.Where("job_run_id = ? AND task_id = ?", runID, taskA).First(&completedA).Error)
	require.Equal(t, int64(3), completedA.OwnerGeneration)

	finalRun, err := store.Get(runID)
	require.NoError(t, err)
	require.Equal(t, StatusSucceeded, finalRun.Status)
}

// TestOwnerManager_RecoverFinalizesCompletedRunStillMarkedRunning pins recovery
// when every task row already reached a terminal state (e.g., the prior owner
// crashed or hit transient DB contention between CompleteTaskOwner and
// store.Complete): Recover must finalize job_runs before publishing, and abort
// recovery if finalization fails so the next dispatch tick retries.
func TestOwnerManager_RecoverFinalizesCompletedRunStillMarkedRunning(t *testing.T) {
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	store := NewStore(db)
	runID, taskA, taskB := seedTwoTaskRun(t, db, store, "node-1")
	require.NoError(t, db.Model(&models.TaskRun{}).Where("job_run_id = ?", runID).Update("claimed_by", "node-1").Error)

	// Persist terminal task rows directly without finalizing job_runs, matching
	// an owner crash or transient finalize failure right after CompleteTaskOwner.
	require.NoError(t, store.CompleteTaskOwner(runID, taskA, TaskStatusSucceeded, "success", "", "node-1", nil, nil, 1, 1, nil, nil))
	require.NoError(t, store.CompleteTaskOwner(runID, taskB, TaskStatusSucceeded, "success", "", "node-1", nil, nil, 2, 1, nil, nil))

	before, err := store.Get(runID)
	require.NoError(t, err)
	require.Equal(t, StatusRunning, before.Status)

	// A transient failure while finalizing must abort recovery before publishing
	// so the next tick retries instead of stranding the run in "running".
	armed := failNextUpdate(t, db)
	armed.Store(true)
	mgr := NewOwnerManager(store, CheckpointConfig{Events: 1, Interval: time.Hour, KeepFulls: 3})
	_, err = mgr.Recover(runID, 2)
	require.Error(t, err)
	require.False(t, armed.Load())
	require.False(t, mgr.Owns(runID), "failed finalization must not publish ownership")

	// Next tick recovers and finalizes the run.
	res, err := mgr.Recover(runID, 2)
	require.NoError(t, err)
	require.True(t, res.Complete)

	after, err := store.Get(runID)
	require.NoError(t, err)
	require.Equal(t, StatusSucceeded, after.Status)
}
