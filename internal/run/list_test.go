package run

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/caesium-cloud/caesium/internal/jobdef/testutil"
	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// list_test.go pins two things about Store.List directly against a real
// (sqlite-backed) database, ahead of the end-to-end coverage in
// test/run_list_test.go:
//
//   - issue #489: cache_hits/executed_tasks/total_tasks must come from the
//     real task_runs rows on the page, not from the Preload("Tasks") that
//     Scan() silently drops.
//   - issue #499: limit/offset must actually bound and page the query, newest
//     run first.

// listFixture is a job with two catalog tasks (alpha, beta) and helpers to
// create job_runs with task_runs of chosen statuses, so counters have real
// data to reconcile against.
type listFixture struct {
	db         *gorm.DB
	jobID      uuid.UUID
	taskAlpha  uuid.UUID
	taskBeta   uuid.UUID
	atomID     uuid.UUID
	nextOffset int
}

func newListFixture(t *testing.T) *listFixture {
	t.Helper()
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })

	now := time.Now().UTC()
	jobID, atomID, taskAlpha, taskBeta := uuid.New(), uuid.New(), uuid.New(), uuid.New()

	require.NoError(t, db.Create(&models.Job{
		ID: jobID, Alias: "list-fixture-" + uuid.NewString()[:8], CreatedAt: now, UpdatedAt: now,
	}).Error)
	require.NoError(t, db.Create(&models.Atom{
		ID: atomID, Engine: models.AtomEngineDocker, Image: "alpine:3.25",
		Command: `["echo","ok"]`, CreatedAt: now, UpdatedAt: now,
	}).Error)
	require.NoError(t, db.Create(&models.Task{
		ID: taskAlpha, JobID: jobID, AtomID: atomID, Name: "alpha", CreatedAt: now, UpdatedAt: now,
	}).Error)
	require.NoError(t, db.Create(&models.Task{
		ID: taskBeta, JobID: jobID, AtomID: atomID, Name: "beta", CreatedAt: now, UpdatedAt: now,
	}).Error)

	return &listFixture{db: db, jobID: jobID, taskAlpha: taskAlpha, taskBeta: taskBeta, atomID: atomID}
}

// addRun creates one job_run with strictly increasing created_at (so ordering
// is deterministic regardless of clock resolution) and returns its id.
func (f *listFixture) addRun(t *testing.T, status string) uuid.UUID {
	t.Helper()
	created := time.Now().UTC().Add(time.Duration(f.nextOffset) * time.Second)
	f.nextOffset++
	runID := uuid.New()
	require.NoError(t, f.db.Create(&models.JobRun{
		ID: runID, JobID: f.jobID, Status: status,
		StartedAt: created, CreatedAt: created, UpdatedAt: created,
	}).Error)
	return runID
}

// addTaskRun records one task_run row for runID/taskID with the given status
// and cache-hit flag.
func (f *listFixture) addTaskRun(t *testing.T, runID, taskID uuid.UUID, status string, cacheHit bool) {
	t.Helper()
	now := time.Now().UTC()
	require.NoError(t, f.db.Create(&models.TaskRun{
		ID: uuid.New(), JobRunID: runID, TaskID: taskID, AtomID: f.atomID,
		Engine: models.AtomEngineDocker, Image: "alpine:3.25", Command: `["echo","ok"]`,
		Status: status, CacheHit: cacheHit, Attempt: 1, MaxAttempts: 1,
		CreatedAt: now, UpdatedAt: now,
	}).Error)
}

// TestStoreListPopulatesRealTaskCounters pins issue #489: List must report
// the SAME cache_hits/executed_tasks/total_tasks a caller would compute by
// hand from the real task_runs rows — not zeros from an association Scan()
// never populated.
func TestStoreListPopulatesRealTaskCounters(t *testing.T) {
	f := newListFixture(t)
	store := NewStore(f.db)

	executedRun := f.addRun(t, string(StatusSucceeded))
	f.addTaskRun(t, executedRun, f.taskAlpha, string(TaskStatusSucceeded), false)
	f.addTaskRun(t, executedRun, f.taskBeta, string(TaskStatusSucceeded), false)

	cachedRun := f.addRun(t, string(StatusSucceeded))
	f.addTaskRun(t, cachedRun, f.taskAlpha, string(TaskStatusSucceeded), false)
	f.addTaskRun(t, cachedRun, f.taskBeta, string(TaskStatusCached), true)

	failedRun := f.addRun(t, string(StatusFailed))
	f.addTaskRun(t, failedRun, f.taskAlpha, string(TaskStatusFailed), false)
	f.addTaskRun(t, failedRun, f.taskBeta, string(TaskStatusSucceeded), false)

	runs, total, hasMore, err := store.List(f.jobID, 0, 0)
	require.NoError(t, err)
	assert.EqualValues(t, 3, total)
	assert.False(t, hasMore, "an unbounded fetch has no continuation")
	require.Len(t, runs, 3)

	byID := make(map[uuid.UUID]*JobRun, len(runs))
	for _, r := range runs {
		byID[r.ID] = r
	}

	executed := byID[executedRun]
	require.NotNil(t, executed)
	assert.Equal(t, 0, executed.CacheHits, "no task in this run was a cache hit")
	assert.Equal(t, 2, executed.ExecutedTasks)
	assert.Equal(t, 2, executed.TotalTasks)

	cached := byID[cachedRun]
	require.NotNil(t, cached)
	assert.Equal(t, 1, cached.CacheHits, "beta was a real cache hit, not a measured zero")
	assert.Equal(t, 1, cached.ExecutedTasks)
	assert.Equal(t, 2, cached.TotalTasks)

	failed := byID[failedRun]
	require.NotNil(t, failed)
	assert.Equal(t, 0, failed.CacheHits)
	assert.Equal(t, 2, failed.ExecutedTasks, "a failed task still counts as executed")
	assert.Equal(t, 2, failed.TotalTasks)

	// The list response stays a summary: full task rows are the detail
	// endpoint's surface. Only the derived counters above are list surface.
	assert.Empty(t, cached.Tasks, "List must not inflate the response with full task rows")
}

// TestStoreListOrdersNewestFirstAndPages pins issue #499: limit/offset must
// actually bound the query (not be silently ignored), pages must be
// non-overlapping, and ordering must be newest-first and stable.
func TestStoreListOrdersNewestFirstAndPages(t *testing.T) {
	f := newListFixture(t)
	store := NewStore(f.db)

	var runIDs []uuid.UUID // oldest to newest
	for i := 0; i < 5; i++ {
		runIDs = append(runIDs, f.addRun(t, string(StatusSucceeded)))
	}

	all, total, hasMore, err := store.List(f.jobID, 0, 0)
	require.NoError(t, err)
	assert.EqualValues(t, 5, total)
	assert.False(t, hasMore)
	require.Len(t, all, 5)
	for i, r := range all {
		assert.Equal(t, runIDs[len(runIDs)-1-i], r.ID, "unbounded List must be newest-first")
	}

	seen := map[uuid.UUID]bool{}
	for offset := 0; offset < 5; offset++ {
		page, pageTotal, pageHasMore, err := store.List(f.jobID, 1, offset)
		require.NoError(t, err)
		assert.EqualValues(t, 5, pageTotal)
		assert.Equal(t, offset < 4, pageHasMore, "hasMore must be true until the last single-row page")
		require.Len(t, page, 1)
		assert.False(t, seen[page[0].ID], "page at offset %d overlapped an earlier page", offset)
		seen[page[0].ID] = true
		assert.Equal(t, runIDs[len(runIDs)-1-offset], page[0].ID)
	}
	assert.Len(t, seen, 5, "five single-row pages must cover every run exactly once")

	empty, emptyTotal, emptyHasMore, err := store.List(f.jobID, 1, 5)
	require.NoError(t, err)
	assert.EqualValues(t, 5, emptyTotal)
	assert.False(t, emptyHasMore)
	assert.Empty(t, empty, "offset past the end returns no rows, not an error")
}

// TestStoreListDerivesContinuationFromPageQueryNotStaleCount pins a review
// finding: List's total COUNT and its page SELECT are two separate reads
// with no shared snapshot. A run committed in the window between them can
// shift the newest-first page enough that comparing the page length against
// that (now-stale) total would silently report no more pages — even though
// older history still exists. hasMore must instead come from the page query
// itself (a limit+1 probe), which is correct regardless of what the earlier
// COUNT saw.
//
// listCountToPageHook lets the test insert a run in exactly that window,
// deterministically, without real concurrency: with 5 existing runs and
// limit=5, a naive `len(page) < total` check sees 5 == 5 and reports no more
// pages; the fix must still report hasMore=true because its own limit+1
// fetch — issued AFTER the insert — sees 6 rows.
func TestStoreListDerivesContinuationFromPageQueryNotStaleCount(t *testing.T) {
	f := newListFixture(t)
	store := NewStore(f.db)

	for i := 0; i < 5; i++ {
		f.addRun(t, string(StatusSucceeded))
	}

	var injectedRun uuid.UUID
	t.Cleanup(func() { listCountToPageHook = nil })
	listCountToPageHook = func() {
		// Runs once, after Count (which reads 5) and before the page Scan —
		// simulating a run committed in that exact window.
		injectedRun = f.addRun(t, string(StatusSucceeded))
		listCountToPageHook = nil // fire once; re-listing later must not re-trigger it
	}

	runs, total, hasMore, err := store.List(f.jobID, 5, 0)
	require.NoError(t, err)
	// total reflects the COUNT read before the insert — it is display data,
	// not the truncation signal, so it is allowed to be stale here.
	assert.EqualValues(t, 5, total)
	require.Len(t, runs, 5, "the page must still be exactly limit rows")
	assert.True(t, hasMore,
		"a run committed between Count and the page Scan must still be visible to the page's own limit+1 probe")

	// The newly-inserted run is newest, so it must be ON this page, and the
	// previously-oldest-of-five run must have been pushed off it — proving
	// the page itself (not a stale total) is what the client actually saw.
	seenIDs := make(map[uuid.UUID]bool, len(runs))
	for _, r := range runs {
		seenIDs[r.ID] = true
	}
	require.NotZero(t, injectedRun)
	assert.True(t, seenIDs[injectedRun], "the inserted run is newest-first and must be on this page")
}

// TestPageTaskRunsByJobRunIDExcludesLargePayloadColumns pins a review finding
// on #489's fix: pageTaskRunsByJobRunID must project only the columns
// the task counters actually read (job_run_id, task_id,
// status, cache_hit) — not the whole TaskRun row. A task_run's persisted log
// snapshot (LogText) can be up to 1 MiB, and a default 100-run page with a
// handful of tasks each would otherwise materialize on that order for every
// list request, solely to throw the rows away after computing three counts.
func TestPageTaskRunsByJobRunIDExcludesLargePayloadColumns(t *testing.T) {
	f := newListFixture(t)
	store := NewStore(f.db)

	runID := f.addRun(t, string(StatusSucceeded))
	bigLog := strings.Repeat("x", 1<<20) // 1 MiB, matching the executor's persisted log-snapshot ceiling.
	now := time.Now().UTC()
	require.NoError(t, f.db.Create(&models.TaskRun{
		ID: uuid.New(), JobRunID: runID, TaskID: f.taskAlpha, AtomID: f.atomID,
		Engine: models.AtomEngineDocker, Image: "alpine:3.25", Command: `["echo","ok"]`,
		Status: string(TaskStatusSucceeded), Attempt: 1, MaxAttempts: 1,
		LogText: bigLog, CreatedAt: now, UpdatedAt: now,
	}).Error)
	require.NoError(t, f.db.Create(&models.TaskRun{
		ID: uuid.New(), JobRunID: runID, TaskID: f.taskBeta, AtomID: f.atomID,
		Engine: models.AtomEngineDocker, Image: "alpine:3.25", Command: `["echo","ok"]`,
		Status: string(TaskStatusCached), CacheHit: true, Attempt: 1, MaxAttempts: 1,
		LogText: bigLog, CreatedAt: now, UpdatedAt: now,
	}).Error)

	// Check the executed SQL itself. A narrow scan destination alone could
	// still fetch and discard every log blob.
	var taskSQL string
	require.NoError(t, f.db.Callback().Row().After("gorm:row").Register("test:task_projection", func(tx *gorm.DB) {
		if tx.Statement.Table == "task_runs" {
			taskSQL = tx.Statement.SQL.String()
		}
	}))
	tasksByRun, err := pageTaskRunsByJobRunID(f.db, []string{runID.String()})
	require.NoError(t, err)
	require.Len(t, tasksByRun[runID], 2)
	require.Contains(t, taskSQL, "cache_hit")
	require.NotContains(t, taskSQL, "log_text")
	require.NotContains(t, taskSQL, "*")

	// The narrow projection must still leave the counters correct end to end.
	runs, _, _, err := store.List(f.jobID, 0, 0)
	require.NoError(t, err)
	require.Len(t, runs, 1)
	assert.Equal(t, 1, runs[0].CacheHits)
	assert.Equal(t, 1, runs[0].ExecutedTasks)
	assert.Equal(t, 2, runs[0].TotalTasks)
}

func TestPageCountersMatchDetailForFanOut(t *testing.T) {
	jobID, taskID, other := uuid.New(), uuid.New(), uuid.New()
	for _, status := range []TaskStatus{TaskStatusSucceeded, TaskStatusFailed, TaskStatusRunning, TaskStatusSkipped, TaskStatusCached} {
		for _, firstHit := range []bool{true, false} {
			rows := []pageTask{
				{taskID, status, firstHit},
				{other, TaskStatusCached, false},
				{taskID, TaskStatusSucceeded, !firstHit},
			}
			model := &models.JobRun{ID: jobID}
			for _, row := range rows {
				model.Tasks = append(model.Tasks, &models.TaskRun{
					TaskID: row.TaskID, Status: string(row.Status), CacheHit: row.CacheHit,
				})
			}
			detail, err := convertRunModelWithCallbacks(model, nil)
			require.NoError(t, err)
			var summary JobRun
			summary.summarizePageTasks(rows)
			require.Equal(t, 2, summary.TotalTasks)
			require.Equal(t, detail.TotalTasks, summary.TotalTasks)
			require.Equal(t, detail.CacheHits, summary.CacheHits)
			require.Equal(t, detail.ExecutedTasks, summary.ExecutedTasks)
		}
	}
}

func TestCatalogTopologyProjectionsPreserveSoftDeletesAndRules(t *testing.T) {
	f := newListFixture(t)
	store := NewStore(f.db)
	runID := f.addRun(t, string(StatusRunning))
	require.NoError(t, f.db.Model(&models.Task{}).Where("id = ?", f.taskBeta).
		Updates(map[string]any{"position": 1, "trigger_rule": "all_done"}).Error)
	edge := &models.TaskEdge{ID: uuid.New(), JobID: f.jobID, FromTaskID: f.taskBeta, ToTaskID: f.taskAlpha}
	require.NoError(t, f.db.Create(edge).Error)
	topo, err := store.LoadRunTopology(runID)
	require.NoError(t, err)
	require.Equal(t, "all_done", topo.TriggerRule[f.taskBeta])
	require.Equal(t, []uuid.UUID{f.taskAlpha}, topo.Adjacency[f.taskBeta])
	require.NoError(t, f.db.Delete(edge).Error)
	topo, err = store.LoadRunTopology(runID)
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{f.taskBeta}, topo.Adjacency[f.taskAlpha])
	require.Empty(t, topo.Adjacency[f.taskBeta])
	require.NoError(t, f.db.Delete(&models.Task{ID: f.taskBeta}).Error)
	topo, err = store.LoadRunTopology(runID)
	require.NoError(t, err)
	require.NotContains(t, topo.Order, f.taskBeta)
	require.Empty(t, topo.Adjacency[f.taskAlpha])
}

func TestStoreListKeepsTaskAndCallbackRowsWithTheirRuns(t *testing.T) {
	f := newListFixture(t)
	store := NewStore(f.db)
	a := f.addRun(t, string(StatusSucceeded))
	b := f.addRun(t, string(StatusSucceeded))
	f.addTaskRun(t, a, f.taskAlpha, string(TaskStatusSucceeded), false)
	f.addTaskRun(t, b, f.taskAlpha, string(TaskStatusCached), true)
	f.addTaskRun(t, a, f.taskBeta, string(TaskStatusSucceeded), false)

	start := time.Now().UTC()
	var want []uuid.UUID
	for i, id := range []uuid.UUID{a, b, a} {
		callback := models.Callback{ID: uuid.New(), JobID: f.jobID, Type: models.CallbackTypeNotification, Configuration: "{}"}
		require.NoError(t, f.db.Create(&callback).Error)
		row := models.CallbackRun{
			ID: uuid.New(), JobID: f.jobID, JobRunID: id, CallbackID: callback.ID,
			Status: models.CallbackRunStatusSucceeded, StartedAt: start.Add(-time.Duration(i) * time.Second),
		}
		require.NoError(t, f.db.Create(&row).Error)
		want = append(want, row.ID)
	}
	runs, _, _, err := store.List(f.jobID, 0, 0)
	require.NoError(t, err)
	require.Len(t, runs, 2)
	require.Equal(t, b, runs[0].ID)
	require.Equal(t, 1, runs[0].CacheHits)
	require.Equal(t, 2, runs[1].ExecutedTasks)
	require.Len(t, runs[0].Callbacks, 1)
	require.Equal(t, want[1], runs[0].Callbacks[0].ID)
	require.Len(t, runs[1].Callbacks, 2)
	require.Equal(t, want[2], runs[1].Callbacks[0].ID)
	require.Equal(t, want[0], runs[1].Callbacks[1].ID)
	detail, err := store.loadCallbackRunsWithDB(f.db, a)
	require.NoError(t, err)
	require.Equal(t, detail, runs[1].Callbacks)
}

func TestStoreListOptionalFieldsAndSingleReader(t *testing.T) {
	f := newListFixture(t)
	store := NewStore(f.db)
	pool, err := f.db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	hidden := f.addRun(t, string(StatusSucceeded))
	require.NoError(t, f.db.Model(&models.JobRun{}).Where("id = ?", hidden).Update("quarantine", true).Error)
	empty := f.addRun(t, string(StatusRunning))
	require.NoError(t, f.db.Model(&models.JobRun{}).Where("id = ?", empty).
		Updates(map[string]any{"params": nil, "error": nil, "namespace": ""}).Error)
	filled := f.addRun(t, string(StatusFailed))
	now := time.Now().UTC().Truncate(time.Second)
	backfill := models.Backfill{ID: uuid.New(), JobID: f.jobID, Start: now, End: now.Add(time.Hour), Status: models.BackfillStatusFailed, Reprocess: models.ReprocessNone}
	require.NoError(t, f.db.Create(&backfill).Error)
	require.NoError(t, f.db.Model(&models.JobRun{}).Where("id = ?", filled).
		Updates(map[string]any{"params": `{"key":"value"}`, "error": "failed", "backfill_id": backfill.ID, "timeout_started_at": now, "completed_at": now, "priority": 3}).Error)

	page, total, more, err := store.ListContext(ctx, f.jobID, 1, 0)
	require.NoError(t, err)
	require.True(t, more)
	require.EqualValues(t, 2, total)
	require.Len(t, page, 1)
	require.Equal(t, filled, page[0].ID)
	require.Equal(t, &backfill.ID, page[0].BackfillID)
	require.Equal(t, "failed", page[0].Error)
	require.Equal(t, 3, page[0].Priority)
	require.Equal(t, map[string]string{"key": "value"}, page[0].Params)
	require.Equal(t, &now, page[0].TimeoutStartedAt)
	require.Equal(t, &now, page[0].CompletedAt)
	require.Zero(t, pool.Stats().InUse)

	all, _, more, err := store.ListContext(ctx, f.jobID, 0, 0)
	require.NoError(t, err)
	require.False(t, more)
	require.Len(t, all, 2)
	require.Equal(t, page[0], all[0])
	r := all[1]
	require.Equal(t, empty, r.ID)
	require.Equal(t, models.DefaultNamespace, r.Namespace)
	require.Empty(t, r.TriggerType)
	require.Empty(t, r.TriggerAlias)
	require.Empty(t, r.Error)
	require.Nil(t, r.Params)
	require.Nil(t, r.TimeoutStartedAt)
	require.Nil(t, r.CompletedAt)
	require.Nil(t, r.BackfillID)
	require.Equal(t, []*TaskRun{}, r.Tasks)
	require.Equal(t, []*CallbackRun{}, r.Callbacks)
}

func TestCatalogTopologySkipsTiesWithOneReader(t *testing.T) {
	f := newListFixture(t)
	conn, err := f.db.DB()
	require.NoError(t, err)
	conn.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	db := f.db.WithContext(ctx)
	start := time.Now().UTC()
	require.NoError(t, db.Model(&models.Task{}).Where("job_id = ?", f.jobID).Update("created_at", start).Error)
	later, last := uuid.New(), uuid.New()
	require.NoError(t, db.Create(&models.Task{ID: later, JobID: f.jobID, AtomID: f.atomID, Name: "later", CreatedAt: start.Add(time.Second)}).Error)
	require.NoError(t, db.Create(&models.Task{ID: last, JobID: f.jobID, AtomID: f.atomID, Name: "last", Position: 1, CreatedAt: start}).Error)
	topo, err := NewStore(db).LoadRunTopology(f.addRun(t, string(StatusRunning)))
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{later}, topo.Adjacency[f.taskAlpha])
	require.Equal(t, []uuid.UUID{later}, topo.Adjacency[f.taskBeta])
	require.Equal(t, []uuid.UUID{last}, topo.Adjacency[later])
	require.Empty(t, topo.Adjacency[last])
}

func TestStoreListLoadsCallbacksOnlyForReturnedRuns(t *testing.T) {
	f := newListFixture(t)
	store := NewStore(f.db)
	older := f.addRun(t, string(StatusSucceeded))
	newer := f.addRun(t, string(StatusSucceeded))
	cb := models.Callback{ID: uuid.New(), JobID: f.jobID, Type: models.CallbackTypeNotification, Configuration: "{}"}
	require.NoError(t, f.db.Create(&cb).Error)
	now := time.Now().UTC().Truncate(time.Second)
	for i := range 2 {
		ts := now.Add(time.Duration(i) * time.Second)
		row := models.CallbackRun{
			ID: uuid.New(), CallbackID: cb.ID, JobID: f.jobID, JobRunID: older,
			Status: models.CallbackRunStatusFailed, Error: "failed", HTTPStatus: 500,
			ResponseBody: "unavailable", RetryCount: i, StartedAt: ts, CompletedAt: &ts,
		}
		require.NoError(t, f.db.Create(&row).Error)
		if i == 1 {
			require.NoError(t, f.db.Model(&row).Updates(map[string]any{
				"error": nil, "response_body": nil, "completed_at": nil, "status": models.CallbackRunStatusPending,
			}).Error)
		}
	}
	detail, err := store.loadCallbackRunsWithDB(f.db, older)
	require.NoError(t, err)
	require.Len(t, detail, 2)
	var lookups [][]any
	require.NoError(t, f.db.Callback().Row().After("gorm:row").Register("test:callback_page", func(tx *gorm.DB) {
		if tx.Statement.Table == "callback_runs" {
			lookups = append(lookups, append([]any(nil), tx.Statement.Vars...))
		}
	}))
	// The extra row used to determine continuation has callbacks. It must
	// not trigger a detail query for the callback-free first page.
	page, _, more, err := store.List(f.jobID, 1, 0)
	require.NoError(t, err)
	require.True(t, more)
	require.Equal(t, []uuid.UUID{newer}, runIDs(page))
	require.Equal(t, []*CallbackRun{}, page[0].Callbacks)
	require.Empty(t, lookups)

	page, _, more, err = store.List(f.jobID, 2, 0)
	require.NoError(t, err)
	require.False(t, more)
	require.Equal(t, []uuid.UUID{newer, older}, runIDs(page))
	require.Equal(t, [][]any{{older.String()}}, lookups)
	require.Equal(t, detail, page[1].Callbacks)
}

func TestCatalogTopologySourceAndScope(t *testing.T) {
	f := newListFixture(t)
	store := NewStore(f.db)
	_, err := store.LoadRunTopology(uuid.New())
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
	id := f.addRun(t, string(StatusRunning))
	edge := models.TaskEdge{ID: uuid.New(), JobID: f.jobID, FromTaskID: f.taskBeta, ToTaskID: f.taskAlpha}
	require.NoError(t, f.db.Create(&edge).Error)
	require.NoError(t, f.db.Delete(&edge).Error)
	require.NoError(t, f.db.Delete(&models.Task{ID: f.taskBeta}).Error)

	current, err := store.LoadRunTopology(id)
	require.NoError(t, err)
	require.Len(t, current.Order, 1)
	require.Contains(t, current.Order, f.taskAlpha)
	all, err := NewStore(f.db.Unscoped()).LoadRunTopology(id)
	require.NoError(t, err)
	require.Len(t, all.Order, 2)
	require.Equal(t, []uuid.UUID{f.taskAlpha}, all.Adjacency[f.taskBeta])

	require.NoError(t, f.db.Delete(&models.Task{ID: f.taskAlpha}).Error)
	empty, err := store.LoadRunTopology(id)
	require.NoError(t, err)
	require.Empty(t, empty.Order)
}
