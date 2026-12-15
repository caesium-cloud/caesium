package run

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestOwnerTasksPreserveIdentityAcrossOrderAndClone(t *testing.T) {
	a, b, unknown := uuid.New(), uuid.New(), uuid.New()
	for name, ranks := range map[string][2]int{
		"reversed": {1, 0}, "sparse": {7, 10}, "negative": {-1, 0}, "tied": {0, 0},
	} {
		t.Run(name, func(t *testing.T) {
			topo := RunTopology{Order: map[uuid.UUID]int{a: ranks[0], b: ranks[1]}}
			rs := NewRunState(topo, 0)
			if ranks[0] == ranks[1] {
				require.ElementsMatch(t, []uuid.UUID{a, b}, rs.ReadyTasks())
			} else if ranks[0] < ranks[1] {
				require.Equal(t, []uuid.UUID{a, b}, rs.ReadyTasks())
			} else {
				require.Equal(t, []uuid.UUID{b, a}, rs.ReadyTasks())
			}
			before, err := rs.Snapshot()
			require.NoError(t, err)
			staged := rs.Clone()
			staged.MarkDispatched(unknown, "someone", 1, 7)
			_, found := staged.TaskState(unknown)
			require.False(t, found)
			require.False(t, staged.ApplyCompletion(unknown, TaskStatusFailed, nil).Applied)
			staged.MarkDispatched(a, "worker", 2, 10)
			require.Equal(t, []uuid.UUID{a}, staged.RunningTasks())
			require.Equal(t, []uuid.UUID{b}, staged.ReadyTasks())
			require.True(t, staged.AnyLeaseOverdue(11))
			require.False(t, rs.AnyLeaseOverdue(11))
			require.True(t, staged.ApplyCompletion(b, TaskStatusSucceeded, nil).Applied)
			require.False(t, staged.IsComplete())
			after, err := rs.Snapshot()
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

func TestOwnerTasksExpansionAndRestoreUseInstanceIDs(t *testing.T) {
	topo, ids := linearTopo(3)
	rs := NewRunState(topo, 0)
	rs.ApplyCompletion(ids[0], TaskStatusSucceeded, nil)
	before, err := rs.Snapshot()
	require.NoError(t, err)
	staged := rs.Clone()
	x, y := uuid.New(), uuid.New()
	staged.ExpandTask(ids[1], []ExpandedInstance{{TaskRunID: x}, {TaskRunID: y, PartitionIndex: 1}})
	staged.MarkDispatched(x, "worker", 1, 100)
	blob, err := staged.Snapshot()
	require.NoError(t, err)
	restored, err := Restore(topo, blob)
	require.NoError(t, err)
	for _, state := range []*RunState{staged, staged.Clone(), restored, restored.Clone()} {
		_, present := state.TaskState(ids[1])
		require.False(t, present)
		require.Equal(t, []uuid.UUID{x}, state.RunningTasks())
		require.Equal(t, []uuid.UUID{y}, state.ReadyTasks())
		require.EqualValues(t, 1, state.ApplyCompletion(ids[0], TaskStatusSucceeded, nil).TerminalSequence)
		got, err := state.Snapshot()
		require.NoError(t, err)
		require.Equal(t, blob, got)
	}
	staged.MarkStarted(x)
	original, err := rs.Snapshot()
	require.NoError(t, err)
	require.Equal(t, before, original)
	require.Equal(t, []uuid.UUID{ids[1]}, rs.ReadyTasks())
}

func TestOwnerTasksRestoreUsesCheckpointMembership(t *testing.T) {
	topo, ids := linearTopo(64)
	extra := uuid.New()
	// A catalog ID absent from the blob must not be resurrected by a
	// capacity hint. A checkpoint may also contain detached outcomes.
	snap := runStateSnapshot{
		Version: 1, Tasks: map[uuid.UUID]*OwnerTaskState{extra: {Status: TaskStatusPending, Attempt: 1}},
		Indegree: map[uuid.UUID]int{extra: 0}, Ready: []uuid.UUID{extra}, Total: 1,
		Outcomes:    map[uuid.UUID]TaskStatus{ids[1]: TaskStatusFailed, ids[2]: TaskStatusSkipped},
		Completions: map[uuid.UUID]completionRecord{ids[1]: {TerminalSequence: 1}, ids[2]: {TerminalSequence: 2}},
	}
	blob, err := json.Marshal(snap)
	require.NoError(t, err)
	rs, err := Restore(topo, blob)
	require.NoError(t, err)
	_, found := rs.TaskState(ids[0])
	require.False(t, found)
	require.True(t, rs.HasFailures())
	require.Equal(t, []uuid.UUID{extra}, rs.ReadyTasks())
	again, err := rs.Snapshot()
	require.NoError(t, err)
	require.Equal(t, blob, again)
}
