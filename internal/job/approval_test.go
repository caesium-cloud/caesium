package job

import (
	"fmt"
	"testing"
	"time"

	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/caesium-cloud/caesium/internal/run"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestLocalApproval(t *testing.T) {
	for _, tc := range []struct {
		decision string
		status   run.TaskStatus
	}{
		{"approve", run.TaskStatusSucceeded}, {"reject", run.TaskStatusFailed}, {"skip", run.TaskStatusSkipped}, {"fail", run.TaskStatusFailed},
	} {
		t.Run(tc.decision, func(t *testing.T) {
			j, store, engine, tasks := characterizationJob(t, 3, [][2]int{{0, 1}, {1, 2}})
			timeout, policy := "1m", "fail"
			if tc.decision == "skip" || tc.decision == "fail" {
				timeout, policy = "250ms", tc.decision
			}
			tasks[1].GateConfig = []byte(fmt.Sprintf(`{"type":"approval","approvers":["@data"],"timeout":"%s","on_timeout":"%s"}`, timeout, policy))
			ctx := t.Context()
			done := make(chan error, 1)
			go func() { done <- j.Run(ctx) }()
			var row models.TaskRun
			require.Eventually(t, func() bool {
				return store.DB().Where("task_id = ? AND gate_id IS NOT NULL", tasks[1].ID).Limit(1).Find(&row).RowsAffected == 1
			}, 10*time.Second, 20*time.Millisecond)
			snapshot, err := store.Get(row.JobRunID)
			require.NoError(t, err)
			require.Equal(t, run.TaskStatusAwaitingApproval, taskRunByID(snapshot, tasks[1].ID).Status)
			require.Len(t, engine.createRequestsForTask(tasks[0].ID), 1)
			require.Empty(t, engine.createRequestsForTask(tasks[1].ID))
			require.Empty(t, engine.createRequestsForTask(tasks[2].ID))
			if timeout == "1m" {
				require.ErrorIs(t, run.DecideApproval(store.DB(), row.ID, uuid.New(), "actor", true), run.ErrGateClosed)
				require.NoError(t, run.DecideApproval(store.DB(), row.ID, *row.GateID, "actor", tc.decision == "approve"))
				require.ErrorIs(t, run.DecideApproval(store.DB(), row.ID, *row.GateID, "actor", false), run.ErrGateClosed)
			}
			select {
			case err = <-done:
				if tc.status == run.TaskStatusFailed {
					require.ErrorContains(t, err, "approval")
				} else {
					require.NoError(t, err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("gate stalled")
			}
			snapshot, err = store.Get(row.JobRunID)
			require.NoError(t, err)
			require.Equal(t, tc.status, taskRunByID(snapshot, tasks[1].ID).Status)
			if tc.status == run.TaskStatusSucceeded {
				require.Len(t, engine.createRequestsForTask(tasks[1].ID), 1)
				require.Len(t, engine.createRequestsForTask(tasks[2].ID), 1)
			} else {
				require.Empty(t, engine.createRequestsForTask(tasks[1].ID))
				require.Empty(t, engine.createRequestsForTask(tasks[2].ID))
			}
		})
	}
}
