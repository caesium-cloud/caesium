package run

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/caesium-cloud/caesium/internal/event"
	"github.com/caesium-cloud/caesium/internal/jobdef/testutil"
	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestRemainingRunTransactionsRetryTransientContention(t *testing.T) {
	t.Run("RetryTask", func(t *testing.T) {
		db := testutil.OpenTestDB(t)
		t.Cleanup(func() { testutil.CloseDB(db) })

		bus := event.New()
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		ch, err := bus.Subscribe(ctx, event.Filter{Types: []event.Type{event.TypeTaskRetrying}})
		require.NoError(t, err)
		store := NewStore(db)
		store.SetBus(bus)

		job, task, atom := seedContentionJobAndTask(t, db)
		runRec, err := store.Start(job.ID, nil)
		require.NoError(t, err)
		tr := seedContentionTaskRun(t, db, runRec.ID, task, atom, TaskStatusRunning)

		fired := false
		const cb = "test:busy_retry_task"
		require.NoError(t, db.Callback().Update().Before("gorm:update").Register(cb, func(tx *gorm.DB) {
			if fired || tx.Statement.Table != "task_runs" {
				return
			}
			fired = true
			_ = tx.AddError(errors.New("database is locked"))
		}))
		t.Cleanup(func() { _ = db.Callback().Update().Remove(cb) })

		require.NoError(t, store.RetryTask(runRec.ID, tr.ID, 2))
		require.True(t, fired)

		var updated models.TaskRun
		require.NoError(t, db.First(&updated, "id = ?", tr.ID).Error)
		require.Equal(t, string(TaskStatusPending), updated.Status)
		require.Equal(t, 2, updated.Attempt)

		retryingEvents := 0
		for {
			select {
			case evt := <-ch:
				if evt.Type == event.TypeTaskRetrying {
					retryingEvents++
				}
			default:
				require.Equal(t, 1, retryingEvents, "failed busy attempt must not duplicate task_retrying events")
				return
			}
		}
	})

	t.Run("SkipTask", func(t *testing.T) {
		db := testutil.OpenTestDB(t)
		t.Cleanup(func() { testutil.CloseDB(db) })

		bus := event.New()
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		ch, err := bus.Subscribe(ctx, event.Filter{Types: []event.Type{event.TypeTaskSkipped}})
		require.NoError(t, err)
		store := NewStore(db)
		store.SetBus(bus)

		job, task, atom := seedContentionJobAndTask(t, db)
		runRec, err := store.Start(job.ID, nil)
		require.NoError(t, err)
		tr := seedContentionTaskRun(t, db, runRec.ID, task, atom, TaskStatusPending)

		fired := false
		const cb = "test:busy_skip_task"
		require.NoError(t, db.Callback().Update().Before("gorm:update").Register(cb, func(tx *gorm.DB) {
			if fired || tx.Statement.Table != "task_runs" {
				return
			}
			fired = true
			_ = tx.AddError(errors.New("database is locked"))
		}))
		t.Cleanup(func() { _ = db.Callback().Update().Remove(cb) })

		require.NoError(t, store.SkipTask(runRec.ID, task.ID, "branch not taken"))
		require.True(t, fired)

		var updated models.TaskRun
		require.NoError(t, db.First(&updated, "id = ?", tr.ID).Error)
		require.Equal(t, string(TaskStatusSkipped), updated.Status)

		skippedEvents := 0
		for {
			select {
			case evt := <-ch:
				if evt.Type == event.TypeTaskSkipped {
					skippedEvents++
				}
			default:
				require.Equal(t, 1, skippedEvents, "failed busy attempt must not duplicate task_skipped events")
				return
			}
		}
	})

	t.Run("RetryFromFailure", func(t *testing.T) {
		db := testutil.OpenTestDB(t)
		t.Cleanup(func() { testutil.CloseDB(db) })
		store := NewStore(db)

		job, task, atom := seedContentionJobAndTask(t, db)
		runRec, err := store.Start(job.ID, nil)
		require.NoError(t, err)
		seedContentionTaskRun(t, db, runRec.ID, task, atom, TaskStatusFailed)
		require.NoError(t, store.Complete(runRec.ID, errors.New("boom")))

		fired := false
		const cb = "test:busy_retry_from_failure"
		require.NoError(t, db.Callback().Update().Before("gorm:update").Register(cb, func(tx *gorm.DB) {
			if fired || tx.Statement.Table != "job_runs" {
				return
			}
			fired = true
			_ = tx.AddError(errors.New("database is locked"))
		}))
		t.Cleanup(func() { _ = db.Callback().Update().Remove(cb) })

		retried, err := store.RetryFromFailure(runRec.ID)
		require.NoError(t, err)
		require.True(t, fired)
		require.Equal(t, StatusRunning, retried.Status)
		require.Len(t, retried.Tasks, 1)
		require.Equal(t, TaskStatusPending, retried.Tasks[0].Status)
	})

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
