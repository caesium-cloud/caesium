package job

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/caesium-cloud/caesium/internal/event"
	"github.com/caesium-cloud/caesium/internal/run"
	"github.com/stretchr/testify/require"
)

// An unbuffered delivery lets the test wait for the previous notification to
// be processed without sleeping or depending on the scheduler.
type completionBus struct {
	event.Bus
	events chan event.Event
	filter chan event.Filter
}

func (b *completionBus) Subscribe(_ context.Context, f event.Filter) (<-chan event.Event, error) {
	b.filter <- f
	return b.events, nil
}

func TestWaitForRunCompletionRechecksTaskHints(t *testing.T) {
	store, id, tasks := waitHaltFixture(t)
	bus := &completionBus{Bus: event.New(), events: make(chan event.Event), filter: make(chan event.Filter, 1)}
	store.SetBus(bus)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- waitForRunCompletion(ctx, store, id, len(tasks), true, time.Hour) }()
	select {
	case filter := <-bus.filter:
		require.Equal(t, id, filter.RunID)
		require.True(t, filter.IncludeQuarantine)
		for _, typ := range []event.Type{event.TypeTaskFailed, event.TypeTaskSkipped, event.TypeTaskCached, event.TypeTaskSucceeded} {
			require.Contains(t, filter.Types, typ)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	hint := func() {
		t.Helper()
		select {
		case bus.events <- event.Event{Type: event.TypeTaskFailed, RunID: id, TaskID: tasks["fail"].ID}:
		case err := <-done:
			t.Fatalf("completed before all rows settled: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	// Neither duplicates nor a failed predecessor can prove completion.
	// A third delivery must be accepted even with a completion check pending.
	for range 3 {
		hint()
	}
	for _, name := range []string{"cleanup", "independent"} {
		require.NoError(t, store.StartTask(id, tasks[name].ID, name))
		require.NoError(t, store.CompleteTask(id, tasks[name].ID, "success", nil, nil))
	}
	// An earlier timer may already have seen the committed tasks.
	send := bus.events
	for delivered := 0; ; {
		select {
		case send <- event.Event{Type: event.TypeTaskSucceeded, RunID: id}:
			delivered++
			if delivered == 2 {
				send = nil
			}
		case err := <-done:
			require.ErrorContains(t, err, "completed with 1 failed task(s)")
			return
		case <-ctx.Done():
			t.Fatal("waited for the poll despite committed terminal tasks")
		}
	}
}

func TestWaitForRunCompletionAlreadyFinished(t *testing.T) {
	store, id, tasks := waitHaltFixture(t)
	for _, name := range []string{"cleanup", "independent"} {
		require.NoError(t, store.StartTask(id, tasks[name].ID, name))
		require.NoError(t, store.CompleteTask(id, tasks[name].ID, "success", nil, nil))
	}
	store.SetBus(event.New())
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.ErrorContains(t, waitForRunCompletion(ctx, store, id, len(tasks), true, time.Hour), "completed with 1 failed task(s)")
}

func TestDistributedProgressRequiresAllTasks(t *testing.T) {
	snapshot := &run.JobRun{Tasks: []*run.TaskRun{{Status: run.TaskStatusCached}, {Status: run.TaskStatusSkipped}}}
	remaining, _, _, err := distributedProgress(snapshot, 3)
	require.NoError(t, err)
	require.Equal(t, 1, remaining)
	snapshot.Tasks = append(snapshot.Tasks, &run.TaskRun{Status: run.TaskStatusAwaitingApproval})
	remaining, _, running, err := distributedProgress(snapshot, 2)
	require.NoError(t, err)
	require.Equal(t, 1, running)
	require.Equal(t, 1, remaining)
	snapshot.Tasks[2].Status = run.TaskStatusCancelled
	_, _, _, err = distributedProgress(snapshot, 3)
	require.ErrorContains(t, err, "cancelled")
}

func TestCompletionHintsCoalescePartitionBurst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := completionHints{remaining: 2}
		h.taskDone()
		require.Nil(t, h.check)
		h.taskDone()
		first := h.check
		require.NotNil(t, first)
		time.Sleep(9 * time.Millisecond)
		for range 1024 {
			h.taskDone()
		}
		require.Equal(t, first, h.check)
		require.Zero(t, h.remaining)
		time.Sleep(time.Millisecond)
		select {
		case <-h.check:
		default:
			t.Fatal("partition events delayed the completion check")
		}
	})
}
