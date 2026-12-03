package runqueue

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caesium-cloud/caesium/internal/event"
	"github.com/caesium-cloud/caesium/internal/jobdef/testutil"
	"github.com/caesium-cloud/caesium/internal/metrics"
	metricstest "github.com/caesium-cloud/caesium/internal/metrics/testutil"
	"github.com/caesium-cloud/caesium/internal/models"
	runstorage "github.com/caesium-cloud/caesium/internal/run"
	"github.com/caesium-cloud/caesium/pkg/env"
	"github.com/caesium-cloud/caesium/pkg/jobdef"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

func enableDataAssertions(t *testing.T, enabled bool) {
	t.Helper()
	val := "false"
	if enabled {
		val = "true"
	}
	t.Setenv("CAESIUM_DATA_ASSERTIONS_ENABLED", val)
	require.NoError(t, env.Process())
	t.Cleanup(func() { _ = env.Process() })
	require.Equal(t, enabled, runstorage.DataAssertionsEnabled())
}

func seedParkConsumerJob(t *testing.T, db *gorm.DB, alias string, datasets []string, sla *jobdef.SLAConfig, concurrency *jobdef.Concurrency, runTimeout time.Duration) *models.Job {
	t.Helper()
	triggerID := uuid.New()
	require.NoError(t, db.Create(&models.Trigger{ID: triggerID, Type: models.TriggerTypeCron}).Error)

	job := &models.Job{
		ID:             uuid.New(),
		Alias:          alias,
		Namespace:      models.DefaultNamespace,
		TriggerID:      triggerID,
		OnUpstreamHold: jobdef.OnUpstreamHoldPark,
		RunTimeout:     runTimeout,
	}
	if sla != nil {
		raw, err := json.Marshal(sla)
		require.NoError(t, err)
		job.SLA = datatypes.JSON(raw)
	}
	if concurrency != nil {
		raw, err := json.Marshal(concurrency)
		require.NoError(t, err)
		job.Concurrency = datatypes.JSON(raw)
	}
	require.NoError(t, db.Create(job).Error)

	for _, ds := range datasets {
		require.NoError(t, db.Create(&models.DatasetDeclaration{
			ID:        uuid.New(),
			JobID:     job.ID,
			JobAlias:  alias,
			StepName:  "consume",
			Name:      ds,
			Direction: models.DatasetDirectionConsumes,
		}).Error)
	}
	return job
}

func seedActiveHoldRow(t *testing.T, db *gorm.DB, dataset string) *models.DatasetHold {
	t.Helper()
	now := time.Now().UTC()
	key := models.DatasetHoldKey("", dataset)
	hold := &models.DatasetHold{
		ID:              uuid.New(),
		Name:            dataset,
		Status:          models.DatasetHoldStatusActive,
		ActiveKey:       &key,
		Reason:          runstorage.AssertionMin,
		HeldByJobID:     uuid.New(),
		HeldByJobAlias:  "producer",
		OccurrenceCount: 1,
		OpenedAt:        now,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	require.NoError(t, db.Create(hold).Error)
	return hold
}

func seedSucceededDurations(t *testing.T, db *gorm.DB, jobID uuid.UUID, durations ...time.Duration) {
	t.Helper()
	base := time.Now().UTC().Add(-12 * time.Hour)
	for i, d := range durations {
		started := base.Add(time.Duration(i) * 10 * time.Minute)
		completed := started.Add(d)
		require.NoError(t, db.Create(&models.JobRun{
			ID:          uuid.New(),
			JobID:       jobID,
			Namespace:   models.DefaultNamespace,
			Status:      string(runstorage.StatusSucceeded),
			StartedAt:   started,
			CompletedAt: &completed,
			CreatedAt:   started,
			UpdatedAt:   completed,
		}).Error)
	}
}

// TestHoldDrainerReleasesWhenAllHoldsClear proves a policy-free consumer with
// metadata.onUpstreamHold: park waits while ANY consumed dataset is held (even
// with CAESIUM_RUN_QUEUE_ENABLED=false), and drains as soon as the last
// blocking hold releases.
func TestHoldDrainerReleasesWhenAllHoldsClear(t *testing.T) {
	enableDataAssertions(t, true)
	t.Cleanup(env.SetRunQueueConsumerEnabled(false))

	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	store := runstorage.NewStore(db)

	job := seedParkConsumerJob(t, db, "park-multi-hold", []string{"ds/a", "ds/b"}, nil, nil, 0)
	holdA := seedActiveHoldRow(t, db, "ds/a")
	holdB := seedActiveHoldRow(t, db, "ds/b")

	// Trigger parks a durable row despite no concurrency policy and queue consumer off.
	_, err := store.Start(job.ID, nil, runstorage.WithStartParams(map[string]string{"batch": "42"}))
	require.ErrorIs(t, err, runstorage.ErrRunParkedByHold)

	var launched []*runstorage.JobRun
	drainer := NewHoldDrainer(HoldDrainerConfig{
		DB:     db,
		Store:  store,
		NodeID: "leader-1",
		LeaderCheck: func(context.Context) (bool, error) {
			return true, nil
		},
		LaunchRun: func(_ context.Context, _ *models.Job, r *runstorage.JobRun) {
			launched = append(launched, r)
		},
	})

	// Both holds active -> stays parked.
	require.NoError(t, drainer.DrainOnce(t.Context()))
	require.Empty(t, launched)

	// Release only ds/a -> ds/b still active -> stays parked.
	_, err = store.ReleaseHold(t.Context(), holdA.ID, runstorage.ReleaseHoldParams{ReleasedBy: "ops", Note: "a ok"})
	require.NoError(t, err)
	require.NoError(t, drainer.DrainOnce(t.Context()))
	require.Empty(t, launched)

	// Release ds/b -> drains and launches with original params.
	beforeReleased := metricstest.CounterValue(t, metrics.RunsHoldDrainedTotal, job.Alias, holdDrainOutcomeReleased)
	_, err = store.ReleaseHold(t.Context(), holdB.ID, runstorage.ReleaseHoldParams{ReleasedBy: "ops", Note: "b ok"})
	require.NoError(t, err)
	require.NoError(t, drainer.DrainOnce(t.Context()))
	require.Len(t, launched, 1)
	assert.Equal(t, map[string]string{"batch": "42"}, launched[0].Params)
	assert.InDelta(t, beforeReleased+1, metricstest.CounterValue(t, metrics.RunsHoldDrainedTotal, job.Alias, holdDrainOutcomeReleased), 0.0001)

	var remaining int64
	require.NoError(t, db.Model(&models.RunQueue{}).Where("job_id = ?", job.ID).Count(&remaining).Error)
	assert.Zero(t, remaining)
}

// TestHoldDrainerForceStartsAtSLADeadlineMinusP95MinusBuffer verifies the exact
// deadline - p95 - buffer force-start boundary and dynamic p95 regression guard.
func TestHoldDrainerForceStartsAtSLADeadlineMinusP95MinusBuffer(t *testing.T) {
	enableDataAssertions(t, true)
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	store := runstorage.NewStore(db)

	job := seedParkConsumerJob(t, db, "park-sla-force", []string{"ds/orders"}, &jobdef.SLAConfig{CompletedBy: "06:00"}, nil, 0)
	seedActiveHoldRow(t, db, "ds/orders")
	// Historical runs: p95 = 30m.
	seedSucceededDurations(t, db, job.ID, 30*time.Minute, 30*time.Minute, 30*time.Minute)

	deadline := time.Date(2026, 8, 1, 6, 0, 0, 0, time.UTC)
	reason := models.RunQueueHeldReasonDatasetHold
	ns := models.DefaultNamespace
	initialForce := deadline.Add(-40 * time.Minute) // 05:20 (30m p95 + 10m buffer)
	row := &models.RunQueue{
		ID:           uuid.New(),
		JobID:        job.ID,
		Priority:     runstorage.PriorityNormalValue,
		CreatedAt:    time.Date(2026, 8, 1, 1, 0, 0, 0, time.UTC),
		Namespace:    &ns,
		HeldReason:   &reason,
		SLADeadline:  &deadline,
		ForceStartAt: &initialForce,
	}
	require.NoError(t, db.Create(row).Error)

	currentTime := time.Date(2026, 8, 1, 5, 19, 59, 0, time.UTC)
	var launched []*runstorage.JobRun
	drainer := NewHoldDrainer(HoldDrainerConfig{
		DB:               db,
		Store:            store,
		NodeID:           "leader-sla",
		ForceStartBuffer: 10 * time.Minute,
		P95Samples:       20,
		LeaderCheck:      func(context.Context) (bool, error) { return true, nil },
		Now:              func() time.Time { return currentTime },
		LaunchRun: func(_ context.Context, _ *models.Job, r *runstorage.JobRun) {
			launched = append(launched, r)
		},
	})

	// 1 second before forceAt (05:20:00) -> stays parked.
	require.NoError(t, drainer.DrainOnce(t.Context()))
	require.Empty(t, launched)

	// Regression guard: a slower run pushes p95 above 30m so forceAt moves
	// earlier than 05:19:59, triggering an immediate force-start on the next tick.
	seedSucceededDurations(t, db, job.ID, 45*time.Minute, 45*time.Minute, 45*time.Minute, 45*time.Minute)
	beforeForced := metricstest.CounterValue(t, metrics.RunsHoldDrainedTotal, job.Alias, holdDrainOutcomeForceStarted)

	require.NoError(t, drainer.DrainOnce(t.Context()))
	require.Len(t, launched, 1, "growing p95 must pull forceAt earlier and force-start")
	assert.InDelta(t, beforeForced+1, metricstest.CounterValue(t, metrics.RunsHoldDrainedTotal, job.Alias, holdDrainOutcomeForceStarted), 0.0001)

	// Persisted JobRun carries HoldDispositionForced for `caesium why`.
	var persisted models.JobRun
	require.NoError(t, db.First(&persisted, "id = ?", launched[0].ID).Error)
	require.NotEmpty(t, persisted.HoldDecision)
	assert.Contains(t, string(persisted.HoldDecision), `"disposition":"forced"`)
}

// TestHoldDrainerColdStartFallbackUsesRunTimeout verifies that with zero
// completed runs, p95 falls back to metadata.runTimeout (and 0 when unset).
func TestHoldDrainerColdStartFallbackUsesRunTimeout(t *testing.T) {
	enableDataAssertions(t, true)
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	store := runstorage.NewStore(db)

	job := seedParkConsumerJob(t, db, "park-cold-timeout", []string{"ds/cold"}, &jobdef.SLAConfig{CompletedBy: "06:00"}, nil, 25*time.Minute)
	seedActiveHoldRow(t, db, "ds/cold")

	deadline := time.Date(2026, 8, 1, 6, 0, 0, 0, time.UTC)
	reason := models.RunQueueHeldReasonDatasetHold
	ns := models.DefaultNamespace
	require.NoError(t, db.Create(&models.RunQueue{
		ID:          uuid.New(),
		JobID:       job.ID,
		Priority:    runstorage.PriorityNormalValue,
		CreatedAt:   time.Date(2026, 8, 1, 1, 0, 0, 0, time.UTC),
		Namespace:   &ns,
		HeldReason:  &reason,
		SLADeadline: &deadline,
	}).Error)

	// forceAt = 06:00 - 25m (runTimeout fallback) - 10m (buffer) = 05:25.
	now := time.Date(2026, 8, 1, 5, 24, 0, 0, time.UTC)
	var launched []*runstorage.JobRun
	drainer := NewHoldDrainer(HoldDrainerConfig{
		DB:               db,
		Store:            store,
		ForceStartBuffer: 10 * time.Minute,
		LeaderCheck:      func(context.Context) (bool, error) { return true, nil },
		Now:              func() time.Time { return now },
		LaunchRun:        func(_ context.Context, _ *models.Job, r *runstorage.JobRun) { launched = append(launched, r) },
	})

	require.NoError(t, drainer.DrainOnce(t.Context()))
	require.Empty(t, launched, "before 05:25 must stay parked")

	now = time.Date(2026, 8, 1, 5, 25, 0, 0, time.UTC)
	require.NoError(t, drainer.DrainOnce(t.Context()))
	require.Len(t, launched, 1, "at 05:25 must force-start using runTimeout fallback")
}

// TestHoldDrainerLeaderGatingAndStaleClaimFailover proves followers never touch
// parked rows, and a new leader reclaims stale dataset_hold claims from a dead
// leader and drains them.
func TestHoldDrainerLeaderGatingAndStaleClaimFailover(t *testing.T) {
	enableDataAssertions(t, true)
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	store := runstorage.NewStore(db)

	job := seedParkConsumerJob(t, db, "park-leader", []string{"ds/leader"}, nil, nil, 0)
	// No active hold -> row is ready to drain, but has a stale claim from a dead leader.
	reason := models.RunQueueHeldReasonDatasetHold
	ns := models.DefaultNamespace
	staleTime := time.Now().UTC().Add(-10 * time.Minute)
	row := &models.RunQueue{
		ID:         uuid.New(),
		JobID:      job.ID,
		Priority:   runstorage.PriorityNormalValue,
		ClaimedBy:  "dead-leader/1",
		ClaimedAt:  &staleTime,
		CreatedAt:  staleTime.Add(-time.Minute),
		Namespace:  &ns,
		HeldReason: &reason,
	}
	require.NoError(t, db.Create(row).Error)

	var isLeader atomic.Bool
	var launched []*runstorage.JobRun
	drainer := NewHoldDrainer(HoldDrainerConfig{
		DB:                  db,
		Store:               store,
		NodeID:              "new-leader",
		StaleClaimThreshold: 2 * time.Minute,
		LeaderCheck:         func(context.Context) (bool, error) { return isLeader.Load(), nil },
		LaunchRun:           func(_ context.Context, _ *models.Job, r *runstorage.JobRun) { launched = append(launched, r) },
	})

	// Follower tick: must neither reclaim nor launch.
	isLeader.Store(false)
	require.NoError(t, drainer.DrainOnce(t.Context()))
	require.Empty(t, launched)
	var afterFollower models.RunQueue
	require.NoError(t, db.First(&afterFollower, "id = ?", row.ID).Error)
	assert.Equal(t, "dead-leader/1", afterFollower.ClaimedBy, "follower must not reclaim stale claims")

	// Leader election: new leader reclaims stale claim and promotes on the same tick.
	isLeader.Store(true)
	require.NoError(t, drainer.DrainOnce(t.Context()))
	require.Len(t, launched, 1)
}

// TestHoldDrainerIsolatedFromConcurrencyDequeuer proves strict population
// separation between Dequeuer and HoldDrainer, AND verifies handoff when an
// ordinary concurrency-queued row meets an active hold on a `park` job.
func TestHoldDrainerIsolatedFromConcurrencyDequeuer(t *testing.T) {
	enableDataAssertions(t, true)
	t.Cleanup(env.SetRunQueueConsumerEnabled(true))

	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	store := runstorage.NewStore(db)

	job := seedParkConsumerJob(t, db, "park-isolated", []string{"ds/iso"}, nil,
		&jobdef.Concurrency{MaxRuns: 1, Strategy: jobdef.ConcurrencyStrategyQueue}, 0)
	hold := seedActiveHoldRow(t, db, "ds/iso")

	// Park one dataset_hold row (ready if hold releases) AND one ordinary queued row.
	_, err := store.Start(job.ID, nil)
	require.ErrorIs(t, err, runstorage.ErrRunParkedByHold)

	// Concurrency Dequeuer must NOT touch the dataset_hold row even if the hold
	// is released!
	_, err = store.ReleaseHold(t.Context(), hold.ID, runstorage.ReleaseHoldParams{ReleasedBy: "ops", Note: "ok"})
	require.NoError(t, err)

	var deqLaunched, holdLaunched []*runstorage.JobRun
	deq := NewDequeuer(Config{
		DB:          db,
		Store:       store,
		NodeID:      "deq",
		LeaderCheck: func(context.Context) (bool, error) { return true, nil },
		LaunchRun:   func(_ context.Context, _ *models.Job, r *runstorage.JobRun) { deqLaunched = append(deqLaunched, r) },
	})
	require.NoError(t, deq.DrainOnce(t.Context()))
	require.Empty(t, deqLaunched, "concurrency Dequeuer must never drain dataset_hold rows")

	// HoldDrainer must NOT touch an ordinary concurrency-queued row.
	ns := models.DefaultNamespace
	ordinaryID := uuid.New()
	require.NoError(t, db.Create(&models.RunQueue{
		ID:        ordinaryID,
		JobID:     job.ID,
		Priority:  runstorage.PriorityNormalValue,
		CreatedAt: time.Now().UTC(),
		Namespace: &ns,
	}).Error)

	// Re-open hold so ordinary row hitting Dequeuer transitions to dataset_hold.
	hold2 := seedActiveHoldRow(t, db, "ds/iso")
	require.NoError(t, deq.DrainOnce(t.Context()))
	require.Empty(t, deqLaunched)

	var handedOff models.RunQueue
	require.NoError(t, db.First(&handedOff, "id = ?", ordinaryID).Error)
	assert.True(t, handedOff.IsDatasetHoldParked(), "ordinary queued row hitting hold on park job must hand off to dataset_hold")
	assert.Empty(t, handedOff.ClaimedBy)

	// Release hold2 and let HoldDrainer promote; maxRuns=1 means first tick
	// starts one run and keeps the second row parked until the first completes.
	_, err = store.ReleaseHold(t.Context(), hold2.ID, runstorage.ReleaseHoldParams{ReleasedBy: "ops", Note: "ok2"})
	require.NoError(t, err)

	holdDrainer := NewHoldDrainer(HoldDrainerConfig{
		DB:          db,
		Store:       store,
		NodeID:      "hold-leader",
		LeaderCheck: func(context.Context) (bool, error) { return true, nil },
		LaunchRun:   func(_ context.Context, _ *models.Job, r *runstorage.JobRun) { holdLaunched = append(holdLaunched, r) },
	})
	require.NoError(t, holdDrainer.DrainOnce(t.Context()))
	require.Len(t, holdLaunched, 1, "maxRuns=1 concurrency invariant still applies during hold drain")

	// Complete first run -> second parked row drains on next tick.
	require.NoError(t, db.Model(&models.JobRun{}).Where("id = ?", holdLaunched[0].ID).
		Update("status", string(runstorage.StatusSucceeded)).Error)
	require.NoError(t, holdDrainer.DrainOnce(t.Context()))
	require.Len(t, holdLaunched, 2)
}

// TestHoldDrainerReactiveDatasetReleasedWakeup verifies HoldDrainer.Run wakes
// immediately on event.TypeDatasetReleased without waiting for a long ticker.
func TestHoldDrainerReactiveDatasetReleasedWakeup(t *testing.T) {
	enableDataAssertions(t, true)
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	store := runstorage.NewStore(db)
	bus := event.New()
	store.SetBus(bus)

	job := seedParkConsumerJob(t, db, "park-reactive", []string{"ds/reactive"}, nil, nil, 0)
	hold := seedActiveHoldRow(t, db, "ds/reactive")

	_, err := store.Start(job.ID, nil)
	require.ErrorIs(t, err, runstorage.ErrRunParkedByHold)

	launchedCh := make(chan *runstorage.JobRun, 1)
	drainer := NewHoldDrainer(HoldDrainerConfig{
		DB:          db,
		Store:       store,
		Bus:         bus,
		NodeID:      "reactive-leader",
		Interval:    time.Hour, // prove wakeup comes from dataset_released, not ticker
		LeaderCheck: func(context.Context) (bool, error) { return true, nil },
		LaunchRun: func(_ context.Context, _ *models.Job, r *runstorage.JobRun) {
			launchedCh <- r
		},
	})

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		drainer.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	// Give Run a brief moment to subscribe on bus.
	time.Sleep(50 * time.Millisecond)

	_, err = store.ReleaseHold(t.Context(), hold.ID, runstorage.ReleaseHoldParams{ReleasedBy: "ops", Note: "reactive"})
	require.NoError(t, err)

	select {
	case r := <-launchedCh:
		require.Equal(t, job.ID, r.JobID)
	case <-time.After(3 * time.Second):
		t.Fatal("hold drainer did not reactively drain after dataset_released")
	}
}

// TestHoldDrainerDropsParkedRowWhenJobMovedNamespace verifies that a parked row
// is never promoted into a namespace its job moved to after parking.
func TestHoldDrainerDropsParkedRowWhenJobMovedNamespace(t *testing.T) {
	enableDataAssertions(t, true)
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	store := runstorage.NewStore(db)

	job := seedParkConsumerJob(t, db, "park-moved-ns", []string{"ds/move"}, nil, nil, 0)
	hold := seedActiveHoldRow(t, db, "ds/move")

	first, err := store.StartWithResult(t.Context(), job.ID, nil, runstorage.WithStartIdempotencyKey("move-k1"))
	require.NoError(t, err)
	require.Equal(t, runstorage.StartOutcomeQueued, first.Outcome)

	// Move job to another namespace and release hold.
	require.NoError(t, db.Model(&models.Job{}).Where("id = ?", job.ID).Update("namespace", "finance").Error)
	_, err = store.ReleaseHold(t.Context(), hold.ID, runstorage.ReleaseHoldParams{ReleasedBy: "ops", Note: "released"})
	require.NoError(t, err)

	var launched []*runstorage.JobRun
	drainer := NewHoldDrainer(HoldDrainerConfig{
		DB:          db,
		Store:       store,
		LeaderCheck: func(context.Context) (bool, error) { return true, nil },
		LaunchRun:   func(_ context.Context, _ *models.Job, r *runstorage.JobRun) { launched = append(launched, r) },
	})
	require.NoError(t, drainer.DrainOnce(t.Context()))
	require.Empty(t, launched, "moved-namespace parked row must be dropped, not started")

	var left int64
	require.NoError(t, db.Model(&models.RunQueue{}).Where("job_id = ?", job.ID).Count(&left).Error)
	assert.Zero(t, left)
}

// TestHoldDrainerConcurrentRaceAtMostOnce exercises multiple HoldDrainer
// instances racing on the same parked row under -race to verify at-most-once
// promotion (PostgreSQL multi-node drain path where LeaderCheck is nil).
func TestHoldDrainerConcurrentRaceAtMostOnce(t *testing.T) {
	enableDataAssertions(t, true)
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	store := runstorage.NewStore(db)

	job := seedParkConsumerJob(t, db, "park-race", []string{"ds/race"}, nil, nil, 0)
	reason := models.RunQueueHeldReasonDatasetHold
	ns := models.DefaultNamespace
	require.NoError(t, db.Create(&models.RunQueue{
		ID:         uuid.New(),
		JobID:      job.ID,
		Priority:   runstorage.PriorityNormalValue,
		CreatedAt:  time.Now().UTC(),
		Namespace:  &ns,
		HeldReason: &reason,
	}).Error)

	var (
		mu       sync.Mutex
		launched []uuid.UUID
		wg       sync.WaitGroup
	)
	start := make(chan struct{})
	const workers = 6
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			d := NewHoldDrainer(HoldDrainerConfig{
				DB:     db,
				Store:  store,
				NodeID: uuid.NewString(),
				LaunchRun: func(_ context.Context, _ *models.Job, r *runstorage.JobRun) {
					mu.Lock()
					launched = append(launched, r.ID)
					mu.Unlock()
				},
			})
			<-start
			_ = d.DrainOnce(t.Context())
		}(i)
	}
	close(start)
	wg.Wait()

	require.Len(t, launched, 1, "concurrent hold drainers must promote a parked row at most once")
}

// TestHoldDrainerForceStartDoesNotPersistPhantomEventsWhenJobIsFull verifies
// that retrying a due force-start row against a full job (queue or fail
// concurrency strategy) persists ZERO forced run_held_upstream events while
// admission refuses the start, and persists exactly ONE forced event pointing
// at the real created JobRun once capacity frees.
func TestHoldDrainerForceStartDoesNotPersistPhantomEventsWhenJobIsFull(t *testing.T) {
	for _, strategy := range []string{jobdef.ConcurrencyStrategyQueue, jobdef.ConcurrencyStrategyFail} {
		t.Run("strategy="+strategy, func(t *testing.T) {
			enableDataAssertions(t, true)
			db := testutil.OpenTestDB(t)
			t.Cleanup(func() { testutil.CloseDB(db) })
			store := runstorage.NewStore(db)
			bus := event.New()
			store.SetBus(bus)

			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			busEvents, err := bus.Subscribe(ctx, event.Filter{Types: []event.Type{event.TypeRunHeldUpstream}})
			require.NoError(t, err)

			job := seedParkConsumerJob(t, db, "park-full-"+strategy, []string{"ds/full-" + strategy},
				&jobdef.SLAConfig{CompletedBy: "06:00"},
				&jobdef.Concurrency{MaxRuns: 1, Strategy: strategy}, 0)

			// Occupy the single concurrency slot with an active run.
			activeRunID := uuid.New()
			now := time.Date(2026, 8, 1, 5, 55, 0, 0, time.UTC)
			require.NoError(t, db.Create(&models.JobRun{
				ID:        activeRunID,
				JobID:     job.ID,
				Namespace: models.DefaultNamespace,
				Status:    string(runstorage.StatusRunning),
				StartedAt: now.Add(-5 * time.Minute),
				CreatedAt: now.Add(-5 * time.Minute),
				UpdatedAt: now.Add(-5 * time.Minute),
			}).Error)

			seedActiveHoldRow(t, db, "ds/full-"+strategy)

			// Seed a due hold-parked row (deadline 06:00, buffer 10m -> forceAt 05:50 <= 05:55).
			deadline := time.Date(2026, 8, 1, 6, 0, 0, 0, time.UTC)
			forceAt := deadline.Add(-10 * time.Minute)
			reason := models.RunQueueHeldReasonDatasetHold
			ns := models.DefaultNamespace
			require.NoError(t, db.Create(&models.RunQueue{
				ID:           uuid.New(),
				JobID:        job.ID,
				Priority:     runstorage.PriorityNormalValue,
				CreatedAt:    now.Add(-time.Hour),
				Namespace:    &ns,
				HeldReason:   &reason,
				SLADeadline:  &deadline,
				ForceStartAt: &forceAt,
			}).Error)

			var launched []*runstorage.JobRun
			drainer := NewHoldDrainer(HoldDrainerConfig{
				DB:               db,
				Store:            store,
				NodeID:           "leader-full",
				ForceStartBuffer: 10 * time.Minute,
				LeaderCheck:      func(context.Context) (bool, error) { return true, nil },
				Now:              func() time.Time { return now },
				LaunchRun:        func(_ context.Context, _ *models.Job, r *runstorage.JobRun) { launched = append(launched, r) },
			})

			// Retry three times while the job is full: zero runs and zero forced events.
			for range 3 {
				require.NoError(t, drainer.DrainOnce(t.Context()))
			}
			require.Empty(t, launched)

			var storedEvents []models.ExecutionEvent
			require.NoError(t, db.Where("job_id = ? AND type = ?", job.ID, string(event.TypeRunHeldUpstream)).
				Find(&storedEvents).Error)
			require.Empty(t, storedEvents, "refused force-start retries must not persist phantom run_held_upstream events")

			select {
			case evt := <-busEvents:
				t.Fatalf("unexpected bus event while job was full: %+v", evt)
			default:
			}

			// Free the concurrency slot: next tick creates the run and persists exactly ONE forced event.
			require.NoError(t, db.Model(&models.JobRun{}).Where("id = ?", activeRunID).
				Update("status", string(runstorage.StatusSucceeded)).Error)
			require.NoError(t, drainer.DrainOnce(t.Context()))
			require.Len(t, launched, 1)

			require.NoError(t, db.Where("job_id = ? AND type = ?", job.ID, string(event.TypeRunHeldUpstream)).
				Find(&storedEvents).Error)
			require.Len(t, storedEvents, 1, "exactly one forced run_held_upstream event must be persisted after creation")
			require.NotNil(t, storedEvents[0].RunID)
			assert.Equal(t, launched[0].ID, *storedEvents[0].RunID, "forced event must reference the real created JobRun")
			assert.Contains(t, string(storedEvents[0].Payload), `"disposition":"forced"`)
		})
	}
}
