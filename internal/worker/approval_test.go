package worker

import (
	"context"
	"testing"
	"time"

	"github.com/caesium-cloud/caesium/internal/atom"
	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/caesium-cloud/caesium/internal/run"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestWorkerApprovalReentryAndTimeout(t *testing.T) {
	store, db, row := seedClaimedTaskRun(t)
	row.GateConfig = []byte(`{"type":"approval","approvers":["@data"],"timeout":"1m","on_timeout":"skip"}`)
	row.PartitionValue = ""
	row.PartitionIndex, row.PartitionCount = 0, 0
	require.NoError(t, db.Save(row).Error)
	ctx := t.Context()
	_, id, err := store.PollApproval(ctx, row.JobRunID, row.TaskID, row.ClaimedBy)
	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil, id)
	require.NoError(t, db.Model(row).Updates(map[string]any{"claimed_by": "next", "gate_expires_at": time.Now().UTC().Add(-time.Minute)}).Error)
	require.ErrorIs(t, run.DecideApproval(db, row.ID, id, "actor", true), run.ErrGateClosed)
	require.NoError(t, db.First(row, "id = ?", row.ID).Error)
	engine := &captureCreateEngine{}
	executor := &runtimeExecutor{store: store, localSink: NewLocalSink(store), engineFactory: func(context.Context, models.AtomEngine) (atom.Engine, error) { return engine, nil }}
	executor.Execute(ctx, row)
	require.Nil(t, engine.createReq)
	var after models.TaskRun
	require.NoError(t, db.First(&after, "id = ?", row.ID).Error)
	require.Equal(t, id, *after.GateID)
	require.Equal(t, run.GateSkipped, after.GateDecision)
	require.Equal(t, string(run.TaskStatusSkipped), after.Status)
	require.Positive(t, after.TerminalSequence)
}

func TestWorkerApprovalFailurePolicy(t *testing.T) {
	for _, tc := range []struct {
		name, timeout             string
		reject, continueOnFailure bool
		gate, sibling             run.TaskStatus
	}{
		{"reject", "fail", true, false, run.TaskStatusFailed, run.TaskStatusSkipped},
		{"expire", "fail", false, false, run.TaskStatusFailed, run.TaskStatusSkipped},
		{"skip", "skip", false, false, run.TaskStatusSkipped, run.TaskStatusPending},
		{"continue", "fail", true, true, run.TaskStatusFailed, run.TaskStatusPending},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, db, row := seedClaimedTaskRun(t)
			row.GateConfig = []byte(`{"type":"approval","approvers":["@data"],"timeout":"1m","on_timeout":"` + tc.timeout + `"}`)
			row.PartitionValue = ""
			row.PartitionIndex, row.PartitionCount = 0, 0
			require.NoError(t, db.Save(row).Error)
			var parent models.Task
			require.NoError(t, db.First(&parent, "id = ?", row.TaskID).Error)
			sibling := models.Task{ID: uuid.New(), JobID: parent.JobID, AtomID: row.AtomID, Name: "independent"}
			require.NoError(t, db.Create(&sibling).Error)
			other := models.TaskRun{ID: uuid.New(), JobRunID: row.JobRunID, TaskID: sibling.ID, AtomID: row.AtomID, Status: string(run.TaskStatusPending)}
			require.NoError(t, db.Create(&other).Error)
			_, gateID, err := store.PollApproval(t.Context(), row.JobRunID, row.TaskID, row.ClaimedBy)
			require.NoError(t, err)
			if tc.reject {
				require.NoError(t, run.DecideApproval(db, row.ID, gateID, "actor", false))
			} else {
				require.NoError(t, db.Model(row).Update("gate_expires_at", time.Now().UTC().Add(-time.Minute)).Error)
			}
			executor := &runtimeExecutor{store: store, localSink: NewLocalSink(store), continueOnFailure: tc.continueOnFailure}
			executor.Execute(t.Context(), row)
			require.NoError(t, db.First(row, "id = ?", row.ID).Error)
			require.Equal(t, string(tc.gate), row.Status)
			require.NoError(t, db.First(&other, "id = ?", other.ID).Error)
			require.Equal(t, string(tc.sibling), other.Status)
		})
	}
}
