package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/caesium-cloud/caesium/internal/atom"
	"github.com/caesium-cloud/caesium/internal/atom/docker"
	"github.com/caesium-cloud/caesium/internal/atom/kubernetes"
	"github.com/caesium-cloud/caesium/internal/atom/podman"
	"github.com/caesium-cloud/caesium/internal/cache"
	"github.com/caesium-cloud/caesium/internal/callback"
	"github.com/caesium-cloud/caesium/internal/dispatch"
	"github.com/caesium-cloud/caesium/internal/imagecheck"
	"github.com/caesium-cloud/caesium/internal/incident"
	jobdefruntime "github.com/caesium-cloud/caesium/internal/jobdef/runtime"
	"github.com/caesium-cloud/caesium/internal/jobdef/secret"
	"github.com/caesium-cloud/caesium/internal/metrics"
	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/caesium-cloud/caesium/internal/replay"
	"github.com/caesium-cloud/caesium/internal/run"
	"github.com/caesium-cloud/caesium/pkg/container"
	"github.com/caesium-cloud/caesium/pkg/env"
	jobdefschema "github.com/caesium-cloud/caesium/pkg/jobdef"
	"github.com/caesium-cloud/caesium/pkg/log"
	pkgtask "github.com/caesium-cloud/caesium/pkg/task"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	taskFailurePolicyContinue = "continue"
)

var (
	secretLogDrainTimeout = run.SecretLogDrainTimeout
	secretLogAbortTimeout = run.SecretLogAbortTimeout
)

type runtimeExecutor struct {
	store             *run.Store
	taskTimeout       time.Duration
	continueOnFailure bool
	engineFactory     func(context.Context, models.AtomEngine) (atom.Engine, error)

	// localSink finalizes ClaimNext'd tasks against the local DB (unchanged from
	// Phase 1).  Dispatched tasks build an owner-routed sink per task instead.
	localSink CompletionSink
	// completePost is the seam the owner sink uses to POST to /internal/complete.
	// nil in production → defaults to dispatch.PostComplete; tests inject a fake.
	completePost   completePoster
	secretResolver secret.Resolver
	// isolationFetch reads the run owner's current isolation context for a
	// dispatched task's secret re-checks. nil in production → defaults to
	// dispatch.FetchIsolation; tests inject a fake owner.
	isolationFetch func(ctx context.Context, ownerBaseURL, token string, runID uuid.UUID) (*jobdefruntime.IsolationContext, error)
	// imageResolver is the digest resolver pinDigests uses. Nil falls back to
	// imagecheck.Default(); tests inject a stub so Create can be asserted
	// against a known digest without a registry.
	imageResolver *imagecheck.Resolver
}

func (e *runtimeExecutor) digestResolver() *imagecheck.Resolver {
	if e != nil && e.imageResolver != nil {
		return e.imageResolver
	}
	return imagecheck.Default()
}

func NewRuntimeExecutor(store *run.Store, taskTimeout time.Duration, failurePolicy string, resolvers ...secret.Resolver) TaskExecutor {
	if store == nil {
		panic("runtime executor requires run store")
	}
	var resolver secret.Resolver
	if len(resolvers) > 0 {
		resolver = resolvers[0]
	}

	return (&runtimeExecutor{
		store:             store,
		taskTimeout:       taskTimeout,
		continueOnFailure: normalizeTaskFailurePolicy(failurePolicy) == taskFailurePolicyContinue,
		engineFactory:     defaultNewEngine,
		localSink:         NewLocalSink(store),
		secretResolver:    resolver,
	}).Execute
}

// sinkFor selects the completion sink for a task.  Dispatched tasks (carrying
// owner metadata in their context) route their terminal outcome back to the
// owner via /internal/complete; ClaimNext'd tasks complete locally exactly as
// in Phase 1.  When run-owner mode is off there is never any dispatchMeta, so
// the local sink is always selected and behavior is byte-identical.
func (e *runtimeExecutor) sinkFor(ctx context.Context) CompletionSink {
	if meta, ok := dispatchMetaFrom(ctx); ok {
		return newOwnerSink(meta, e.completePost)
	}
	return e.localSink
}

func (e *runtimeExecutor) Execute(ctx context.Context, taskRun *models.TaskRun) {
	if taskRun == nil {
		return
	}

	// Select the completion sink once per task: owner-routed for dispatched
	// tasks, local DB writes for ClaimNext'd tasks.
	sink := e.sinkFor(ctx)

	deadline, err := e.store.TaskExecutionDeadlineForRun(ctx, taskRun.JobRunID, taskRun.ID)
	if err != nil {
		err = fmt.Errorf("load frozen task deadlines: %w", err)
		log.Error("failed to load worker task deadlines", "task_id", taskRun.TaskID, "run_id", taskRun.JobRunID, "error", err)
		if persistErr := sink.Failed(ctx, taskRun, err); persistErr != nil && !errors.Is(persistErr, run.ErrTaskClaimMismatch) {
			log.Error("failed to persist task deadline load failure", "run_id", taskRun.JobRunID, "task_id", taskRun.TaskID, "error", persistErr)
		}
		return
	}
	effectiveTaskTimeout := deadline.TaskTimeout
	if effectiveTaskTimeout == 0 {
		effectiveTaskTimeout = e.taskTimeout
	}
	timeouts := executionTimeouts{
		taskTimeout: effectiveTaskTimeout,
		runTimeout:  deadline.RunTimeout,
		taskID:      taskRun.TaskID.String(),
	}
	if deadline.RunTimeout > 0 {
		timeouts.runDeadline = deadline.RunStarted.Add(deadline.RunTimeout)
		if e.deferRunDeadline(taskRun, timeouts, "before_execution", time.Now()) {
			// The run owner owns the atomic run-timeout transition. Sending this
			// through the ordinary task-failure sink would lose the typed cause and
			// could apply failure-policy cascades before the owner fails every
			// unfinished task together.
			return
		}
	}

	if len(taskRun.GateConfig) > 0 {
		if err := e.awaitApproval(ctx, taskRun, timeouts); err != nil {
			if ctx.Err() == nil && !errors.Is(err, context.DeadlineExceeded) {
				if persistErr := sink.Failed(ctx, taskRun, err); persistErr != nil && !errors.Is(persistErr, run.ErrTaskClaimMismatch) {
					log.Error("persist approval outcome", "run_id", taskRun.JobRunID, "task_id", taskRun.TaskID, "error", persistErr)
				}
				// The durable status distinguishes rejection and timeout-fail
				// from timeout-skip, including after an owner handoff.
				e.haltRunAfterFailure(taskRun)
			}
			return
		}
	}
	jobAlias := ""
	resolveJobAlias := func() string {
		if jobAlias != "" {
			return jobAlias
		}

		var result struct {
			Alias string
		}
		if err := e.store.DB().
			Table("job_runs").
			Select("jobs.alias AS alias").
			Joins("join jobs on jobs.id = job_runs.job_id").
			Where("job_runs.id = ?", taskRun.JobRunID).
			Take(&result).Error; err == nil && strings.TrimSpace(result.Alias) != "" {
			jobAlias = result.Alias
			return jobAlias
		}

		jobAlias = "unknown"
		return jobAlias
	}

	var descriptor *models.TaskExecutionDescriptor
	if taskRun.Quarantine {
		if !taskRun.ReplaySafe {
			err := fmt.Errorf("quarantined replay task is not replay safe: task %s", taskRun.TaskID)
			log.Error("refusing unsafe quarantined worker task", "task_id", taskRun.TaskID, "run_id", taskRun.JobRunID, "error", err)
			if persistErr := sink.Failed(ctx, taskRun, err); persistErr != nil && !errors.Is(persistErr, run.ErrTaskClaimMismatch) {
				log.Error("failed to persist replay-safe guard failure", "run_id", taskRun.JobRunID, "task_id", taskRun.TaskID, "error", persistErr)
			}
			return
		}
		// Addressed by the TaskRun PRIMARY KEY, not the catalog task id: a
		// quarantined replay of a fanned baseline materializes N sibling rows
		// under one task id, each carrying its own frozen descriptor, and the
		// task-id form resolved that to an arbitrary sibling.
		loaded, descErr := e.store.TaskExecutionDescriptor(ctx, taskRun.JobRunID, taskRun.ID)
		if descErr != nil {
			err := fmt.Errorf("replay descriptor unavailable for quarantined task: %w", descErr)
			log.Error("failed to load replay descriptor for worker task", "task_id", taskRun.TaskID, "run_id", taskRun.JobRunID, "error", err)
			if persistErr := sink.Failed(ctx, taskRun, err); persistErr != nil && !errors.Is(persistErr, run.ErrTaskClaimMismatch) {
				log.Error("failed to persist replay descriptor failure", "run_id", taskRun.JobRunID, "task_id", taskRun.TaskID, "error", persistErr)
			}
			return
		}
		descriptor = loaded
		if descriptor.Baseline.JobAlias != "" {
			jobAlias = descriptor.Baseline.JobAlias
		}
	}

	// Load the task model to get retry configuration.
	var taskModel models.Task
	hasTaskModel := e.store.DB().First(&taskModel, "id = ?", taskRun.TaskID).Error == nil
	taskName := taskRun.TaskID.String()
	if hasTaskModel && taskModel.Name != "" {
		taskName = taskModel.Name
	}
	if descriptor != nil && descriptor.Baseline.TaskName != "" {
		taskName = descriptor.Baseline.TaskName
	}

	// fanOut is the step's fan-out scheduling metadata. It is NOT part of the
	// cache identity (only the per-instance partition is); it is read here for
	// the injected env var's name, which fanOut.env may rename and which the
	// local lane already honours.
	var fanOut *jobdefschema.FanOut
	if hasTaskModel {
		decoded, foErr := jobdefruntime.DecodeFanOutConfig(taskModel.FanOutConfig)
		if foErr != nil {
			log.Warn("failed to decode fanOut config for worker task", "task_id", taskRun.TaskID, "error", foErr)
		} else {
			fanOut = decoded
		}
	}

	var atomSpec container.Spec
	if descriptor != nil {
		atomSpec = descriptor.ContainerSpec
		if atomSpec.Kubernetes == nil && descriptor.KubernetesSpec != nil {
			atomSpec.Kubernetes = descriptor.KubernetesSpec
		}
	} else {
		var err error
		atomSpec, err = e.loadAtomSpec(taskRun.AtomID)
		if err != nil {
			log.Error("failed to load atom spec for worker task", "task_id", taskRun.TaskID, "atom_id", taskRun.AtomID, "error", err)
			if persistErr := sink.Failed(ctx, taskRun, err); persistErr != nil && !errors.Is(persistErr, run.ErrTaskClaimMismatch) {
				log.Error("failed to persist atom spec load failure", "run_id", taskRun.JobRunID, "task_id", taskRun.TaskID, "error", persistErr)
			}
			return
		}
	}
	runParams, runNamespace, err := e.loadRunInputs(taskRun.JobRunID)
	if err != nil {
		log.Error("failed to load run params for worker task", "task_id", taskRun.TaskID, "run_id", taskRun.JobRunID, "error", err)
		if persistErr := sink.Failed(ctx, taskRun, err); persistErr != nil && !errors.Is(persistErr, run.ErrTaskClaimMismatch) {
			log.Error("failed to persist run param load failure", "run_id", taskRun.JobRunID, "task_id", taskRun.TaskID, "error", persistErr)
		}
		return
	}

	// Substitute ${CAESIUM_PARAM_*} in the step-declared env before hashing and
	// before container create. Quarantined replay honors the capability bit
	// frozen on the baseline descriptor: descriptors captured before this
	// feature must keep the literal env semantics that historically executed.
	if descriptor == nil || descriptor.Runtime.ParamEnvInterpolation {
		interpolatedEnv, interpolateErr := jobdefruntime.InterpolateParamRefs(atomSpec.Env, runParams)
		if interpolateErr != nil {
			log.Error("failed to interpolate run params in step env", "task_id", taskRun.TaskID, "run_id", taskRun.JobRunID, "error", interpolateErr)
			if persistErr := sink.Failed(ctx, taskRun, interpolateErr); persistErr != nil && !errors.Is(persistErr, run.ErrTaskClaimMismatch) {
				log.Error("failed to persist env interpolation failure", "run_id", taskRun.JobRunID, "task_id", taskRun.TaskID, "error", persistErr)
			}
			return
		}
		atomSpec.Env = interpolatedEnv
	}

	// The run namespace's Kubernetes mapping (identity-and-access C1), read
	// once for this execution from this node's policy before its cache
	// identity and held across its retries: the pod target, the cache key, the
	// recorded descriptor, the namespace relative secret://k8s references read
	// in, and the published result all come from this one policy revision. A
	// Kubernetes task whose target cannot be known fails as a configuration
	// failure, never retried.
	//
	// A task dispatched with its owner's isolation context reads the mapping
	// from that context, never from this node's policy (§10.1); a context
	// resolved for another namespace is refused.
	kubeMapping, mappingErr := e.kubernetesMapping(ctx, runNamespace, taskRun.Engine)
	if mappingErr != nil {
		log.Error("worker task kubernetes target refused", "task_id", taskRun.TaskID, "run_id", taskRun.JobRunID, "namespace", runNamespace, "error", mappingErr)
		e.reportInputFailure(ctx, sink, taskRun, mappingErr, timeouts)
		return
	}
	if err := e.store.RecordTaskKubernetesTarget(taskRun.JobRunID, taskRun.ID, kubeMapping, taskRun.ExecutionDescriptor); err != nil {
		log.Warn("failed to record task kubernetes target on its descriptor", "task_id", taskRun.TaskID, "run_id", taskRun.JobRunID, "error", err)
	}

	// Namespace secret rules, read from this node's policy for the run's
	// persisted namespace, are checked before the cache lookup so a reference
	// the namespace no longer allows is never served from cache (and again
	// right before the lookup). A denial is a configuration failure: reported
	// once, never retried.
	if e.secretsDenied(ctx, sink, taskRun, runNamespace, kubeMapping, atomSpec, timeouts, false) {
		return
	}

	// Capture execution inputs before any identity or cache work. The absolute
	// run deadline applies to acquisition; the per-attempt timer starts only
	// when executeTask begins an actual attempt.
	acquisitionCtx, acquisitionCancel := runCompletionContext(ctx, timeouts)
	matchFrom := run.PartitionMatchFrom(taskRun.ExecutionDescriptor)
	if descriptor != nil {
		matchFrom = descriptor.DAG.MatchFrom
	}
	inputs, inputErr := e.store.InstanceExecutionInputs(acquisitionCtx, taskRun.JobRunID, taskRun.TaskID, matchFrom, taskRun.PartitionValue)
	acquisitionCancel()
	if inputErr != nil {
		e.reportInputFailure(ctx, sink, taskRun, fmt.Errorf("acquire predecessor execution inputs: %w", inputErr), timeouts)
		return
	}
	outputEnv, outputEnvErr := pkgtask.BuildOutputEnv(inputs.OutputsByName)
	if outputEnvErr != nil {
		e.reportInputFailure(ctx, sink, taskRun, outputEnvErr, timeouts)
		return
	}
	if ctx.Err() != nil || e.deferRunDeadline(taskRun, timeouts, "after_input_acquisition", time.Now()) {
		return
	}

	// Cache check: attempt to satisfy the task from cache before container execution.
	var cacheStore *cache.Store
	var cacheHash string
	// resolvedImageDigest is the content digest folded into cacheHash when
	// pinning is on; empty otherwise. Reused when caching the result.
	var resolvedImageDigest, unresolvedImageIdentity string
	// hashInputBlob is the canonical secret-redacted decomposition of the
	// HashInput; reused when caching the result so a cache hit can be explained.
	var hashInputBlob []byte
	cacheCfg := jobdefschema.CacheConfig{
		Enabled:    taskRun.CacheEnabled,
		TTL:        taskRun.CacheTTL,
		Version:    taskRun.CacheVersion,
		PinDigests: taskRun.CachePinDigests,
		DigestTTL:  taskRun.CacheDigestTTL,
		// Scheduler-set on the row (internal/run/store.go) so a worker builds
		// the SAME identity key as local execution. An empty CacheChain — every
		// row written before the column existed — means transitive, whose hash
		// is byte-identical to the pre-chain era.
		Chain:    taskRun.CacheChain,
		TTLNever: taskRun.CacheTTLNever,
	}
	// A fanned instance's identity hash is persisted whether or not caching is
	// on, exactly as the local lane does (internal/job/job.go's per-instance
	// dispatch computes and writes it outside its `if cacheCfg.Enabled` block).
	// The hash is what makes ONE PARTITION addressable — `caesium receipt get`,
	// `caesium why --partition`, `run retry --partition` and the receipt's
	// per-partition attestation all match on it — and caching is only one of its
	// consumers. Gating the write on caching meant a distributed run with the
	// cache off left every instance row's hash empty, so the partitions of a
	// group were no longer distinguishable units of work.
	//
	// Caching still gates what caching owns: the lookup below and the publish
	// after a successful run.
	needsIdentityHash := cacheCfg.Enabled || run.IsFanOutInstance(taskRun)
	if cacheCfg.Chain != cache.ChainValues && workerImageIdentityChecksRequired(taskRun, descriptor) {
		if unknown, err := e.store.HasUnresolvedPredecessorImage(taskRun.JobRunID, taskRun.TaskID); unknown || err != nil {
			unresolvedImageIdentity = uuid.NewString()
			needsIdentityHash = true
			if err != nil {
				log.Warn("cache bypassed: predecessor image identity query failed", "task_id", taskRun.TaskID, "reason", "identity_query_failed", "error", err)
			} else {
				log.Warn("cache bypassed: transitive predecessor image identity unavailable", "task_id", taskRun.TaskID, "reason", "unresolved_predecessor")
			}
		}
	}
	if needsIdentityHash {
		if cacheCfg.Enabled && unresolvedImageIdentity == "" {
			cacheStore = cache.NewStore(e.store.DB())
		}

		// Look up job alias for hash computation.
		cacheJobAlias := resolveJobAlias()

		// Build merged env for hashing, excluding volatile per-run vars.
		// atomSpec.Env is already ${CAESIUM_PARAM_*}-interpolated above.
		mergedEnv := make(map[string]string, len(atomSpec.Env))
		maps.Copy(mergedEnv, atomSpec.Env)
		if len(outputEnv) > 0 {
			maps.Copy(mergedEnv, outputEnv)
		}

		// When digest pinning is on, resolve the image tag to its content
		// digest and fold the digest into the cache key. Unresolved identity
		// bypasses cache reuse/publication and changes transitive downstream keys.
		//
		// Gated on cacheCfg.Enabled, matching the local lane's
		// resolveTaskCacheIdentity (`if cacheCfg.Enabled && cacheCfg.PinDigests`):
		// the digest exists only to make a cache key miss on a moved tag, so with
		// the cache off there is no key to protect. It must also stay empty here
		// or the two lanes would fold DIFFERENT fields into one partition's
		// identity and the same unit of work would hash differently depending on
		// which executor ran it.
		if cacheCfg.Enabled {
			if descriptor != nil && descriptor.Runtime.ResolvedImageDigest != "" {
				resolvedImageDigest = descriptor.Runtime.ResolvedImageDigest
			} else if cacheCfg.PinDigests {
				if digest, derr := e.digestResolver().Resolve(ctx, taskRun.Engine, taskRun.Image, cacheCfg.DigestTTL); derr == nil {
					resolvedImageDigest = digest
				} else {
					unresolvedImageIdentity = uuid.NewString()
					cacheStore = nil
					log.Warn("cache bypassed: requested image digest could not be resolved", "task_id", taskRun.TaskID, "image", taskRun.Image, "error", derr)
				}
			}
		}

		kubeTarget, kubeSecretNamespace := jobdefruntime.KubernetesIdentity(taskRun.Engine, kubeMapping, mergedEnv)
		hashInput := cache.HashInput{
			JobAlias:                  cacheJobAlias,
			Namespace:                 runNamespace,
			TaskName:                  taskName,
			Image:                     taskRun.Image,
			ResolvedImageDigest:       resolvedImageDigest,
			UnresolvedImageIdentity:   unresolvedImageIdentity,
			Command:                   parseTaskCommand(taskRun.Command),
			Env:                       mergedEnv,
			WorkDir:                   atomSpec.WorkDir,
			Mounts:                    atomSpec.Mounts,
			ResolvedVolumeMounts:      atomSpec.ResolvedVolumeMounts,
			Kubernetes:                atomSpec.Kubernetes,
			KubernetesTarget:          kubeTarget,
			KubernetesSecretNamespace: kubeSecretNamespace,
			PredecessorHashes:         inputs.Hashes,
			PredecessorOutputs:        inputs.OutputsByName,
			RunParams:                 runParams,
			Partition:                 taskRun.PartitionValue,
			PartitionFingerprint:      taskRun.PartitionFingerprint,
			// All three partition fields, exactly as the local lane sets them
			// (internal/job/job.go). Dropping the attributes here would let the
			// two lanes disagree about one instance's cache identity, so the same
			// unit of work would hash differently depending on which executor ran
			// it — a permanent cache miss that looks like cache flakiness.
			PartitionAttributes: decodePartitionAttributes(taskRun.PartitionAttributes),
			// The chain mode, exactly as the local lane sets it. Dropping it
			// here would let the two lanes fold DIFFERENT fields into one task's
			// identity, so the same unit of work would hash differently
			// depending on which executor ran it.
			Chain:        cacheCfg.Chain,
			CacheVersion: cacheCfg.Version,
		}
		cacheHash = hashInput.Compute()
		// Serialize the decomposed input to a canonical, secret-redacted blob so
		// a distributed worker persists the same field-by-field record the local
		// path does (the worker rebuilds the identical HashInput from the
		// scheduler-propagated TaskRun + predecessor data). A serialization
		// failure is non-fatal — the hash is still written without the blob.
		blob, blobErr := hashInput.CanonicalJSON(cacheHash)
		if blobErr != nil {
			if unresolvedImageIdentity != "" {
				if persistErr := sink.Failed(ctx, taskRun, fmt.Errorf("serialize unresolved image identity: %w", blobErr)); persistErr != nil {
					log.Error("failed to persist identity serialization failure", "error", persistErr)
				}
				return
			}
			log.Warn("cache: failed to serialize hash-input blob", "task_id", taskRun.TaskID, "error", blobErr)
			blob = nil
		}
		hashInputBlob = blob
		// Address the INSTANCE, not the catalog task: SetTaskHashWithBlob resolves
		// its reference through loadTaskRunByIDOrUnique, so a fanned step's
		// catalog id names N rows and the write is refused — the instance's own
		// hash and hash-input blob would never land, leaving `caesium why
		// --partition`, `receipt get` and `run retry --partition` with no identity
		// to match. The descriptor write below already passes taskRun.ID.
		if err := e.store.SetTaskHashWithBlob(taskRun.JobRunID, taskRun.ID, cacheHash, resolvedImageDigest, hashInputBlob); err != nil {
			if unresolvedImageIdentity != "" {
				if persistErr := sink.Failed(ctx, taskRun, fmt.Errorf("persist unresolved image identity: %w", err)); persistErr != nil {
					log.Error("failed to persist identity failure", "error", persistErr)
				}
				return
			}
			log.Warn("cache: failed to persist task hash", "task_id", taskRun.TaskID, "hash", cacheHash, "error", err)
		}
		if err := e.store.UpdateTaskExecutionDescriptorInputs(taskRun.JobRunID, taskRun.ID, inputs.DescriptorOutputs, inputs.DescriptorHashes, cacheHash, resolvedImageDigest, hashInputBlob); err != nil {
			if unresolvedImageIdentity != "" {
				if persistErr := sink.Failed(ctx, taskRun, fmt.Errorf("persist unresolved image execution descriptor: %w", err)); persistErr != nil {
					log.Error("failed to persist descriptor identity failure", "error", persistErr)
				}
				return
			}
			log.Warn("cache: failed to persist task execution descriptor inputs", "task_id", taskRun.TaskID, "error", err)
		}

		if cacheStore != nil {
			// Recheck with a fresh scope right before the lookup: input
			// acquisition and digest resolution above can block, and a rule
			// revoked meanwhile must not let the cached result through.
			if e.secretsDenied(ctx, sink, taskRun, runNamespace, kubeMapping, atomSpec, timeouts, true) {
				return
			}
			entry, found, getErr := cacheStore.Get(cacheHash)
			// A cache entry with no recorded partition list (nil, not merely
			// empty — see cache.Entry.Partitions) is ambiguous for a task with a
			// downstream fan-out consumer: it might be a pre-fan-out entry (or
			// one written before the parser learned to record an explicit `[]`)
			// that never had the chance to record one. The worker is the only
			// place that can still choose to run the container for real, so
			// decide HERE, before ever reporting a cache hit — once this reports
			// "cached" to the owner (in-memory or SQL), the container is never
			// coming back. Treat the combination as a miss, exactly like `found`
			// were false; ordinary tasks are unaffected since
			// HasAnyFanOutConsumerForRun/HasFanOutSuccessor are false for them.
			//
			// BOTH lookup errors below fail CLOSED — treat the hit as a MISS, exactly
			// as a cacheStore.Get error already does in this same block. An
			// inconclusive answer from either query would otherwise let an
			// unrecorded-partitions entry resolve "cached" on a run that DOES use
			// fan-out: the group expands to nothing and the consumer is silently
			// skipped via onEmpty — the exact collapse this gate exists to prevent.
			// The cost of failing closed is one extra execution of this task on a
			// rare transient read error; the cost of failing open is a silently
			// empty group. (The per-run pre-filter is still what keeps ordinary
			// hits cheap — it only changes what happens when that query ERRORS.)
			if found && entry.Partitions == nil {
				hasAnyFanOut, hafErr := e.store.HasAnyFanOutConsumerForRun(taskRun.JobRunID)
				switch {
				case hafErr != nil:
					log.Warn("cache: failed to check whether this run uses fan-out; treating the hit as unusable (fail closed)",
						"task_id", taskRun.TaskID, "hash", cacheHash, "error", hafErr)
					found = false
				case hasAnyFanOut:
					hasConsumer, hcErr := e.store.HasFanOutSuccessor(taskRun.JobRunID, taskRun.TaskID)
					switch {
					case hcErr != nil:
						log.Warn("cache: failed to check for a fan-out consumer; treating the hit as unusable (fail closed)",
							"task_id", taskRun.TaskID, "hash", cacheHash, "error", hcErr)
						found = false
					case hasConsumer:
						log.Info("cache: no partition list recorded on the cache entry; re-running producer to record one",
							"task_id", taskRun.TaskID, "hash", cacheHash)
						found = false
					}
				}
			}
			if getErr != nil {
				log.Warn("cache: lookup failed", "task_id", taskRun.TaskID, "hash", cacheHash, "error", getErr)
			} else if found {
				// Cache resolution can outlive the run budget. Recheck the durable
				// absolute deadline immediately before the cached terminal write;
				// publishing the hit would otherwise release successors after the
				// run timeout had already won.
				if e.deferRunDeadline(taskRun, timeouts, "cache_completion", time.Now()) {
					// See the initial deadline check above: only the run owner may
					// publish the typed, all-task run-timeout transition.
					return
				}
				log.Info("cache hit for worker task", "task_id", taskRun.TaskID, "hash", cacheHash, "cached_run_id", entry.RunID)
				source := run.CacheHitSource{
					RunID:     entry.RunID,
					CreatedAt: entry.CreatedAt,
					ExpiresAt: entry.ExpiresAt,
				}
				reportCtx, reportCancel := runCompletionContext(ctx, timeouts)
				// A cache hit is a completion, and for a fan-out producer it is
				// the completion that must still expand the group: the cached
				// partition list stands in for the container output nobody ran.
				var cacheErr error
				if withParts, ok := sink.(cachedPartitionSink); ok && len(entry.Partitions) > 0 {
					cacheErr = withParts.CachedWithPartitions(reportCtx, taskRun, source, entry.Result, entry.Output, entry.BranchSelections, entry.Partitions)
				} else {
					cacheErr = sink.Cached(reportCtx, taskRun, source, entry.Result, entry.Output, entry.BranchSelections)
				}
				reportCancel()
				if err := cacheErr; err != nil {
					if errors.Is(err, run.ErrTaskClaimMismatch) {
						log.Info("worker task claim changed during cache hit", "task_id", taskRun.TaskID, "run_id", taskRun.JobRunID)
						return
					}
					if e.deferRunDeadline(taskRun, timeouts, "cache_report", time.Now()) {
						return
					}
					if errors.Is(err, errOwnerCompletionNotDelivered) || errors.Is(err, context.Canceled) || (ctx.Err() != nil && errors.Is(err, ctx.Err())) {
						log.Info("worker cache completion canceled", "task_run_id", taskRun.ID, "run_id", taskRun.JobRunID, "error", err)
						return
					}
					if errors.Is(err, dispatch.ErrCompletionApplicationRejected) {
						e.reportTaskFailure(ctx, sink, taskRun, err, timeouts)
						return
					}
					log.Error("cache: failed to persist cache hit", "task_id", taskRun.TaskID, "error", err)
					// Fall through to normal execution on persistence failure.
				} else {
					if !taskRun.Quarantine {
						metrics.TaskCacheHitsTotal.WithLabelValues(cacheJobAlias, taskName).Inc()
					}
					return
				}
			}
		}
	}

	maxAttempts := max(taskRun.MaxAttempts, 1)
	currentAttempt := max(taskRun.Attempt, 1)

	var lastErr error
	for attempt := currentAttempt; attempt <= maxAttempts; attempt++ {
		emitted, execErr := e.executeTask(ctx, taskRun, sink, atomSpec, runParams, outputEnv, resolveJobAlias(), runNamespace, kubeMapping, descriptor, fanOut, resolvedImageDigest, timeouts, attempt >= maxAttempts)
		// executeTask performs log parsing, schema checks, and data assertions
		// after the atom exits. Any of those can return an ordinary error after
		// the absolute run budget expired. Classify at this central seam before
		// retry/reset or sink.Failed so the owner retains sole ownership of the
		// atomic run-timeout transition. A claim mismatch remains authoritative:
		// this worker no longer owns any result, including a timeout result.
		if execErr != nil && !errors.Is(execErr, run.ErrTaskClaimMismatch) {
			if deadlineErr := timeouts.runDeadlineError(time.Now()); deadlineErr != nil {
				execErr = deadlineErr
			}
		}
		if execErr == nil {
			// Store successful result in cache, including any partition list this
			// producer emitted: a later hit replays the result without running
			// the container that printed the markers, so the entry is the only
			// place the group's shape can come from.
			if cacheStore != nil && cacheHash != "" && !taskRun.Quarantine {
				e.storeCacheEntry(cacheStore, cacheCfg, cacheHash, resolvedImageDigest, hashInputBlob, taskRun, resolveJobAlias(), emitted)
			} else if taskRun.Quarantine && cacheStore != nil && cacheHash != "" {
				log.Info("quarantined worker task skipped cache publication", "task_id", taskRun.TaskID, "hash", cacheHash)
			}
			return
		}

		if errors.Is(execErr, run.ErrTaskClaimMismatch) {
			log.Info("worker task claim changed; skipping execution result", "task_id", taskRun.TaskID, "run_id", taskRun.JobRunID)
			return
		}

		if errors.Is(execErr, errTaskStartNotPersisted) || errors.Is(execErr, errOwnerCompletionNotDelivered) || errors.Is(execErr, context.Canceled) || (ctx.Err() != nil && errors.Is(execErr, ctx.Err())) {
			log.Info("worker task canceled", "task_id", taskRun.TaskID, "run_id", taskRun.JobRunID)
			return
		}

		lastErr = execErr
		// A namespace secret denial (the policy changed after the before-cache
		// check) is permanent until the policy changes again: no retry.
		if run.IsRunDeadlineError(execErr) || errors.Is(execErr, dispatch.ErrCompletionApplicationRejected) || errors.Is(execErr, secret.ErrSecretDenied) {
			break
		}

		// No more attempts — break to failure handling.
		if attempt >= maxAttempts {
			break
		}

		// Compute retry delay (retryDelay * 2^(attempt-1) if backoff, else retryDelay).
		var retryModel *models.Task
		if hasTaskModel {
			retryModel = &taskModel
		}
		delay := workerRetryDelay(descriptor, retryModel, attempt)

		log.Info("retrying worker task", "run_id", taskRun.JobRunID, "task_id", taskRun.TaskID, "attempt", attempt, "next_attempt", attempt+1, "delay", delay, "error", lastErr)

		if !taskRun.Quarantine {
			metrics.TaskRetriesTotal.WithLabelValues(resolveJobAlias(), taskRun.TaskID.String(), strconv.Itoa(attempt)).Inc()
		}

		// Address the INSTANCE, not the catalog task: RetryTaskClaimed resolved
		// its reference through loadTaskRunByIDOrUnique, so a fanned step's
		// catalog id named N rows and the reset was refused (ErrAmbiguousTaskRun)
		// — silently, because the failure is only logged.
		//
		// It is also the CLAIM-HOLDING reset. RetryTaskClaimed re-pends the row,
		// but StartTaskClaimed only starts a row that is `running`, so the very
		// next attempt tore its container down with ErrTaskClaimMismatch and
		// abandoned the task — the worker's in-process retry budget was
		// unreachable on both lanes. This worker never released the claim and is
		// about to launch the next container itself, so the row stays running and
		// claimed between attempts.
		if retryErr := e.store.RetryTaskClaimedInstance(taskRun.JobRunID, taskRun.ID, attempt+1, taskRun.ClaimedBy); retryErr != nil {
			if errors.Is(retryErr, run.ErrTaskClaimMismatch) {
				log.Info("worker task claim changed before retry persistence", "task_id", taskRun.TaskID, "run_id", taskRun.JobRunID)
				return
			}
			log.Error("failed to persist worker task retry state", "run_id", taskRun.JobRunID, "task_id", taskRun.TaskID, "error", retryErr)
		}

		// Update local attempt counter and sleep before the next attempt.
		// Lease renewal during the delay is handled by the per-node batched renewal
		// ticker on the Worker.
		taskRun.Attempt = attempt + 1
		if delay > 0 {
			e.sleepRetryDelay(ctx, delay)
		}

		if ctx.Err() != nil {
			return
		}
	}

	// The run owner enforces the same durable absolute deadline and atomically
	// fails the JobRun plus every unfinished TaskRun. Reporting this as an
	// ordinary task failure first would run failure-policy cascades and turn
	// pending work into dependency skips before the timeout transaction can
	// truthfully resolve it. A resumed owner uses the same anchor, so this does
	// not grant fresh time if the original owner disappears at the boundary.
	if run.IsRunDeadlineError(lastErr) {
		e.deferRunDeadline(taskRun, timeouts, "after_attempt", time.Now())
		return
	}

	e.reportTaskFailure(ctx, sink, taskRun, lastErr, timeouts)
}

// reportInputFailure refuses terminal writes when acquisition outlived its
// ownership or absolute run window. The owner remains authoritative for both.
// secretsDenied runs the namespace secret allow-check over every reference
// in spec with a scope read from this node's policy now — or, for a task
// dispatched with its owner's isolation context, from that context (recheck:
// from the owner's current rules) — and reports a denial as a terminal input
// failure (true). It runs before the cache lookup, so a reference the
// namespace no longer allows is never served from cache.
func (e *runtimeExecutor) secretsDenied(ctx context.Context, sink CompletionSink, taskRun *models.TaskRun, runNamespace string, kubeMapping atom.KubeTarget, spec container.Spec, timeouts executionTimeouts, recheck bool) bool {
	err := jobdefruntime.CheckContainerSpecSecretsAllowed(e.secretScope(ctx, taskRun, runNamespace, kubeMapping, recheck), spec)
	if err == nil {
		return false
	}
	log.Error("worker task secret reference denied", "task_id", taskRun.TaskID, "run_id", taskRun.JobRunID, "namespace", runNamespace, "error", err)
	e.reportInputFailure(ctx, sink, taskRun, err, timeouts)
	return true
}

// errIsolationNamespace is matched by a refusal to run a dispatched task whose
// isolation context was resolved for a namespace other than its run's. The
// message carries secret.DeniedMarker so the failure is classified config.
var errIsolationNamespace = errors.New("isolation context " + secret.DeniedMarker + " of the run")

// dispatchedIsolation returns the owner's isolation context for a task
// dispatched with one (nil otherwise: a pulled task, or an owner serving no
// policy file or predating the context).
func dispatchedIsolation(ctx context.Context) (*jobdefruntime.IsolationContext, dispatchMeta) {
	meta, ok := dispatchMetaFrom(ctx)
	if !ok {
		return nil, dispatchMeta{}
	}
	return meta.Isolation, meta
}

// kubernetesMapping is the run namespace's Kubernetes mapping for this
// execution: from the owner's isolation context when the task carries one,
// else from this node's policy (jobdefruntime.KubernetesMapping).
func (e *runtimeExecutor) kubernetesMapping(ctx context.Context, runNamespace string, engine models.AtomEngine) (atom.KubeTarget, error) {
	isolation, _ := dispatchedIsolation(ctx)
	if isolation == nil {
		return jobdefruntime.KubernetesMapping(runNamespace, engine, false)
	}
	if models.NamespaceOrDefault(isolation.Namespace) != models.NamespaceOrDefault(runNamespace) {
		return atom.KubeTarget{}, fmt.Errorf("%w %q: resolved for namespace %q", errIsolationNamespace, runNamespace, isolation.Namespace)
	}
	return isolation.KubernetesMapping(engine)
}

// podTarget is the target an engine request carries: with the owner's
// isolation context, an unmapped Kubernetes pod runs in the owner's default
// namespace rather than this worker's.
func (e *runtimeExecutor) podTarget(ctx context.Context, engine models.AtomEngine, mapping atom.KubeTarget) atom.KubeTarget {
	if isolation, _ := dispatchedIsolation(ctx); isolation != nil {
		return isolation.PodTarget(engine, mapping)
	}
	return jobdefruntime.PodTarget(engine, mapping)
}

// secretScope scopes the secret resolver to the run namespace. A pulled task
// (or one from an owner that sent no context) reads this node's policy at every
// check. A task dispatched with its owner's isolation context never does: the
// first check uses the dispatched rules, and every re-check (consultOwner —
// right before the cache lookup, resolution, replay verification) asks the
// owner for its current rules, so a revocation since the dispatch applies; an
// owner that cannot be asked denies.
func (e *runtimeExecutor) secretScope(ctx context.Context, taskRun *models.TaskRun, runNamespace string, kubeMapping atom.KubeTarget, consultOwner bool) *secret.ScopedResolver {
	isolation, meta := dispatchedIsolation(ctx)
	if isolation == nil {
		return secret.ForNamespaceTarget(e.secretResolver, runNamespace, kubeMapping.Namespace)
	}
	var current func() (secret.IsolationRules, error)
	if consultOwner {
		fetch := e.isolationFetch
		if fetch == nil {
			fetch = dispatch.FetchIsolation
		}
		current = func() (secret.IsolationRules, error) {
			fresh, err := fetch(ctx, meta.OwnerBaseURL, meta.Token, taskRun.JobRunID)
			if err != nil {
				log.Warn("worker task cannot read its owner's isolation context; denying its secret references",
					"task_id", taskRun.TaskID, "run_id", taskRun.JobRunID, "owner", meta.OwnerBaseURL, "error", err)
				return secret.IsolationRules{}, err
			}
			return fresh.SecretRules(), nil
		}
	}
	return secret.ForIsolation(e.secretResolver, runNamespace, isolation.SecretReadNamespace, isolation.SecretRules(), current)
}

func (e *runtimeExecutor) reportInputFailure(ctx context.Context, sink CompletionSink, taskRun *models.TaskRun, failure error, timeouts executionTimeouts) {
	if errors.Is(failure, run.ErrTaskClaimMismatch) || ctx.Err() != nil || e.deferRunDeadline(taskRun, timeouts, "input_failure", time.Now()) {
		return
	}
	if err := e.store.EnsureTaskRunStartable(taskRun.JobRunID, taskRun.ID, taskRun.ClaimedBy); err != nil {
		log.Info("worker input failure no longer has a startable claim", "task_run_id", taskRun.ID, "error", err)
		return
	}
	if ctx.Err() != nil || e.deferRunDeadline(taskRun, timeouts, "input_failure_report", time.Now()) {
		return
	}
	e.reportTaskFailure(ctx, sink, taskRun, failure, timeouts)
}

// reportTaskFailure retains the same claim and absolute run window when a
// finished result is rejected, including a cached result that ran no atom.
func (e *runtimeExecutor) reportTaskFailure(ctx context.Context, sink CompletionSink, taskRun *models.TaskRun, lastErr error, timeouts executionTimeouts) {
	failureCtx, failureCancel := runCompletionContext(ctx, timeouts)
	persistErr := sink.Failed(failureCtx, taskRun, lastErr)
	failureCancel()
	if e.deferRunDeadline(taskRun, timeouts, "failure_report", time.Now()) {
		return
	}
	if persistErr != nil {
		if errors.Is(persistErr, run.ErrTaskClaimMismatch) {
			log.Info("worker task claim changed before failure persistence", "task_id", taskRun.TaskID, "run_id", taskRun.JobRunID)
			// The row may still have failed under this claim — a final attempt
			// that reported a failure RESULT terminalizes it through the
			// completion route above, and a later delivery is refused — so the
			// halt is decided from the durable row, not from this outcome.
			e.haltRunAfterFailure(taskRun)
			return
		}
		if errors.Is(persistErr, errOwnerCompletionNotDelivered) || errors.Is(persistErr, context.Canceled) || (ctx.Err() != nil && errors.Is(persistErr, ctx.Err())) {
			log.Info("worker failure report canceled", "task_run_id", taskRun.ID, "run_id", taskRun.JobRunID, "error", persistErr)
			return
		}
		log.Error("failed to persist worker task failure", "run_id", taskRun.JobRunID, "task_id", taskRun.TaskID, "error", persistErr)
	}

	if !e.continueOnFailure {
		e.haltRunAfterFailure(taskRun)
		return
	}

	descendants, descErr := collectDescendantsFromEdges(e.store.DB(), taskRun.TaskID)
	if descErr != nil {
		log.Error("failed to collect descendant tasks", "run_id", taskRun.JobRunID, "task_id", taskRun.TaskID, "error", descErr)
		return
	}

	reason := fmt.Sprintf("skipped due to failed dependency task %s", taskRun.TaskID)
	for _, taskID := range descendants {
		if skipErr := e.store.SkipTask(taskRun.JobRunID, taskID, reason); skipErr != nil {
			log.Error("failed to persist skipped descendant task", "run_id", taskRun.JobRunID, "task_id", taskID, "error", skipErr)
		}
	}
}

// haltRunAfterFailure is the distributed worker's half of
// CAESIUM_TASK_FAILURE_POLICY=halt: stop the run from admitting new work.
//
// The failure transaction already resolved THIS task's successors by trigger
// rule (the store's route-completeness contract: an all_done consumer is
// released, an all_success one skipped with its rule reason). What halt adds is
// the rest of the DAG — every step that has not started and is not
// failure-tolerant is skipped right here, before the owner's next dispatch tick
// can claim it, so the only work that starts after a failure is the work whose
// trigger rule says it should. The local executor issues the same sweep
// (internal/job/job.go haltUnstarted) and the run-completion waiter repeats it
// as a belt-and-braces pass; all three share run.Store.HaltUnstartedTasks.
//
// It sweeps only when the durable row really is failed. The caller can reach
// here on a claim mismatch, and a mismatch also means "resolved out from under
// me" — cancelled by a concurrency replace, reclaimed by another node whose
// attempt may yet succeed — and halting a run on a failure that did not happen
// would strand every step of it.
func (e *runtimeExecutor) haltRunAfterFailure(taskRun *models.TaskRun) {
	if e.continueOnFailure || taskRun == nil {
		return
	}
	var row models.TaskRun
	if err := e.store.DB().Select("status").First(&row, "id = ?", taskRun.ID).Error; err != nil {
		log.Error("failed to read task row before halting run", "run_id", taskRun.JobRunID, "task_id", taskRun.TaskID, "error", err)
		return
	}
	if row.Status != string(run.TaskStatusFailed) {
		return
	}
	if _, err := e.store.HaltUnstartedTasks(taskRun.JobRunID, taskRun.TaskID, nil); err != nil {
		log.Error("failed to halt unstarted tasks after failure", "run_id", taskRun.JobRunID, "task_id", taskRun.TaskID, "error", err)
	}
}

// workerRetryDelay retains the frozen positive-delay preference and the
// legacy task-model fallback; attempt selection is unchanged at the caller.
func workerRetryDelay(descriptor *models.TaskExecutionDescriptor, taskModel *models.Task, attempt int) time.Duration {
	if descriptor != nil && descriptor.Runtime.RetryDelay > 0 {
		return run.ComputeRetryDelay(descriptor.Runtime.RetryDelay, descriptor.Runtime.RetryBackoff, attempt)
	}
	if taskModel != nil && taskModel.RetryDelay > 0 {
		return run.ComputeRetryDelay(taskModel.RetryDelay, taskModel.RetryBackoff, attempt)
	}
	return 0
}

// sleepRetryDelay sleeps for the given duration, respecting context cancellation.
// Lease renewal during retry delays is handled by the per-node batched renewal
// ticker on the Worker (see Worker.runLeaseRenewal).
func (e *runtimeExecutor) sleepRetryDelay(ctx context.Context, delay time.Duration) {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

func (e *runtimeExecutor) loadAtomSpec(atomID uuid.UUID) (container.Spec, error) {
	var atomModel models.Atom
	if err := e.store.DB().Select("spec").First(&atomModel, "id = ?", atomID).Error; err != nil {
		return container.Spec{}, err
	}
	if len(atomModel.Spec) == 0 {
		return container.Spec{}, nil
	}
	var spec container.Spec
	if err := json.Unmarshal(atomModel.Spec, &spec); err != nil {
		return container.Spec{}, fmt.Errorf("decode atom spec: %w", err)
	}
	return spec, nil
}

func (e *runtimeExecutor) loadRunInputs(runID uuid.UUID) (map[string]string, string, error) {
	var jobRun models.JobRun
	if err := e.store.DB().Select("params", "namespace").First(&jobRun, "id = ?", runID).Error; err != nil {
		return nil, "", err
	}
	if len(jobRun.Params) == 0 {
		return nil, models.NamespaceOrDefault(jobRun.Namespace), nil
	}
	var params map[string]string
	if err := json.Unmarshal(jobRun.Params, &params); err != nil {
		return nil, "", fmt.Errorf("decode run params: %w", err)
	}
	return params, models.NamespaceOrDefault(jobRun.Namespace), nil
}

// decodePartitionAttributes decodes the scalar attributes persisted on a fan-out
// instance row.  A decode failure yields nil rather than an error: the caller is
// building a cache identity, and a nil map simply means "no attributes" — the
// same value an unfanned or bare-string partition carries.
func decodePartitionAttributes(raw []byte) map[string]string {
	if len(raw) == 0 {
		return nil
	}
	var attrs map[string]string
	if err := json.Unmarshal(raw, &attrs); err != nil {
		log.Warn("failed to decode partition attributes", "error", err)
		return nil
	}
	if len(attrs) == 0 {
		return nil
	}
	return attrs
}

// partitionFromTaskRun rebuilds the normalized partition object from the columns
// the expansion transaction persisted.  All four fields round-trip, so
// CAESIUM_PARTITION_JSON in a distributed container is byte-identical to the
// local lane's — a producer's `dependsOn` and attributes are visible to the
// container that consumes the partition, not silently dropped on one lane.
func partitionFromTaskRun(taskRun *models.TaskRun) pkgtask.Partition {
	part := pkgtask.Partition{
		Key:         taskRun.PartitionValue,
		Fingerprint: taskRun.PartitionFingerprint,
		Attributes:  decodePartitionAttributes(taskRun.PartitionAttributes),
	}
	if len(taskRun.PartitionDependsOn) > 0 {
		var deps []string
		if err := json.Unmarshal(taskRun.PartitionDependsOn, &deps); err != nil {
			log.Warn("failed to decode partition dependsOn", "task_id", taskRun.TaskID, "error", err)
		} else if len(deps) > 0 {
			part.DependsOn = deps
		}
	}
	return part
}

// partitionEnv builds the fan-out env vars injected into a fanned instance's
// container: the partition key under fanOut.env (default CAESIUM_PARTITION) and
// the normalized object under the fixed CAESIUM_PARTITION_JSON, which validation
// forbids renaming.  Returns nil for an unfanned task.
func partitionEnv(taskRun *models.TaskRun, fanOut *jobdefschema.FanOut) map[string]string {
	if taskRun == nil || taskRun.PartitionValue == "" {
		return nil
	}
	envName := jobdefschema.DefaultFanOutEnv
	if fanOut != nil && fanOut.Env != "" {
		envName = fanOut.Env
	}
	out := map[string]string{envName: taskRun.PartitionValue}
	if raw, err := partitionFromTaskRun(taskRun).CanonicalJSON(); err == nil {
		out[jobdefschema.FanOutPartitionJSONEnv] = string(raw)
	} else {
		log.Warn("failed to encode partition object", "task_id", taskRun.TaskID, "error", err)
	}
	return out
}

func buildRunParamEnv(runID uuid.UUID, jobAlias string, params map[string]string) map[string]string {
	return jobdefruntime.BuildRunParamEnv(runID, jobAlias, params)
}

// executeTask runs one attempt and returns the partition list the container
// emitted (nil for a non-producer), which the caller folds into the task's cache
// entry so a later hit can still expand the group.
//
// finalAttempt tells the attempt whether it is allowed to write a terminal
// outcome for a container that reported failure. On any earlier attempt the
// failure is returned to the retry loop and NOTHING is persisted, so the row
// stays this worker's to reset. A successful result is always reported: success
// ends the task whatever the attempt budget said.
func (e *runtimeExecutor) executeTask(ctx context.Context, taskRun *models.TaskRun, sink CompletionSink, atomSpec container.Spec, runParams map[string]string, outputEnv map[string]string, jobAlias, runNamespace string, kubeMapping atom.KubeTarget, descriptor *models.TaskExecutionDescriptor, fanOut *jobdefschema.FanOut, resolvedImageDigest string, timeouts executionTimeouts, finalAttempt bool) ([]pkgtask.Partition, error) {
	taskCtx, cancel := timeouts.attemptContext(ctx, time.Now())
	defer cancel()
	if err := context.Cause(taskCtx); err != nil {
		return nil, err
	}

	engineFactory := e.engineFactory
	if engineFactory == nil {
		engineFactory = defaultNewEngine
	}
	engine, err := engineFactory(taskCtx, taskRun.Engine)
	if err != nil {
		return nil, err
	}

	command := parseTaskCommand(taskRun.Command)
	atomName := fmt.Sprintf("%s-%s", taskRun.TaskID, taskRun.JobRunID)
	// Fan-out siblings share (TaskID, JobRunID); without the instance identity
	// every sibling after the first collides on the container name. Mirrors
	// run.isFanOutInstance.
	if taskRun.PartitionCount > 1 || (taskRun.PartitionCount > 0 && taskRun.PartitionValue != "") {
		atomName = fmt.Sprintf("%s-%s", atomName, taskRun.ID)
	}
	if taskRun.ClaimAttempt > 0 {
		atomName = fmt.Sprintf("%s-attempt%d", atomName, taskRun.ClaimAttempt)
	}

	// Resolution and replay identity verification each read the namespace's
	// secret rules afresh (from the owner, for a dispatched task with its
	// isolation context): a policy reload since the before-cache check — or
	// during the resolution itself — applies to the next operation.
	secretScope := e.secretScope(ctx, taskRun, runNamespace, kubeMapping, true)
	spec, secretIdentities, err := jobdefruntime.ResolveContainerSpecSecretsWithIdentities(taskCtx, secretScope.Resolver(), atomSpec)
	if err != nil {
		return nil, err
	}
	if descriptor != nil && taskRun.Quarantine {
		if err := replay.VerifyReplaySecretIdentities(taskCtx, secretScope.Resolver(), descriptor.SecretRefs, secretIdentities, spec.Env); err != nil {
			return nil, err
		}
	}
	if len(secretIdentities) > 0 && !taskRun.Quarantine {
		refs := make([]models.TaskExecutionSecretRef, 0, len(secretIdentities))
		for _, resolved := range secretIdentities {
			refs = append(refs, run.SecretIdentityDescriptorRef(resolved.EnvKey, resolved.Ref, resolved.Identity))
		}
		if err := e.store.UpdateTaskExecutionDescriptorSecretRefs(taskRun.JobRunID, taskRun.ID, refs); err != nil {
			log.Warn("failed to persist worker task execution descriptor secret identity", "task_id", taskRun.TaskID, "error", err)
		}
	}
	secretBearing := len(secretIdentities) > 0
	secretValues := incident.SecretValuesFromEnv(atomSpec.Env, spec.Env)
	secretLogFence := run.SecretLogFence{
		Attempt:    max(taskRun.Attempt, 1),
		Claim:      &run.TaskClaim{ClaimedBy: taskRun.ClaimedBy, ClaimAttempt: taskRun.ClaimAttempt},
		Generation: uuid.NewString(),
	}
	if secretBearing {
		if err := e.store.PrepareSecretTaskLog(taskRun.JobRunID, taskRun.ID, secretLogFence); err != nil {
			return nil, fmt.Errorf("prepare scrubbed task log: %w", err)
		}
	}

	paramEnv := buildRunParamEnv(taskRun.JobRunID, jobAlias, runParams)
	if len(spec.Env) > 0 || len(paramEnv) > 0 || len(outputEnv) > 0 || taskRun.PartitionValue != "" {
		merged := make(map[string]string, len(spec.Env)+len(paramEnv)+len(outputEnv)+2)
		maps.Copy(merged, spec.Env)
		maps.Copy(merged, paramEnv)
		maps.Copy(merged, outputEnv)
		maps.Copy(merged, partitionEnv(taskRun, fanOut))
		spec.Env = merged
	}

	// engine.Create both creates AND starts the container, so this is the last
	// moment a task that was resolved out from under this worker can still be
	// prevented from running. Real time passes between the claim and this point
	// — image pulls, secret and output resolution, and for a dispatched task the
	// hop through the inbound hand-off — and
	// fail_fast cancelling a sibling of an already-failed group revokes its claim
	// (internal/run: markInstanceCancelledBeforeStartTx). Without this check the
	// cancelled instance's container starts, and only the StartTaskClaimed below
	// notices, after the work has begun.
	if err := e.store.EnsureTaskRunStartable(taskRun.JobRunID, taskRun.ID, taskRun.ClaimedBy); err != nil {
		return nil, err
	}

	podTarget := e.podTarget(ctx, taskRun.Engine, kubeMapping)
	a, err := engine.Create(&atom.EngineCreateRequest{
		Name:    atomName,
		Image:   imagecheck.PinReference(taskRun.Image, resolvedImageDigest),
		Command: command,
		Spec:    spec,
		Target:  podTarget,
	})
	if err != nil {
		return nil, err
	}

	if err := e.persistTaskStart(taskCtx, taskRun, a.ID()); err != nil {
		// Create already started this atom, but its identity was not committed.
		// Clean it up on every failure, including lost claims and deadlines,
		// before abandoning the claim or reporting a permanent error.
		log.Info("worker task start not persisted; stopping container",
			"run_id", taskRun.JobRunID, "task_id", taskRun.TaskID, "task_run_id", taskRun.ID, "atom_id", a.ID(), "error", err)
		if stopErr := engine.Stop(&atom.EngineStopRequest{ID: a.ID(), Namespace: podTarget.Namespace, Force: true}); stopErr != nil {
			log.Warn("failed to stop container after task start persistence failed",
				"run_id", taskRun.JobRunID, "task_id", taskRun.TaskID, "atom_id", a.ID(), "error", stopErr)
		}
		return nil, err
	}

	var resourceSampler *atom.ResourceSampler
	vars := env.Variables()
	if vars.ResourceStatsEnabled {
		resourceSampler = atom.StartResourceSampler(taskCtx, engine, a.ID(), vars.ResourceStatsSampleInterval)
		defer resourceSampler.Stop(nil)
	}

	var (
		secretLogStream    io.ReadCloser
		secretLogCollector *run.SecretLogCollector
		secretLogResult    <-chan run.SecretLogCaptureResult
	)
	if secretBearing {
		if stream, streamErr := engine.Logs(&atom.EngineLogsRequest{ID: a.ID(), Namespace: podTarget.Namespace}); streamErr != nil {
			log.Warn("failed to open scrubbed live task log; will retry after completion",
				"task_id", taskRun.TaskID, "atom_id", a.ID(), "error", streamErr)
		} else {
			secretLogStream = stream
			collector := run.NewSecretLogCollector(e.store, taskRun.JobRunID, taskRun.ID, secretLogFence,
				secretValues, pkgtask.MaxLogSnapshotBytes)
			secretLogCollector = collector
			secretLogResult = run.StartSecretTaskLogCapture(stream, collector, 0, vars.FanOutMaxPartitions)
		}
	}

	finalAtom, monitorErr := e.monitorTask(taskCtx, taskRun, engine, a, resourceSampler)
	if resourceSampler != nil {
		// monitorTask joins the sampler before error cleanup removes the
		// runtime. Keep its valid samples even when Wait provides no final
		// inspect snapshot; the Create snapshot is not exit/OOM evidence.
		var inspected atom.Atom
		if monitorErr == nil {
			inspected = finalAtom
		}
		outcome := run.TaskResourceOutcome{ResourceSummary: resourceSampler.Stop(inspected), RuntimeID: a.ID(), Attempt: taskRun.Attempt, ClaimedBy: taskRun.ClaimedBy, ClaimAttempt: taskRun.ClaimAttempt}
		if inspected != nil {
			outcome.ExitCode = inspected.ExitCode()
		}
		if resourceErr := e.store.SetTaskResourceOutcome(taskRun.JobRunID, taskRun.ID, outcome); resourceErr != nil {
			log.Warn("failed to persist worker task resource outcome", "task_id", taskRun.TaskID, "error", resourceErr)
		}
	}
	if monitorErr != nil {
		if secretLogCollector != nil {
			secretLogCollector.Abort()
		}
		if secretLogStream != nil {
			_ = secretLogStream.Close()
		}
		return nil, monitorErr
	}
	// Use the post-Wait snapshot, since Create may still report Unknown.
	a = finalAtom

	// Capture the raw exit code before Result() folds it into a coarse status and
	// the incident classifier loses it. Best-effort: a persistence failure must
	// not fail an otherwise-complete task.
	if resourceSampler == nil {
		if err := e.store.SetTaskExitCode(taskRun.JobRunID, taskRun.ID, a.ExitCode()); err != nil {
			log.Warn("failed to persist task exit code", "task_id", taskRun.TaskID, "error", err)
		}
	}

	// Parse structured task output and branch markers in a single pass
	// over the log stream (no full buffering). Logs must be fetched before
	// engine.Stop runs, because Stop tears down the underlying container/pod.
	var taskOutput map[string]string
	var branchSelections []string
	var partitions []pkgtask.Partition
	// metricsCapture carries the samples AND how completely they were read: a
	// log this executor could not fetch or parse, and a metrics scan that
	// overflowed its cap, both mean a declared metric's absence proves nothing
	// (issue #437). The evaluator downgrades those verdicts to `unavailable`
	// instead of failing the task for an infrastructure fault.
	var metricsCapture run.MetricsCapture
	var logSnapshot *run.TaskLogSnapshot
	var markers *pkgtask.Markers
	var parseErr error
	var logErr error
	var secretLogDrainTimedOut bool
	if secretLogResult != nil {
		capture, timedOut := run.DrainSecretTaskLogCapture(secretLogResult, secretLogCollector, secretLogStream,
			secretLogDrainTimeout, secretLogAbortTimeout)
		markers, parseErr = capture.Markers, capture.Err
		secretLogDrainTimedOut = timedOut
		if capture.PersistErr != nil {
			log.Warn("failed to persist scrubbed live task log", "task_id", taskRun.TaskID, "error", capture.PersistErr)
		}
	} else {
		logs, openErr := engine.Logs(&atom.EngineLogsRequest{ID: a.ID()})
		logErr = openErr
		if openErr == nil {
			if secretBearing {
				collector := run.NewSecretLogCollector(e.store, taskRun.JobRunID, taskRun.ID, secretLogFence,
					secretValues, pkgtask.MaxLogSnapshotBytes)
				markers, parseErr = run.CaptureSecretTaskLogs(logs, collector, 0, env.Variables().FanOutMaxPartitions)
				if persistErr := collector.Err(); persistErr != nil {
					log.Warn("failed to persist scrubbed task log", "task_id", taskRun.TaskID, "error", persistErr)
				}
			} else {
				markers, parseErr = pkgtask.CaptureMarkersWithLimits(logs, pkgtask.MaxLogSnapshotBytes, 0, env.Variables().FanOutMaxPartitions)
				if closeErr := logs.Close(); closeErr != nil {
					log.Warn("failed to close log stream", "task_id", taskRun.TaskID, "error", closeErr)
				}
			}
		}
	}
	if logErr != nil {
		metricsCapture.Unreadable = true
		log.Warn("failed to read task logs; markers and dataset metrics are unavailable for this task",
			"task_id", taskRun.TaskID, "atom_id", a.ID(), "error", logErr)
	} else {
		switch {
		case parseErr != nil:
			if _, ok := errors.AsType[*pkgtask.PartitionError](parseErr); ok && !secretLogDrainTimedOut {
				stopErr := engine.Stop(&atom.EngineStopRequest{ID: a.ID(), Force: true})
				if stopErr != nil {
					return nil, fmt.Errorf("%w (also failed to stop atom: %w)", parseErr, stopErr)
				}
				return nil, parseErr
			}
			metricsCapture.Unreadable = true
			log.Warn("failed to parse task markers", "task_id", taskRun.TaskID, "error", parseErr)
		case markers == nil:
			metricsCapture.Unreadable = true
		default:
			taskOutput = markers.Output
			partitions = markers.Partitions
			metricsCapture.Samples = markers.Metrics
			if markers.MetricsTruncated {
				metricsCapture.Truncated = true
				log.Warn("dataset metrics exceeded the marker cap; some samples were dropped",
					"task_id", taskRun.TaskID, "cap_bytes", pkgtask.MaxMetricsBytes)
			}
			if len(markers.Branches) > 0 {
				branchSelections = markers.Branches
			}
			if markers.LogText != "" || markers.LogTruncated {
				logSnapshot = &run.TaskLogSnapshot{
					Text:      markers.LogText,
					Truncated: markers.LogTruncated,
				}
			}
		}
	}

	if stopErr := engine.Stop(&atom.EngineStopRequest{ID: a.ID(), Force: true}); stopErr != nil {
		log.Warn("failed to stop atom after task completion", "task_id", taskRun.TaskID, "atom_id", a.ID(), "error", stopErr)
	}
	if secretLogDrainTimedOut {
		return nil, fmt.Errorf("timed out draining scrubbed task log")
	}

	// Persist the captured log BEFORE any path that can return early. The Stop
	// above is stop-AND-remove on every engine, so this snapshot is now the only
	// copy of the container's output — and a task that fails its declared
	// outputSchema below is precisely the one whose log someone will open.
	// Keyed on the TaskRun primary key so a fan-out instance records its own log
	// instead of broadcasting across (job_run_id, task_id) siblings.
	if err := e.store.SaveCapturedTaskLogSnapshot(taskRun.JobRunID, taskRun.ID, logSnapshot); err != nil {
		log.Warn("failed to persist task log snapshot", "task_id", taskRun.TaskID, "error", err)
	}

	// Runtime schema validation: if the task declares an outputSchema and the job has
	// schemaValidation enabled, validate the actual output against the schema.
	if err := e.runSchemaValidation(taskRun, taskOutput); err != nil {
		return nil, err
	}

	// Decide the attempt's outcome BEFORE any terminal write.
	//
	// A non-success engine result on a NON-FINAL attempt is a failed ATTEMPT, not
	// a failed task. Routing it through the completion sink anyway durably
	// terminalizes the row — and for a fan-out producer expands its successors,
	// and for a group member runs the failurePolicy cascade — after which the
	// retry loop is resetting a row that is already terminal. For a fanned
	// instance that reset used to be addressed by the catalog task id, which
	// names N rows and is refused, so the next attempt ran against the terminal
	// row and its completion was claim-rejected: the instance ended failed with
	// its remaining attempts silently discarded. Only the final attempt may
	// terminalize, which is also what makes a retried instance record exactly one
	// terminal write instead of one per attempt.
	result := string(a.Result())
	if !run.IsSuccessfulTaskResult(result) {
		failure := fmt.Errorf("task %s failed with result %q", taskRun.TaskID, result)
		if !finalAttempt {
			return partitions, failure
		}
		// Log capture, teardown, and validation all happen after Wait. They may
		// cross the durable run deadline even though the container itself
		// finished first. Recheck immediately before the terminal write so a
		// late failure result cannot win the race to publish under an expired
		// execution window.
		if deadlineErr := timeouts.runDeadlineError(time.Now()); deadlineErr != nil {
			return nil, deadlineErr
		}
		// Final attempt: the container ran and reported its own result, so the
		// COMPLETION route owns the full set of failure consequences (the
		// group's failurePolicy, the in-group skip cascade, the successor
		// advance). That is deliberately the success sink carrying a failure
		// result — see the comment on run.completeTask's TaskStatusFailed branch.
		if err := e.reportCompletion(ctx, sink, taskRun, result, taskOutput, branchSelections, partitions, timeouts); err != nil {
			return nil, err
		}
		return partitions, failure
	}

	// Data-quality seam, on the same instance row as schema validation but
	// deliberately BELOW the outcome decision and only on a SUCCEEDING attempt.
	//
	// A retry reuses this row (RetryTaskClaimedInstance keys on taskRun.ID), and
	// run.Baseline's cleanliness filter reads the row's FINAL status — so
	// recording on every attempt would let a failed attempt 1 emitting
	// `rowCount: 0` and a succeeding attempt 2 both count as clean samples of the
	// same run and poison the median. The local executor cannot produce that
	// (its seam runs only when execErr == nil), and the two executors must
	// baseline a job identically.
	if err := e.runDataAssertions(ctx, taskRun, metricsCapture); err != nil {
		return nil, err
	}

	// As above, completion is authorized by the absolute run window, not just
	// by whether it was live when the atom started or Wait returned.
	if deadlineErr := timeouts.runDeadlineError(time.Now()); deadlineErr != nil {
		return nil, deadlineErr
	}
	if err := e.reportCompletion(ctx, sink, taskRun, result, taskOutput, branchSelections, partitions, timeouts); err != nil {
		return nil, err
	}

	return partitions, nil
}

// deferRunDeadline records why no task terminal write is made. The run owner
// must retain the atomic all-task transition rather than applying task policy.
func (e *runtimeExecutor) deferRunDeadline(taskRun *models.TaskRun, timeouts executionTimeouts, stage string, now time.Time) bool {
	if timeouts.runDeadlineError(now) == nil {
		return false
	}
	log.Warn("worker task awaiting atomic run deadline finalization",
		"reason", "run_owner_finalization_pending", "stage", stage,
		"run_id", taskRun.JobRunID, "task_id", taskRun.TaskID,
		"task_run_id", taskRun.ID, "deadline", timeouts.runDeadline,
		"observed_at", now)
	return true
}

// A finished container no longer needs its per-attempt runtime timer, but its
// completion must still fit the absolute run window and the live claim context.
func runCompletionContext(parent context.Context, timeouts executionTimeouts) (context.Context, context.CancelFunc) {
	if timeouts.runDeadline.IsZero() {
		return context.WithCancel(parent)
	}
	return context.WithDeadlineCause(parent, timeouts.runDeadline, run.NewRunDeadlineError(timeouts.runTimeout))
}

// reportCompletion routes a finished attempt's terminal outcome through the
// completion sink, preferring the partition-carrying route when the sink
// implements it and this container emitted a partition list.
func (e *runtimeExecutor) reportCompletion(
	ctx context.Context,
	sink CompletionSink,
	taskRun *models.TaskRun,
	result string,
	taskOutput map[string]string,
	branchSelections []string,
	partitions []pkgtask.Partition,
	timeouts executionTimeouts,
) error {
	reportCtx, cancel := runCompletionContext(ctx, timeouts)
	defer cancel()
	if withParts, ok := sink.(interface {
		SucceededWithPartitions(context.Context, *models.TaskRun, string, map[string]string, []string, []pkgtask.Partition) error
	}); ok && len(partitions) > 0 {
		return withParts.SucceededWithPartitions(reportCtx, taskRun, result, taskOutput, branchSelections, partitions)
	}
	return sink.Succeeded(reportCtx, taskRun, result, taskOutput, branchSelections)
}

// runSchemaValidation records any output-schema violations on THIS INSTANCE's
// row. The instance TaskRun id is load-bearing: SaveSchemaViolations refuses a
// catalog task id that resolves to N sibling rows, and the refusal is only
// logged — so keying on taskRun.TaskID meant a fanned step recorded nothing at
// all. In fail mode that discards the evidence for the very failure being
// reported; in warn mode it opens a schema_violation incident with no row
// behind it.
func (e *runtimeExecutor) runSchemaValidation(taskRun *models.TaskRun, output map[string]string) error {
	if taskRun == nil {
		return nil
	}
	return run.ValidateTaskOutputSchemaInstance(
		e.store, taskRun.JobRunID, taskRun.TaskID, taskRun.ID,
		output, taskRun.OutputSchema, taskRun.SchemaValidation,
	)
}

// runDataAssertions records the dataset metrics THIS INSTANCE self-reported.
// Like runSchemaValidation it keys on taskRun.ID, not taskRun.TaskID: a fanned
// step has N sibling rows and each partition owns its own samples. Its caller
// invokes it only on a succeeding attempt — see the comment at the call site.
//
// It goes through the CLAIMED variant, carrying the claim this worker took at
// dispatch. This worker may have lost its lease while the container ran — a
// reclaim (run.ReclaimOwnerExpiredClaims) or an owner takeover
// (run.ResetInFlightTasks) re-pends the row, deletes this attempt's samples and
// hands it to another worker — and the seam is reached anyway, ahead of the
// completion that would be claim-rejected. Without the fence the superseded
// attempt's samples land on top of the new owner's and the (dataset, metric)
// baseline carries two sample sets for one logical run. The claim identity is
// exactly what the row carried when this worker claimed it: claim_attempt makes
// it a token rather than a name, so even this worker RE-claiming the same row
// does not let its superseded attempt write.
//
// The capture, not a bare sample slice, is what crosses this seam: it is the
// only place that knows whether an absent metric was never emitted or merely
// never read, and the evaluator cannot reconstruct that afterwards. The two
// travel together and answer different questions — the claim decides whether
// this attempt may record anything, the capture decides what a metric's
// absence means if it may.
func (e *runtimeExecutor) runDataAssertions(ctx context.Context, taskRun *models.TaskRun, capture run.MetricsCapture) error {
	if taskRun == nil {
		return nil
	}
	claim := &run.TaskClaim{ClaimedBy: taskRun.ClaimedBy, ClaimAttempt: taskRun.ClaimAttempt}
	return run.EvaluateDataAssertionsClaimed(ctx, e.store, taskRun.JobRunID, taskRun.TaskID, taskRun.ID, claim, capture)
}

// storeCacheEntry reads back the completed task run and stores the result in the cache.
func (e *runtimeExecutor) storeCacheEntry(cacheStore *cache.Store, cacheCfg jobdefschema.CacheConfig, hash, resolvedImageDigest string, hashInputBlob []byte, taskRun *models.TaskRun, jobAlias string, partitions []pkgtask.Partition) {
	if taskRun.Quarantine {
		log.Info("quarantined worker task suppressed cache store entry", "task_id", taskRun.TaskID, "hash", hash)
		return
	}

	// Read back the completed task run to get output and result.
	// Keyed on the TaskRun primary key: (job_run_id, task_id) names N rows for a
	// fanned step, so this read would cache an arbitrary sibling's result under
	// this instance's hash.
	var completed models.TaskRun
	if err := e.store.DB().Where("id = ?", taskRun.ID).First(&completed).Error; err != nil {
		log.Warn("cache: failed to read completed task run for caching", "task_id", taskRun.TaskID, "error", err)
		return
	}

	// Only cache successful results.
	if !run.IsSuccessfulTaskResult(completed.Result) {
		return
	}

	// Resolve the job ID from the job run.
	var jobRun models.JobRun
	if err := e.store.DB().Select("job_id").First(&jobRun, "id = ?", taskRun.JobRunID).Error; err != nil {
		log.Warn("cache: failed to look up job ID for caching", "run_id", taskRun.JobRunID, "error", err)
		return
	}

	// Resolve task name.
	var taskModel models.Task
	if err := e.store.DB().Select("name").First(&taskModel, "id = ?", taskRun.TaskID).Error; err != nil {
		log.Warn("cache: failed to look up task name for caching", "task_id", taskRun.TaskID, "error", err)
		return
	}

	// Decode output and branch selections from JSON.
	var output map[string]string
	if len(completed.Output) > 0 {
		_ = json.Unmarshal(completed.Output, &output)
	}
	var branchSelections []string
	if len(completed.BranchSelections) > 0 {
		_ = json.Unmarshal(completed.BranchSelections, &branchSelections)
	}

	// Value-verified short-circuit (D2): this worker task re-executed because
	// its own identity hash changed (a cache miss). If it produced output
	// byte-identical to a prior successful run, persist that prior run's
	// identity as the effective hash so downstream tasks — which read
	// PredecessorHashes (COALESCE(effective_hash, hash)) from the DB — see an
	// unchanged predecessor and cache-hit instead of re-running. The
	// substitution only happens when content equality is PROVEN; otherwise
	// EquivalentPriorHash returns hash and no effective_hash is written
	// (re-run downstream — always safe). Excluding hash from the prior query
	// makes the order relative to the Put below irrelevant.
	//
	// Ordering note: this task is already marked Succeeded (sink.Succeeded ran
	// before storeCacheEntry) when effective_hash is written here. A downstream
	// claimed in that narrow window would read the producer's true hash without
	// the effective_hash and therefore re-run — a missed optimization, NEVER a
	// stale result. The invariant (a miss is always safe) is preserved; we
	// optimize the common case and never risk a false short-circuit.
	if priors, priorErr := cacheStore.PriorEntriesByTask(jobRun.JobID, taskModel.Name, hash); priorErr != nil {
		log.Warn("short-circuit: failed to load prior entries", "task_id", taskRun.TaskID, "error", priorErr)
	} else if effectiveHash := cache.EquivalentPriorHash(hash, output, priors); effectiveHash != hash {
		metrics.TaskCacheShortCircuitsTotal.WithLabelValues(jobAlias, taskModel.Name).Inc()
		log.Info("value-verified short-circuit for worker task", "task_id", taskRun.TaskID, "new_hash", hash, "effective_hash", effectiveHash)
		// Address the INSTANCE, not the catalog task. SetTaskEffectiveHash
		// resolves its second argument through loadTaskRunByIDOrUnique, so a
		// catalog task ID naming N fan-out siblings returns ErrAmbiguousTaskRun
		// and the short-circuit hash is never persisted — silently, because the
		// failure is only logged. Matches the SetTaskHashWithBlob call above.
		if scErr := e.store.SetTaskEffectiveHash(taskRun.JobRunID, taskRun.ID, effectiveHash); scErr != nil {
			log.Warn("short-circuit: failed to persist effective hash", "task_id", taskRun.TaskID, "error", scErr)
		}
	}

	entry := &cache.Entry{
		Hash:                hash,
		JobID:               jobRun.JobID,
		TaskName:            taskModel.Name,
		Result:              completed.Result,
		Output:              output,
		BranchSelections:    branchSelections,
		RunID:               taskRun.JobRunID,
		TaskRunID:           completed.ID,
		ResolvedImageDigest: resolvedImageDigest,
		HashInputBlob:       hashInputBlob,
		Partitions:          partitions,
		CreatedAt:           time.Now().UTC(),
	}

	entry.ExpiresAt = cache.EntryExpiry(entry.CreatedAt, cacheCfg.TTL, cacheCfg.TTLNever)

	if err := cacheStore.Put(entry); err != nil {
		log.Warn("cache: failed to store entry", "task_id", taskRun.TaskID, "hash", hash, "error", err)
	} else {
		log.Info("cache: stored entry for worker task", "task_id", taskRun.TaskID, "hash", hash)
	}
}

// monitorTask blocks until the engine reports the atom has terminated and
// returns the post-Wait atom snapshot.
//
// On the success path the caller is responsible for stopping/cleaning up the
// atom — monitorTask intentionally leaves it running so the caller can read
// logs from the live container/pod before teardown.
//
// On any error path (deadline exceeded, parent cancellation, engine.Wait
// failure) monitorTask cancels and joins the sampler, then makes a best-effort
// engine.Stop before returning, so failures don't leak orphaned containers/pods.
// The Stop uses a detached
// context inside each engine implementation so cleanup still runs even when
// the parent context has been cancelled.
//
// Lease renewal is no longer done per-task inside monitorTask. The Worker
// issues a single batched UPDATE for all in-flight claims via its per-node
// renewal ticker (see Worker.runLeaseRenewal).
func (e *runtimeExecutor) monitorTask(ctx context.Context, taskRun *models.TaskRun, engine atom.Engine, a atom.Atom, resourceSampler *atom.ResourceSampler) (atom.Atom, error) {
	waitResult := make(chan struct {
		atom atom.Atom
		err  error
	}, 1)
	go func() {
		next, err := engine.Wait(&atom.EngineWaitRequest{ID: a.ID(), Context: ctx})
		waitResult <- struct {
			atom atom.Atom
			err  error
		}{atom: next, err: err}
	}()

	stopAtom := func() error {
		if resourceSampler != nil {
			resourceSampler.Stop(nil)
		}
		return engine.Stop(&atom.EngineStopRequest{ID: a.ID(), Force: true})
	}
	deadlineError := func(stopErr error) error {
		cause := context.Cause(ctx)
		if cause == nil {
			cause = ctx.Err()
		}
		if stopErr != nil {
			return fmt.Errorf("%w; failed to stop atom %s: %v", cause, a.ID(), stopErr)
		}
		return cause
	}

	for {
		select {
		case <-ctx.Done():
			stopErr := stopAtom()
			if stopErr != nil && !errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
				log.Warn("failed to stop atom after task cancellation", "task_id", taskRun.TaskID, "atom_id", a.ID(), "error", stopErr)
			}
			return a, deadlineError(stopErr)
		case result := <-waitResult:
			if ctx.Err() != nil {
				return a, deadlineError(stopAtom())
			}
			if result.err != nil {
				if stopErr := stopAtom(); stopErr != nil {
					log.Warn("failed to stop atom after engine wait error", "task_id", taskRun.TaskID, "atom_id", a.ID(), "error", stopErr)
				}
				return a, result.err
			}
			return result.atom, nil
		}
	}
}

func defaultNewEngine(ctx context.Context, engineType models.AtomEngine) (atom.Engine, error) {
	switch engineType {
	case models.AtomEngineDocker:
		return docker.NewEngine(ctx), nil
	case models.AtomEngineKubernetes:
		return kubernetes.NewEngine(ctx)
	case models.AtomEnginePodman:
		return podman.NewEngine(ctx), nil
	default:
		return nil, fmt.Errorf("unsupported engine type: %v", engineType)
	}
}

func parseTaskCommand(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}

	var parsed []string
	if err := json.Unmarshal([]byte(raw), &parsed); err == nil {
		return parsed
	}

	return []string{raw}
}

func normalizeTaskFailurePolicy(value string) string {
	return run.NormalizeTaskFailurePolicy(value)
}

func collectDescendantsFromEdges(db *gorm.DB, start uuid.UUID) ([]uuid.UUID, error) {
	queue := []uuid.UUID{start}
	seen := map[uuid.UUID]struct{}{}
	descendants := make([]uuid.UUID, 0)

	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]

		var edges []models.TaskEdge
		if err := db.Where("from_task_id = ?", current).Find(&edges).Error; err != nil {
			return nil, err
		}

		frontier := make([]uuid.UUID, 0, len(edges))
		for _, edge := range edges {
			if _, ok := seen[edge.ToTaskID]; ok {
				continue
			}
			seen[edge.ToTaskID] = struct{}{}
			frontier = append(frontier, edge.ToTaskID)
		}
		if len(frontier) == 0 {
			continue
		}

		// A TOLERANT successor is not a casualty of its predecessor's failure —
		// its rule is what decides, once every predecessor is terminal. Skipping
		// it here is a lie the store then has to live with, and it raced the
		// store's own advancement: a failed predecessor releases an all_done
		// consumer (outstanding_predecessors → 0, task_ready) and this sweep
		// then marked it `skipped` before the owner's next dispatch tick could
		// claim it. The local executor's sweep has always filtered by rule
		// (internal/job skipDescendantsFiltered); this one did not, which is the
		// drift run.IsTolerantTriggerRule now prevents.
		//
		// Like the local sweep, a tolerant node also stops the walk: what lies
		// beyond it depends on how it resolves, which is not known yet.
		rules, err := triggerRulesByTaskID(db, frontier)
		if err != nil {
			return nil, err
		}
		for _, id := range frontier {
			if run.IsTolerantTriggerRule(rules[id]) {
				continue
			}
			descendants = append(descendants, id)
			queue = append(queue, id)
		}
	}

	return descendants, nil
}

// triggerRulesByTaskID reads the effective trigger rule for a set of catalog
// tasks in one query. A task the catalog no longer has resolves to the empty
// rule, which IsTolerantTriggerRule treats as the all_success default — the
// safe direction here, since an unknown successor of a failed task is skipped
// rather than left dangling.
func triggerRulesByTaskID(db *gorm.DB, ids []uuid.UUID) (map[uuid.UUID]string, error) {
	out := make(map[uuid.UUID]string, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	var rows []models.Task
	if err := db.Select("id", "trigger_rule").Where("id IN ?", ids).Find(&rows).Error; err != nil {
		return nil, err
	}
	for i := range rows {
		out[rows[i].ID] = rows[i].TriggerRule
	}
	return out, nil
}

// Read only the gate from the already-loaded row; ordinary execution continues
// using its existing runtime inputs. Legacy and malformed freezes stay conservative.
func workerImageIdentityChecksRequired(taskRun *models.TaskRun, descriptor *models.TaskExecutionDescriptor) bool {
	if taskRun.CacheEnabled && taskRun.CachePinDigests || bytes.Contains(taskRun.HashInputBlob, []byte(`"unresolvedImageIdentity"`)) {
		return true
	}
	if descriptor == nil {
		var frozen models.TaskExecutionDescriptor
		if json.Unmarshal(taskRun.ExecutionDescriptor, &frozen) != nil {
			return true
		}
		descriptor = &frozen
	}
	return descriptor.SchemaVersion != models.TaskExecutionDescriptorSchemaVersion || descriptor.Run.ImageIdentityChecksRequired == nil || *descriptor.Run.ImageIdentityChecksRequired
}

// Keep the worker lease while the gate is open. The regular claim renewal
// and cancellation machinery owns the execution context throughout the wait.
func (e *runtimeExecutor) awaitApproval(ctx context.Context, task *models.TaskRun, timeouts executionTimeouts) error {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if e.deferRunDeadline(task, timeouts, "approval", time.Now()) {
			return context.DeadlineExceeded
		}
		decision, opened, err := e.store.PollApproval(ctx, task.JobRunID, task.TaskID, task.ClaimedBy)
		if err != nil {
			return err
		}
		callback.NotifyApproval(ctx, e.store.DB(), task.JobRunID, task.TaskID, opened)
		switch decision {
		case run.GateApproved:
			return nil
		case run.GateSkipped:
			return errors.New(run.GateSkipReason)
		case "":
		default:
			return fmt.Errorf("approval gate %s", decision)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
