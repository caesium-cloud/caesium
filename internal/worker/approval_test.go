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
