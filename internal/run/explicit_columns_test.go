package run

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/caesium-cloud/caesium/internal/jobdef/testutil"
	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
)

func TestExplicitRunSelectColumnsHaveNoWildcards(t *testing.T) {
	require.NotEmpty(t, jobRunSelectColumns)
	require.NotContains(t, jobRunSelectColumns, "*")
	require.Contains(t, jobRunSelectColumns, "job_runs.id")
	require.Contains(t, jobRunSelectColumns, "job_runs.namespace")
	require.Contains(t, jobRunSelectColumns, "job_runs.driver_heartbeat_at")

	require.NotEmpty(t, taskRunSelectColumns)
	require.NotContains(t, taskRunSelectColumns, "*")
	require.Contains(t, taskRunSelectColumns, "task_runs.id")
	require.Contains(t, taskRunSelectColumns, "task_runs.job_run_id")
	require.Contains(t, taskRunSelectColumns, "task_runs.partition_value")

	for _, col := range strings.Split(jobRunSelectColumns, ", ") {
		require.True(t, strings.HasPrefix(col, "job_runs."), "unexpected column %q", col)
	}
	for _, col := range strings.Split(taskRunSelectColumns, ", ") {
		require.True(t, strings.HasPrefix(col, "task_runs."), "unexpected column %q", col)
	}
}

func TestRunReadsSurviveTrailingAddedColumns(t *testing.T) {
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	store := NewStore(db)

	now := time.Now().UTC().Truncate(time.Second)
	trigger := models.Trigger{
		ID:        uuid.New(),
		Alias:     "cron-trigger",
		Type:      models.TriggerTypeCron,
		CreatedAt: now,
		UpdatedAt: now,
	}
	require.NoError(t, db.Create(&trigger).Error)

	job := models.Job{
		ID:        uuid.New(),
		Alias:     "lifecycle-queue",
		TriggerID: trigger.ID,
		Labels:    datatypes.JSONMap{"lane": "lifecycle"},
		CreatedAt: now,
		UpdatedAt: now,
	}
	require.NoError(t, db.Create(&job).Error)

	atom := models.Atom{
		ID:        uuid.New(),
		Engine:    models.AtomEngineDocker,
		Image:     "alpine:3.25",
		Command:   `["echo","ok"]`,
		CreatedAt: now,
		UpdatedAt: now,
	}
	require.NoError(t, db.Create(&atom).Error)

	task := models.Task{
		ID:        uuid.New(),
		JobID:     job.ID,
		AtomID:    atom.ID,
		Name:      "step-a",
		CreatedAt: now,
		UpdatedAt: now,
	}
	require.NoError(t, db.Create(&task).Error)

	runID := uuid.New()
	require.NoError(t, db.Create(&models.JobRun{
		ID:               runID,
		JobID:            job.ID,
		TriggerID:        trigger.ID,
		TriggerType:      string(models.TriggerTypeCron),
		TriggerAlias:     trigger.Alias,
		Params:           datatypes.JSON(`{"key":"value"}`),
		TimeoutStartedAt: &now,
		CompletedAt:      &now,
		Priority:         3,
		Status:           string(StatusSucceeded),
		StartedAt:        now,
		CreatedAt:        now,
		UpdatedAt:        now,
	}).Error)

	require.NoError(t, db.Create(&models.TaskRun{
		ID:        uuid.New(),
		JobRunID:  runID,
		TaskID:    task.ID,
		AtomID:    atom.ID,
		Engine:    models.AtomEngineDocker,
		Image:     "alpine:3.25",
		Command:   `["echo","ok"]`,
		Status:    string(TaskStatusSucceeded),
		CreatedAt: now,
		UpdatedAt: now,
	}).Error)

	// Simulate a forward migration adding columns to job_runs and task_runs.
	require.NoError(t, db.Exec("ALTER TABLE job_runs ADD COLUMN future_upgrade_col text NOT NULL DEFAULT ''").Error)
	require.NoError(t, db.Exec("ALTER TABLE task_runs ADD COLUMN future_upgrade_col text NOT NULL DEFAULT ''").Error)

	loaded, err := store.Get(runID)
	require.NoError(t, err)
	require.Equal(t, "lifecycle-queue", loaded.JobAlias)
	require.Equal(t, map[string]string{"lane": "lifecycle"}, loaded.JobLabels)
	require.Equal(t, string(models.TriggerTypeCron), loaded.TriggerType)
	require.Equal(t, "cron-trigger", loaded.TriggerAlias)

	listed, total, hasMore, err := store.List(job.ID, 10, 0)
	require.NoError(t, err)
	require.Equal(t, int64(1), total)
	require.False(t, hasMore)
	require.Len(t, listed, 1)
	require.Equal(t, runID, listed[0].ID)
	require.Equal(t, "lifecycle-queue", listed[0].JobAlias)
	// List omits job labels and task details. All other public fields and
	// counters must agree, including trigger metadata from the joined row.
	summary := *loaded
	summary.JobLabels = nil
	summary.Tasks = []*TaskRun{}
	require.Equal(t, &summary, listed[0])

	byName, err := store.latestTerminalTaskRunsByName(context.Background(), runID)
	require.NoError(t, err)
	require.Contains(t, byName, runDiffInstanceID{TaskName: "step-a"})
}
