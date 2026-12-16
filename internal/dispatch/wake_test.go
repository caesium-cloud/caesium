package dispatch

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/caesium-cloud/caesium/internal/event"
	"github.com/caesium-cloud/caesium/internal/jobdef/testutil"
	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/caesium-cloud/caesium/internal/run"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type wakeLeases struct {
	reads, takeovers, reclaims atomic.Int32
}

func (l *wakeLeases) OwnedRunsWithGenerations(context.Context, string, ...uuid.UUID) (map[uuid.UUID]int64, error) {
	l.reads.Add(1)
	return nil, nil
}

func (l *wakeLeases) AcquireExpiredLeases(context.Context, string, time.Duration) (int64, error) {
	l.takeovers.Add(1)
	return 0, nil
}

func (l *wakeLeases) AcquireOwnExpiredLeases(context.Context, string, time.Duration, []uuid.UUID) (int64, error) {
	l.reclaims.Add(1)
	return 0, nil
}

func startWakeLoop(t *testing.T, bus event.Bus, manager *run.OwnerManager, interval time.Duration) *wakeLeases {
	t.Helper()
	leases := &wakeLeases{}
	loop := NewDispatchLoop(DispatchLoopConfig{
		Bus: bus, LeaseStore: leases, OwnerManager: manager, Interval: interval,
		Peers: &testPeerLister{peers: []string{"127.0.0.1:9001"}},
	})
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	go loop.Run(ctx)
	synctest.Wait()
	return leases
}

func TestDispatchWakeCoalescesFromFirstEvent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		bus := event.New()
		leases := startWakeLoop(t, bus, &run.OwnerManager{}, time.Second)
		bus.Publish(event.Event{RunID: uuid.New(), Type: event.TypeTaskStarted})
		time.Sleep(dispatchCoalesce)
		synctest.Wait()
		require.Zero(t, int(leases.reads.Load()))
		bus.Publish(event.Event{RunID: uuid.New(), Type: event.TypeTaskReady, Quarantine: true})
		time.Sleep(dispatchCoalesce - time.Millisecond)
		for range 10 {
			bus.Publish(event.Event{RunID: uuid.New(), Type: event.TypeTaskSucceeded})
		}
		synctest.Wait()
		require.Zero(t, int(leases.reads.Load()))
		time.Sleep(time.Millisecond)
		synctest.Wait()
		require.Equal(t, 1, int(leases.reads.Load()))
		time.Sleep(dispatchCoalesce)
		synctest.Wait()
		require.Equal(t, 1, int(leases.reads.Load()))
		for i, typ := range []event.Type{event.TypeTaskSucceeded, event.TypeTaskFailed, event.TypeTaskSkipped, event.TypeTaskCached} {
			bus.Publish(event.Event{RunID: uuid.New(), Type: typ})
			time.Sleep(dispatchCoalesce)
			synctest.Wait()
			require.Equal(t, 2+i, int(leases.reads.Load()))
		}
		require.Zero(t, int(leases.takeovers.Load()))
		require.Zero(t, int(leases.reclaims.Load()))
		time.Sleep(time.Second - 7*dispatchCoalesce)
		synctest.Wait()
		require.Equal(t, 6, int(leases.reads.Load()))
		require.Equal(t, 1, int(leases.takeovers.Load()))
		require.Equal(t, 1, int(leases.reclaims.Load()))
	})
}

func TestDispatchWakeSQLAndTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		bus := event.New()
		leases := startWakeLoop(t, bus, nil, time.Second)
		bus.Publish(event.Event{RunID: uuid.New(), Type: event.TypeTaskSucceeded})
		time.Sleep(dispatchCoalesce)
		synctest.Wait()
		require.Zero(t, int(leases.reads.Load()))
		bus.Publish(event.Event{RunID: uuid.New(), Type: event.TypeTaskReady})
		time.Sleep(dispatchCoalesce)
		synctest.Wait()
		require.Equal(t, 1, int(leases.reads.Load()))
		// A tick inside the coalescing window already handles the pending work.
		time.Sleep(time.Second - 2*dispatchCoalesce - time.Millisecond)
		bus.Publish(event.Event{RunID: uuid.New(), Type: event.TypeTaskReady})
		time.Sleep(2 * dispatchCoalesce)
		synctest.Wait()
		require.Equal(t, 2, int(leases.reads.Load()))
	})
}

type unavailableWakeBus struct {
	event.Bus
	err error
}

func (b unavailableWakeBus) Subscribe(context.Context, event.Filter) (<-chan event.Event, error) {
	ch := make(chan event.Event)
	close(ch)
	return ch, b.err
}

func TestDispatchWakePollingFallback(t *testing.T) {
	for name, bus := range map[string]event.Bus{"absent": nil, "closed": unavailableWakeBus{}, "failed": unavailableWakeBus{err: errors.New("offline")}} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				leases := startWakeLoop(t, bus, nil, time.Second)
				time.Sleep(2 * time.Second)
				synctest.Wait()
				require.Equal(t, 2, int(leases.reads.Load()))
			})
		})
	}
}

type wakeTasks struct{ queried []uuid.UUID }

func (s *wakeTasks) PendingTasksForDispatch(_ context.Context, id uuid.UUID, _ int) ([]models.TaskRun, error) {
	s.queried = append(s.queried, id)
	return nil, nil
}

func TestDispatchWakeTargetsOnlyOwnedHints(t *testing.T) {
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	ls := run.NewLeaseStore(db)
	ctx := t.Context()
	const local = "127.0.0.1:9001"
	a, b, remote := uuid.New(), uuid.New(), uuid.New()
	for id, owner := range map[uuid.UUID]string{a: local, b: local, remote: "other"} {
		_, err := ls.AcquireLease(ctx, id, owner, time.Minute)
		require.NoError(t, err)
	}
	var calls int
	tasks := &wakeTasks{}
	l := NewDispatchLoop(DispatchLoopConfig{
		NodeID: local, LeaseStore: ls, Store: tasks,
		Peers: PeerListerFunc(func(context.Context) ([]string, error) { calls++; return []string{local}, nil }),
	})
	l.dispatchReady(ctx, []uuid.UUID{remote}, 0)
	require.Zero(t, calls)
	require.Empty(t, tasks.queried)
	ref := uuid.New()
	l.rateLimitDelays[b] = map[uuid.UUID]time.Time{ref: time.Now().Add(time.Hour)}
	l.dispatchReady(ctx, []uuid.UUID{a, remote}, 0)
	require.Equal(t, []uuid.UUID{a}, tasks.queried)
	require.Contains(t, l.rateLimitDelays[b], ref, "partial lease reads must not forget other runs")
	tasks.queried = nil
	l.tick(ctx)
	require.ElementsMatch(t, []uuid.UUID{a, b}, tasks.queried)
	require.Equal(t, 2, calls, "full polls must refresh membership")
}

func TestDispatchWakeMembershipLifetime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls int
		loop := NewDispatchLoop(DispatchLoopConfig{Peers: PeerListerFunc(func(context.Context) ([]string, error) {
			calls++
			return []string{"127.0.0.1:9001"}, nil
		})})
		for range 10 {
			require.NotEmpty(t, loop.dispatchMembers(t.Context(), true))
			time.Sleep(25 * time.Millisecond)
		}
		require.Equal(t, 1, calls)
		require.NotEmpty(t, loop.dispatchMembers(t.Context(), true))
		require.Equal(t, 2, calls)
		require.NotEmpty(t, loop.dispatchMembers(t.Context(), false))
		require.Equal(t, 3, calls)
	})
}

func TestDispatchCompletionNeedsWaitingWorkAndCapacity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		leases := &wakeLeases{}
		pool := &localSlots{completed: make(chan struct{}, 1), returned: make(chan struct{}, 1)}
		loop := NewDispatchLoop(DispatchLoopConfig{
			NodeID: "127.0.0.1:9001", LeaseStore: leases, LocalPool: pool,
			Peers: &testPeerLister{}, Interval: time.Second,
		})
		loop.setMemberPeers(loop.buildPeers(nil))
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go loop.Run(ctx)
		synctest.Wait()
		wake := func() {
			pool.completed <- struct{}{}
			synctest.Wait()
			time.Sleep(dispatchCoalesce)
			synctest.Wait()
		}
		wake()
		require.Zero(t, leases.reads.Load(), "no waiting tasks")
		for range 3 {
			loop.noteCapacityRejection(uuid.New(), uuid.New(), time.Now(), time.Now())
		}
		wake()
		require.Zero(t, leases.reads.Load(), "a full pool must not trigger a full lease read")
		// The pull lookup outlasts the coalescing window. Its empty
		// reservation return resumes the original completion exactly once.
		time.Sleep(350 * time.Millisecond)
		synctest.Wait()
		require.Zero(t, leases.reads.Load())
		pool.free = 1
		pool.returned <- struct{}{}
		synctest.Wait()
		time.Sleep(dispatchCoalesce)
		synctest.Wait()
		require.Equal(t, int32(1), leases.reads.Load())
		pool.returned <- struct{}{}
		time.Sleep(dispatchCoalesce)
		synctest.Wait()
		require.Equal(t, int32(1), leases.reads.Load(), "an empty pull cannot start another refill")
		require.Zero(t, leases.takeovers.Load())
		require.Zero(t, leases.reclaims.Load())
		close(pool.completed)
		time.Sleep(time.Second)
		synctest.Wait()
		require.Equal(t, int32(2), leases.reads.Load(), "polling survives loss of the hint channel")
	})
}
