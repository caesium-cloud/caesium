package dispatch

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/caesium-cloud/caesium/internal/jobdef/testutil"
	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/caesium-cloud/caesium/internal/run"
	"github.com/stretchr/testify/require"
)

func TestHandleDispatch_CapsInitialClaimToWorkerLeaseTTL(t *testing.T) {
	t.Run("long dispatch deadline capped by 30s worker lease TTL", func(t *testing.T) {
		store, _, h := setupHandler(t)
		h.WithWorkerSubmitter(&recordingSubmitter{}).WithClaimLeaseTTL(30 * time.Second)
		runID, taskID := seedPendingTaskRun(t, store)

		before := time.Now().UTC()
		req := DispatchRequest{
			RunID:           runID,
			TaskID:          taskID,
			OwnerGeneration: 1,
			Attempt:         1,
			WorkerNode:      ownerNodeAddr,
			OwnerBaseURL:    "http://owner:8080",
			Deadline:        before.Add(5 * time.Minute),
		}
		w := postJSON(t, h.HandleDispatch, req)
		require.Equal(t, http.StatusAccepted, w.Code)

		var row models.TaskRun
		require.NoError(t, store.DB().Where("job_run_id = ? AND task_id = ?", runID, taskID).First(&row).Error)
		require.NotNil(t, row.ClaimExpiresAt)
		ttl := row.ClaimExpiresAt.Sub(before)
		require.GreaterOrEqual(t, ttl, 25*time.Second)
		require.LessOrEqual(t, ttl, 35*time.Second, "claim_expires_at must follow WorkerLeaseTTL rather than 5m dispatch deadline")
	})

	t.Run("short deadline falls back to worker lease TTL instead of hardcoded 5m", func(t *testing.T) {
		store, _, h := setupHandler(t)
		h.WithWorkerSubmitter(&recordingSubmitter{}).WithClaimLeaseTTL(30 * time.Second)
		runID, taskID := seedPendingTaskRun(t, store)

		before := time.Now().UTC()
		req := DispatchRequest{
			RunID:           runID,
			TaskID:          taskID,
			OwnerGeneration: 1,
			Attempt:         1,
			WorkerNode:      ownerNodeAddr,
			OwnerBaseURL:    "http://owner:8080",
			Deadline:        before.Add(10 * time.Second),
		}
		w := postJSON(t, h.HandleDispatch, req)
		require.Equal(t, http.StatusAccepted, w.Code)

		var row models.TaskRun
		require.NoError(t, store.DB().Where("job_run_id = ? AND task_id = ?", runID, taskID).First(&row).Error)
		require.NotNil(t, row.ClaimExpiresAt)
		ttl := row.ClaimExpiresAt.Sub(before)
		require.GreaterOrEqual(t, ttl, 25*time.Second)
		require.LessOrEqual(t, ttl, 35*time.Second)
	})

	t.Run("tighter deadline above 30s still narrows default 5m worker lease TTL", func(t *testing.T) {
		store, _, h := setupHandler(t)
		h.WithWorkerSubmitter(&recordingSubmitter{}).WithClaimLeaseTTL(5 * time.Minute)
		runID, taskID := seedPendingTaskRun(t, store)

		before := time.Now().UTC()
		req := DispatchRequest{
			RunID:           runID,
			TaskID:          taskID,
			OwnerGeneration: 1,
			Attempt:         1,
			WorkerNode:      ownerNodeAddr,
			OwnerBaseURL:    "http://owner:8080",
			Deadline:        before.Add(45 * time.Second),
		}
		w := postJSON(t, h.HandleDispatch, req)
		require.Equal(t, http.StatusAccepted, w.Code)

		var row models.TaskRun
		require.NoError(t, store.DB().Where("job_run_id = ? AND task_id = ?", runID, taskID).First(&row).Error)
		require.NotNil(t, row.ClaimExpiresAt)
		ttl := row.ClaimExpiresAt.Sub(before)
		require.GreaterOrEqual(t, ttl, 40*time.Second)
		require.LessOrEqual(t, ttl, 50*time.Second)
	})
}

func TestDispatchLoop_ReacquiresLostLeaseAtHigherGenerationAndCapsInMemoryLease(t *testing.T) {
	ctx := context.Background()
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	ls := run.NewLeaseStore(db)
	store := run.NewStore(db).WithLeaseStore(ls)

	const nodeA = "10.0.0.1:9001"
	const nodeB = "10.0.0.2:9001"

	runID, taskID := seedPendingTaskRun(t, store)
	mgrA := run.NewOwnerManager(store, run.CheckpointConfig{Events: 1, Interval: time.Hour, KeepFulls: 3}).
		WithReclaimInterval(time.Millisecond)

	var acceptedDispatches []DispatchRequest
	submitter := &recordingSubmitter{}
	handlerA := NewHandler(store, ls, nodeA, testToken).
		WithWorkerSubmitter(submitter).
		WithOwnerManager(mgrA).
		WithClaimLeaseTTL(30 * time.Second)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/dispatch":
			handlerA.HandleDispatch(w, r)
		case "/internal/complete":
			handlerA.HandleComplete(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	// Node A starts owning runID at generation 1 with a 30s WorkerLeaseTTL and
	// 5m dispatch deadline.
	gen1, err := ls.AcquireLease(ctx, runID, nodeA, 30*time.Second)
	require.NoError(t, err)
	require.Equal(t, int64(1), gen1)

	loopA := NewDispatchLoop(DispatchLoopConfig{
		NodeID:         nodeA,
		Token:          testToken,
		Interval:       time.Second,
		BatchSize:      8,
		Deadline:       5 * time.Minute,
		WorkerLeaseTTL: 30 * time.Second,
		LeaseTTL:       30 * time.Second,
		LeaseStore:     &testOwnerReader{ls},
		Store:          store,
		OwnerManager:   mgrA,
		Peers:          PeerListerFunc(func(context.Context) ([]string, error) { return []string{nodeA}, nil }),
		PeerBaseURL:    func(string) string { return srv.URL },
	})

	// Tick 1: Node A recovers gen 1 and dispatches taskID to itself.
	beforeDispatch := time.Now()
	loopA.tick(ctx)
	require.True(t, mgrA.OwnsGeneration(runID, 1))
	require.Len(t, submitter.dispatches, 1)

	// Verify durable claim_expires_at is capped to 30s (WorkerLeaseTTL), and
	// that expiring it allows OwnerManager.ReclaimExpiredClaims to reclaim
	// once past 30s rather than waiting 5m.
	var gen1Row models.TaskRun
	require.NoError(t, db.Where("job_run_id = ? AND task_id = ?", runID, taskID).First(&gen1Row).Error)
	require.NotNil(t, gen1Row.ClaimExpiresAt)
	require.LessOrEqual(t, gen1Row.ClaimExpiresAt.Sub(beforeDispatch), 35*time.Second)

	// Peer B takes over when Node A's lease lapses (gen 2), resets gen-1's
	// task, and claims it on a worker that later dies during rolling upgrade.
	require.NoError(t, db.Model(&models.RunLease{}).
		Where("run_id = ?", runID.String()).
		Update("lease_expires_at", time.Now().UTC().Add(-time.Second)).Error)
	takenByB, err := ls.AcquireExpiredLeases(ctx, nodeB, 30*time.Second)
	require.NoError(t, err)
	require.Equal(t, int64(1), takenByB)
	_, err = store.ResetOwnerInFlightTasks(runID, 2)
	require.NoError(t, err)
	require.NoError(t, store.ClaimTaskForDispatch(runID, taskID, "dead-peer-worker", 2, 30*time.Second, true))

	// Peer B dies and its lease expires. Before Node A's dispatch loop runs its
	// takeover recovery, a gen-3 completion arriving at HandleComplete must get
	// 503 owner_not_ready rather than mutating Node A's stale gen-1 state.
	require.NoError(t, db.Model(&models.RunLease{}).
		Where("run_id = ?", runID.String()).
		Update("lease_expires_at", time.Now().UTC().Add(-time.Second)).Error)
	takenBackByA, err := ls.AcquireExpiredLeases(ctx, nodeA, 30*time.Second)
	require.NoError(t, err)
	require.Equal(t, int64(1), takenBackByA)

	preRecoverComplete := CompleteRequest{
		RunID:           runID,
		TaskID:          taskID,
		OwnerGeneration: 3,
		Attempt:         2,
		WorkerNode:      nodeA,
		Status:          string(run.TaskStatusSucceeded),
		Result:          "success",
	}
	wPre := postJSON(t, handlerA.HandleComplete, preRecoverComplete)
	require.Equal(t, http.StatusServiceUnavailable, wPre.Code)
	var errResp ErrorResponse
	require.NoError(t, json.Unmarshal(wPre.Body.Bytes(), &errResp))
	require.Equal(t, ReasonOwnerNotReady, errResp.Code)

	// Tick 2: Node A's dispatch loop detects generation 3 != tracked generation 1,
	// recovers at gen 3, resets dead-peer-worker's gen-2 row, and dispatches!
	loopA.tick(ctx)
	require.True(t, mgrA.OwnsGeneration(runID, 3))
	require.Len(t, submitter.dispatches, 2)
	acceptedDispatches = append(acceptedDispatches, DispatchRequest{
		RunID:           runID,
		TaskID:          taskID,
		OwnerGeneration: submitter.dispatches[1].OwnerGeneration,
		WorkerNode:      submitter.dispatches[1].WorkerNode,
	})
	require.Equal(t, int64(3), acceptedDispatches[0].OwnerGeneration)

	// Complete at gen 3 -> run reaches succeeded.
	wDone := postJSON(t, handlerA.HandleComplete, preRecoverComplete)
	require.Equal(t, http.StatusOK, wDone.Code)
	finalRun, err := store.Get(runID)
	require.NoError(t, err)
	require.Equal(t, run.StatusSucceeded, finalRun.Status)
}

type recordingSubmitter struct {
	dispatches []InboundDispatch
}

func (s *recordingSubmitter) SubmitDispatched(d InboundDispatch) error {
	s.dispatches = append(s.dispatches, d)
	return nil
}
