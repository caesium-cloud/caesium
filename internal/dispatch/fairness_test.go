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
// push-dispatch interleaves tasks across namespaces within a single tick and
// rotates the starting namespace across consecutive ticks.
func TestDispatchLoopRoundRobinsAcrossNamespacesAndRotatesTicks(t *testing.T) {
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	policy.SetProcessHolder(nil)
	t.Cleanup(func() { policy.SetProcessHolder(nil) })

	store := run.NewStore(db)
	leaseStore := run.NewLeaseStore(db)

	var mu sync.Mutex
	var received []string
	nsByRun := map[uuid.UUID]string{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req DispatchRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		mu.Lock()
		received = append(received, nsByRun[req.RunID])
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

	// Tick 1: alpha and beta interleave strictly within one tick.
	loop.tick(t.Context())
	mu.Lock()
	tick1 := append([]string(nil), received...)
	received = nil
	mu.Unlock()
	require.Equal(t, []string{"alpha", "beta", "alpha", "beta", "alpha", "beta"}, tick1)

	// Seed one new ready task in each namespace; tick 2 rotates to start with beta.
	runA2, _ := seedOwnedRunWithPendingTasks(t, db, leaseStore, nodeID, "alpha", 1, "", 0)
	runB2, _ := seedOwnedRunWithPendingTasks(t, db, leaseStore, nodeID, "beta", 1, "", 0)
	nsByRun[runA2] = "alpha"
	nsByRun[runB2] = "beta"

	loop.tick(t.Context())
	mu.Lock()
	tick2 := append([]string(nil), received...)
	mu.Unlock()
	require.Equal(t, []string{"beta", "alpha"}, tick2)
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
	var tick1NS []string
	for _, r := range received {
		tick1NS = append(tick1NS, nsByRun[r.RunID])
	}
	received = nil
	mu.Unlock()
	require.Equal(t, []string{"alpha", "beta", "beta"}, tick1NS)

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
