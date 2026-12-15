package dispatch

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caesium-cloud/caesium/internal/jobdef/testutil"
	"github.com/caesium-cloud/caesium/internal/metrics"
	metrictestutil "github.com/caesium-cloud/caesium/internal/metrics/testutil"
	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/caesium-cloud/caesium/internal/run"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
)

// -- Test helpers ------------------------------------------------------------

// testPeerLister is a stub PeerLister that returns a fixed set of addresses.
type testPeerLister struct {
	mu    sync.Mutex
	peers []string
}

func (p *testPeerLister) DispatchPeers(_ context.Context) ([]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.peers...), nil
}

// testOwnerReader wraps run.LeaseStore to satisfy OwnerReader.
type testOwnerReader struct {
	ls *run.LeaseStore
}

func (r *testOwnerReader) OwnedRunsWithGenerations(ctx context.Context, ownerNode string, runIDs ...uuid.UUID) (map[uuid.UUID]int64, error) {
	return r.ls.OwnedRunsWithGenerations(ctx, ownerNode, runIDs...)
}

func (r *testOwnerReader) AcquireExpiredLeases(ctx context.Context, newOwner string, ttl time.Duration) (int64, error) {
	return r.ls.AcquireExpiredLeases(ctx, newOwner, ttl)
}

func (r *testOwnerReader) AcquireOwnExpiredLeases(ctx context.Context, owner string, ttl time.Duration, held []uuid.UUID) (int64, error) {
	return r.ls.AcquireOwnExpiredLeases(ctx, owner, ttl, held)
}

// testTaskReader wraps run.Store to satisfy TaskPendingReader.
type testTaskReader struct {
	s *run.Store
}

func (r *testTaskReader) PendingTasksForDispatch(ctx context.Context, runID uuid.UUID, limit int) ([]models.TaskRun, error) {
	return r.s.PendingTasksForDispatch(ctx, runID, limit)
}

// counterValue reads the current value of a prometheus.Counter.
func counterValue(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		t.Fatalf("counter.Write: %v", err)
	}
	return m.GetCounter().GetValue()
}

// counterVecValue reads the current value of a prometheus.CounterVec for the
// given label values.
func counterVecValue(t *testing.T, cv *prometheus.CounterVec, lvs ...string) float64 {
	t.Helper()
	return metrictestutil.CounterValue(t, cv, lvs...)
}

// serverPort parses the port from an httptest.Server's listener address string
// ("127.0.0.1:PORT") and returns it as an int.
func serverPort(t *testing.T, s *httptest.Server) int {
	t.Helper()
	_, portStr, err := net.SplitHostPort(s.Listener.Addr().String())
	require.NoError(t, err, "parse server listener port")
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err, "convert port to int")
	return port
}

// serverNodeID returns a "127.0.0.1:PORT" style node address that the dispatch
// loop will convert to http://127.0.0.1:PORT using the same port (apiPort ==
// serverPort(s)).  This lets us route loop dispatches to the test server.
func serverNodeID(t *testing.T, s *httptest.Server) (nodeID string, apiPort int) {
	t.Helper()
	apiPort = serverPort(t, s)
	nodeID = net.JoinHostPort("127.0.0.1", strconv.Itoa(apiPort))
	return nodeID, apiPort
}

// -- Constants ---------------------------------------------------------------

const (
	loopToken = "loop-test-token"
)

// -- Test DB helpers ---------------------------------------------------------

// insertPendingTask inserts a minimal pending task_runs row directly using the
// underlying gorm connection exposed via store.DB().
func insertPendingTask(t *testing.T, store *run.Store, runID, taskID uuid.UUID) {
	t.Helper()

	task := &models.TaskRun{
		ID:                      uuid.New(),
		JobRunID:                runID,
		TaskID:                  taskID,
		AtomID:                  uuid.New(),
		Engine:                  "docker",
		Image:                   "busybox:1.38.0", // pinned to pass guardrails check
		Command:                 "[]",
		Status:                  string(run.TaskStatusPending),
		ClaimedBy:               "",
		OutstandingPredecessors: 0,
		Attempt:                 1,
		MaxAttempts:             1,
	}
	require.NoError(t, store.DB().Create(task).Error)
}

// -- Tests -------------------------------------------------------------------

// TestDispatchLoop_HappyPath verifies that the loop finds one ready task on an
// owned run, dispatches it to a stub worker that returns 202, and increments
// caesium_dispatch_sent_total.
func TestDispatchLoop_HappyPath(t *testing.T) {
	metrics.Register()

	// Track how many dispatch calls arrive at the stub server.
	var received atomic.Int32

	// Stub worker: accepts dispatches unconditionally.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received.Add(1)
		var req DispatchRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		require.Equal(t, 1, req.Attempt)
		require.NotZero(t, req.OwnerGeneration)
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(server.Close)

	nodeID, apiPort := serverNodeID(t, server)

	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	ls := run.NewLeaseStore(db)
	store := run.NewStore(db).WithLeaseStore(ls)

	runID := uuid.New()
	_, err := ls.AcquireLease(context.Background(), runID, nodeID, 30*time.Second)
	require.NoError(t, err)
	taskID := uuid.New()
	insertPendingTask(t, store, runID, taskID)

	beforeSent := counterValue(t, metrics.DispatchSentTotal)

	loop := NewDispatchLoop(DispatchLoopConfig{
		NodeID:     nodeID,
		APIPort:    apiPort,
		Token:      loopToken,
		Interval:   50 * time.Millisecond,
		BatchSize:  64,
		Deadline:   5 * time.Minute,
		LeaseStore: &testOwnerReader{ls},
		Store:      &testTaskReader{store},
		Peers:      &testPeerLister{}, // no external peers; self is added automatically
	})

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	t.Cleanup(cancel)
	loop.Run(ctx)

	require.GreaterOrEqual(t, received.Load(), int32(1), "should have dispatched at least once")
	afterSent := counterValue(t, metrics.DispatchSentTotal)
	require.Greater(t, afterSent, beforeSent, "caesium_dispatch_sent_total should have incremented")
}

// TestDispatchLoop_FallbackOnRejection verifies that when the stub worker
// returns 409, the task remains pending+unclaimed, the rejection counter
// increments, and the next tick dispatches again.
func TestDispatchLoop_FallbackOnRejection(t *testing.T) {
	metrics.Register()

	var received atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received.Add(1)
		w.WriteHeader(http.StatusConflict) // 409 — reject
	}))
	t.Cleanup(server.Close)

	nodeID, apiPort := serverNodeID(t, server)

	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	ls := run.NewLeaseStore(db)
	store := run.NewStore(db).WithLeaseStore(ls)

	runID := uuid.New()
	_, err := ls.AcquireLease(context.Background(), runID, nodeID, 30*time.Second)
	require.NoError(t, err)
	taskID := uuid.New()
	insertPendingTask(t, store, runID, taskID)

	beforeRejected := counterVecValue(t, metrics.DispatchRejectedTotal, DispatchReasonWorkerRejected)

	loop := NewDispatchLoop(DispatchLoopConfig{
		NodeID:     nodeID,
		APIPort:    apiPort,
		Token:      loopToken,
		Interval:   50 * time.Millisecond,
		BatchSize:  64,
		Deadline:   5 * time.Minute,
		LeaseStore: &testOwnerReader{ls},
		Store:      &testTaskReader{store},
		Peers:      &testPeerLister{},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	t.Cleanup(cancel)
	loop.Run(ctx)

	afterRejected := counterVecValue(t, metrics.DispatchRejectedTotal, DispatchReasonWorkerRejected)
	require.Greater(t, afterRejected, beforeRejected,
		"caesium_dispatch_rejected_total{worker_rejected} should increment")

	// Task must still be pending+unclaimed since dispatch was always rejected.
	tasks, err := store.PendingTasksForDispatch(context.Background(), runID, 10)
	require.NoError(t, err)
	require.Len(t, tasks, 1, "task should remain pending+unclaimed after rejected dispatch")

	require.GreaterOrEqual(t, received.Load(), int32(1), "stub should have received at least one request")
}

// TestDispatchLoop_NoOwnedRuns verifies that when the node owns no runs, the
// loop exits early without calling PostDispatch.
func TestDispatchLoop_NoOwnedRuns(t *testing.T) {
	metrics.Register()

	var called atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called.Store(true)
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(server.Close)

	nodeID, apiPort := serverNodeID(t, server)

	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	ls := run.NewLeaseStore(db)
	store := run.NewStore(db).WithLeaseStore(ls)
	// No leases acquired — OwnedRuns returns empty.

	loop := NewDispatchLoop(DispatchLoopConfig{
		NodeID:     nodeID,
		APIPort:    apiPort,
		Token:      loopToken,
		Interval:   50 * time.Millisecond,
		BatchSize:  64,
		Deadline:   5 * time.Minute,
		LeaseStore: &testOwnerReader{ls},
		Store:      &testTaskReader{store},
		Peers:      &testPeerLister{},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	t.Cleanup(cancel)
	loop.Run(ctx)

	require.False(t, called.Load(), "PostDispatch should never be called when no runs are owned")
}

// TestDispatchLoop_NoPeers verifies that when peer discovery returns empty AND
// the node ID is non-routable, the loop increments
// caesium_dispatch_rejected_total{reason=no_peers} and exits the tick early.
func TestDispatchLoop_NoPeers(t *testing.T) {
	metrics.Register()

	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	ls := run.NewLeaseStore(db)
	store := run.NewStore(db).WithLeaseStore(ls)

	// Acquire a lease so OwnedRuns returns a non-empty set.
	const nodeID = "@abstract-unix" // abstract-unix address; skipped by buildPeerURLs
	runID := uuid.New()
	_, err := ls.AcquireLease(context.Background(), runID, nodeID, 30*time.Second)
	require.NoError(t, err)

	// Peer lister returns empty; NodeID is abstract so self-URL is also empty.
	peers := &testPeerLister{}

	beforeNoPeers := counterVecValue(t, metrics.DispatchRejectedTotal, DispatchReasonNoPeers)

	loop := NewDispatchLoop(DispatchLoopConfig{
		NodeID:     nodeID, // abstract unix — skipped by buildPeerURLs; no self URL
		APIPort:    8080,
		Token:      loopToken,
		Interval:   50 * time.Millisecond,
		BatchSize:  64,
		Deadline:   5 * time.Minute,
		LeaseStore: &testOwnerReader{ls},
		Store:      &testTaskReader{store},
		Peers:      peers,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	t.Cleanup(cancel)
	loop.Run(ctx)

	afterNoPeers := counterVecValue(t, metrics.DispatchRejectedTotal, DispatchReasonNoPeers)
	require.Greater(t, afterNoPeers, beforeNoPeers,
		"caesium_dispatch_rejected_total{no_peers} should increment when no peer URLs resolve")
}

// TestDispatchLoop_BatchCap verifies that when an owned run has more ready
// tasks than the batch limit, only BatchSize tasks are returned per
// PendingTasksForDispatch call.
func TestDispatchLoop_BatchCap(t *testing.T) {
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	ls := run.NewLeaseStore(db)
	store := run.NewStore(db).WithLeaseStore(ls)

	runID := uuid.New()
	const nodeID = "127.0.0.1:9001"
	_, err := ls.AcquireLease(context.Background(), runID, nodeID, 30*time.Second)
	require.NoError(t, err)

	const totalTasks = 200
	const batchSize = 64

	for range totalTasks {
		insertPendingTask(t, store, runID, uuid.New())
	}

	// PendingTasksForDispatch with limit=batchSize should cap the result.
	tasks, err := store.PendingTasksForDispatch(context.Background(), runID, batchSize)
	require.NoError(t, err)
	require.Len(t, tasks, batchSize,
		"PendingTasksForDispatch with limit=%d should return at most %d tasks from %d",
		batchSize, batchSize, totalTasks)

	// Verify that with a larger limit we get all tasks.
	allTasks, err := store.PendingTasksForDispatch(context.Background(), runID, totalTasks+1)
	require.NoError(t, err)
	require.Len(t, allTasks, totalTasks,
		"PendingTasksForDispatch with limit>total should return all %d tasks", totalTasks)
}

// TestDispatchLoop_SelfDispatch verifies that when there is exactly one peer
// (self), the dispatch envelope's WorkerNode is populated and dispatches reach
// the local node.
func TestDispatchLoop_SelfDispatch(t *testing.T) {
	metrics.Register()

	var capturedReq DispatchRequest
	var mu sync.Mutex
	var received atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received.Add(1)
		var req DispatchRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err == nil {
			mu.Lock()
			capturedReq = req
			mu.Unlock()
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(server.Close)

	nodeID, apiPort := serverNodeID(t, server)

	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	ls := run.NewLeaseStore(db)
	store := run.NewStore(db).WithLeaseStore(ls)
	runID := uuid.New()
	_, err := ls.AcquireLease(context.Background(), runID, nodeID, 30*time.Second)
	require.NoError(t, err)
	insertPendingTask(t, store, runID, uuid.New())

	loop := NewDispatchLoop(DispatchLoopConfig{
		NodeID:     nodeID, // single peer: self
		APIPort:    apiPort,
		Token:      loopToken,
		Interval:   50 * time.Millisecond,
		BatchSize:  64,
		Deadline:   5 * time.Minute,
		LeaseStore: &testOwnerReader{ls},
		Store:      &testTaskReader{store},
		Peers:      &testPeerLister{}, // no external peers
	})

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	t.Cleanup(cancel)
	loop.Run(ctx)

	require.GreaterOrEqual(t, received.Load(), int32(1), "should have dispatched to self at least once")

	mu.Lock()
	wn := capturedReq.WorkerNode
	mu.Unlock()

	require.NotEmpty(t, wn, "WorkerNode should be set in the DispatchRequest")
	require.Contains(t, wn, "127.0.0.1",
		"WorkerNode should reference the local host")
}

// TestDispatchLoop_RoundRobin verifies that 6 tasks across 3 peer node IDs
// are distributed exactly 2 per peer. All dispatches reach a single mux server
// (so the test doesn't have to engineer 3 servers on the same port); the
// distribution is observed via the WorkerNode field on each received
// DispatchRequest. This is enabled by the PeerBaseURL config override, which
// the test points at the mux for every peer node ID.
func TestDispatchLoop_RoundRobin(t *testing.T) {
	metrics.Register()

	const numTasks = 6

	// Single mux server captures every dispatch and records its WorkerNode.
	var (
		wnMu        sync.Mutex
		workerNodes []string
	)
	mux := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req DispatchRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err == nil {
			wnMu.Lock()
			workerNodes = append(workerNodes, req.WorkerNode)
			wnMu.Unlock()
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(mux.Close)

	// 3 logical peer node IDs (matching the dqlite-port style that
	// CAESIUM_NODE_ADDRESS uses). Self is omitted so buildPeers gives us
	// exactly these three plus self (the owner) for 4 total — but the owner's
	// nodeID is one of these three, so dedup keeps it at 3.
	const ownerNodeID = "node-a:9001"
	peerNodeIDs := []string{ownerNodeID, "node-b:9001", "node-c:9001"}

	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	ls := run.NewLeaseStore(db)
	store := run.NewStore(db).WithLeaseStore(ls)

	runID := uuid.New()
	_, err := ls.AcquireLease(context.Background(), runID, ownerNodeID, 30*time.Second)
	require.NoError(t, err)
	for range numTasks {
		insertPendingTask(t, store, runID, uuid.New())
	}

	loop := NewDispatchLoop(DispatchLoopConfig{
		NodeID:     ownerNodeID,
		APIPort:    8080, // unused because PeerBaseURL overrides
		Token:      loopToken,
		Interval:   time.Hour, // we call tick() directly
		BatchSize:  64,
		Deadline:   5 * time.Minute,
		LeaseStore: &testOwnerReader{ls},
		Store:      &testTaskReader{store},
		Peers:      &testPeerLister{peers: peerNodeIDs},
		// All peer node IDs resolve to the same mux URL so dispatches actually
		// land somewhere observable; WorkerNode keeps the original nodeID so we
		// can verify distribution.
		PeerBaseURL: func(_ string) string { return mux.URL },
	})

	loop.tick(context.Background())

	wnMu.Lock()
	got := append([]string(nil), workerNodes...)
	wnMu.Unlock()

	require.Len(t, got, numTasks, "every task should be dispatched in one tick")

	counts := map[string]int{}
	for _, wn := range got {
		counts[wn]++
	}
	for _, peerID := range peerNodeIDs {
		require.Equal(t, numTasks/len(peerNodeIDs), counts[peerID],
			"peer %q should receive numTasks/numPeers=%d dispatches, got %d",
			peerID, numTasks/len(peerNodeIDs), counts[peerID])
	}
}

// peerIDs extracts the nodeID of each peer (test helper).
func peerIDs(peers []peer) []string {
	out := make([]string, len(peers))
	for i, p := range peers {
		out[i] = p.nodeID
	}
	return out
}

// TestDispatchLoop_PeerCircuitBreaker unit-tests the bench/healthy-peer logic: a
// network-error bench filters a peer out, self is never benched, an expired bench
// is cleared so the peer is retried, and an all-benched set falls back to the full
// list so dispatch never starves.
func TestDispatchLoop_PeerCircuitBreaker(t *testing.T) {
	loop := NewDispatchLoop(DispatchLoopConfig{
		NodeID: "self:9001",
		Peers:  &testPeerLister{},
	})
	ps := []peer{{nodeID: "dead:9001"}, {nodeID: "live:9001"}, {nodeID: "self:9001"}}

	require.Len(t, loop.healthyPeers(ps), 3, "all peers healthy initially")

	loop.benchPeer("dead:9001")
	got := loop.healthyPeers(ps)
	require.NotContains(t, peerIDs(got), "dead:9001", "benched peer is filtered out")
	require.Len(t, got, 2)

	loop.benchPeer("self:9001")
	require.Contains(t, peerIDs(loop.healthyPeers(ps)), "self:9001", "self is never benched")

	// An expired bench is cleared and the peer rejoins the rotation.
	loop.benchMu.Lock()
	loop.benchedPeers["dead:9001"] = time.Now().Add(-time.Second)
	loop.benchMu.Unlock()
	require.Contains(t, peerIDs(loop.healthyPeers(ps)), "dead:9001", "expired bench lets the peer back in")
	loop.benchMu.Lock()
	_, stillBenched := loop.benchedPeers["dead:9001"]
	loop.benchMu.Unlock()
	require.False(t, stillBenched, "expired bench entry is deleted")

	// All peers benched → fall back to the full list (never starve).
	ext := []peer{{nodeID: "a:9001"}, {nodeID: "b:9001"}}
	loop.benchPeer("a:9001")
	loop.benchPeer("b:9001")
	require.Len(t, loop.healthyPeers(ext), 2, "all-benched falls back to the full list")
}

// TestDispatchLoop_BenchesUnreachablePeer verifies the breaker end-to-end through
// the loop: a peer that fails with a network error is benched after the first
// failure, so subsequent ticks route to the reachable peer instead of repeatedly
// timing out on the dead one.
func TestDispatchLoop_BenchesUnreachablePeer(t *testing.T) {
	metrics.Register()

	// Reachable peer (self): rejects with 409 so the task stays pending and the
	// loop keeps dispatching every tick, exercising the round-robin repeatedly.
	live := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
	}))
	t.Cleanup(live.Close)

	// Dead peer: start a server to get a real address, then close it so dials are
	// refused — a network error, distinct from a 409 rejection.
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := dead.URL
	dead.Close()

	const liveID, deadID = "live:9001", "dead:9001"

	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	ls := run.NewLeaseStore(db)
	store := run.NewStore(db).WithLeaseStore(ls)

	runID := uuid.New()
	_, err := ls.AcquireLease(context.Background(), runID, liveID, 30*time.Second)
	require.NoError(t, err)
	insertPendingTask(t, store, runID, uuid.New())

	beforeNet := counterVecValue(t, metrics.DispatchRejectedTotal, DispatchReasonNetworkError)
	beforeRej := counterVecValue(t, metrics.DispatchRejectedTotal, DispatchReasonWorkerRejected)

	loop := NewDispatchLoop(DispatchLoopConfig{
		NodeID:     liveID, // self == the reachable (409) peer
		APIPort:    8080,
		Token:      loopToken,
		Interval:   20 * time.Millisecond,
		BatchSize:  64,
		Deadline:   5 * time.Minute,
		LeaseStore: &testOwnerReader{ls},
		Store:      &testTaskReader{store},
		Peers:      &testPeerLister{peers: []string{deadID}}, // dead peer is first in the rotation
		PeerBaseURL: func(nodeAddr string) string {
			if nodeAddr == deadID {
				return deadURL
			}
			return live.URL
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	t.Cleanup(cancel)
	loop.Run(ctx)

	netDelta := counterVecValue(t, metrics.DispatchRejectedTotal, DispatchReasonNetworkError) - beforeNet
	rejDelta := counterVecValue(t, metrics.DispatchRejectedTotal, DispatchReasonWorkerRejected) - beforeRej

	require.Equal(t, float64(1), netDelta, "dead peer is hit once, then benched for the rest of the run")
	require.GreaterOrEqual(t, rejDelta, float64(2), "reachable peer keeps receiving dispatches after the dead one is benched")
}

func TestDispatchCandidatesBoundConcurrencyAndWait(t *testing.T) {
	gate := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	defer release()
	entered := make(chan DispatchRequest, 32)
	var active, maxActive atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req DispatchRequest
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		n := active.Add(1)
		for old := maxActive.Load(); n > old; old = maxActive.Load() {
			if maxActive.CompareAndSwap(old, n) {
				break
			}
		}
		entered <- req
		<-gate
		active.Add(-1)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()
	loop := NewDispatchLoop(DispatchLoopConfig{Deadline: time.Minute})
	runID := uuid.New()
	candidates := make([]dispatchCandidate, 32)
	for i := range candidates {
		candidates[i] = dispatchCandidate{taskID: uuid.New(), taskRunID: uuid.New(), executionRef: uuid.New(), attempt: i + 1}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		loop.dispatchCandidates(ctx, runID, 7, candidates, []peer{{nodeID: "peer", baseURL: server.URL}})
		close(done)
	}()
	for range 16 {
		select {
		case req := <-entered:
			require.Equal(t, runID, req.RunID)
			require.Equal(t, int64(7), req.OwnerGeneration)
			require.NotEqual(t, req.TaskID, req.TaskRunID)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	select {
	case <-done:
		t.Fatal("returned before in-flight posts finished")
	default:
	}
	release()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.LessOrEqual(t, maxActive.Load(), int32(16))
	require.Len(t, entered, 16)
	canceled, stop := context.WithCancel(t.Context())
	stop()
	before := loop.counter.Load()
	loop.dispatchCandidates(canceled, runID, 7, candidates, []peer{{nodeID: "peer", baseURL: server.URL}})
	require.Equal(t, before, loop.counter.Load(), "canceled dispatch must not start candidates")
}

func TestDispatchCandidatesKeepQuarantineMetricPolicy(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) }))
	defer server.Close()
	loop := NewDispatchLoop(DispatchLoopConfig{Deadline: time.Minute})
	before := counterValue(t, metrics.DispatchSentTotal)
	loop.dispatchCandidates(t.Context(), uuid.New(), 1, []dispatchCandidate{{taskID: uuid.New(), quarantine: true}, {taskID: uuid.New()}}, []peer{{nodeID: "peer", baseURL: server.URL}})
	require.Equal(t, before+1, counterValue(t, metrics.DispatchSentTotal))
}

type candidateRejectLimiter struct{}

func (candidateRejectLimiter) Acquire(context.Context, string, int, int, time.Duration) (bool, error) {
	return false, nil
}

type candidateParkStore struct{ parked uuid.UUID }

func (*candidateParkStore) PendingTasksForDispatch(context.Context, uuid.UUID, int) ([]models.TaskRun, error) {
	return nil, nil
}
func (s *candidateParkStore) RateLimitTask(_ context.Context, _, ref uuid.UUID, _ time.Time) error {
	s.parked = ref
	return nil
}

func TestDispatchCandidatesRateLimitUsesIndependentExecutionReference(t *testing.T) {
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	store := run.NewStore(db)
	runID, taskID, rows := seedFannedRun(t, db, store)
	parked := &candidateParkStore{}
	loop := NewDispatchLoop(DispatchLoopConfig{Store: parked, RateLimitDB: db, RateLimiter: candidateRejectLimiter{}})
	ref := uuid.New()
	// The request's instance id and the rate-limit parking identity are independent.
	loop.dispatchCandidates(t.Context(), runID, 1, []dispatchCandidate{{taskID: taskID, taskRunID: rows[0], executionRef: ref}}, []peer{{nodeID: "unused", baseURL: "http://127.0.0.1:1"}})
	require.Equal(t, ref, parked.parked)
}
