package worker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/caesium-cloud/caesium/internal/auth/policy"
	jobdeftestutil "github.com/caesium-cloud/caesium/internal/jobdef/testutil"
	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/caesium-cloud/caesium/internal/ratelimit"
	"github.com/caesium-cloud/caesium/internal/run"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

func useClaimerPolicy(t *testing.T, body string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "policy.yaml")
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	holder, err := policy.LoadFile(t.Context(), policy.HolderOptions{Path: path})
	require.NoError(t, err)
	previous := policy.ProcessHolder()
	t.Cleanup(func() { policy.SetProcessHolder(previous) })
	policy.SetProcessHolder(holder)
}

func seedNamespacedPendingTask(t *testing.T, db *gorm.DB, ns string, priority int, createdAt time.Time, rateLimitResource string, rateLimitLimit int) *models.TaskRun {
	t.Helper()
	triggerID := uuid.New()
	jobID := uuid.New()
	atomID := uuid.New()
	taskID := uuid.New()
	runID := uuid.New()

	require.NoError(t, db.Create(&models.Trigger{
		ID:        triggerID,
		Alias:     "trig-" + triggerID.String()[:8],
		Type:      models.TriggerTypeCron,
		CreatedAt: createdAt,
		UpdatedAt: createdAt,
	}).Error)

	job := &models.Job{
		ID:        jobID,
		Alias:     fmt.Sprintf("job-%s-%s", ns, jobID.String()[:8]),
		Namespace: ns,
		TriggerID: triggerID,
		CreatedAt: createdAt,
		UpdatedAt: createdAt,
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
		CreatedAt: createdAt,
		UpdatedAt: createdAt,
	}).Error)

	task := &models.Task{
		ID:        taskID,
		JobID:     jobID,
		AtomID:    atomID,
		Name:      "step",
		CreatedAt: createdAt,
		UpdatedAt: createdAt,
	}
	if rateLimitResource != "" {
		task.RateLimitResource = rateLimitResource
		task.RateLimitUnits = 1
	}
	require.NoError(t, db.Create(task).Error)

	if priority == 0 {
		priority = run.PriorityNormalValue
	}
	require.NoError(t, db.Create(&models.JobRun{
		ID:          runID,
		JobID:       jobID,
		Namespace:   ns,
		TriggerID:   triggerID,
		TriggerType: string(models.TriggerTypeCron),
		Status:      string(run.StatusRunning),
		Priority:    priority,
		StartedAt:   createdAt,
		CreatedAt:   createdAt,
		UpdatedAt:   createdAt,
	}).Error)

	tr := &models.TaskRun{
		ID:                      uuid.New(),
		JobRunID:                runID,
		TaskID:                  taskID,
		AtomID:                  atomID,
		Engine:                  models.AtomEngineDocker,
		Image:                   "alpine:3.23",
		Command:                 `["sh","-c","true"]`,
		Status:                  string(run.TaskStatusPending),
		Priority:                priority,
		OutstandingPredecessors: 0,
		CreatedAt:               createdAt,
		UpdatedAt:               createdAt,
	}
	require.NoError(t, db.Create(tr).Error)
	return tr
}

// TestClaimerRoundRobinsAcrossNamespacesPreventsStarvation verifies that a
// noisy namespace with an older backlog cannot starve quieter namespaces:
// ClaimNext alternates across namespaces within the same priority tier.
func TestClaimerRoundRobinsAcrossNamespacesPreventsStarvation(t *testing.T) {
	db := jobdeftestutil.OpenTestDB(t)
	t.Cleanup(func() { jobdeftestutil.CloseDB(db) })

	base := time.Now().UTC().Add(-10 * time.Minute)
	nsByTask := make(map[uuid.UUID]string)

	// Noisy namespace "alpha" submits 5 older tasks first.
	for i := range 5 {
		tr := seedNamespacedPendingTask(t, db, "alpha", run.PriorityNormalValue, base.Add(time.Duration(i)*time.Second), "", 0)
		nsByTask[tr.ID] = "alpha"
	}
	// Quieter namespaces "beta" and "gamma" submit tasks later.
	for i := range 2 {
		trB := seedNamespacedPendingTask(t, db, "beta", run.PriorityNormalValue, base.Add(time.Minute+time.Duration(i)*time.Second), "", 0)
		nsByTask[trB.ID] = "beta"
		trG := seedNamespacedPendingTask(t, db, "gamma", run.PriorityNormalValue, base.Add(2*time.Minute+time.Duration(i)*time.Second), "", 0)
		nsByTask[trG.ID] = "gamma"
	}

	claimer := NewClaimer("fair-worker", run.NewStore(db), 2*time.Minute)
	var claimedOrder []string
	for {
		claimed, err := claimer.ClaimNext(context.Background())
		require.NoError(t, err)
		if claimed == nil {
			break
		}
		claimedOrder = append(claimedOrder, nsByTask[claimed.ID])
	}

	require.Equal(t, []string{
		"alpha", "beta", "gamma",
		"alpha", "beta", "gamma",
		"alpha", "alpha", "alpha",
	}, claimedOrder)
}

// TestClaimerPriorityBeatsNamespaceRoundRobin verifies that higher-priority
// tasks are always claimed before lower-priority tasks, while namespaces
// round-robin within each priority tier.
func TestClaimerPriorityBeatsNamespaceRoundRobin(t *testing.T) {
	db := jobdeftestutil.OpenTestDB(t)
	t.Cleanup(func() { jobdeftestutil.CloseDB(db) })

	base := time.Now().UTC().Add(-5 * time.Minute)
	labelByTask := make(map[uuid.UUID]string)

	seed := func(ns string, prio int, label string, offset time.Duration) {
		tr := seedNamespacedPendingTask(t, db, ns, prio, base.Add(offset), "", 0)
		labelByTask[tr.ID] = label
	}

	// Normal tasks in alpha and beta (oldest timestamps).
	seed("alpha", run.PriorityNormalValue, "alpha:normal", 0)
	seed("alpha", run.PriorityNormalValue, "alpha:normal", time.Second)
	seed("beta", run.PriorityNormalValue, "beta:normal", 2*time.Second)
	// High-priority tasks in beta and gamma (newer timestamps).
	seed("beta", run.PriorityHighValue, "beta:high", 10*time.Second)
	seed("beta", run.PriorityHighValue, "beta:high", 11*time.Second)
	seed("gamma", run.PriorityHighValue, "gamma:high", 12*time.Second)
	// Low-priority task in alpha.
	seed("alpha", run.PriorityLowValue, "alpha:low", 20*time.Second)

	claimer := NewClaimer("prio-fair-worker", run.NewStore(db), 2*time.Minute)
	var got []string
	for {
		claimed, err := claimer.ClaimNext(context.Background())
		require.NoError(t, err)
		if claimed == nil {
			break
		}
		got = append(got, labelByTask[claimed.ID])
	}

	// High priority tier drains first (round-robining beta and gamma),
	// then normal priority tier round-robins (alpha, beta, alpha),
	// then low priority drains last.
	require.Equal(t, []string{
		"beta:high", "gamma:high", "beta:high",
		"alpha:normal", "beta:normal", "alpha:normal",
		"alpha:low",
	}, got)
}

// TestClaimerEnforcesNamespaceMaxConcurrentTasksQuota verifies that ClaimNext
// skips a namespace that has reached quotas.maxConcurrentTasks, immediately
// serves other namespaces, and resumes the capped namespace once a task ends.
func TestClaimerEnforcesNamespaceMaxConcurrentTasksQuota(t *testing.T) {
	db := jobdeftestutil.OpenTestDB(t)
	t.Cleanup(func() { jobdeftestutil.CloseDB(db) })

	useClaimerPolicy(t, `apiVersion: v1
kind: AccessPolicy
namespaces:
  default: {}
  alpha:
    quotas:
      maxConcurrentTasks: 1
  beta: {}
`)

	base := time.Now().UTC().Add(-5 * time.Minute)
	nsByTask := make(map[uuid.UUID]string)
	for i := range 3 {
		tr := seedNamespacedPendingTask(t, db, "alpha", run.PriorityNormalValue, base.Add(time.Duration(i)*time.Second), "", 0)
		nsByTask[tr.ID] = "alpha"
	}
	for i := range 2 {
		tr := seedNamespacedPendingTask(t, db, "beta", run.PriorityNormalValue, base.Add(time.Minute+time.Duration(i)*time.Second), "", 0)
		nsByTask[tr.ID] = "beta"
	}

	claimer := NewClaimer("quota-worker", run.NewStore(db), 2*time.Minute)

	first, err := claimer.ClaimNext(context.Background())
	require.NoError(t, err)
	require.NotNil(t, first)
	require.Equal(t, "alpha", nsByTask[first.ID])

	// alpha is now at maxConcurrentTasks=1; beta must claim both its tasks.
	second, err := claimer.ClaimNext(context.Background())
	require.NoError(t, err)
	require.NotNil(t, second)
	require.Equal(t, "beta", nsByTask[second.ID])

	third, err := claimer.ClaimNext(context.Background())
	require.NoError(t, err)
	require.NotNil(t, third)
	require.Equal(t, "beta", nsByTask[third.ID])

	// Only alpha's 2 remaining tasks are pending, and alpha is at cap -> nil.
	fourth, err := claimer.ClaimNext(context.Background())
	require.NoError(t, err)
	require.Nil(t, fourth, "alpha is at maxConcurrentTasks=1 so nothing is claimable")

	// Finishing alpha's first task opens its slot immediately.
	require.NoError(t, db.Model(&models.TaskRun{}).Where("id = ?", first.ID).Update("status", string(run.TaskStatusSucceeded)).Error)
	fifth, err := claimer.ClaimNext(context.Background())
	require.NoError(t, err)
	require.NotNil(t, fifth)
	require.Equal(t, "alpha", nsByTask[fifth.ID])
}

// TestClaimerIsolatesRateLimitBudgetPerNamespace verifies that exhausting a
// resource rate limit in one namespace never blocks another namespace declaring
// the same resource name, and that a rate-limited claim advances the cursor.
func TestClaimerIsolatesRateLimitBudgetPerNamespace(t *testing.T) {
	db := jobdeftestutil.OpenTestDB(t)
	t.Cleanup(func() { jobdeftestutil.CloseDB(db) })

	now := time.Date(2026, 12, 1, 12, 0, 15, 0, time.UTC)
	base := now.Add(-time.Minute)
	nsByTask := make(map[uuid.UUID]string)

	// alpha has 2 tasks sharing "vendor-api" (limit 1/1m).
	for i := range 2 {
		tr := seedNamespacedPendingTask(t, db, "alpha", run.PriorityNormalValue, base.Add(time.Duration(i)*time.Second), "vendor-api", 1)
		nsByTask[tr.ID] = "alpha"
	}
	// beta has 1 task using the same resource name "vendor-api" (limit 1/1m).
	trBeta := seedNamespacedPendingTask(t, db, "beta", run.PriorityNormalValue, base.Add(10*time.Second), "vendor-api", 1)
	nsByTask[trBeta.ID] = "beta"

	limiter := ratelimit.NewLimiter(db, ratelimit.WithClock(func() time.Time { return now }))
	claimer := NewClaimer("rl-worker", run.NewStore(db), 2*time.Minute).WithRateLimiter(limiter)

	// Claim 1: alpha task 1 acquires alpha's token.
	c1, err := claimer.ClaimNext(context.Background())
	require.NoError(t, err)
	require.NotNil(t, c1)
	require.Equal(t, "alpha", nsByTask[c1.ID])

	// Claim 2: round-robin selects beta, which has its own independent token!
	c2, err := claimer.ClaimNext(context.Background())
	require.NoError(t, err)
	require.NotNil(t, c2)
	require.Equal(t, "beta", nsByTask[c2.ID])

	// Claim 3: alpha task 2 hits alpha's rate limit and is re-pended (returns nil).
	c3, err := claimer.ClaimNext(context.Background())
	require.NoError(t, err)
	require.Nil(t, c3)
}

// TestClaimerConcurrentWorkersEnforceTaskQuota exercises concurrent ClaimNext
// callers under -race to verify maxConcurrentTasks is never exceeded.
func TestClaimerConcurrentWorkersEnforceTaskQuota(t *testing.T) {
	db := jobdeftestutil.OpenTestDB(t)
	t.Cleanup(func() { jobdeftestutil.CloseDB(db) })

	useClaimerPolicy(t, `apiVersion: v1
kind: AccessPolicy
namespaces:
  default: {}
  capped:
    quotas:
      maxConcurrentTasks: 2
  open: {}
`)

	base := time.Now().UTC().Add(-time.Minute)
	nsByTask := make(map[uuid.UUID]string)
	for i := range 6 {
		tr := seedNamespacedPendingTask(t, db, "capped", run.PriorityNormalValue, base.Add(time.Duration(i)*time.Millisecond), "", 0)
		nsByTask[tr.ID] = "capped"
	}
	for i := range 4 {
		tr := seedNamespacedPendingTask(t, db, "open", run.PriorityNormalValue, base.Add(time.Second+time.Duration(i)*time.Millisecond), "", 0)
		nsByTask[tr.ID] = "open"
	}

	store := run.NewStore(db)
	var mu sync.Mutex
	claimedByNS := map[string]int{}
	var wg sync.WaitGroup
	for w := range 6 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			claimer := NewClaimer(fmt.Sprintf("worker-%d", id), store, 2*time.Minute)
			for range 4 {
				claimed, err := claimer.ClaimNext(context.Background())
				if err != nil {
					t.Errorf("worker-%d ClaimNext error: %v", id, err)
					return
				}
				if claimed == nil {
					return
				}
				mu.Lock()
				claimedByNS[nsByTask[claimed.ID]]++
				mu.Unlock()
			}
		}(w)
	}
	wg.Wait()

	require.Equal(t, 2, claimedByNS["capped"], "capped namespace must never exceed maxConcurrentTasks=2")
	require.Equal(t, 4, claimedByNS["open"], "uncapped namespace must claim all 4 tasks")
}

func TestClaimerWaitsWhenNamespacePolicyPending(t *testing.T) {
	db := jobdeftestutil.OpenTestDB(t)
	t.Cleanup(func() { jobdeftestutil.CloseDB(db) })

	previous := policy.ProcessHolder()
	t.Cleanup(func() {
		run.ExpectNamespacePolicy(false)
		policy.SetProcessHolder(previous)
	})
	policy.SetProcessHolder(nil)
	run.ExpectNamespacePolicy(true)

	seedNamespacedPendingTask(t, db, "alpha", run.PriorityNormalValue, time.Now().UTC(), "", 0)
	claimer := NewClaimer("pending-policy-worker", run.NewStore(db), 2*time.Minute)
	claimed, err := claimer.ClaimNext(context.Background())
	require.NoError(t, err)
	require.Nil(t, claimed)
}
