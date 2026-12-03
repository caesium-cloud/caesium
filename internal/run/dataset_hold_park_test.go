package run

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/caesium-cloud/caesium/internal/event"
	"github.com/caesium-cloud/caesium/internal/jobdef/testutil"
	"github.com/caesium-cloud/caesium/internal/metrics"
	metricstestutil "github.com/caesium-cloud/caesium/internal/metrics/testutil"
	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/caesium-cloud/caesium/pkg/jobdef"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

func TestResolveNextSLADeadline(t *testing.T) {
	ref := time.Date(2026, 7, 10, 4, 30, 0, 0, time.UTC)

	t.Run("later same day", func(t *testing.T) {
		raw := datatypes.JSON(`{"completedBy":"06:00"}`)
		got := ResolveNextSLADeadline(raw, ref)
		require.NotNil(t, got)
		assert.Equal(t, time.Date(2026, 7, 10, 6, 0, 0, 0, time.UTC), *got)
	})

	t.Run("already passed rolls to next day", func(t *testing.T) {
		raw := datatypes.JSON(`{"completedBy":"04:00"}`)
		got := ResolveNextSLADeadline(raw, ref)
		require.NotNil(t, got)
		assert.Equal(t, time.Date(2026, 7, 11, 4, 0, 0, 0, time.UTC), *got)
	})

	t.Run("exact match rolls to next day", func(t *testing.T) {
		raw := datatypes.JSON(`{"completedBy":"04:30"}`)
		got := ResolveNextSLADeadline(raw, ref)
		require.NotNil(t, got)
		assert.Equal(t, time.Date(2026, 7, 11, 4, 30, 0, 0, time.UTC), *got)
	})

	t.Run("duration-only SLA yields nil wall-clock deadline", func(t *testing.T) {
		raw := datatypes.JSON(`{"duration":1800000000000}`)
		assert.Nil(t, ResolveNextSLADeadline(raw, ref))
	})

	t.Run("empty or malformed returns nil", func(t *testing.T) {
		assert.Nil(t, ResolveNextSLADeadline(nil, ref))
		assert.Nil(t, ResolveNextSLADeadline(datatypes.JSON(`{"completedBy":"25:99"}`), ref))
		assert.Nil(t, ResolveNextSLADeadline(datatypes.JSON(`not-json`), ref))
	})
}

func TestComputeHoldParkForceStart(t *testing.T) {
	deadline := time.Date(2026, 7, 10, 6, 0, 0, 0, time.UTC)
	got := ComputeHoldParkForceStart(deadline, 45*time.Minute, 10*time.Minute)
	assert.Equal(t, time.Date(2026, 7, 10, 5, 5, 0, 0, time.UTC), got)

	// Negative p95/buffer are clamped to 0.
	assert.Equal(t, deadline, ComputeHoldParkForceStart(deadline, -5*time.Minute, -2*time.Minute))
}

func seedCompletedRuns(t *testing.T, db *gorm.DB, jobID uuid.UUID, durations []time.Duration, status Status, quarantine bool) {
	t.Helper()
	base := time.Now().UTC().Add(-24 * time.Hour)
	for i, d := range durations {
		started := base.Add(time.Duration(i) * time.Hour)
		completed := started.Add(d)
		require.NoError(t, db.Create(&models.JobRun{
			ID:          uuid.New(),
			JobID:       jobID,
			Namespace:   models.DefaultNamespace,
			Status:      string(status),
			Quarantine:  quarantine,
			StartedAt:   started,
			CompletedAt: &completed,
			CreatedAt:   started,
			UpdatedAt:   completed,
		}).Error)
	}
}

func TestJobDurationP95(t *testing.T) {
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	store := NewStore(db)

	jobID := uuid.New()
	require.NoError(t, db.Create(&models.Job{ID: jobID, Alias: "p95-job"}).Error)

	// Cold start with no fallback returns 0; with runTimeout returns fallback.
	p95, err := store.JobDurationP95(t.Context(), jobID, 0, 20)
	require.NoError(t, err)
	assert.Equal(t, time.Duration(0), p95)

	p95, err = store.JobDurationP95(t.Context(), jobID, 30*time.Minute, 20)
	require.NoError(t, err)
	assert.Equal(t, 30*time.Minute, p95)

	// Failed and quarantined runs must be excluded from p95.
	seedCompletedRuns(t, db, jobID, []time.Duration{5 * time.Hour}, StatusFailed, false)
	seedCompletedRuns(t, db, jobID, []time.Duration{4 * time.Hour}, StatusSucceeded, true)
	p95, err = store.JobDurationP95(t.Context(), jobID, 0, 20)
	require.NoError(t, err)
	assert.Equal(t, time.Duration(0), p95, "failed and quarantined runs must not feed p95")

	// Seed 20 succeeded runs: 1m .. 20m -> linearly interpolated p95 = 19.05m.
	durations := make([]time.Duration, 20)
	for i := range 20 {
		durations[i] = time.Duration(i+1) * time.Minute
	}
	seedCompletedRuns(t, db, jobID, durations, StatusSucceeded, false)
	p95, err = store.JobDurationP95(t.Context(), jobID, 30*time.Minute, 20)
	require.NoError(t, err)
	assert.InDelta(t, 19.05*60.0, p95.Seconds(), 0.5)
}

// TestAdmitParksRunWhenOnUpstreamHoldIsPark verifies that a consumer declaring
// metadata.onUpstreamHold: park parks a durable run_queue row stamped with
// held_reason=dataset_hold, sla_deadline, and force_start_at, emits a
// non-paging run_held_upstream event, increments RunsHoldParkedTotal, and wraps
// ErrRunQueued.
func TestAdmitParksRunWhenOnUpstreamHoldIsPark(t *testing.T) {
	setDataAssertions(t, true)
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	store := NewStore(db)
	bus := event.New()
	store.SetBus(bus)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	events, err := bus.Subscribe(ctx, event.Filter{
		Types: []event.Type{event.TypeRunHeldUpstream, event.TypeRunStarted},
	})
	require.NoError(t, err)

	dataset := "warehouse/orders"
	jobID := seedConsumerJob(t, db, "park-consumer", dataset, jobdef.OnUpstreamHoldPark)
	// Give the job a completedBy SLA and historical succeeded runs for p95.
	require.NoError(t, db.Model(&models.Job{}).Where("id = ?", jobID).
		Update("sla", datatypes.JSON(`{"completedBy":"23:59"}`)).Error)
	seedCompletedRuns(t, db, jobID, []time.Duration{20 * time.Minute, 20 * time.Minute, 20 * time.Minute}, StatusSucceeded, false)
	hold := seedActiveHold(t, db, dataset)

	beforeParked := metricstestutil.CounterValue(t, metrics.RunsHoldParkedTotal, "park-consumer", dataset)

	started, err := store.Start(jobID, nil, WithStartParams(map[string]string{"env": "prod"}))
	require.ErrorIs(t, err, ErrRunParkedByHold)
	require.ErrorIs(t, err, ErrRunQueued, "park must wrap ErrRunQueued for existing callers")
	require.Nil(t, started)

	// No JobRun was created yet; one durable run_queue row exists.
	var runs []models.JobRun
	require.NoError(t, db.Where("job_id = ? AND status <> ?", jobID, string(StatusSucceeded)).Find(&runs).Error)
	assert.Empty(t, runs, "parking creates no running or skipped JobRun")

	var rows []models.RunQueue
	require.NoError(t, db.Where("job_id = ?", jobID).Find(&rows).Error)
	require.Len(t, rows, 1)
	require.True(t, rows[0].IsDatasetHoldParked())
	require.NotNil(t, rows[0].SLADeadline, "sla_deadline must be frozen at park time")
	require.NotNil(t, rows[0].ForceStartAt, "force_start_at must be derived at park time")
	expectedForce := ComputeHoldParkForceStart(*rows[0].SLADeadline, 20*time.Minute, DefaultHoldParkForceStartBuffer)
	assert.Equal(t, expectedForce, rows[0].ForceStartAt.UTC())
	assert.Equal(t, map[string]string{"env": "prod"}, decodeRunParams(rows[0].Params))

	// Metric incremented.
	assert.InDelta(t, beforeParked+1, metricstestutil.CounterValue(t, metrics.RunsHoldParkedTotal, "park-consumer", dataset), 0.0001)

	// Non-paging run_held_upstream event emitted with disposition="park" and queue_id.
	select {
	case evt := <-events:
		require.Equal(t, event.TypeRunHeldUpstream, evt.Type)
		var payload RunHeldUpstreamEvent
		require.NoError(t, json.Unmarshal(evt.Payload, &payload))
		assert.Equal(t, hold.ID, payload.HoldID)
		assert.Equal(t, dataset, payload.Dataset)
		assert.Equal(t, jobdef.OnUpstreamHoldPark, payload.Disposition)
		require.NotNil(t, payload.QueueID)
		assert.Equal(t, rows[0].ID, *payload.QueueID)
		require.NotNil(t, payload.SLADeadline)
		require.NotNil(t, payload.ForceStartAt)
	case <-time.After(time.Second):
		t.Fatal("expected run_held_upstream event for parked run")
	}
}

// TestAdmitParkBackfillStillSkips ensures backfill children (which carry
// backfill_id that run_queue does not persist) fall back to skip-with-reason
// rather than losing backfill_id in run_queue.
func TestAdmitParkBackfillStillSkips(t *testing.T) {
	setDataAssertions(t, true)
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	store := NewStore(db)

	dataset := "warehouse/backfill-orders"
	jobID := seedConsumerJob(t, db, "park-backfill", dataset, jobdef.OnUpstreamHoldPark)
	seedActiveHold(t, db, dataset)

	backfillID := uuid.New()
	_, err := store.StartForBackfill(jobID, backfillID, nil)
	require.ErrorIs(t, err, ErrRunHeldUpstream)

	var queued int64
	require.NoError(t, db.Model(&models.RunQueue{}).Where("job_id = ?", jobID).Count(&queued).Error)
	assert.Zero(t, queued, "backfill children must not be parked in run_queue")
}

// TestParkStartIdempotencyResolvesOnPromotion verifies an idempotent start on a
// hold-parked job returns queued/dataset_hold on replay while parked, and
// resolves to created with the promoted run ID once StartHoldParkedRun promotes
// it.
func TestParkStartIdempotencyResolvesOnPromotion(t *testing.T) {
	setDataAssertions(t, true)
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	store := NewStore(db)

	dataset := "warehouse/idempotent-orders"
	jobID := seedConsumerJob(t, db, "park-idem", dataset, jobdef.OnUpstreamHoldPark)
	hold := seedActiveHold(t, db, dataset)

	first, err := store.StartWithResult(t.Context(), jobID, nil, WithStartIdempotencyKey("key-1"))
	require.NoError(t, err)
	assert.Equal(t, StartOutcomeQueued, first.Outcome)
	assert.Equal(t, StartQueueReasonDatasetHold, first.Reason)
	require.NotNil(t, first.QueueID)
	assert.False(t, first.Replayed)

	// Replay while still parked returns the same queue entry without parking a second row.
	replay, err := store.StartWithResult(t.Context(), jobID, nil, WithStartIdempotencyKey("key-1"))
	require.NoError(t, err)
	assert.Equal(t, StartOutcomeQueued, replay.Outcome)
	assert.Equal(t, StartQueueReasonDatasetHold, replay.Reason)
	require.NotNil(t, replay.QueueID)
	assert.Equal(t, *first.QueueID, *replay.QueueID)
	assert.True(t, replay.Replayed)

	var queuedCount int64
	require.NoError(t, db.Model(&models.RunQueue{}).Where("job_id = ?", jobID).Count(&queuedCount).Error)
	assert.Equal(t, int64(1), queuedCount)

	// Release hold, claim, and promote the parked row.
	_, err = store.ReleaseHold(t.Context(), hold.ID, ReleaseHoldParams{ReleasedBy: "alice", Note: "fixed"})
	require.NoError(t, err)

	claimed, err := store.ClaimHoldParkedRun(t.Context(), *first.QueueID, "leader/1", time.Now().UTC())
	require.NoError(t, err)
	require.NotNil(t, claimed)

	promoted, err := store.StartHoldParkedRun(t.Context(), claimed, false)
	require.NoError(t, err)
	require.NotNil(t, promoted)

	// Replay after promotion resolves to created with the promoted run ID.
	resolved, err := store.StartWithResult(t.Context(), jobID, nil, WithStartIdempotencyKey("key-1"))
	require.NoError(t, err)
	assert.Equal(t, StartOutcomeCreated, resolved.Outcome)
	require.NotNil(t, resolved.RunID)
	assert.Equal(t, promoted.ID, *resolved.RunID)
	assert.True(t, resolved.Replayed)
}

// TestForceStartRecordsHoldDecisionForWhy verifies that a hold-parked run
// force-started near its SLA deadline stamps HoldDispositionForced on
// job_runs.hold_decision so `caesium why` explains why it ran on held data.
func TestForceStartRecordsHoldDecisionForWhy(t *testing.T) {
	setDataAssertions(t, true)
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	store := NewStore(db)

	dataset := "warehouse/sla-orders"
	jobID := seedConsumerJob(t, db, "park-sla-why", dataset, jobdef.OnUpstreamHoldPark)
	hold := seedActiveHold(t, db, dataset)

	first, err := store.StartWithResult(t.Context(), jobID, nil)
	require.NoError(t, err)
	require.Equal(t, StartOutcomeQueued, first.Outcome)
	require.NotNil(t, first.QueueID)

	claimed, err := store.ClaimHoldParkedRun(t.Context(), *first.QueueID, "leader/force", time.Now().UTC())
	require.NoError(t, err)
	require.NotNil(t, claimed)

	// Without forceStart, promotion refuses with ErrRunStillHeldUpstream and keeps the row.
	_, err = store.StartHoldParkedRun(t.Context(), claimed, false)
	require.ErrorIs(t, err, ErrRunStillHeldUpstream)

	// With forceStart=true, promotion creates the run and records HoldDispositionForced.
	promoted, err := store.StartHoldParkedRun(t.Context(), claimed, true)
	require.NoError(t, err)
	require.NotNil(t, promoted)

	var persisted models.JobRun
	require.NoError(t, db.First(&persisted, "id = ?", promoted.ID).Error)
	decision := whyHoldDecision(t.Context(), &persisted, "")
	require.NotNil(t, decision)
	assert.Equal(t, HoldDispositionForced, decision.Disposition)
	require.Len(t, decision.Holds, 1)
	assert.Equal(t, hold.ID, decision.Holds[0].HoldID)
	assert.Contains(t, summarizeHoldAdmission(decision), "force-started near SLA deadline (metadata.onUpstreamHold: park)")
}

// TestReleaseQueuedRunParkedByHoldReturnsJobReadErrorWithoutLosingDeadlines
// verifies that a transient failure loading the job during hold-park handoff
// returns an error and leaves the run_queue row untouched (never converting it
// to dataset_hold with NULL sla_deadline / force_start_at).
func TestReleaseQueuedRunParkedByHoldReturnsJobReadErrorWithoutLosingDeadlines(t *testing.T) {
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	store := NewStore(db)

	jobID := seedConsumerJob(t, db, "park-handoff-err", "warehouse/handoff", jobdef.OnUpstreamHoldPark)
	require.NoError(t, db.Model(&models.Job{}).Where("id = ?", jobID).
		Update("sla", datatypes.JSON(`{"completedBy":"23:59"}`)).Error)

	ns := models.DefaultNamespace
	now := time.Now().UTC()
	row := &models.RunQueue{
		ID:        uuid.New(),
		JobID:     jobID,
		Priority:  PriorityNormalValue,
		ClaimedBy: "deq/1",
		ClaimedAt: &now,
		CreatedAt: now,
		Namespace: &ns,
	}
	require.NoError(t, db.Create(row).Error)

	// Cancelled context forces the job SELECT inside ReleaseQueuedRunParkedByHold to fail.
	cancelledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	updated, err := store.ReleaseQueuedRunParkedByHold(cancelledCtx, row, "deq/1", now)
	require.Error(t, err, "a failed job read must be returned instead of parking with NULL deadlines")
	assert.False(t, updated)

	var persisted models.RunQueue
	require.NoError(t, db.First(&persisted, "id = ?", row.ID).Error)
	assert.Nil(t, persisted.HeldReason, "row must not be converted to dataset_hold on job-read failure")
	assert.Nil(t, persisted.SLADeadline)
	assert.Nil(t, persisted.ForceStartAt)
	assert.Equal(t, "deq/1", persisted.ClaimedBy, "caller still owns the claim to release and retry")

	// Once the read succeeds on retry, both deadline columns are populated.
	updated, err = store.ReleaseQueuedRunParkedByHold(t.Context(), row, "deq/1", now)
	require.NoError(t, err)
	assert.True(t, updated)

	require.NoError(t, db.First(&persisted, "id = ?", row.ID).Error)
	require.True(t, persisted.IsDatasetHoldParked())
	require.NotNil(t, persisted.SLADeadline, "retry must freeze sla_deadline")
	require.NotNil(t, persisted.ForceStartAt, "retry must compute force_start_at")
	assert.Empty(t, persisted.ClaimedBy)
}
