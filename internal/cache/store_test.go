package cache

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caesium-cloud/caesium/internal/jobdef/testutil"
	"github.com/caesium-cloud/caesium/internal/metrics"
	metrictest "github.com/caesium-cloud/caesium/internal/metrics/testutil"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	return NewStore(db)
}

func sampleEntry() *Entry {
	return &Entry{
		Hash:             "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890",
		JobID:            uuid.New(),
		TaskName:         "my-task",
		Result:           "success",
		Output:           map[string]string{"key": "value"},
		BranchSelections: []string{"branch-a"},
		RunID:            uuid.New(),
		TaskRunID:        uuid.New(),
		CreatedAt:        time.Now().UTC(),
		ExpiresAt:        nil,
	}
}

func TestPutThenGet(t *testing.T) {
	store := newTestStore(t)
	entry := sampleEntry()

	require.NoError(t, store.Put(entry))

	got, found, err := store.Get(entry.Hash)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, entry.Hash, got.Hash)
	assert.Equal(t, entry.JobID, got.JobID)
	assert.Equal(t, entry.TaskName, got.TaskName)
	assert.Equal(t, entry.Result, got.Result)
	assert.Equal(t, entry.Output, got.Output)
	assert.Equal(t, entry.BranchSelections, got.BranchSelections)
	assert.Equal(t, entry.RunID, got.RunID)
	assert.Equal(t, entry.TaskRunID, got.TaskRunID)
}

func TestGetNonexistent(t *testing.T) {
	store := newTestStore(t)

	got, found, err := store.Get("nonexistent-hash")
	require.NoError(t, err)
	assert.False(t, found)
	assert.Nil(t, got)
}

// TestPutThenGet_HashInputBlobPersists asserts the decomposed-input blob is
// written to and read back from the new TaskCache JSON column verbatim, so a
// cache hit can be explained field-by-field. This exercises the AutoMigrate'd
// nullable column end-to-end.
func TestPutThenGet_HashInputBlobPersists(t *testing.T) {
	store := newTestStore(t)
	entry := sampleEntry()

	in := HashInput{
		JobAlias: "j",
		TaskName: "t",
		Image:    "alpine:3.25",
		Env:      map[string]string{"FOO": "bar"},
	}
	blob, err := in.CanonicalJSON(in.Compute())
	require.NoError(t, err)
	entry.HashInputBlob = blob

	require.NoError(t, store.Put(entry))

	got, found, err := store.Get(entry.Hash)
	require.NoError(t, err)
	require.True(t, found)
	assert.JSONEq(t, string(blob), string(got.HashInputBlob),
		"persisted blob must round-trip through the cache column")
}

// TestPutThenGet_NilHashInputBlob asserts an entry with no blob round-trips with
// a nil/empty blob column (the nullable contract — pre-A2 rows and cache-off
// paths stay valid).
func TestPutThenGet_NilHashInputBlob(t *testing.T) {
	store := newTestStore(t)
	entry := sampleEntry() // HashInputBlob unset

	require.NoError(t, store.Put(entry))

	got, found, err := store.Get(entry.Hash)
	require.NoError(t, err)
	require.True(t, found)
	assert.Empty(t, got.HashInputBlob)
}

func TestExpiredEntryReturnsFalse(t *testing.T) {
	store := newTestStore(t)
	entry := sampleEntry()
	expired := time.Now().UTC().Add(-1 * time.Hour)
	entry.ExpiresAt = &expired

	require.NoError(t, store.Put(entry))

	got, found, err := store.Get(entry.Hash)
	require.NoError(t, err)
	assert.False(t, found)
	assert.Nil(t, got)
}

func TestNonExpiredEntryReturnsTrue(t *testing.T) {
	store := newTestStore(t)
	entry := sampleEntry()
	future := time.Now().UTC().Add(1 * time.Hour)
	entry.ExpiresAt = &future

	require.NoError(t, store.Put(entry))

	got, found, err := store.Get(entry.Hash)
	require.NoError(t, err)
	assert.True(t, found)
	assert.NotNil(t, got)
}

func TestInvalidateRemovesSpecificTask(t *testing.T) {
	store := newTestStore(t)
	jobID := uuid.New()

	entry1 := sampleEntry()
	entry1.JobID = jobID
	entry1.TaskName = "task-a"
	entry1.Hash = "hash1"
	require.NoError(t, store.Put(entry1))

	entry2 := sampleEntry()
	entry2.JobID = jobID
	entry2.TaskName = "task-b"
	entry2.Hash = "hash2"
	require.NoError(t, store.Put(entry2))

	require.NoError(t, store.Invalidate(jobID, "task-a"))

	_, found, err := store.Get("hash1")
	require.NoError(t, err)
	assert.False(t, found)

	_, found, err = store.Get("hash2")
	require.NoError(t, err)
	assert.True(t, found)
}

func TestInvalidateJobRemovesAll(t *testing.T) {
	store := newTestStore(t)
	jobID := uuid.New()

	entry1 := sampleEntry()
	entry1.JobID = jobID
	entry1.TaskName = "task-a"
	entry1.Hash = "hash1"
	require.NoError(t, store.Put(entry1))

	entry2 := sampleEntry()
	entry2.JobID = jobID
	entry2.TaskName = "task-b"
	entry2.Hash = "hash2"
	require.NoError(t, store.Put(entry2))

	require.NoError(t, store.InvalidateJob(jobID))

	_, found, err := store.Get("hash1")
	require.NoError(t, err)
	assert.False(t, found)

	_, found, err = store.Get("hash2")
	require.NoError(t, err)
	assert.False(t, found)
}

func TestListByJobReturnsNonExpired(t *testing.T) {
	store := newTestStore(t)
	jobID := uuid.New()

	// Non-expired entry
	entry1 := sampleEntry()
	entry1.JobID = jobID
	entry1.Hash = "hash1"
	require.NoError(t, store.Put(entry1))

	// Expired entry
	entry2 := sampleEntry()
	entry2.JobID = jobID
	entry2.Hash = "hash2"
	expired := time.Now().UTC().Add(-1 * time.Hour)
	entry2.ExpiresAt = &expired
	require.NoError(t, store.Put(entry2))

	entries, err := store.ListByJob(jobID)
	require.NoError(t, err)
	assert.Len(t, entries, 1)
	assert.Equal(t, "hash1", entries[0].Hash)
}

func TestPriorEntriesByTask_ExcludesHashAndExpired(t *testing.T) {
	store := newTestStore(t)
	jobID := uuid.New()

	// A prior successful entry for the task.
	prior := sampleEntry()
	prior.JobID = jobID
	prior.TaskName = "extract"
	prior.Hash = "h_old"
	prior.Output = map[string]string{"row_count": "42"}
	require.NoError(t, store.Put(prior))

	// The current re-execution's own (new) entry — must be excluded.
	current := sampleEntry()
	current.JobID = jobID
	current.TaskName = "extract"
	current.Hash = "h_new"
	current.Output = map[string]string{"row_count": "42"}
	require.NoError(t, store.Put(current))

	// An expired prior — must be excluded.
	expiredEntry := sampleEntry()
	expiredEntry.JobID = jobID
	expiredEntry.TaskName = "extract"
	expiredEntry.Hash = "h_expired"
	past := time.Now().UTC().Add(-time.Hour)
	expiredEntry.ExpiresAt = &past
	require.NoError(t, store.Put(expiredEntry))

	// A different task's entry — must be excluded.
	other := sampleEntry()
	other.JobID = jobID
	other.TaskName = "load"
	other.Hash = "h_other"
	require.NoError(t, store.Put(other))

	priors, err := store.PriorEntriesByTask(jobID, "extract", "h_new")
	require.NoError(t, err)
	require.Len(t, priors, 1)
	assert.Equal(t, "h_old", priors[0].Hash)
	assert.Equal(t, map[string]string{"row_count": "42"}, priors[0].Output)

	// End to end: the proof presents h_old for the byte-identical re-execution.
	got := EquivalentPriorHash("h_new", map[string]string{"row_count": "42"}, priors)
	assert.Equal(t, "h_old", got)
}

func TestPriorEntriesByTask_EmptyTaskName(t *testing.T) {
	store := newTestStore(t)
	priors, err := store.PriorEntriesByTask(uuid.New(), "", "h_new")
	require.NoError(t, err)
	assert.Empty(t, priors)
}

func TestPruneRemovesExpiredEntries(t *testing.T) {
	store := newTestStore(t)

	// Expired entry
	entry1 := sampleEntry()
	entry1.Hash = "hash-expired"
	expired := time.Now().UTC().Add(-1 * time.Hour)
	entry1.ExpiresAt = &expired
	require.NoError(t, store.Put(entry1))

	// Non-expired entry
	entry2 := sampleEntry()
	entry2.Hash = "hash-valid"
	future := time.Now().UTC().Add(1 * time.Hour)
	entry2.ExpiresAt = &future
	require.NoError(t, store.Put(entry2))

	// No expiry entry
	entry3 := sampleEntry()
	entry3.Hash = "hash-no-expiry"
	entry3.ExpiresAt = nil
	require.NoError(t, store.Put(entry3))

	count, err := store.Prune()
	require.NoError(t, err)
	assert.Equal(t, 1, count)

	// Verify expired is gone
	_, found, err := store.Get("hash-expired")
	require.NoError(t, err)
	assert.False(t, found)

	// Verify others remain
	_, found, err = store.Get("hash-valid")
	require.NoError(t, err)
	assert.True(t, found)

	_, found, err = store.Get("hash-no-expiry")
	require.NoError(t, err)
	assert.True(t, found)
}

func TestEntriesMetricSamplesPersistedCacheOutsideWrites(t *testing.T) {
	store := newTestStore(t)
	var queries atomic.Int64
	require.NoError(t, store.db.Callback().Query().Before("gorm:query").Register("test:count_queries", func(*gorm.DB) {
		queries.Add(1)
	}))
	entry := sampleEntry()
	require.NoError(t, store.Put(entry))
	require.NoError(t, store.Put(entry))
	require.Zero(t, queries.Load(), "neither insert nor conflict update should recount the cache")

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		RefreshEntriesMetric(ctx, store.db, 10*time.Millisecond)
	}()
	defer func() {
		cancel()
		<-done
	}()
	require.Eventually(t, func() bool {
		return metrictest.GaugeValue(t, metrics.TaskCacheEntries) == 1
	}, time.Second, time.Millisecond)
	require.NoError(t, store.InvalidateJob(entry.JobID))
	require.Eventually(t, func() bool {
		return metrictest.GaugeValue(t, metrics.TaskCacheEntries) == 0
	}, time.Second, time.Millisecond)
}
