package ratelimit

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caesium-cloud/caesium/internal/jobdef/testutil"
	"github.com/caesium-cloud/caesium/internal/metrics"
	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
)

func TestLimiterAcquireConditionalUpsertRowsAffected(t *testing.T) {
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })
	metrics.RateLimitAcquiredTotal.Reset()
	metrics.RateLimitRejectedTotal.Reset()

	now := time.Date(2026, 6, 29, 12, 0, 15, 0, time.UTC)
	limiter := NewLimiter(db, WithClock(func() time.Time { return now }))

	acquired, err := limiter.Acquire(context.Background(), "database", 1, 2, time.Minute)
	require.NoError(t, err)
	require.True(t, acquired, "first insert should affect one row")

	acquired, err = limiter.Acquire(context.Background(), "database", 1, 2, time.Minute)
	require.NoError(t, err)
	require.True(t, acquired, "guarded update within the limit should affect one row")

	acquired, err = limiter.Acquire(context.Background(), "database", 1, 2, time.Minute)
	require.NoError(t, err)
	require.False(t, acquired, "guarded update over the limit should affect zero rows")

	var token models.RateLimitToken
	require.NoError(t, db.First(&token, "resource = ? AND window_key = ?", "database", now.Truncate(time.Minute).Format(time.RFC3339Nano)).Error)
	require.Equal(t, 2, token.Consumed, "rejected acquire must not increment consumed")
	require.Equal(t, 2, token.LimitVal)

	now = now.Add(time.Minute)
	acquired, err = limiter.Acquire(context.Background(), "database", 1, 2, time.Minute)
	require.NoError(t, err)
	require.True(t, acquired, "new window should insert a fresh token")
}

func TestLimiterAcquireConflictUsesCurrentCallerLimit(t *testing.T) {
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })

	now := time.Date(2026, 6, 29, 12, 0, 15, 0, time.UTC)
	limiter := NewLimiter(db, WithClock(func() time.Time { return now }))

	acquired, err := limiter.Acquire(context.Background(), "database", 1, 5, time.Minute)
	require.NoError(t, err)
	require.True(t, acquired)

	acquired, err = limiter.Acquire(context.Background(), "database", 2, 2, time.Minute)
	require.NoError(t, err)
	require.False(t, acquired, "conflict guard must use the second caller's lower limit")

	acquired, err = limiter.Acquire(context.Background(), "database", 1, 2, time.Minute)
	require.NoError(t, err)
	require.True(t, acquired, "one more unit should fit under the second caller's limit")

	var token models.RateLimitToken
	require.NoError(t, db.First(&token, "resource = ? AND window_key = ?", "database", now.Truncate(time.Minute).Format(time.RFC3339Nano)).Error)
	require.Equal(t, 2, token.Consumed)
	require.Equal(t, 2, token.LimitVal)
}

func TestLimiterRejectsSingleAcquireOverLimitOnFreshWindow(t *testing.T) {
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })

	now := time.Date(2026, 6, 29, 12, 0, 15, 0, time.UTC)
	limiter := NewLimiter(db, WithClock(func() time.Time { return now }))

	acquired, err := limiter.Acquire(context.Background(), "database", 3, 2, time.Minute)
	require.NoError(t, err)
	require.False(t, acquired)

	var count int64
	require.NoError(t, db.Model(&models.RateLimitToken{}).Where("resource = ?", "database").Count(&count).Error)
	require.Zero(t, count)
}

func TestLimiterNormalizesSubMinuteWindows(t *testing.T) {
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })

	now := time.Date(2026, 6, 29, 12, 0, 0, 0, time.UTC)
	limiter := NewLimiter(db, WithClock(func() time.Time { return now }))

	acquired, err := limiter.Acquire(context.Background(), "api", 1, 1, time.Second)
	require.NoError(t, err)
	require.True(t, acquired)

	now = now.Add(30 * time.Second)
	acquired, err = limiter.Acquire(context.Background(), "api", 1, 1, time.Second)
	require.NoError(t, err)
	require.False(t, acquired, "sub-minute windows should share the same one-minute bucket")
}

func TestRuleForTaskTreatsMissingOrEmptyResourceAsNoRule(t *testing.T) {
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })

	rule, ok, err := RuleForTask(context.Background(), db, uuid.New(), uuid.New())
	require.NoError(t, err)
	require.False(t, ok)
	require.Nil(t, rule)

	now := time.Date(2026, 6, 29, 12, 0, 15, 0, time.UTC)
	triggerID := uuid.New()
	jobID := uuid.New()
	atomID := uuid.New()
	taskID := uuid.New()
	runID := uuid.New()

	require.NoError(t, db.Create(&models.Trigger{
		ID:        triggerID,
		Type:      models.TriggerTypeCron,
		CreatedAt: now,
		UpdatedAt: now,
	}).Error)
	require.NoError(t, db.Create(&models.Job{
		ID:        jobID,
		Alias:     "unlimited-job",
		TriggerID: triggerID,
		CreatedAt: now,
		UpdatedAt: now,
	}).Error)
	require.NoError(t, db.Create(&models.Atom{
		ID:        atomID,
		Engine:    models.AtomEngineDocker,
		Image:     "alpine:3.23",
		Command:   `["sh","-c","true"]`,
		CreatedAt: now,
		UpdatedAt: now,
	}).Error)
	require.NoError(t, db.Create(&models.Task{
		ID:        taskID,
		JobID:     jobID,
		AtomID:    atomID,
		Name:      "unlimited-step",
		CreatedAt: now,
		UpdatedAt: now,
	}).Error)
	require.NoError(t, db.Create(&models.JobRun{
		ID:          runID,
		JobID:       jobID,
		TriggerID:   triggerID,
		TriggerType: string(models.TriggerTypeCron),
		Status:      "running",
		StartedAt:   now,
		CreatedAt:   now,
		UpdatedAt:   now,
	}).Error)
	require.NoError(t, db.Create(&models.TaskRun{
		ID:        uuid.New(),
		JobRunID:  runID,
		TaskID:    taskID,
		AtomID:    atomID,
		Engine:    models.AtomEngineDocker,
		Image:     "alpine:3.23",
		Command:   `["sh","-c","true"]`,
		Status:    "pending",
		CreatedAt: now,
		UpdatedAt: now,
	}).Error)

	rule, ok, err = RuleForTask(context.Background(), db, runID, taskID)
	require.NoError(t, err)
	require.False(t, ok)
	require.Nil(t, rule)
}

func TestLimiterIsolatesBudgetsAcrossNamespaces(t *testing.T) {
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })

	now := time.Date(2026, 12, 1, 12, 0, 15, 0, time.UTC)
	limiter := NewLimiter(db, WithClock(func() time.Time { return now }))

	// Exhaust "vendor-api" (limit 2) in marketing.
	ok, err := limiter.AcquireInNamespace(context.Background(), "marketing", "vendor-api", 1, 2, time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = limiter.AcquireInNamespace(context.Background(), "marketing", "vendor-api", 1, 2, time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = limiter.AcquireInNamespace(context.Background(), "marketing", "vendor-api", 1, 2, time.Minute)
	require.NoError(t, err)
	require.False(t, ok, "marketing exhausted its own budget")

	// Finance has its own independent budget for the same resource and window.
	ok, err = limiter.AcquireInNamespace(context.Background(), "finance", "vendor-api", 2, 2, time.Minute)
	require.NoError(t, err)
	require.True(t, ok, "marketing exhaustion must not starve finance")
	ok, err = limiter.AcquireInNamespace(context.Background(), "finance", "vendor-api", 1, 2, time.Minute)
	require.NoError(t, err)
	require.False(t, ok, "finance exhausted its own budget")

	// Empty namespace normalizes to default and shares Acquire's bucket.
	ok, err = limiter.AcquireInNamespace(context.Background(), "", "vendor-api", 1, 2, time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = limiter.Acquire(context.Background(), "vendor-api", 1, 2, time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = limiter.Acquire(context.Background(), "vendor-api", 1, 2, time.Minute)
	require.NoError(t, err)
	require.False(t, ok)

	var defaultCount, namespacedCount int64
	require.NoError(t, db.Model(&models.RateLimitToken{}).Where("resource = ?", "vendor-api").Count(&defaultCount).Error)
	require.NoError(t, db.Model(&models.NamespaceRateLimitToken{}).Where("resource = ?", "vendor-api").Count(&namespacedCount).Error)
	require.Equal(t, int64(1), defaultCount, "default namespace uses rate_limit_tokens")
	require.Equal(t, int64(2), namespacedCount, "marketing and finance hold separate namespace_rate_limit_tokens buckets")
}

// TestLimiterRollingUpgradeCompatibilityWithLegacyWriter verifies that an old
// cluster member executing the pre-fairness ON CONFLICT(resource, window_key)
// upsert against an upgraded catalog continues making progress and shares the
// exact same default-namespace budget with upgraded nodes, while non-default
// namespaces remain isolated in namespace_rate_limit_tokens.
func TestLimiterRollingUpgradeCompatibilityWithLegacyWriter(t *testing.T) {
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })

	now := time.Date(2026, 12, 2, 12, 0, 15, 0, time.UTC)
	windowStart := now.Truncate(time.Minute)
	windowKey := windowStart.Format(time.RFC3339Nano)
	expiresAt := windowStart.Add(time.Minute)

	legacyAcquire := func(resource string, units, limit int) (bool, error) {
		res := db.Exec(`
	INSERT INTO rate_limit_tokens (resource, window_key, consumed, limit_val, expires_at)
	VALUES (?, ?, ?, ?, ?)
	ON CONFLICT(resource, window_key) DO UPDATE SET
		consumed = consumed + ?,
		limit_val = ?
	WHERE consumed + ? <= ?`,
			resource, windowKey, units, limit, expiresAt, units, limit, units, limit,
		)
		return res.RowsAffected == 1, res.Error
	}

	limiter := NewLimiter(db, WithClock(func() time.Time { return now }))

	// Old node acquires 1 of 2 units in default.
	ok, err := legacyAcquire("vendor-api", 1, 2)
	require.NoError(t, err)
	require.True(t, ok, "old writer must succeed against upgraded catalog")

	// Upgraded node acquires the 2nd of 2 units in default (shared budget).
	ok, err = limiter.AcquireInNamespace(context.Background(), models.DefaultNamespace, "vendor-api", 1, 2, time.Minute)
	require.NoError(t, err)
	require.True(t, ok, "new writer shares default budget with old writer")

	// Old node's 3rd acquire is rejected because the shared default budget is full.
	ok, err = legacyAcquire("vendor-api", 1, 2)
	require.NoError(t, err)
	require.False(t, ok, "old writer observes consumption written by new writer")

	// Upgraded node in a non-default namespace still gets its own full budget.
	ok, err = limiter.AcquireInNamespace(context.Background(), "marketing", "vendor-api", 2, 2, time.Minute)
	require.NoError(t, err)
	require.True(t, ok, "non-default namespace must remain isolated from default")
}

func TestLimiterConcurrentMultiNamespaceContention(t *testing.T) {
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })

	now := time.Date(2026, 12, 1, 12, 0, 15, 0, time.UTC)
	limiter := NewLimiter(db, WithClock(func() time.Time { return now }))

	const (
		limit      = 3
		goroutines = 8
	)
	var marketingOK, financeOK atomic.Int64
	var wg sync.WaitGroup
	for range goroutines {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if ok, err := limiter.AcquireInNamespace(context.Background(), "marketing", "shared-api", 1, limit, time.Minute); err == nil && ok {
				marketingOK.Add(1)
			}
		}()
		go func() {
			defer wg.Done()
			if ok, err := limiter.AcquireInNamespace(context.Background(), "finance", "shared-api", 1, limit, time.Minute); err == nil && ok {
				financeOK.Add(1)
			}
		}()
	}
	wg.Wait()

	require.Equal(t, int64(limit), marketingOK.Load(), "marketing must admit exactly its limit")
	require.Equal(t, int64(limit), financeOK.Load(), "finance must admit exactly its limit independently")
}

func TestRuleForTaskResolvesRunNamespace(t *testing.T) {
	db := testutil.OpenTestDB(t)
	t.Cleanup(func() { testutil.CloseDB(db) })

	now := time.Date(2026, 12, 1, 12, 0, 15, 0, time.UTC)
	seed := func(ns, alias string) (uuid.UUID, uuid.UUID) {
		triggerID := uuid.New()
		jobID := uuid.New()
		atomID := uuid.New()
		taskID := uuid.New()
		runID := uuid.New()

		require.NoError(t, db.Create(&models.Trigger{ID: triggerID, Type: models.TriggerTypeCron, CreatedAt: now, UpdatedAt: now}).Error)
		require.NoError(t, db.Create(&models.Job{
			ID:         jobID,
			Alias:      alias,
			Namespace:  ns,
			TriggerID:  triggerID,
			RateLimits: datatypes.JSON(`[{"resource":"vendor-api","limit":5,"window":"1m"}]`),
			CreatedAt:  now,
			UpdatedAt:  now,
		}).Error)
		require.NoError(t, db.Create(&models.Atom{ID: atomID, Engine: models.AtomEngineDocker, Image: "alpine:3.23", Command: `["true"]`, CreatedAt: now, UpdatedAt: now}).Error)
		require.NoError(t, db.Create(&models.Task{
			ID:                taskID,
			JobID:             jobID,
			AtomID:            atomID,
			Name:              "step",
			RateLimitResource: "vendor-api",
			RateLimitUnits:    2,
			CreatedAt:         now,
			UpdatedAt:         now,
		}).Error)
		require.NoError(t, db.Create(&models.JobRun{
			ID:          runID,
			JobID:       jobID,
			Namespace:   ns,
			TriggerID:   triggerID,
			TriggerType: string(models.TriggerTypeCron),
			Status:      "running",
			StartedAt:   now,
			CreatedAt:   now,
			UpdatedAt:   now,
		}).Error)
		require.NoError(t, db.Create(&models.TaskRun{
			ID:        uuid.New(),
			JobRunID:  runID,
			TaskID:    taskID,
			AtomID:    atomID,
			Engine:    models.AtomEngineDocker,
			Image:     "alpine:3.23",
			Command:   `["true"]`,
			Status:    "pending",
			CreatedAt: now,
			UpdatedAt: now,
		}).Error)
		return runID, taskID
	}

	mktRun, mktTask := seed("marketing", "mkt-api-job")
	finRun, finTask := seed("finance", "fin-api-job")

	mktRule, ok, err := RuleForTask(context.Background(), db, mktRun, mktTask)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "marketing", mktRule.Namespace)
	require.Equal(t, "vendor-api", mktRule.Resource)
	require.Equal(t, 2, mktRule.Units)

	finRule, ok, err := RuleForTask(context.Background(), db, finRun, finTask)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "finance", finRule.Namespace)
	require.Equal(t, "vendor-api", finRule.Resource)
}
