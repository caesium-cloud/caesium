package job

import (
	"maps"
	"time"

	"github.com/caesium-cloud/caesium/internal/cache"
	jobdefruntime "github.com/caesium-cloud/caesium/internal/jobdef/runtime"
	"github.com/caesium-cloud/caesium/internal/metrics"
	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/caesium-cloud/caesium/internal/ratelimit"
	jobdefschema "github.com/caesium-cloud/caesium/pkg/jobdef"
	"github.com/caesium-cloud/caesium/pkg/log"
	"github.com/google/uuid"
)

func (l *localRun) getCacheStore() *cache.Store {
	l.cacheStoreOnce.Do(func() { l.cacheStore = cache.NewStore(l.store.DB()) })
	return l.cacheStore
}

// resolveTaskCacheIdentity computes the cache config plus the partition-free
// hash-input args for a task. Shared by the unfanned path and every instance
// of a fanned group so both fold in exactly the same fields.
func (l *localRun) resolveTaskCacheIdentity(
	taskID uuid.UUID,
	taskModel *models.Task,
	runner *atomRunner,
	outputEnv map[string]string,
	predOutputs map[string]map[string]string,
) (jobdefschema.CacheConfig, taskHashInputArgs, map[uuid.UUID]string, error) {
	ctx := l.ctx
	j := l.j
	store := l.store
	snapshot := l.snapshot
	predecessors := l.predecessors
	runID := l.runID
	imageIdentityChecksRequired := l.imageIdentityChecksRequired
	// The cache configuration the SCHEDULER resolved onto this run's rows,
	// not a fresh resolution of the live step/job/env config. RegisterTasks
	// calls ResolveCacheConfig once and freezes all seven fields; the
	// distributed worker rebuilds them straight off the row. Re-resolving
	// here made a retried run's cache identity lane-dependent: a `job apply`
	// that bumped `cache.version`, switched `cache.chain`, or toggled
	// `cache.enabled` changed the local key and the local publish decision
	// while the worker kept replaying the registered one.
	cacheCfg := runner.cacheCfg
	predHashByID := make(map[uuid.UUID]string)

	jobAlias := j.alias
	taskName := ""
	if taskModel != nil {
		taskName = taskModel.Name
	}
	// A quarantined replay hashes the baseline's job alias and task name.
	// The live catalog may have been renamed after the baseline ran.
	if runner.replay != nil {
		if runner.replay.Baseline.JobAlias != "" {
			jobAlias = runner.replay.Baseline.JobAlias
		}
		if runner.replay.Baseline.TaskName != "" {
			taskName = runner.replay.Baseline.TaskName
		}
	}

	// Volatile per-run env (CAESIUM_RUN_ID, the injected partition, …) is
	// deliberately excluded: only the step's declared env (after
	// ${CAESIUM_PARAM_*} substitution) and the resolved predecessor outputs
	// are identity. Interpolation happens here, before Compute, so two runs
	// with different params cannot cache-hit on a shared token. A replay
	// descriptor that omits ParamEnvInterpolation keeps the literal env.
	var interpolatedEnv map[string]string
	if runner.interpolateStepEnv() {
		var err error
		interpolatedEnv, err = jobdefruntime.InterpolateParamRefs(runner.spec.Env, snapshot.Params)
		if err != nil {
			return cacheCfg, taskHashInputArgs{}, nil, err
		}
	} else {
		interpolatedEnv = runner.spec.Env
	}
	mergedEnv := make(map[string]string, len(interpolatedEnv)+len(outputEnv))
	maps.Copy(mergedEnv, interpolatedEnv)
	maps.Copy(mergedEnv, outputEnv)

	var predHashes []string
	for _, predID := range predecessors[taskID] {
		if h, ok := l.taskHash(predID); ok {
			predHashes = append(predHashes, h)
			predHashByID[predID] = h
		}
	}

	// When digest pinning is on, fold the resolved content digest (not the
	// mutable tag) into the key. If resolution fails, bypass reuse and
	// publication and carry run-specific uncertainty into downstream hashes.
	//
	// The digest exists only to make a cache key miss on a moved tag, so it
	// is resolved only when caching is actually on: with the cache disabled
	// there is no key to protect and the registry round-trip would be pure
	// cost on every task.
	var resolvedImageDigest, unresolvedImageIdentity string
	if cacheCfg.Enabled {
		// A recorded digest wins, including when pinning is off. The worker
		// uses the same rule so a replay does not re-resolve a moved tag.
		if runner.replay != nil && runner.replay.Runtime.ResolvedImageDigest != "" {
			resolvedImageDigest = runner.replay.Runtime.ResolvedImageDigest
		} else if cacheCfg.PinDigests {
			// The engine the ROW froze, matching the distributed lane's
			// imagecheck.Resolve(ctx, taskRun.Engine, taskRun.Image, ...) — the
			// digest is folded into the cache key, so the two lanes must resolve
			// it against the same engine or one unit of work hashes differently
			// depending on which executor ran it.
			engineKind := runner.engineKind
			if engineKind == "" {
				engineKind = models.AtomEngineDocker
			}
			if digest, derr := j.digestResolver().Resolve(ctx, engineKind, runner.image, cacheCfg.DigestTTL); derr == nil {
				resolvedImageDigest = digest
			} else {
				unresolvedImageIdentity = uuid.NewString()
				log.Warn("cache bypassed: requested image digest could not be resolved", "task", taskName, "image", runner.image, "error", derr)
			}
		}
	}
	if imageIdentityChecksRequired && cacheCfg.Chain != cache.ChainValues && unresolvedImageIdentity == "" {
		if unknown, err := store.HasUnresolvedPredecessorImage(runID, taskID); unknown || err != nil {
			unresolvedImageIdentity = uuid.NewString()
			if err != nil {
				log.Warn("cache bypassed: predecessor image identity query failed", "task", taskName, "reason", "identity_query_failed", "error", err)
			} else {
				log.Warn("cache bypassed: transitive predecessor image identity unavailable", "task", taskName, "reason", "unresolved_predecessor")
			}
		}
	}
	runner.resolvedImageDigest = resolvedImageDigest
	kubeTarget, kubeSecretNamespace := jobdefruntime.KubernetesIdentity(runner.engineKind, runner.kubeMapping, mergedEnv)

	return cacheCfg, taskHashInputArgs{
		JobAlias:                  jobAlias,
		Namespace:                 snapshot.Namespace,
		TaskName:                  taskName,
		Image:                     runner.image,
		ResolvedImageDigest:       resolvedImageDigest,
		UnresolvedImageIdentity:   unresolvedImageIdentity,
		Command:                   runner.command,
		Env:                       mergedEnv,
		WorkDir:                   runner.spec.WorkDir,
		Mounts:                    runner.spec.Mounts,
		ResolvedVolumeMounts:      runner.spec.ResolvedVolumeMounts,
		Kubernetes:                runner.spec.Kubernetes,
		KubernetesTarget:          kubeTarget,
		KubernetesSecretNamespace: kubeSecretNamespace,
		PredecessorHashes:         predHashes,
		PredecessorOutputs:        predOutputs,
		RunParams:                 snapshot.Params,
		CacheVersion:              cacheCfg.Version,
		Chain:                     cacheCfg.Chain,
	}, predHashByID, nil
}

// acquireRateLimitFor consumes one rate-limit token for ONE UNIT OF WORK.
//
// taskID selects the RULE — declarations are per step, so every instance of a
// fanned step shares one. taskRef is the row a rejection parks, and it is a
// different thing: the catalog task id for an unfanned step, the instance's
// own TaskRun id for a fan-out instance. RateLimitTask refuses a catalog id
// that names N siblings (ErrAmbiguousTaskRun), so conflating the two both
// halted the run and, before that, let a whole group through on one token.
//
// One token per instance is what makes the local lane agree with the
// distributed ones: the claimer and the owner dispatcher each acquire per
// TaskRun row against the same catalog rule, so a `2 per minute` rule means
// two PARTITIONS a minute wherever the step runs. Acquiring once for the
// group meant a 1000-partition step consumed a single token locally and a
// thousand under a worker.
func (l *localRun) acquireRateLimitFor(taskID, taskRef uuid.UUID, partition string) (bool, time.Time, error) {
	ctx := l.ctx
	j := l.j
	store := l.store
	runID := l.runID
	rateLimiter := l.rateLimiter
	rule, ok, err := ratelimit.RuleForTask(ctx, store.DB(), runID, taskID)
	if err != nil {
		return false, time.Time{}, err
	}
	if !ok {
		return true, time.Time{}, nil
	}
	acquired, err := rateLimiter.AcquireInNamespace(ctx, rule.Namespace, rule.Resource, rule.Units, rule.Limit, rule.Window)
	if err != nil {
		return false, time.Time{}, err
	}
	if acquired {
		return true, time.Time{}, nil
	}

	now := time.Now().UTC()
	retryAfter := now.Add(ratelimit.RetryAfter(now, rule.Window))
	if err := store.RateLimitTask(ctx, runID, taskRef, retryAfter); err != nil {
		return false, time.Time{}, err
	}
	metrics.RunSkippedTotal.WithLabelValues(j.alias, "rate_limit").Inc()
	logArgs := []any{"job_id", j.id, "run_id", runID, "task_id", taskID, "resource", rule.Resource, "retry_after", retryAfter}
	if partition != "" {
		logArgs = append(logArgs, "partition", partition)
	}
	log.Info("task delayed by rate limit", logArgs...)
	return false, retryAfter, nil
}
