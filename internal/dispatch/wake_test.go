package dispatch

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/caesium-cloud/caesium/internal/event"
	"github.com/caesium-cloud/caesium/internal/run"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type wakeLeases struct {
	reads, takeovers, reclaims atomic.Int32
}

func (l *wakeLeases) OwnedRunsWithGenerations(context.Context, string) (map[uuid.UUID]int64, error) {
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
		bus.Publish(event.Event{Type: event.TypeTaskStarted})
		time.Sleep(dispatchCoalesce)
		synctest.Wait()
		require.Zero(t, int(leases.reads.Load()))
		bus.Publish(event.Event{Type: event.TypeTaskReady, Quarantine: true})
		time.Sleep(dispatchCoalesce - time.Millisecond)
		for range 10 {
			bus.Publish(event.Event{Type: event.TypeTaskSucceeded})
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
			bus.Publish(event.Event{Type: typ})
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
		bus.Publish(event.Event{Type: event.TypeTaskSucceeded})
		time.Sleep(dispatchCoalesce)
		synctest.Wait()
		require.Zero(t, int(leases.reads.Load()))
		bus.Publish(event.Event{Type: event.TypeTaskReady})
		time.Sleep(dispatchCoalesce)
		synctest.Wait()
		require.Equal(t, 1, int(leases.reads.Load()))
		// A tick inside the coalescing window already handles the pending work.
		time.Sleep(time.Second - 2*dispatchCoalesce - time.Millisecond)
		bus.Publish(event.Event{Type: event.TypeTaskReady})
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
