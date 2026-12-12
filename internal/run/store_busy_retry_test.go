package run

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/caesium-cloud/caesium/internal/event"
	"github.com/caesium-cloud/caesium/internal/jobdef/testutil"
	"github.com/caesium-cloud/caesium/internal/metrics"
	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestRunTransactionCommitContentionPublishesOnlyCommittedEffects(t *testing.T) {
	for _, tc := range []struct {
		name             string
		initialStatus    TaskStatus
		finalStatus      TaskStatus
		eventTypes       []event.Type
		countedTaskRows  float64
		countedEventRows float64
		apply            func(*testing.T, *Store, uuid.UUID, models.TaskRun)
	}{
		{
			name: "RetryTask", initialStatus: TaskStatusRunning, finalStatus: TaskStatusPending,
			eventTypes:      []event.Type{event.TypeTaskRetrying, event.TypeTaskReady},
			countedTaskRows: 1, countedEventRows: 2,
			apply: func(t *testing.T, store *Store, runID uuid.UUID, tr models.TaskRun) {
				require.NoError(t, store.RetryTask(runID, tr.ID, 2))
				require.NoError(t, store.db.First(&tr, "id = ?", tr.ID).Error)
				require.Equal(t, 2, tr.Attempt)
			},
		},
		{
			name: "SkipTask", initialStatus: TaskStatusPending, finalStatus: TaskStatusSkipped,
			eventTypes:      []event.Type{event.TypeTaskSkipped},
			countedTaskRows: 1, countedEventRows: 1,
			apply: func(t *testing.T, store *Store, runID uuid.UUID, tr models.TaskRun) {
				require.NoError(t, store.SkipTask(runID, tr.TaskID, "branch not taken"))
			},
		},
		{
			name: "RetryFromFailure", initialStatus: TaskStatusFailed, finalStatus: TaskStatusPending,
			eventTypes: []event.Type{event.TypeTaskReady, event.TypeRunRetried},
			// The task_ready insert uses dbWriteCounts. run_retried is appended separately.
			countedEventRows: 1,
			apply: func(t *testing.T, store *Store, runID uuid.UUID, _ models.TaskRun) {
				retried, err := store.RetryFromFailure(runID)
				require.NoError(t, err)
				require.Equal(t, StatusRunning, retried.Status)
				require.Len(t, retried.Tasks, 1)
				require.Equal(t, TaskStatusPending, retried.Tasks[0].Status)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := testutil.OpenTestDB(t)
			t.Cleanup(func() { testutil.CloseDB(db) })

			job, task, atom := seedContentionJobAndTask(t, db)
			setup := NewStore(db)
			runRec, err := setup.Start(job.ID, nil)
			require.NoError(t, err)
			tr := seedContentionTaskRun(t, db, runRec.ID, task, atom, tc.initialStatus)
			if tc.initialStatus == TaskStatusFailed {
				require.NoError(t, setup.Complete(runRec.ID, errors.New("boom")))
			}

			bus := event.New()
			filter := event.Filter{Types: tc.eventTypes}
			ch, err := bus.Subscribe(t.Context(), filter)
			require.NoError(t, err)
			store, pool := storeWithCommitContention(t, db, errors.New("database is locked"), 1)
			store.SetBus(bus)
			lastSequence, err := store.EventStore().LatestSequence(t.Context())
			require.NoError(t, err)
			taskWrites := func() float64 {
				return timeoutCounter(t, metrics.DBWritesTotal, metrics.DBWriteCategoryTaskRunStatus)
			}
			eventWrites := func() float64 {
				return timeoutCounter(t, metrics.DBWritesTotal, metrics.DBWriteCategoryEventInsert)
			}
			beforeTaskWrites, beforeEventWrites := taskWrites(), eventWrites()

			// Commit is attempted after events and counts have been buffered.
			pool.afterRollback = func() {
				require.Equal(t, 1, pool.commits)
				gotSequence, err := store.EventStore().LatestSequence(t.Context())
				require.NoError(t, err)
				require.Equal(t, lastSequence, gotSequence)
				require.Empty(t, ch)
				require.Equal(t, beforeTaskWrites, taskWrites())
				require.Equal(t, beforeEventWrites, eventWrites())
			}

			tc.apply(t, store, runRec.ID, tr)
			require.Equal(t, 1, pool.rollbacks)
			require.GreaterOrEqual(t, pool.commits, 2)
			require.NoError(t, db.First(&tr, "id = ?", tr.ID).Error)
			require.Equal(t, string(tc.finalStatus), tr.Status)
			require.Equal(t, beforeTaskWrites+tc.countedTaskRows, taskWrites())
			require.Equal(t, beforeEventWrites+tc.countedEventRows, eventWrites())

			committed, err := store.EventStore().ListSince(t.Context(), lastSequence, 10, filter)
			require.NoError(t, err)
			require.Len(t, committed, len(tc.eventTypes))
			for i, typ := range tc.eventTypes {
				require.Equal(t, typ, committed[i].Type)
				select {
				case published := <-ch:
					require.Equal(t, typ, published.Type)
					require.Equal(t, runRec.ID, published.RunID)
					require.Equal(t, committed[i].Sequence, published.Sequence)
				default:
					t.Fatalf("committed %s event was not published", typ)
				}
			}
			require.Empty(t, ch, "rolled-back events must not be published")
		})
	}
}

func TestRemainingRunTransactionsRetryTransientContention(t *testing.T) {
	t.Run("HasReleasablePending", func(t *testing.T) {
		db := testutil.OpenTestDB(t)
		t.Cleanup(func() { testutil.CloseDB(db) })
		store := NewStore(db)

		job, task, atom := seedContentionJobAndTask(t, db)
		runRec, err := store.Start(job.ID, nil)
		require.NoError(t, err)
		seedContentionTaskRun(t, db, runRec.ID, task, atom, TaskStatusPending)

		fired := false
		const cb = "test:busy_has_releasable"
		require.NoError(t, db.Callback().Query().Before("gorm:query").Register(cb, func(tx *gorm.DB) {
			if fired || tx.Statement.Table != "task_runs" {
				return
			}
			fired = true
			_ = tx.AddError(errors.New("database is locked"))
		}))
		t.Cleanup(func() { _ = db.Callback().Query().Remove(cb) })

		releasable, err := store.HasReleasablePending(runRec.ID)
		require.NoError(t, err)
		require.True(t, fired)
		require.True(t, releasable)
	})

	t.Run("DataAssertionClaimCheck", func(t *testing.T) {
		db := testutil.OpenTestDB(t)
		t.Cleanup(func() { testutil.CloseDB(db) })
		store := NewStore(db)

		job, task, atom := seedContentionJobAndTask(t, db)
		runRec, err := store.Start(job.ID, nil)
		require.NoError(t, err)
		tr := seedContentionTaskRun(t, db, runRec.ID, task, atom, TaskStatusRunning)
		require.NoError(t, db.Model(&tr).Updates(map[string]any{
			"claimed_by":    "worker-a",
			"claim_attempt": 1,
		}).Error)

		fired := false
		const cb = "test:busy_claim_check"
		require.NoError(t, db.Callback().Query().Before("gorm:query").Register(cb, func(tx *gorm.DB) {
			if fired || tx.Statement.Table != "task_runs" {
				return
			}
			fired = true
			_ = tx.AddError(errors.New("database is locked"))
		}))
		t.Cleanup(func() { _ = db.Callback().Query().Remove(cb) })

		claim := &TaskClaim{ClaimedBy: "worker-a", ClaimAttempt: 1}
		held, err := releaseHoldsForCleanRun(context.Background(), store, claim, tr.ID, nil, runRec.ID, nil)
		require.NoError(t, err)
		require.True(t, fired)
		require.True(t, held)
	})
}

func seedContentionJobAndTask(t *testing.T, db *gorm.DB) (models.Job, models.Task, models.Atom) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	trigger := models.Trigger{
		ID:        uuid.New(),
		Alias:     "contention-trigger-" + uuid.NewString()[:8],
		Type:      models.TriggerTypeCron,
		CreatedAt: now,
		UpdatedAt: now,
	}
	require.NoError(t, db.Create(&trigger).Error)

	job := models.Job{
		ID:        uuid.New(),
		Alias:     "contention-job-" + uuid.NewString()[:8],
		TriggerID: trigger.ID,
		CreatedAt: now,
		UpdatedAt: now,
	}
	require.NoError(t, db.Create(&job).Error)

	atom := models.Atom{
		ID:        uuid.New(),
		Engine:    models.AtomEngineDocker,
		Image:     "alpine:3.23",
		Command:   `["echo","ok"]`,
		CreatedAt: now,
		UpdatedAt: now,
	}
	require.NoError(t, db.Create(&atom).Error)

	task := models.Task{
		ID:        uuid.New(),
		JobID:     job.ID,
		AtomID:    atom.ID,
		Name:      "step-1",
		CreatedAt: now,
		UpdatedAt: now,
	}
	require.NoError(t, db.Create(&task).Error)
	return job, task, atom
}

func seedContentionTaskRun(t *testing.T, db *gorm.DB, runID uuid.UUID, task models.Task, atom models.Atom, status TaskStatus) models.TaskRun {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	tr := models.TaskRun{
		ID:        uuid.New(),
		JobRunID:  runID,
		TaskID:    task.ID,
		AtomID:    atom.ID,
		Engine:    atom.Engine,
		Image:     atom.Image,
		Command:   atom.Command,
		Status:    string(status),
		CreatedAt: now,
		UpdatedAt: now,
	}
	require.NoError(t, db.Create(&tr).Error)
	return tr
}
