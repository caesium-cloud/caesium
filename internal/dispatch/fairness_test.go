package dispatch

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/caesium-cloud/caesium/internal/auth/policy"
	"github.com/caesium-cloud/caesium/internal/jobdef/testutil"
	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/caesium-cloud/caesium/internal/ratelimit"
	"github.com/caesium-cloud/caesium/internal/run"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

func useDispatchPolicy(t *testing.T, body string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "policy.yaml")
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	holder, err := policy.LoadFile(t.Context(), policy.HolderOptions{Path: path})
	require.NoError(t, err)
	previous := policy.ProcessHolder()
	t.Cleanup(func() { policy.SetProcessHolder(previous) })
	policy.SetProcessHolder(holder)
}

func seedOwnedRunWithPendingTasks(t *testing.T, db *gorm.DB, leaseStore *run.LeaseStore, ownerNode, ns string, taskCount int, rateLimitResource string, rateLimitLimit int) (uuid.UUID, []uuid.UUID) {
	t.Helper()
	now := time.Now().UTC()
	triggerID := uuid.New()
	jobID := uuid.New()
	atomID := uuid.New()
	runID := uuid.New()

	require.NoError(t, db.Create(&models.Trigger{
		ID:        triggerID,
		Alias:     "trig-" + triggerID.String()[:8],
		Type:      models.TriggerTypeCron,
		CreatedAt: now,
		UpdatedAt: now,
	}).Error)

	job := &models.Job{
		ID:        jobID,
		Alias:     fmt.Sprintf("disp-%s-%s", ns, jobID.String()[:8]),
		Namespace: ns,
		TriggerID: triggerID,
		CreatedAt: now,
		UpdatedAt: now,
	}
	if rateLimitResource != "" {
		job.RateLimits = datatypes.JSON(fmt.Sprintf(`[{"resource":%q,"limit":%d,"window":"1m"}]`, rateLimitResource, rateLimitLimit))
	}
	require.NoError(t, db.Create(job).Error)

	require.NoError(t, db.Create(&models.Atom{
		ID:        atomID,
		Engine:    models.AtomEngineDocker,
		Image:     "alpine:3.23",
		Command:   `["sh","-c","true"]`,
		CreatedAt: now,
		UpdatedAt: now,
	}).Error)

	require.NoError(t, db.Create(&models.JobRun{
		ID:          runID,
		JobID:       jobID,
		Namespace:   ns,
		TriggerID:   triggerID,
		TriggerType: string(models.TriggerTypeCron),
		Status:      string(run.StatusRunning),
		StartedAt:   now,
		CreatedAt:   now,
		UpdatedAt:   now,
	}).Error)

	_, err := leaseStore.AcquireLease(t.Context(), runID, ownerNode, 5*time.Minute)
	require.NoError(t, err)

	taskRunIDs := make([]uuid.UUID, 0, taskCount)
	for i := range taskCount {
		taskID := uuid.New()
		task := &models.Task{
			ID:        taskID,
			JobID:     jobID,
			AtomID:    atomID,
			Name:      fmt.Sprintf("step-%d", i),
			CreatedAt: now.Add(time.Duration(i) * time.Millisecond),
			UpdatedAt: now.Add(time.Duration(i) * time.Millisecond),
		}
		if rateLimitResource != "" {
			task.RateLimitResource = rateLimitResource
			task.RateLimitUnits = 1
		}
		require.NoError(t, db.Create(task).Error)

		tr := &models.TaskRun{
			ID:                      uuid.New(),
			JobRunID:                runID,
			TaskID:                  taskID,
			AtomID:                  atomID,
			Engine:                  models.AtomEngineDocker,
			Image:                   "alpine:3.23",
			Command:                 `["sh","-c","true"]`,
			Status:                  string(run.TaskStatusPending),
			OutstandingPredecessors: 0,
			CreatedAt:               now.Add(time.Duration(i) * time.Millisecond),
			UpdatedAt:               now.Add(time.Duration(i) * time.Millisecond),
		}
		require.NoError(t, db.Create(tr).Error)
		taskRunIDs = append(taskRunIDs, tr.ID)
	}
	return runID, taskRunIDs
}

// TestDispatchLoopRoundRobinsAcrossNamespacesAndRotatesTicks verifies that
// push-dispatch plans tasks in strict round-robin order across namespaces
// within a single tick, rotates the starting namespace across ticks, and
// dispatches every planned task across namespaces.
func TestDispatchLoopRoundRobinsAcrossNamespacesAndRotatesTicks(t *testing.T) {
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	policy.SetProcessHolder(nil)
	t.Cleanup(func() { policy.SetProcessHolder(nil) })

	store := run.NewStore(db)
	leaseStore := run.NewLeaseStore(db)

	var mu sync.Mutex
	countsByNS := map[string]int{}
	nsByRun := map[uuid.UUID]string{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req DispatchRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		mu.Lock()
		countsByNS[nsByRun[req.RunID]]++
		mu.Unlock()
		// Mark dispatched row running so the next tick does not re-dispatch it.
		require.NoError(t, db.Model(&models.TaskRun{}).Where("id = ?", req.TaskRunID).
			Updates(map[string]any{"status": string(run.TaskStatusRunning), "claimed_by": req.WorkerNode}).Error)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	nodeID, apiPort := serverNodeID(t, srv)
	runA, _ := seedOwnedRunWithPendingTasks(t, db, leaseStore, nodeID, "alpha", 3, "", 0)
	runB, _ := seedOwnedRunWithPendingTasks(t, db, leaseStore, nodeID, "beta", 3, "", 0)
	nsByRun[runA] = "alpha"
	nsByRun[runB] = "beta"

	loop := NewDispatchLoop(DispatchLoopConfig{
		NodeID:     nodeID,
		APIPort:    apiPort,
		Token:      loopToken,
		LeaseStore: leaseStore,
		Store:      store,
		Peers:      &testPeerLister{peers: []string{nodeID}},
	})

	// Verify exact round-robin selection order across namespaces.
	batchA := loop.prepareRunBatch(t.Context(), runA, 1, "alpha", []peer{{nodeID: nodeID, baseURL: srv.URL}})
	batchB := loop.prepareRunBatch(t.Context(), runB, 1, "beta", []peer{{nodeID: nodeID, baseURL: srv.URL}})
	require.NotNil(t, batchA)
	require.NotNil(t, batchB)
	planned := loop.planRoundRobinDispatches(t.Context(), []*nsDispatchQueue{
		{namespace: "alpha", remaining: -1, batches: []*preparedRunBatch{batchA}, candIdx: []int{0}},
		{namespace: "beta", remaining: -1, batches: []*preparedRunBatch{batchB}, candIdx: []int{0}},
	})
	var plannedOrder []string
	for _, item := range planned {
		plannedOrder = append(plannedOrder, item.batch.namespace)
	}
	require.Equal(t, []string{"alpha", "beta", "alpha", "beta", "alpha", "beta"}, plannedOrder)

	// Tick 1: serves alpha first (sets fairNsCursor="alpha") and dispatches all 6 tasks.
	loop.tick(t.Context())
	mu.Lock()
	require.Equal(t, 3, countsByNS["alpha"])
	require.Equal(t, 3, countsByNS["beta"])
	mu.Unlock()
	loop.fairMu.Lock()
	require.Equal(t, "alpha", loop.fairNsCursor)
	loop.fairMu.Unlock()

	// Tick 2: rotates past "alpha" so "beta" goes first.
	runA2, _ := seedOwnedRunWithPendingTasks(t, db, leaseStore, nodeID, "alpha", 1, "", 0)
	runB2, _ := seedOwnedRunWithPendingTasks(t, db, leaseStore, nodeID, "beta", 1, "", 0)
	nsByRun[runA2] = "alpha"
	nsByRun[runB2] = "beta"

	loop.tick(t.Context())
	mu.Lock()
	require.Equal(t, 4, countsByNS["alpha"])
	require.Equal(t, 4, countsByNS["beta"])
	mu.Unlock()
	loop.fairMu.Lock()
	require.Equal(t, "beta", loop.fairNsCursor)
	loop.fairMu.Unlock()
}

// TestDispatchLoopReclaimsExpiredClaimsBeforeApplyingTaskQuota verifies that a
// crashed worker holding an expired running claim in a maxConcurrentTasks=1
// namespace is reclaimed BEFORE computing namespace budgets, so the namespace
// recovers automatically instead of staying permanently blocked at budget=0.
func TestDispatchLoopReclaimsExpiredClaimsBeforeApplyingTaskQuota(t *testing.T) {
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	useDispatchPolicy(t, `apiVersion: v1
kind: AccessPolicy
namespaces:
  default: {}
  alpha:
    quotas:
      maxConcurrentTasks: 1
`)

	store := run.NewStore(db)
	leaseStore := run.NewLeaseStore(db)

	var mu sync.Mutex
	var dispatched []uuid.UUID
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req DispatchRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		mu.Lock()
		dispatched = append(dispatched, req.TaskRunID)
		mu.Unlock()
		require.NoError(t, db.Model(&models.TaskRun{}).Where("id = ?", req.TaskRunID).
			Updates(map[string]any{"status": string(run.TaskStatusRunning), "claimed_by": req.WorkerNode}).Error)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	nodeID, apiPort := serverNodeID(t, srv)
	runA, tasksA := seedOwnedRunWithPendingTasks(t, db, leaseStore, nodeID, "alpha", 2, "", 0)

	// Simulate a dead worker holding alpha's only task-quota slot with an
	// expired claim lease.
	expired := time.Now().UTC().Add(-2 * time.Minute)
	require.NoError(t, db.Model(&models.TaskRun{}).Where("id = ?", tasksA[0]).Updates(map[string]any{
		"status":           string(run.TaskStatusRunning),
		"claimed_by":       "dead-worker",
		"claim_expires_at": expired,
		"owner_generation": 1,
	}).Error)

	loop := NewDispatchLoop(DispatchLoopConfig{
		NodeID:     nodeID,
		APIPort:    apiPort,
		Token:      loopToken,
		LeaseStore: leaseStore,
		Store:      store,
		Peers:      &testPeerLister{peers: []string{nodeID}},
	})

	// On the very next tick, the expired claim must be reclaimed before
	// budgets["alpha"] is computed, freeing the slot and dispatching 1 task.
	loop.tick(t.Context())
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, dispatched, 1, "expired claim must be reclaimed before namespace budget check so alpha makes progress")
	require.Equal(t, tasksA[0], dispatched[0], "oldest ready task (reclaimed) dispatches first")

	// Confirm the second task remained pending due to maxConcurrentTasks=1.
	var second models.TaskRun
	require.NoError(t, db.First(&second, "id = ?", tasksA[1]).Error)
	require.Equal(t, string(run.TaskStatusPending), second.Status)
	_ = runA
}

// TestDispatchLoopMultiNamespaceSlowPeerDoesNotBlockHealthyNamespace verifies
// that multi-namespace round-robin dispatch runs through the bounded
// concurrent pool: a blocked/slow peer handling one request does not serialize
// or stall tasks routed to a healthy peer, and a dead peer benched mid-tick is
// skipped by subsequent tasks in the same tick.
func TestDispatchLoopMultiNamespaceSlowPeerDoesNotBlockHealthyNamespace(t *testing.T) {
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	policy.SetProcessHolder(nil)
	t.Cleanup(func() { policy.SetProcessHolder(nil) })

	store := run.NewStore(db)
	leaseStore := run.NewLeaseStore(db)

	releaseSlow := make(chan struct{})
	slowStarted := make(chan struct{}, 4)
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case slowStarted <- struct{}{}:
		default:
		}
		select {
		case <-releaseSlow:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer slowSrv.Close()

	fastGot := make(chan uuid.UUID, 16)
	fastSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req DispatchRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		fastGot <- req.TaskRunID
		w.WriteHeader(http.StatusAccepted)
	}))
	defer fastSrv.Close()

	slowID, _ := serverNodeID(t, slowSrv)
	fastID, _ := serverNodeID(t, fastSrv)

	// Seed 2 namespaces so multi-namespace round-robin path is exercised.
	seedOwnedRunWithPendingTasks(t, db, leaseStore, fastID, "alpha", 2, "", 0)
	seedOwnedRunWithPendingTasks(t, db, leaseStore, fastID, "beta", 2, "", 0)

	loop := NewDispatchLoop(DispatchLoopConfig{
		NodeID:     fastID,
		Token:      loopToken,
		LeaseStore: leaseStore,
		Store:      store,
		Peers:      &testPeerLister{peers: []string{slowID, fastID}},
		PeerBaseURL: func(nodeAddr string) string {
			if nodeAddr == slowID {
				return slowSrv.URL
			}
			return fastSrv.URL
		},
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		loop.tick(t.Context())
	}()

	// Wait until slowSrv is actively blocked, then confirm fastSrv STILL
	// completes its dispatches while slowSrv remains blocked.
	select {
	case <-slowStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("expected slow peer to receive a dispatch")
	}

	receivedFast := 0
	deadline := time.After(2 * time.Second)
	for receivedFast < 2 {
		select {
		case <-fastGot:
			receivedFast++
		case <-deadline:
			close(releaseSlow)
			t.Fatalf("healthy peer received only %d tasks while slow peer was blocked; multi-namespace dispatch must be concurrent", receivedFast)
		}
	}

	close(releaseSlow)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("tick did not finish after releasing slow peer")
	}
}

// TestDispatchLoopMultiNamespaceSkipsBenchedPeerMidTick verifies that when a
// peer fails with a network error mid-tick during a multi-namespace batch
// exceeding maxConcurrent (16), dispatchPlanned refreshes healthyPeers per
// slot so subsequent dispatches in the same tick skip the newly benched peer.
func TestDispatchLoopMultiNamespaceSkipsBenchedPeerMidTick(t *testing.T) {
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	policy.SetProcessHolder(nil)
	t.Cleanup(func() { policy.SetProcessHolder(nil) })

	store := run.NewStore(db)
	leaseStore := run.NewLeaseStore(db)

	// Dead peer: start a test server and immediately close it so connections
	// fail fast with ECONNREFUSED and bench the peer mid-tick.
	deadSrv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadID, _ := serverNodeID(t, deadSrv)
	deadURL := deadSrv.URL
	deadSrv.Close()

	var fastHits sync.Mutex
	fastCount := 0
	fastSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fastHits.Lock()
		fastCount++
		fastHits.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	defer fastSrv.Close()
	fastID, _ := serverNodeID(t, fastSrv)

	// 24 total tasks across 2 namespaces (> maxConcurrent=16).
	seedOwnedRunWithPendingTasks(t, db, leaseStore, fastID, "alpha", 12, "", 0)
	seedOwnedRunWithPendingTasks(t, db, leaseStore, fastID, "beta", 12, "", 0)

	loop := NewDispatchLoop(DispatchLoopConfig{
		NodeID:     fastID,
		Token:      loopToken,
		LeaseStore: leaseStore,
		Store:      store,
		Peers:      &testPeerLister{peers: []string{deadID, fastID}},
		PeerBaseURL: func(nodeAddr string) string {
			if nodeAddr == deadID {
				return deadURL
			}
			return fastSrv.URL
		},
	})

	loop.tick(t.Context())
	loop.benchMu.Lock()
	_, deadBenched := loop.benchedPeers[deadID]
	loop.benchMu.Unlock()
	require.True(t, deadBenched, "dead peer must be benched mid-tick")

	fastHits.Lock()
	got := fastCount
	fastHits.Unlock()
	// Without mid-tick healthyPeers refresh, round-robin over 2 peers would
	// send 12/24 to deadID and only 12 to fastID. With refresh, once deadID
	// benches after the first wave, remaining tasks route straight to fastID.
	require.Greater(t, got, 12, "healthy peer must receive tasks redirected away from the mid-tick benched peer")
}

// TestDispatchLoopEnforcesNamespaceMaxConcurrentTasksQuota verifies that
// DispatchLoop budgets tasks against quotas.maxConcurrentTasks per tick,
// never posting beyond the cap while still serving uncapped namespaces.
func TestDispatchLoopEnforcesNamespaceMaxConcurrentTasksQuota(t *testing.T) {
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	useDispatchPolicy(t, `apiVersion: v1
kind: AccessPolicy
namespaces:
  default: {}
  alpha:
    quotas:
      maxConcurrentTasks: 1
  beta: {}
`)

	store := run.NewStore(db)
	leaseStore := run.NewLeaseStore(db)

	var mu sync.Mutex
	var received []DispatchRequest
	nsByRun := map[uuid.UUID]string{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req DispatchRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		mu.Lock()
		received = append(received, req)
		mu.Unlock()
		require.NoError(t, db.Model(&models.TaskRun{}).Where("id = ?", req.TaskRunID).
			Updates(map[string]any{"status": string(run.TaskStatusRunning), "claimed_by": req.WorkerNode}).Error)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	nodeID, apiPort := serverNodeID(t, srv)
	runA, tasksA := seedOwnedRunWithPendingTasks(t, db, leaseStore, nodeID, "alpha", 3, "", 0)
	runB, _ := seedOwnedRunWithPendingTasks(t, db, leaseStore, nodeID, "beta", 2, "", 0)
	nsByRun[runA] = "alpha"
	nsByRun[runB] = "beta"

	loop := NewDispatchLoop(DispatchLoopConfig{
		NodeID:     nodeID,
		APIPort:    apiPort,
		Token:      loopToken,
		LeaseStore: leaseStore,
		Store:      store,
		Peers:      &testPeerLister{peers: []string{nodeID}},
	})

	// Tick 1: alpha dispatches only 1 task (cap=1); beta dispatches both tasks.
	loop.tick(t.Context())
	mu.Lock()
	tick1Counts := map[string]int{}
	for _, r := range received {
		tick1Counts[nsByRun[r.RunID]]++
	}
	received = nil
	mu.Unlock()
	require.Equal(t, 1, tick1Counts["alpha"], "alpha is capped at maxConcurrentTasks=1")
	require.Equal(t, 2, tick1Counts["beta"], "beta is uncapped and dispatches both tasks")

	// Tick 2: alpha is still at cap -> zero HTTP posts.
	loop.tick(t.Context())
	mu.Lock()
	require.Empty(t, received, "at cap, dispatch loop must not spam workers")
	mu.Unlock()

	// Complete alpha's first task -> Tick 3 dispatches alpha's second task.
	require.NoError(t, db.Model(&models.TaskRun{}).Where("id = ?", tasksA[0]).Update("status", string(run.TaskStatusSucceeded)).Error)
	loop.tick(t.Context())
	mu.Lock()
	require.Len(t, received, 1)
	require.Equal(t, runA, received[0].RunID)
	require.Equal(t, tasksA[1], received[0].TaskRunID)
	mu.Unlock()
}

// TestHandleDispatchReturns409NamespaceTaskQuotaAtCap drives the real HTTP
// dispatch handler against ClaimTaskForDispatch to confirm 409
// namespace_task_quota when a namespace reaches quotas.maxConcurrentTasks.
func TestHandleDispatchReturns409NamespaceTaskQuotaAtCap(t *testing.T) {
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	useDispatchPolicy(t, `apiVersion: v1
kind: AccessPolicy
namespaces:
  default: {}
  alpha:
    quotas:
      maxConcurrentTasks: 1
  beta: {}
`)

	store := run.NewStore(db)
	leaseStore := run.NewLeaseStore(db)
	const nodeID = "worker-a:8080"

	runA, tasksA := seedOwnedRunWithPendingTasks(t, db, leaseStore, nodeID, "alpha", 2, "", 0)
	runB, tasksB := seedOwnedRunWithPendingTasks(t, db, leaseStore, nodeID, "beta", 1, "", 0)

	var trA0, trA1, trB0 models.TaskRun
	require.NoError(t, db.First(&trA0, "id = ?", tasksA[0]).Error)
	require.NoError(t, db.First(&trA1, "id = ?", tasksA[1]).Error)
	require.NoError(t, db.First(&trB0, "id = ?", tasksB[0]).Error)

	submitter := &fakeSubmitter{}
	handler := NewHandler(store, leaseStore, nodeID, loopToken).WithWorkerSubmitter(submitter)

	post := func(runID, taskID, taskRunID uuid.UUID) *httptest.ResponseRecorder {
		body, err := json.Marshal(DispatchRequest{
			RunID:           runID,
			TaskID:          taskID,
			TaskRunID:       taskRunID,
			OwnerGeneration: 1,
			Attempt:         1,
			WorkerNode:      nodeID,
			OwnerBaseURL:    "http://127.0.0.1:8080",
			Deadline:        time.Now().UTC().Add(time.Minute),
		})
		require.NoError(t, err)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/internal/dispatch", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+loopToken)
		rec := httptest.NewRecorder()
		handler.HandleDispatch(rec, req)
		return rec
	}

	// First task in alpha -> 202 Accepted.
	rec1 := post(runA, trA0.TaskID, trA0.ID)
	require.Equal(t, http.StatusAccepted, rec1.Code)

	// Second task in alpha -> 409 namespace_task_quota.
	rec2 := post(runA, trA1.TaskID, trA1.ID)
	require.Equal(t, http.StatusConflict, rec2.Code)
	var errResp ErrorResponse
	require.NoError(t, json.Unmarshal(rec2.Body.Bytes(), &errResp))
	require.Equal(t, ReasonNamespaceTaskQuota, errResp.Code)

	// Sibling namespace beta -> 202 Accepted.
	rec3 := post(runB, trB0.TaskID, trB0.ID)
	require.Equal(t, http.StatusAccepted, rec3.Code)
}

// TestDispatchLoopIsolatesRateLimitsByNamespace proves that exhausting a
// declared resource's rate limit in one namespace does not throttle another
// namespace declaring the same resource name in push-dispatch mode.
func TestDispatchLoopIsolatesRateLimitsByNamespace(t *testing.T) {
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	policy.SetProcessHolder(nil)
	t.Cleanup(func() { policy.SetProcessHolder(nil) })

	store := run.NewStore(db)
	leaseStore := run.NewLeaseStore(db)
	now := time.Date(2026, 12, 1, 12, 0, 15, 0, time.UTC)
	limiter := ratelimit.NewLimiter(db, ratelimit.WithClock(func() time.Time { return now }))

	var mu sync.Mutex
	countsByNS := map[string]int{}
	nsByRun := map[uuid.UUID]string{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req DispatchRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		mu.Lock()
		countsByNS[nsByRun[req.RunID]]++
		mu.Unlock()
		require.NoError(t, db.Model(&models.TaskRun{}).Where("id = ?", req.TaskRunID).
			Updates(map[string]any{"status": string(run.TaskStatusRunning), "claimed_by": req.WorkerNode}).Error)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	nodeID, apiPort := serverNodeID(t, srv)
	runA, _ := seedOwnedRunWithPendingTasks(t, db, leaseStore, nodeID, "alpha", 2, "shared-api", 1)
	runB, _ := seedOwnedRunWithPendingTasks(t, db, leaseStore, nodeID, "beta", 1, "shared-api", 1)
	nsByRun[runA] = "alpha"
	nsByRun[runB] = "beta"

	loop := NewDispatchLoop(DispatchLoopConfig{
		NodeID:      nodeID,
		APIPort:     apiPort,
		Token:       loopToken,
		LeaseStore:  leaseStore,
		Store:       store,
		RateLimitDB: db,
		RateLimiter: limiter,
		Peers:       &testPeerLister{peers: []string{nodeID}},
	})

	loop.tick(t.Context())
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 1, countsByNS["alpha"], "alpha admits 1 task and rate-limits its 2nd")
	require.Equal(t, 1, countsByNS["beta"], "beta has its own independent shared-api budget")
}

// TestDispatchLoopMultiNamespaceIncapableWorkerDoesNotSpendRateLimitTokens
// verifies that in multi-namespace round-robin dispatch, rate-limit tokens are
// only acquired AFTER buildDispatchRequest confirms a capable worker can run
// the task. When an isolated task has no isolation_v1-capable worker, repeated
// ticks must not spend its rate-limit budget, so once a capable worker becomes
// available the full budget is still intact and the task dispatches immediately.
func TestDispatchLoopMultiNamespaceIncapableWorkerDoesNotSpendRateLimitTokens(t *testing.T) {
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	useDispatchPolicy(t, `apiVersion: v1
kind: AccessPolicy
namespaces:
  default: {}
  alpha:
    secrets:
      allow:
        - env/ALPHA_*
  beta: {}
`)

	store := run.NewStore(db)
	leaseStore := run.NewLeaseStore(db)
	now := time.Date(2026, 12, 3, 12, 0, 15, 0, time.UTC)
	limiter := ratelimit.NewLimiter(db, ratelimit.WithClock(func() time.Time { return now }))

	var mu sync.Mutex
	capable := false
	dispatchedByNS := map[string]int{}
	nsByRun := map[uuid.UUID]string{}

	var nodeID string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/capabilities":
			mu.Lock()
			isCapable := capable
			mu.Unlock()
			caps := []string{}
			if isCapable {
				caps = []string{CapabilityIsolationV1}
			}
			w.Header().Set("Content-Type", "application/json")
			require.NoError(t, json.NewEncoder(w).Encode(CapabilitiesResponse{
				NodeID:          nodeID,
				ProtocolVersion: InternalProtocolVersion,
				Capabilities:    caps,
			}))
		case "/internal/dispatch":
			var req DispatchRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			mu.Lock()
			dispatchedByNS[nsByRun[req.RunID]]++
			mu.Unlock()
			require.NoError(t, db.Model(&models.TaskRun{}).Where("id = ?", req.TaskRunID).
				Updates(map[string]any{"status": string(run.TaskStatusRunning), "claimed_by": req.WorkerNode}).Error)
			w.WriteHeader(http.StatusAccepted)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var apiPort int
	nodeID, apiPort = serverNodeID(t, srv)

	// alpha is isolated and rate-limited to 1 unit/1m; beta is non-isolated.
	runA, _ := seedOwnedRunWithPendingTasks(t, db, leaseStore, nodeID, "alpha", 1, "vendor-api", 1)
	runB, _ := seedOwnedRunWithPendingTasks(t, db, leaseStore, nodeID, "beta", 1, "", 0)
	nsByRun[runA] = "alpha"
	nsByRun[runB] = "beta"

	loop := NewDispatchLoop(DispatchLoopConfig{
		NodeID:      nodeID,
		APIPort:     apiPort,
		Token:       loopToken,
		LeaseStore:  leaseStore,
		Store:       store,
		RateLimitDB: db,
		RateLimiter: limiter,
		Peers:       &testPeerLister{peers: []string{nodeID}},
	})

	// Ticks 1 & 2 while worker lacks isolation_v1: beta runs, alpha waits and
	// MUST NOT spend any rate-limit tokens.
	loop.tick(t.Context())
	// Re-seed another beta task so tick 2 also exercises the multi-namespace path.
	runB2, _ := seedOwnedRunWithPendingTasks(t, db, leaseStore, nodeID, "beta", 1, "", 0)
	nsByRun[runB2] = "beta"
	loop.tick(t.Context())

	mu.Lock()
	require.Equal(t, 0, dispatchedByNS["alpha"], "incapable worker must not receive isolated alpha task")
	require.Equal(t, 2, dispatchedByNS["beta"], "non-isolated beta tasks still dispatch")
	mu.Unlock()

	var tokenCount int64
	require.NoError(t, db.Model(&models.NamespaceRateLimitToken{}).
		Where("namespace = ? AND resource = ?", "alpha", "vendor-api").
		Count(&tokenCount).Error)
	require.Zero(t, tokenCount, "unschedulable isolated task must not spend rate-limit tokens")

	// Once a capable worker becomes available, alpha's full rate-limit budget is
	// still intact and the task dispatches immediately.
	mu.Lock()
	capable = true
	mu.Unlock()
	loop.forgetPeerCapability(nodeID)
	runB3, _ := seedOwnedRunWithPendingTasks(t, db, leaseStore, nodeID, "beta", 1, "", 0)
	nsByRun[runB3] = "beta"

	loop.tick(t.Context())
	mu.Lock()
	require.Equal(t, 1, dispatchedByNS["alpha"], "alpha must dispatch using its unspent budget once a capable worker arrives")
	require.Equal(t, 3, dispatchedByNS["beta"])
	mu.Unlock()

	var tok models.NamespaceRateLimitToken
	require.NoError(t, db.First(&tok, "namespace = ? AND resource = ?", "alpha", "vendor-api").Error)
	require.Equal(t, 1, tok.Consumed)
}
