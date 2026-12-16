package job

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	asvc "github.com/caesium-cloud/caesium/api/rest/service/atom"
	"github.com/caesium-cloud/caesium/api/rest/service/task"
	"github.com/caesium-cloud/caesium/api/rest/service/taskedge"
	"github.com/caesium-cloud/caesium/internal/atom"
	"github.com/caesium-cloud/caesium/internal/atom/docker"
	"github.com/caesium-cloud/caesium/internal/atom/kubernetes"
	"github.com/caesium-cloud/caesium/internal/atom/podman"
	"github.com/caesium-cloud/caesium/internal/cache"
	"github.com/caesium-cloud/caesium/internal/callback"
	"github.com/caesium-cloud/caesium/internal/event"
	"github.com/caesium-cloud/caesium/internal/imagecheck"
	jobdefruntime "github.com/caesium-cloud/caesium/internal/jobdef/runtime"
	"github.com/caesium-cloud/caesium/internal/jobdef/secret"
	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/caesium-cloud/caesium/internal/run"
	"github.com/caesium-cloud/caesium/internal/runlife"
	"github.com/caesium-cloud/caesium/pkg/container"
	"github.com/caesium-cloud/caesium/pkg/dqlite"
	"github.com/caesium-cloud/caesium/pkg/env"
	jobdefschema "github.com/caesium-cloud/caesium/pkg/jobdef"
	"github.com/caesium-cloud/caesium/pkg/jsonutil"
	"github.com/caesium-cloud/caesium/pkg/log"
	pkgtask "github.com/caesium-cloud/caesium/pkg/task"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	secretLogDrainTimeout = run.SecretLogDrainTimeout
	secretLogAbortTimeout = run.SecretLogAbortTimeout
)

// runStartReadBackoffs bounds retries for transient dqlite contention (e.g.
// "checkpoint in progress") on the idempotent reads the run-start /
// DAG-materialization path issues. A contention blip on any of these reads
// would otherwise fail the entire run before a single task row is created.
// ~630ms total across 6 retries — deliberately longer than the per-statement
// connection-pool retry because a WAL checkpoint can outlast a single
// statement's budget, and a stalled run start is far worse than a brief wait.
var runStartReadBackoffs = []time.Duration{
	10 * time.Millisecond,
	20 * time.Millisecond,
	40 * time.Millisecond,
	80 * time.Millisecond,
	160 * time.Millisecond,
	320 * time.Millisecond,
}

const haltedDispatchWaitInterval = 50 * time.Millisecond

var errUnresolvedIdentityTerminalWrite = errors.New("unresolved image identity failure could not be terminalized")

type taskResult struct {
	id              uuid.UUID
	err             error
	skippedByBranch []uuid.UUID
}

// retryOnContention runs fn, retrying only on transient dqlite contention.
//
// The global connection-pool retry (pkg/db) covers a contended statement at
// call time, but dqlite can surface a "checkpoint in progress" error during
// row iteration — after QueryContext has already returned cleanly — which
// escapes that layer and would propagate up as a fatal run-start error. The
// run-start reads guarded here are side-effect-free (or abort without
// committing on contention), so re-running the whole call is safe. A cancelled
// context stops the loop and returns the last error.
// contentionRetrier retries idempotent work that fails on transient dqlite
// contention. Do is a generic method so callers can return a value from the
// retried function instead of closing over an outer variable.
type contentionRetrier struct {
	backoffs []time.Duration
}

func (r contentionRetrier) Do[T any](ctx context.Context, fn func() (T, error)) (T, error) {
	var zero T
	for attempt := 0; ; attempt++ {
		value, err := fn()
		if err == nil || !dqlite.IsContentionError(err) || attempt >= len(r.backoffs) {
			return value, err
		}
		base := r.backoffs[attempt]
		d := base
		if maxJitter := int64(base / 5); maxJitter > 0 {
			d = base - time.Duration(rand.Int64N(maxJitter+1))
		}
		timer := time.NewTimer(d)
		select {
		case <-ctx.Done():
			timer.Stop()
			// Return the cancellation, not the dqlite error, so the run's
			// failure reason is a clear cancellation rather than a misleading
			// "checkpoint in progress".
			return zero, ctx.Err()
		case <-timer.C:
		}
	}
}

// adoptCommittedStart settles a trigger start whose admission committed its
// run but could not read it back (a *run.RunCommittedError). Returning that
// error would strand the run `running` with nothing executing it, and its
// message — the read error's — could look like contention to
// retryOnContentionDo, which would then start the request a second time. So
// the exact run is re-read and executed here; if it never reads back it is
// finalized (Store.RecoverCommittedRun) and the error returned carries no
// driver text; a run this call finalized gets the job's completion callbacks
// here, since no executor will (never for a quarantined run). Any other
// result passes through unchanged.
func (j *job) adoptCommittedStart(ctx context.Context, store *run.Store, started *run.JobRun, err error) (*run.JobRun, error) {
	rec, recoverErr := store.RecoverCommittedRun(ctx, err, runStartReadBackoffs)
	if !rec.Committed {
		return started, err
	}
	if recoverErr != nil {
		if rec.DispatchCallbacks() {
			if dispatchErr := j.dispatchRunCallbacks(context.WithoutCancel(ctx), rec.JobID, rec.RunID, rec.Cause); dispatchErr != nil {
				log.Error("callback dispatch failure", "job_id", rec.JobID, "run_id", rec.RunID, "error", dispatchErr)
			}
		}
		return nil, recoverErr
	}
	log.Warn("run start reported a read-back error after committing the run; executing the committed run",
		"job_id", rec.Run.JobID, "run_id", rec.Run.ID, "error", err)
	return rec.Run, nil
}

func retryOnContention(ctx context.Context, fn func() error) error {
	_, err := retryOnContentionDo(ctx, func() (struct{}, error) {
		return struct{}{}, fn()
	})
	return err
}

func retryOnContentionDo[T any](ctx context.Context, fn func() (T, error)) (T, error) {
	return contentionRetrier{backoffs: runStartReadBackoffs}.Do(ctx, fn)
}

func waitForHaltedDispatchResult(results <-chan taskResult, wait time.Duration) (taskResult, bool) {
	if wait <= 0 {
		wait = haltedDispatchWaitInterval
	}

	timer := time.NewTimer(wait)
	defer timer.Stop()

	select {
	case result := <-results:
		return result, true
	case <-timer.C:
		return taskResult{}, false
	}
}

// Job
type Job interface {
	Run(ctx context.Context) error
}

type job struct {
	id                     uuid.UUID
	triggerID              *uuid.UUID
	maxParallelTasks       int
	taskTimeout            time.Duration
	runTimeout             time.Duration
	namespace              string
	alias                  string
	priority               string
	priorityOverride       string
	concurrency            *jobdefschema.Concurrency
	rateLimits             []jobdefschema.RateLimit
	params                 map[string]string
	runStoreFactory        func() *run.Store
	envVariables           func() env.Environment
	taskServiceFactory     func(context.Context) task.Task
	atomServiceFactory     func(context.Context) asvc.Atom
	taskEdgeServiceFactory func(context.Context) taskedge.TaskEdge
	dispatchRunCallbacks   func(context.Context, uuid.UUID, uuid.UUID, error) error
	newDockerEngine        func(context.Context) atom.Engine
	// newKubernetesEngine returns an error (instead of panicking) when the
	// kubernetes engine cannot be constructed — e.g. no reachable kubeconfig —
	// so the local attempt can surface a clean, actionable failure. See #479.
	newKubernetesEngine func(context.Context) (atom.Engine, error)
	newPodmanEngine     func(context.Context) atom.Engine
	atomPollInterval    time.Duration
	secretResolver      secret.Resolver
	// clientProcess marks a run a client process executes (WithClientProcess):
	// its secret scope never waits for a server access policy.
	clientProcess bool
	// startNamespaceGuard is WithStartNamespaceGuard's admission guard.
	startNamespaceGuard func(namespace string) error
	// imageResolver is the digest resolver pinDigests uses. Nil falls back to
	// imagecheck.Default(); tests inject a stub so Create can be asserted
	// against a known digest without a registry.
	imageResolver *imagecheck.Resolver
	// beforeComplete is an unexported test seam for the window between an
	// engine deciding to finalize the run and the completion write beginning —
	// the DAG loop's shutdown window, and the aborted-resume finalizer's.
	// Production leaves it nil; keeping the hook before the store transaction
	// lets race regressions interleave RetryPartition deterministically without
	// database locks/sleeps.
	beforeComplete func(uuid.UUID)
	// rateLimitClock is an unexported test seam for the rate limiter's clock.
	// Production leaves it nil and the limiter reads the wall clock.
	//
	// ratelimit.Limiter is a FIXED-window limiter: it buckets on
	// now.Truncate(window), floored at one minute. A test that asserts "a
	// 2-per-minute rule admits exactly two of these four partitions" therefore
	// only holds while the whole dispatch pass stays inside one minute bucket —
	// a pass that straddles :00 gets a fresh bucket and admits two more. Under
	// `-race` that is a real, if rare, source of "the limiter admitted three".
	// Pinning the clock removes the boundary instead of sleeping past it.
	rateLimitClock func() time.Time
	// partitionRetryReplacementFor names the retry-reset instances a
	// replacement engine (startReplacementRun) was started to drive. It bounds
	// the completion fence: a replacement that still leaves THOSE instances
	// pending abandons them explicitly instead of spawning yet another
	// replacement, while a retry that lands in its own shutdown window is a
	// fresh request handed to a further engine. nil for every other engine.
	partitionRetryReplacementFor map[uuid.UUID]struct{}
	// dispatchedInstances records every fan-out instance this engine actually
	// launched a container for. A partition retry reuses the instance row, so
	// row identity alone cannot tell "the retry I was started for and could
	// not dispatch" from "a fresh retry of the same partition after I ran it
	// and it failed again"; whether THIS engine dispatched the row can.
	dispatchedInstancesMu sync.Mutex
	dispatchedInstances   map[uuid.UUID]struct{}
}

// noteInstanceDispatched records that this engine launched the instance.
func (j *job) noteInstanceDispatched(taskRunID uuid.UUID) {
	j.dispatchedInstancesMu.Lock()
	defer j.dispatchedInstancesMu.Unlock()
	if j.dispatchedInstances == nil {
		j.dispatchedInstances = make(map[uuid.UUID]struct{})
	}
	j.dispatchedInstances[taskRunID] = struct{}{}
}

// ownsUndispatchedRetry reports whether a still-pending retry-reset instance
// is one this replacement was started for and never managed to dispatch —
// the only kind it may abandon. Anything else pending is fresh work.
func (j *job) ownsUndispatchedRetry(taskRunID uuid.UUID) bool {
	if _, assigned := j.partitionRetryReplacementFor[taskRunID]; !assigned {
		return false
	}
	j.dispatchedInstancesMu.Lock()
	defer j.dispatchedInstancesMu.Unlock()
	_, dispatched := j.dispatchedInstances[taskRunID]
	return !dispatched
}

// handOffPendingPartitionRetries is the last resort of a bounded completion
// loop: the fence kept refusing while the loop's own scans found nothing to
// classify. Whatever is pending NOW — fresh or not — goes to a replacement
// engine, because returning would leave it pending on a run with no engine.
// Reports whether a replacement was started.
func (j *job) handOffPendingPartitionRetries(ctx context.Context, store *run.Store, runID uuid.UUID, params map[string]string) (bool, error) {
	if serverShutdown(ctx) {
		return false, runlife.ErrServerShutdown
	}
	pending, err := store.PendingPartitionRetries(runID)
	if err != nil {
		log.Error("run completion kept being refused and the pending partition retries could not be read",
			"job_id", j.id, "run_id", runID, "error", err)
		return false, nil
	}
	if len(pending) == 0 {
		log.Error("run completion kept being refused with no pending partition retry visible; leaving the run for an operator",
			"job_id", j.id, "run_id", runID)
		return false, nil
	}
	ids := make([]uuid.UUID, 0, len(pending))
	for i := range pending {
		ids = append(ids, pending[i].ID)
	}
	log.Error("run completion kept being refused; handing every pending partition retry to a replacement engine",
		"job_id", j.id, "run_id", runID, "instances", len(ids))
	if err := j.startReplacementRun(ctx, runID, params, ids); err != nil {
		if serverShutdown(ctx) {
			return false, runlife.ErrServerShutdown
		}
		return false, j.abandonRejectedReplacement(store, runID, ids, err)
	}
	return true, nil
}

// recoverPendingPartitionRetries is the bounded end of the completion fence,
// shared by the normal completion path and the early-failure finalizer. It
// sorts the run's still-pending retry-reset instances into the ones THIS
// engine was started for and could not dispatch — resolved explicitly
// (skipped, reason on the row), since nothing about a further engine would
// differ — and fresh requests, which are handed to a replacement engine.
// handedOff is true when a replacement now owns the run's finalization; the
// returned error is the run error, possibly replaced by the abandon reason.
func (j *job) recoverPendingPartitionRetries(ctx context.Context, store *run.Store, runID uuid.UUID, params map[string]string, runErr error) (handedOff bool, updated error, err error) {
	if serverShutdown(ctx) {
		return false, runlife.ErrServerShutdown, nil
	}
	pending, err := store.PendingPartitionRetries(runID)
	if err != nil {
		return false, runErr, err
	}
	var mine, fresh []uuid.UUID
	for i := range pending {
		if j.ownsUndispatchedRetry(pending[i].ID) {
			mine = append(mine, pending[i].ID)
		} else {
			fresh = append(fresh, pending[i].ID)
		}
	}
	// Abandon before handing off: a replacement started for the fresh rows
	// must not inherit rows this engine already failed to dispatch, or they
	// would bounce between engines instead of resolving.
	if len(mine) > 0 {
		if serverShutdown(ctx) {
			return false, runlife.ErrServerShutdown, nil
		}
		reason := run.PartitionRetryAbandonedReasonPrefix + " the replacement engine could not dispatch the reset instance; retry the run"
		abandoned, abandonErr := store.AbandonPartitionRetries(runID, mine, reason)
		log.Error("partition retry could not be dispatched by the replacement engine; abandoning it",
			"job_id", j.id, "run_id", runID, "abandoned", abandoned, "error", abandonErr)
		if abandonErr != nil {
			// The rows are still pending and marked. Handing them to yet
			// another engine would only repeat this failure; stop here and
			// let the caller report a run that needs an operator.
			return false, runErr, abandonErr
		}
		if runErr == nil {
			runErr = errors.New(reason)
		}
	}
	if len(fresh) > 0 {
		log.Info("partition retry landed after the DAG finished; starting replacement engine",
			"job_id", j.id, "run_id", runID, "instances", len(fresh))
		if admissionErr := j.startReplacementRun(ctx, runID, params, fresh); admissionErr != nil {
			if serverShutdown(ctx) {
				return false, runlife.ErrServerShutdown, nil
			}
			failure := j.abandonRejectedReplacement(store, runID, fresh, admissionErr)
			if errors.Is(failure, admissionErr) && !errors.Is(failure, errReplacementAbandonFailed) {
				return false, errors.Join(runErr, failure), nil
			}
			return false, runErr, failure
		}
		return true, runErr, nil
	}
	return false, runErr, nil
}

// JobOption configures a job before execution.
type JobOption func(*job)

func New(m *models.Job, opts ...JobOption) Job {
	j := &job{
		id:                     m.ID,
		triggerID:              &m.TriggerID,
		maxParallelTasks:       m.MaxParallelTasks,
		taskTimeout:            m.TaskTimeout,
		runTimeout:             m.RunTimeout,
		namespace:              models.NamespaceOrDefault(m.Namespace),
		alias:                  m.Alias,
		priority:               m.Priority,
		concurrency:            unmarshalConcurrency(m.Concurrency),
		rateLimits:             unmarshalRateLimits(m.RateLimits),
		runStoreFactory:        run.Default,
		envVariables:           env.Variables,
		taskServiceFactory:     task.Service,
		atomServiceFactory:     asvc.Service,
		taskEdgeServiceFactory: taskedge.Service,
		dispatchRunCallbacks: func(ctx context.Context, jobID, runID uuid.UUID, runErr error) error {
			return callback.Default().Dispatch(ctx, jobID, runID, runErr)
		},
		newDockerEngine:     func(ctx context.Context) atom.Engine { return docker.NewEngine(ctx) },
		newKubernetesEngine: func(ctx context.Context) (atom.Engine, error) { return kubernetes.NewEngine(ctx) },
		newPodmanEngine:     func(ctx context.Context) atom.Engine { return podman.NewEngine(ctx) },
		atomPollInterval:    env.Variables().AtomPollInterval,
	}

	for _, opt := range opts {
		if opt == nil {
			continue
		}
		opt(j)
	}

	return j
}

// atomRunner is one local-lane task's execution recipe. Every field the TaskRun
// row freezes is read FROM that row, not from a live catalog read, so a
// re-entered run — `caesium run retry` after a `job apply` — executes what the
// run was registered with, exactly as the distributed worker does. See
// buildLocalRunners for the field-by-field correspondence.
type atomRunner struct {
	matchFrom   string
	engineKind  models.AtomEngine
	image       string
	command     []string
	maxAttempts int
	taskTimeout time.Duration
	// cacheCfg is the cache configuration the SCHEDULER resolved at
	// RegisterTasks, rebuilt from the row's seven cache columns the way
	// runtimeExecutor.Execute rebuilds it. It must not be re-resolved from the
	// live step/job/env config: cacheCfg.Version and cacheCfg.Chain are folded
	// into the identity hash and cacheCfg.Enabled gates publication, so
	// re-resolving would give a retried task a different cache key — and a
	// different publish decision — depending on which lane ran it.
	cacheCfg jobdefschema.CacheConfig
	// outputSchema / schemaValidation are the frozen contract this task's output
	// is judged against, matching runtimeExecutor.runSchemaValidation. Reading
	// them live meant a retry after an apply that edited `outputSchema` or
	// flipped `metadata.schemaValidation` passed on one lane and failed on the
	// other.
	outputSchema     []byte
	schemaValidation string
	spec             container.Spec
	// Each execution attempt needs its own engine bound to that attempt's task
	// context. The runner recipe is shared by retry attempts and fan-out
	// siblings, so never store a context-bound engine on it.
	newEngine func(context.Context) (atom.Engine, error)
	// resolvedImageDigest is the content digest pinDigests resolved for this
	// task. Create pins the runtime image to it so a locally cached tag cannot
	// execute older content than the cache key recorded.
	resolvedImageDigest string
	// kubeMapping is the run namespace's Kubernetes mapping
	// (identity-and-access C1), resolved once per task execution before its
	// cache identity and shared by its retries and fan-out instances: the pod
	// target, the cache key, the descriptor and the namespace relative
	// secret://k8s references read in all use it.
	kubeMapping atom.KubeTarget
	// kubeMappingErr is the refusal to resolve kubeMapping for this execution
	// (a Kubernetes step whose target cannot be known). An unfanned step
	// fails on it at once; each fan-out instance fails on it through its own
	// instance row.
	kubeMappingErr error
	// replay is the baseline execution descriptor a quarantined local task
	// reconstructs from. Nil on an ordinary run, which keeps the live atom
	// spec. The distributed worker loads the same descriptor in
	// runtimeExecutor.Execute; both lanes then share its env, mounts, retry
	// delay, secret refs, job alias, and task name.
	replay *models.TaskExecutionDescriptor
}

// interpolateStepEnv reports whether ${CAESIUM_PARAM_*} in the step env is
// expanded before hashing and container create. A nil descriptor is an
// ordinary run and always expands. A replay descriptor expands only when the
// baseline captured the capability bit; descriptors from before that feature
// omit it and keep their literal env.
func (r *atomRunner) interpolateStepEnv() bool {
	return r == nil || r.replay == nil || r.replay.Runtime.ParamEnvInterpolation
}

const (
	executionModeLocal       = "local"
	executionModeDistributed = "distributed"
)

// fanOutSweepTimeout bounds the fan-out straggler sweep, which runs on a context
// detached from the run's so a CANCELLED run still resolves its instance rows
// (local mode has no recovery owner to revisit them). Detaching removes the
// deadline the run's context supplied, so the sweep carries its own: generous
// enough for a 10k-instance group's reads and writes, short enough that a wedged
// database cannot hold the run loop open indefinitely.
const fanOutSweepTimeout = 10 * time.Second

func WithTriggerID(id *uuid.UUID) JobOption {
	return func(j *job) {
		j.triggerID = id
	}
}

// WithRunStoreFactory overrides the run store used for execution state.
func WithRunStoreFactory(factory func() *run.Store) JobOption {
	return func(j *job) {
		if factory != nil {
			j.runStoreFactory = factory
		}
	}
}

// WithEnvVariables overrides the environment configuration.
func WithEnvVariables(variables func() env.Environment) JobOption {
	return func(j *job) {
		if variables != nil {
			j.envVariables = variables
		}
	}
}

// WithTaskServiceFactory overrides the task service used to look up tasks.
func WithTaskServiceFactory(factory func(context.Context) task.Task) JobOption {
	return func(j *job) {
		if factory != nil {
			j.taskServiceFactory = factory
		}
	}
}

// WithAtomServiceFactory overrides the atom service used to look up atoms.
func WithAtomServiceFactory(factory func(context.Context) asvc.Atom) JobOption {
	return func(j *job) {
		if factory != nil {
			j.atomServiceFactory = factory
		}
	}
}

// WithTaskEdgeServiceFactory overrides the task edge service used to look up edges.
func WithTaskEdgeServiceFactory(factory func(context.Context) taskedge.TaskEdge) JobOption {
	return func(j *job) {
		if factory != nil {
			j.taskEdgeServiceFactory = factory
		}
	}
}

// WithDispatchRunCallbacks overrides the callback dispatch function.
func WithDispatchRunCallbacks(dispatch func(context.Context, uuid.UUID, uuid.UUID, error) error) JobOption {
	return func(j *job) {
		if dispatch != nil {
			j.dispatchRunCallbacks = dispatch
		}
	}
}

// WithDockerEngineFactory overrides the Docker engine constructor.
func WithDockerEngineFactory(factory func(context.Context) atom.Engine) JobOption {
	return func(j *job) {
		if factory != nil {
			j.newDockerEngine = factory
		}
	}
}

// WithKubernetesEngineFactory overrides the Kubernetes engine constructor.
// Unlike the Docker/Podman factories, this one can fail (no reachable
// kubeconfig) and returns an error rather than panicking; buildLocalRunners
// surfaces that error as a clean run failure instead of an unrecovered panic.
func WithKubernetesEngineFactory(factory func(context.Context) (atom.Engine, error)) JobOption {
	return func(j *job) {
		if factory != nil {
			j.newKubernetesEngine = factory
		}
	}
}

// WithPodmanEngineFactory overrides the Podman engine constructor.
func WithPodmanEngineFactory(factory func(context.Context) atom.Engine) JobOption {
	return func(j *job) {
		if factory != nil {
			j.newPodmanEngine = factory
		}
	}
}

// WithAtomPollInterval overrides the polling interval for atom completion checks.
func WithAtomPollInterval(interval time.Duration) JobOption {
	return func(j *job) {
		if interval > 0 {
			j.atomPollInterval = interval
		}
	}
}

// WithParams attaches run parameters to the job.
// Parameters are injected into each task's environment as
// CAESIUM_PARAM_<KEY>=<VALUE> (KEY uppercased).
func WithParams(params map[string]string) JobOption {
	return func(j *job) {
		j.params = params
	}
}

// WithStartNamespaceGuard carries a caller's authority into this run's
// admission (identity-and-access A6): the guard is passed to the run store as
// run.WithStartNamespaceGuard on every admission path Run takes, so it is
// checked inside the admission transaction against the namespace admission
// freezes from the job row. A manual trigger fire by a namespace-confined
// caller uses it, so a job moved out of the caller's namespaces between the
// request's authorisation and the launch is never admitted. A nil guard
// changes nothing.
func WithStartNamespaceGuard(guard func(namespace string) error) JobOption {
	return func(j *job) {
		j.startNamespaceGuard = guard
	}
}

func WithPriorityOverride(priority string) JobOption {
	return func(j *job) {
		j.priorityOverride = strings.TrimSpace(priority)
	}
}

// WithSecretResolver configures secret:// resolution for step environment
// values. If omitted, Run builds the resolver from the processed environment.
func WithSecretResolver(resolver secret.Resolver) JobOption {
	return func(j *job) {
		j.secretResolver = resolver
	}
}

// WithClientProcess marks the run as executed by a client process (`caesium
// dev`, `caesium reproduce`, a no-server `caesium run retry`) rather than by
// the server. A client never installs the server's access policy, so its
// secret scope ignores a CAESIUM_AUTH_POLICY_FILE inherited from the
// environment instead of waiting for a policy no initialisation in the process
// will load (secret.ForClientNamespace).
func WithClientProcess() JobOption {
	return func(j *job) {
		j.clientProcess = true
	}
}

func (j *job) digestResolver() *imagecheck.Resolver {
	if j != nil && j.imageResolver != nil {
		return j.imageResolver
	}
	return imagecheck.Default()
}

// withPartitionRetryReplacement flags an engine as the replacement started
// for the given retry-reset instances, which landed in the previous engine's
// shutdown window.
func withPartitionRetryReplacement(taskRunIDs []uuid.UUID) JobOption {
	return func(j *job) {
		j.partitionRetryReplacementFor = make(map[uuid.UUID]struct{}, len(taskRunIDs))
		for _, id := range taskRunIDs {
			j.partitionRetryReplacementFor[id] = struct{}{}
		}
	}
}

// serverShutdown relinquishes the executor without changing durable claims.
// A run deadline or user cancellation recorded first keeps its own authority.
func serverShutdown(ctx context.Context) bool {
	return errors.Is(runlife.CancellationCause(ctx), runlife.ErrServerShutdown)
}

// reserveLocalChild preserves direct local execution when no server owner is
// carried. Server adapters always supply an owner; its closure is authoritative.
func reserveLocalChild(ctx context.Context) (context.Context, func(), error) {
	if owner := runlife.FromContext(ctx); owner != nil {
		return owner.Reserve(ctx)
	}
	return context.WithoutCancel(ctx), func() {}, nil
}

var errReplacementAbandonFailed = errors.New("replacement refusal could not resolve retry markers")

// abandonRejectedReplacement resolves only the retry set whose launch was refused.
// The original completion owner keeps a nonnil cause and finalizes the run.
func (j *job) abandonRejectedReplacement(store *run.Store, runID uuid.UUID, ids []uuid.UUID, admissionErr error) error {
	reason := fmt.Sprintf("%s replacement engine admission refused: %v; retry the run", run.PartitionRetryAbandonedReasonPrefix, admissionErr)
	abandoned, err := store.AbandonPartitionRetries(runID, ids, reason)
	log.Error("partition retry replacement admission refused", "job_id", j.id, "run_id", runID, "abandoned", abandoned, "error", admissionErr, "abandon_error", err)
	if err != nil {
		return errors.Join(admissionErr, errReplacementAbandonFailed, err)
	}
	return fmt.Errorf("%s: %w", reason, admissionErr)
}

// startReplacementRun kicks off a new in-process engine against an existing
// run, matching HTTP partition-retry kickoff: job.New → Run with the run id
// in context so the DAG rehydrates existing TaskRun rows (including a
// partition that RetryPartition reset after this engine left runFannedGroup).
// taskRunIDs are the retry-reset instances the replacement is responsible for.
func (j *job) startReplacementRun(ctx context.Context, runID uuid.UUID, params map[string]string, taskRunIDs []uuid.UUID) error {
	workCtx, releaseWork, err := reserveLocalChild(ctx)
	if err != nil {
		return err
	}
	cancelCtx, release := RegisterRunCancel(workCtx, runID)
	go func() {
		defer releaseWork()
		// The replacement engine registers its own cancellable context against
		// the SAME run id: the registry holds a set per run, so cancelling the
		// run reaches this engine and the one that spawned it.
		defer release()
		runCtx := run.WithContext(cancelCtx, runID)
		replacement := New(&models.Job{
			ID:               j.id,
			Alias:            j.alias,
			Namespace:        j.namespace,
			MaxParallelTasks: j.maxParallelTasks,
			TaskTimeout:      j.taskTimeout,
			RunTimeout:       j.runTimeout,
			Priority:         j.priority,
		},
			WithTriggerID(nil),
			WithParams(params),
			WithPriorityOverride(j.priorityOverride),
			WithRunStoreFactory(j.runStoreFactory),
			WithEnvVariables(j.envVariables),
			WithTaskServiceFactory(j.taskServiceFactory),
			WithAtomServiceFactory(j.atomServiceFactory),
			WithTaskEdgeServiceFactory(j.taskEdgeServiceFactory),
			WithDispatchRunCallbacks(j.dispatchRunCallbacks),
			WithDockerEngineFactory(j.newDockerEngine),
			WithKubernetesEngineFactory(j.newKubernetesEngine),
			WithPodmanEngineFactory(j.newPodmanEngine),
			WithAtomPollInterval(j.atomPollInterval),
			WithSecretResolver(j.secretResolver),
			withPartitionRetryReplacement(taskRunIDs),
		)
		if engine, ok := replacement.(*job); ok {
			// Test seams only; production leaves both nil. Carrying
			// beforeComplete lets a regression interleave a retry with the
			// replacement's own shutdown window; carrying rateLimitClock keeps
			// the replacement's admission decisions in the same fixed window as
			// the engine that spawned it.
			engine.beforeComplete = j.beforeComplete
			engine.rateLimitClock = j.rateLimitClock
			// A client process's replacement is still client-side.
			engine.clientProcess = j.clientProcess
		}
		if err := replacement.Run(runCtx); err != nil {
			log.Error("partition retry replacement run failure", "id", j.id, "run_id", runID, "error", err)
		}
	}()
	return nil
}

// finalizeAbortedResume finalizes a resumed run whose engine failed before its
// completion defer was armed. The retry-reset instances this engine was
// started for are resolved explicitly (skipped, with the reason on the row)
// so Complete's fence does not refuse, any fresh retry is handed to a
// replacement, the run is marked failed with the engine's error, and
// callbacks fire as for any failed run. A run another path already finalized
// is left alone.
func (j *job) finalizeAbortedResume(ctx context.Context, store *run.Store, runID uuid.UUID, cause error) {
	if serverShutdown(ctx) {
		return
	}
	snapshot, err := store.Get(runID)
	if err != nil {
		log.Error("resumed engine failed before executing and the run could not be read", "job_id", j.id, "run_id", runID, "cause", cause, "error", err)
		return
	}
	switch snapshot.Status {
	case run.StatusSucceeded, run.StatusFailed, run.StatusCancelled:
		return
	}
	// Only the retries this engine was started for may be abandoned; a retry
	// accepted meanwhile is fresh work that gets its own engine (which, if
	// it fails the same way, abandons exactly that set — bounded). A retry
	// can also land between the scan and the completion write; the fence
	// then refuses, and the classification is simply repeated, a bounded
	// number of times, exactly as the normal completion path does.
	var finalized bool
	terminationWon := func() bool {
		switch original := context.Cause(ctx); {
		case run.IsRunDeadlineError(original):
			cause = original
		case serverShutdown(ctx):
			cause = runlife.ErrServerShutdown
		case ctx.Err() == context.Canceled:
			cause = run.NewRunCancellationError(context.Cause(ctx))
		default:
			return false
		}
		return true
	}
	complete := func() (bool, error) {
		terminationWon()
		if errors.Is(cause, runlife.ErrServerShutdown) && !run.IsRunDeadlineError(cause) {
			return false, nil
		}
		return store.CompleteIfActive(runID, cause)
	}
	if terminationWon() {
		// This resume already owns an admitted run, but cancellation won
		// before the normal finalizer was armed. Settle its unfinished rows
		// atomically instead of handing work to a closed owner supervisor.
		if j.beforeComplete != nil {
			j.beforeComplete(runID)
		}
		finalized, err = complete()
		if err != nil {
			log.Error("cancelled aborted resume could not be finalized", "job_id", j.id, "run_id", runID, "error", err)
			return
		}
	} else {
		for attempt := 0; ; attempt++ {
			if terminationWon() {
				finalized, err = complete()
				break
			}
			if attempt >= 2 {
				// Bounded like the normal completion path: the last word is a
				// hand-off (itself retried), never a return that strands a retry.
				for range 3 {
					if terminationWon() {
						finalized, err = complete()
						break
					}
					handedOff, handoffErr := j.handOffPendingPartitionRetries(ctx, store, runID, j.params)
					if terminationWon() {
						finalized, err = complete()
						break
					}
					if handedOff {
						return
					}
					if handoffErr != nil {
						cause = errors.Join(cause, handoffErr)
					}
					finalized, err = complete()
					if !errors.Is(err, run.ErrRunHasPendingWork) {
						break
					}
				}
				if err != nil {
					log.Error("aborted resume could not be finalized or handed off; leaving the run for an operator",
						"job_id", j.id, "run_id", runID, "error", err)
					return
				}
				break
			}
			var handedOff bool
			var updated error
			handedOff, updated, err = j.recoverPendingPartitionRetries(ctx, store, runID, j.params, cause)
			if terminationWon() {
				finalized, err = complete()
				break
			}
			if err != nil {
				log.Error("retry-reset instances of an aborted resume could not be resolved; leaving the run for an operator", "job_id", j.id, "run_id", runID, "error", err)
				return
			}
			if handedOff {
				return
			}
			cause = updated
			if j.beforeComplete != nil {
				j.beforeComplete(runID)
			}
			finalized, err = complete()
			if errors.Is(err, run.ErrRunHasPendingWork) {
				continue
			}
			if err != nil {
				log.Error("run completion persistence failure after aborted resume", "job_id", j.id, "run_id", runID, "error", err)
				return
			}
			break
		}
	}
	if err != nil {
		log.Error("aborted resume completion persistence failure", "job_id", j.id, "run_id", runID, "error", err)
		return
	}
	if !finalized {
		// Another path finalized the run between the status read and this
		// write; it owns the callbacks.
		return
	}
	log.Error("resumed engine failed before executing; run finalized as failed", "job_id", j.id, "run_id", runID, "error", cause)
	if snapshot.Quarantine {
		return
	}
	if err := j.dispatchRunCallbacks(context.Background(), j.id, runID, cause); err != nil {
		log.Error("callback dispatch failure", "job_id", j.id, "run_id", runID, "error", err)
	}
}

// pendingGroupIndegree returns the smallest outstanding_predecessors among a
// fanned step's still-pending instances, which is the node's true cross-step
// indegree: every instance shares the step's cross-step predecessors, and a
// pending row whose in-group dependencies are all satisfied — a retried root,
// or the first retried link of a chain — carries exactly that count. ok is
// false when the step has no pending instance to read.
func pendingGroupIndegree(store *run.Store, runID, taskID uuid.UUID) (int, bool) {
	var rows []models.TaskRun
	if err := store.DB().Select("outstanding_predecessors").
		Where("job_run_id = ? AND task_id = ? AND status = ? AND partition_count > 0",
			runID, taskID, string(run.TaskStatusPending)).
		Find(&rows).Error; err != nil {
		log.Warn("failed to read pending fan-out instances for re-entry", "run_id", runID, "task_id", taskID, "error", err)
		return 0, false
	}
	if len(rows) == 0 {
		return 0, false
	}
	minOutstanding := rows[0].OutstandingPredecessors
	for _, row := range rows[1:] {
		if row.OutstandingPredecessors < minOutstanding {
			minOutstanding = row.OutstandingPredecessors
		}
	}
	return minOutstanding, true
}

// buildLocalRunners populates runners (keyed by catalog task ID) from the
// task_runs rows the run was REGISTERED with, so the local lane and the
// distributed worker agree on where a task's execution recipe comes from.
//
// Which fields the row freezes is the whole contract here. RegisterTasks
// (internal/run/store.go) snapshots engine, image, command and max_attempts onto
// the row and never rewrites them — retryFromFailure resets scheduling and
// evidence columns only — so those four come from currentRun.Tasks, which is
// the same set the distributed worker reads off taskRun.
//
// The container spec (env, workDir, mounts, kubernetes) is NOT a column on the
// row. An ordinary run resolves it live via the row's FROZEN AtomID, matching
// the worker's loadAtomSpec. A quarantined replay does not: it copies
// ContainerSpec (and KubernetesSpec, when the container spec omitted it) off
// the baseline execution descriptor, the same reconstruction
// runtimeExecutor.Execute uses. atomsByTask supplies the atom already read
// for RegisterTasks whenever it is the same one, so the common path issues
// no extra query.
//
// currentRun.Tasks is the collapsed view (one entry per catalog task, carrying
// the first instance's frozen columns). That is the unfanned recipe and the
// fan-out template. A quarantined group's instances do not execute that
// template: runFannedGroup loads each TaskRun's own descriptor, because
// siblings can record different image digests and secret versions.
func buildLocalRunners(
	ctx context.Context,
	j *job,
	svc asvc.Atom,
	store *run.Store,
	currentRun *run.JobRun,
	defaultTaskTimeout time.Duration,
	atomsByTask map[uuid.UUID]*models.Atom,
	runners map[uuid.UUID]*atomRunner,
) error {
	specByAtom := make(map[uuid.UUID]container.Spec, len(currentRun.Tasks))
	for _, taskState := range currentRun.Tasks {
		if taskState == nil {
			continue
		}
		taskID := taskState.TaskID

		var spec container.Spec
		var replayDesc *models.TaskExecutionDescriptor
		if currentRun.Quarantine || taskState.Quarantine {
			// Per task, not per atom. Sibling steps can share an atom id and
			// still carry different frozen specs, and a fanned group's
			// collapsed view has overwritten its row id with the catalog task
			// id, so the descriptor is loaded from one instance row.
			var err error
			spec, replayDesc, err = quarantinedReplaySpec(ctx, store, currentRun.ID, taskID)
			if err != nil {
				return err
			}
		} else {
			var ok bool
			spec, ok = specByAtom[taskState.AtomID]
			if !ok {
				if cached := atomsByTask[taskID]; cached != nil && cached.ID == taskState.AtomID {
					spec = cached.ContainerSpec()
				} else {
					// A row whose atom the catalog no longer resolves — a run being
					// retried after its step was retired, whose atom `job apply`
					// soft-deleted. Leaving the runner unbuilt keeps the failure
					// exactly where it was before this map was built from the rows:
					// scheduling THAT task reports "missing runner", while a retry
					// whose retired task already succeeded still completes.
					frozenAtom, err := retryOnContentionDo(ctx, func() (*models.Atom, error) {
						return svc.Get(taskState.AtomID)
					})
					if err != nil {
						if !errors.Is(err, gorm.ErrRecordNotFound) {
							return err
						}
						log.Warn("no catalog atom for registered task; task is not runnable",
							"job_id", j.id, "task_id", taskID, "atom_id", taskState.AtomID, "error", err)
						continue
					}
					spec = frozenAtom.ContainerSpec()
				}
				specByAtom[taskState.AtomID] = spec
			}
		}

		runner := &atomRunner{
			matchFrom:   taskState.MatchFrom,
			engineKind:  taskState.Engine,
			image:       taskState.Image,
			command:     slices.Clone(taskState.Command),
			maxAttempts: taskState.MaxAttempts,
			taskTimeout: defaultTaskTimeout,
			// Rebuilt field-for-field from the row, identical to the worker's
			// construction in runtimeExecutor.Execute. An empty CacheChain —
			// every row written before that column existed — means transitive,
			// whose hash is byte-identical to the pre-chain era.
			cacheCfg: jobdefschema.CacheConfig{
				Enabled:    taskState.CacheEnabled,
				TTL:        taskState.CacheTTL,
				Version:    taskState.CacheVersion,
				PinDigests: taskState.CachePinDigests,
				DigestTTL:  taskState.CacheDigestTTL,
				Chain:      taskState.CacheChain,
				TTLNever:   taskState.CacheTTLNever,
			},
			outputSchema:     slices.Clone(taskState.OutputSchema),
			schemaValidation: taskState.SchemaValidation,
			spec:             spec,
			replay:           replayDesc,
		}
		if runner.maxAttempts < 1 {
			runner.maxAttempts = 1
		}

		log.Info("evaluating task atom", "job_id", j.id, "task_id", taskID, "engine", taskState.Engine, "atom_id", taskState.AtomID)

		switch taskState.Engine {
		case models.AtomEngineDocker:
			runner.newEngine = func(ctx context.Context) (atom.Engine, error) {
				return j.newDockerEngine(ctx), nil
			}
		case models.AtomEngineKubernetes:
			runner.newEngine = j.newKubernetesEngine
		case models.AtomEnginePodman:
			runner.newEngine = func(ctx context.Context) (atom.Engine, error) {
				return j.newPodmanEngine(ctx), nil
			}
		default:
			return fmt.Errorf("unable to run atom with engine: %v", taskState.Engine)
		}

		runners[taskID] = runner
	}

	return nil
}

// quarantinedReplaySpec loads the template spec for one quarantined catalog
// task. Replay safety is an execution gate, matching runtimeExecutor.Execute,
// which checks it only for a task it is about to run. A row the constructor
// already reused (status cached) or that is otherwise terminal stays in the
// frozen graph and is not checked: an unchanged step that was not recorded
// replay-safe is allowed to keep its recorded result, and must not reject a
// sibling step that still has to execute. A row that will execute must be
// replay safe. The template is the first instance's descriptor. An unfanned
// task has only that row, so this is the spec it executes. A fanned group
// does not: each instance is reconstructed from its own descriptor in
// runFannedGroup.
func quarantinedReplaySpec(ctx context.Context, store *run.Store, runID, taskID uuid.UUID) (container.Spec, *models.TaskExecutionDescriptor, error) {
	rows, err := retryOnContentionDo(ctx, func() ([]models.TaskRun, error) {
		return store.TaskRunsForTask(runID, taskID)
	})
	if err != nil {
		return container.Spec{}, nil, err
	}
	if len(rows) == 0 {
		return container.Spec{}, nil, fmt.Errorf("quarantined replay task %s has no task rows to reconstruct", taskID)
	}
	for i := range rows {
		if run.IsTerminal(run.TaskStatus(rows[i].Status)) {
			continue
		}
		if !rows[i].ReplaySafe {
			return container.Spec{}, nil, fmt.Errorf("quarantined replay task is not replay safe: task %s", taskID)
		}
	}
	descriptor, err := retryOnContentionDo(ctx, func() (*models.TaskExecutionDescriptor, error) {
		return store.TaskExecutionDescriptor(ctx, runID, rows[0].ID)
	})
	if err != nil {
		return container.Spec{}, nil, fmt.Errorf("replay descriptor unavailable for quarantined task: %w", err)
	}
	spec := descriptor.ContainerSpec
	if spec.Kubernetes == nil && descriptor.KubernetesSpec != nil {
		spec.Kubernetes = descriptor.KubernetesSpec
	}
	return spec, descriptor, nil
}

// prepareQuarantinedLocalGraph builds the in-memory DAG for a local
// quarantined replay from the frozen descriptors, not the live catalog.
// Replay materialize already inserted the task rows; RegisterTasks would
// admit a step added by a later apply. A run with no rows fails closed.
func prepareQuarantinedLocalGraph(
	ctx context.Context,
	j *job,
	store *run.Store,
	runID uuid.UUID,
) (
	tasks models.Tasks,
	taskOrder map[uuid.UUID]int,
	atomsByTask map[uuid.UUID]*models.Atom,
	tasksByID map[uuid.UUID]*models.Task,
	triggerRuleByTask map[uuid.UUID]string,
	adjacency map[uuid.UUID][]uuid.UUID,
	predecessors map[uuid.UUID][]uuid.UUID,
	indegree map[uuid.UUID]int,
	err error,
) {
	current, err := retryOnContentionDo(ctx, func() (*run.JobRun, error) {
		return store.Get(runID)
	})
	if err != nil {
		return nil, nil, nil, nil, nil, nil, nil, nil, err
	}
	if current == nil || len(current.Tasks) == 0 {
		return nil, nil, nil, nil, nil, nil, nil, nil, fmt.Errorf("quarantined replay run %s has no task rows to reconstruct", runID)
	}

	topo, err := retryOnContentionDo(ctx, func() (run.RunTopology, error) {
		return store.LoadRunTopology(runID)
	})
	if err != nil {
		return nil, nil, nil, nil, nil, nil, nil, nil, err
	}
	if len(topo.Order) == 0 {
		return nil, nil, nil, nil, nil, nil, nil, nil, fmt.Errorf("quarantined replay run %s has no descriptor topology", runID)
	}

	live, err := retryOnContentionDo(ctx, func() (models.Tasks, error) {
		return j.taskServiceFactory(ctx).List(&task.ListRequest{
			JobID:   j.id.String(),
			OrderBy: []string{"position", "created_at"},
		})
	})
	if err != nil {
		return nil, nil, nil, nil, nil, nil, nil, nil, err
	}
	liveByID := make(map[uuid.UUID]*models.Task, len(live))
	for _, liveTask := range live {
		if liveTask != nil {
			liveByID[liveTask.ID] = liveTask
		}
	}

	ordered := make([]uuid.UUID, 0, len(topo.Order))
	for id := range topo.Order {
		ordered = append(ordered, id)
	}
	slices.SortFunc(ordered, func(a, b uuid.UUID) int {
		return topo.Order[a] - topo.Order[b]
	})

	tasks = make(models.Tasks, 0, len(ordered))
	taskOrder = make(map[uuid.UUID]int, len(ordered))
	tasksByID = make(map[uuid.UUID]*models.Task, len(ordered))
	triggerRuleByTask = make(map[uuid.UUID]string, len(ordered))
	adjacency = make(map[uuid.UUID][]uuid.UUID, len(ordered))
	predecessors = make(map[uuid.UUID][]uuid.UUID, len(ordered))
	indegree = make(map[uuid.UUID]int, len(ordered))
	atomsByTask = map[uuid.UUID]*models.Atom{}

	for idx, id := range ordered {
		model := liveByID[id]
		if model == nil {
			// The catalog step was deleted after the baseline. Fan-out config
			// then stays empty, which is also what the worker does when the
			// task row is gone. The name falls back to the id; the descriptor
			// baseline name is applied later, where the hash is built.
			model = &models.Task{ID: id, JobID: j.id, Name: id.String()}
		}
		tasks = append(tasks, model)
		taskOrder[id] = idx
		tasksByID[id] = model
		rule := topo.TriggerRule[id]
		if rule == "" {
			rule = jobdefschema.TriggerRuleAllSuccess
		}
		triggerRuleByTask[id] = rule
		adjacency[id] = append([]uuid.UUID(nil), topo.Adjacency[id]...)
		predecessors[id] = append([]uuid.UUID(nil), topo.Predecessors[id]...)
		indegree[id] = len(predecessors[id])
	}
	return tasks, taskOrder, atomsByTask, tasksByID, triggerRuleByTask, adjacency, predecessors, indegree, nil
}

// buildParamEnv returns a map of environment variables derived from params.
// It also injects CAESIUM_RUN_ID and CAESIUM_JOB_ALIAS.
func buildParamEnv(runID uuid.UUID, jobAlias string, params map[string]string) map[string]string {
	return jobdefruntime.BuildRunParamEnv(runID, jobAlias, params)
}

// quarantinedBaselineAlias picks the baseline job alias from the earliest
// reconstructed task. Map iteration is random, so task order is the tie break.
// An empty baseline falls back to the live alias.
func quarantinedBaselineAlias(runners map[uuid.UUID]*atomRunner, taskOrder map[uuid.UUID]int, fallback string) string {
	best := -1
	alias := fallback
	for id, runner := range runners {
		if runner == nil || runner.replay == nil || runner.replay.Baseline.JobAlias == "" {
			continue
		}
		order, ok := taskOrder[id]
		if !ok {
			continue
		}
		if best < 0 || order < best {
			best = order
			alias = runner.replay.Baseline.JobAlias
		}
	}
	return alias
}

// taskHashInputArgs is the shared cache identity input for local execution.
// Source-specific command and partition decoding stays at each call site.
type taskHashInputArgs = cache.HashInput

// applyCacheHit marks a task cached, replaying a cached fan-out producer's
// partition list into the same transaction when there is one, so the consumer's
// group expands from cache exactly as it does from a fresh completion.
//
// Losing that list is not a degraded cache hit but a wrong run: the producer
// resolves instantly, the fanned consumer never expands, and the group collapses
// to its unexpanded template row — a green run that did none of the work. The
// call is therefore direct and compile-time checked rather than resolved through
// an optional-capability assertion: dropping CacheHitTaskWithPartitions from the
// store must break the build, not silently reinstate that failure mode on the
// one route (cached producer) nobody varies.
func applyCacheHit(
	store *run.Store,
	runID, taskID uuid.UUID,
	source run.CacheHitSource,
	result string,
	output map[string]string,
	branchSelections []string,
	partitions []pkgtask.Partition,
) (*run.CompleteTaskResult, error) {
	if len(partitions) > 0 {
		return store.CacheHitTaskWithPartitions(runID, taskID, source, result, output, branchSelections, partitions)
	}
	return store.CacheHitTask(runID, taskID, source, result, output, branchSelections)
}

func unmarshalConcurrency(raw []byte) *jobdefschema.Concurrency {
	if len(raw) == 0 {
		return nil
	}
	v, err := jsonutil.Unmarshal[*jobdefschema.Concurrency](raw)
	if err != nil {
		log.Warn("failed to unmarshal job concurrency metadata", "error", err)
		return nil
	}
	return v
}

func unmarshalRateLimits(raw []byte) []jobdefschema.RateLimit {
	if len(raw) == 0 {
		return nil
	}
	v, err := jsonutil.Unmarshal[[]jobdefschema.RateLimit](raw)
	if err != nil {
		log.Warn("failed to unmarshal job rate limit metadata", "error", err)
		return nil
	}
	return v
}

func (j *job) Run(ctx context.Context) (err error) {
	store := j.runStoreFactory()

	// A resumed run — its id arrives in ctx from partition-retry kickoff, a
	// shutdown-window replacement, whole-run retry, replay, or POST /runs —
	// was reopened (or created) by the caller and has no other engine. The
	// completion defer below is what finalizes it, so a failure before that
	// defer is armed (a secret resolver that cannot be built, a persistent
	// store error) would leave the run running forever with nothing left to
	// execute it. Finalize it here instead.
	finalizationHandled := false
	if resumeID, resuming := run.FromContext(ctx); resuming {
		defer func() {
			if finalizationHandled || err == nil {
				return
			}
			j.finalizeAbortedResume(ctx, store, resumeID, err)
		}()
	}
	if serverShutdown(ctx) {
		return runlife.ErrServerShutdown
	}
	vars := j.envVariables()
	secretResolver := j.secretResolver
	if secretResolver == nil {
		var err error
		secretResolver, err = jobdefruntime.BuildSecretResolver(vars)
		if err != nil {
			return fmt.Errorf("secret resolver configuration failure: %w", err)
		}
	}

	// NOTE: the env cache defaults are deliberately NOT read here any more. The
	// scheduler folds them into each row at RegisterTasks (cache.ConfigFromEnv
	// there), and the executor reads the frozen result off the row so a
	// re-entered run keeps the configuration it was registered with.
	//
	// Lazily built, but fanned instances resolve their cache identity from
	// concurrent goroutines, so the initialization must be once-only rather
	// than a racy nil check.

	executionMode := normalizeExecutionMode(vars.ExecutionMode)
	failurePolicy := normalizeTaskFailurePolicy(vars.TaskFailurePolicy)
	continueOnFailure := failurePolicy == taskFailurePolicyContinue

	// The run-level timeout is applied after resolving the durable run row. A
	// resumed execution must inherit its frozen timeout and current retry-window
	// anchor rather than receive a fresh budget from mutable job metadata.
	runTimeout := j.runTimeout

	maxParallel := j.maxParallelTasks
	if maxParallel <= 0 {
		maxParallel = vars.MaxParallelTasks
	}
	if maxParallel <= 0 {
		maxParallel = runtime.NumCPU()
	}

	resolveRun := func() (*run.JobRun, error) {
		if serverShutdown(ctx) {
			return nil, runlife.ErrServerShutdown
		}
		startOpts := []run.StartOption{run.WithStartParams(j.params)}
		if j.startNamespaceGuard != nil {
			startOpts = append(startOpts, run.WithStartNamespaceGuard(j.startNamespaceGuard))
		}
		startPriority := strings.TrimSpace(j.priorityOverride)
		if startPriority == "" {
			startPriority = strings.TrimSpace(j.priority)
		}
		if startPriority != "" {
			startOpts = append(startOpts, run.WithStartPriority(startPriority))
		}

		if id, ok := run.FromContext(ctx); ok {
			existing, err := store.Get(id)
			if err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					started, err := store.Start(j.id, j.triggerID, startOpts...)
					return j.adoptCommittedStart(ctx, store, started, err)
				}
				return nil, err
			}
			return existing, nil
		}

		if admitted, handled, err := store.AdmitRun(j.id, j.triggerID, startOpts...); handled || err != nil {
			return j.adoptCommittedStart(ctx, store, admitted, err)
		}

		running, err := store.FindRunning(j.id)
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}

		if running != nil {
			// A guarded start (identity-and-access A6) never adopts a run
			// persisted outside the caller's authority: the job may have
			// moved and been started elsewhere after AdmitRun's check.
			if j.startNamespaceGuard != nil {
				if err := j.startNamespaceGuard(running.Namespace); err != nil {
					return nil, err
				}
			}
			if executionMode == executionModeDistributed {
				return store.Get(running.ID)
			}

			// A local attempt holds no claim, so re-pending this run's tasks
			// here would execute them beside a container that may still be
			// running, whether under a live driver or an orphan of a dead one.
			// A live driver finishes the run; a dead one's run is finalized by
			// recovery (run_recovery.go). Either way this start has no work.
			log.Info("trigger start skipped: the job already has a run in flight", "job_id", j.id, "run_id", running.ID)
			return nil, run.ErrRunSkipped
		}

		started, err := store.Start(j.id, j.triggerID, startOpts...)
		return j.adoptCommittedStart(ctx, store, started, err)
	}

	snapshot, err := retryOnContentionDo(ctx, resolveRun)
	if err != nil {
		if errors.Is(err, run.ErrRunSkipped) || errors.Is(err, run.ErrRunQueued) {
			return nil
		}
		return err
	}
	if snapshot == nil {
		return nil
	}
	if snapshot.Status == run.StatusCancelled {
		// Durable cancellation can precede delivery of its asynchronous event.
		// A caller's earlier status read and live registered context are not
		// authority to resume this row. Its terminal write already owns the
		// original cause and callbacks; do not register tasks or finalize again.
		finalizationHandled = true
		return fmt.Errorf("run %s cancelled (%s): %w", snapshot.ID, snapshot.Error, context.Canceled)
	}

	runID := snapshot.ID
	runQuarantined := snapshot.Quarantine

	// THE run-cancel registration, for every path that reaches an engine.
	//
	// The kickoff sites register too, but they can only do so for a run id they
	// already hold — and the trigger paths do not: `caesium` cron
	// (internal/trigger/cron, both the scheduled fire and the catch-up sweep),
	// http, event and webhook triggers all call job.New(...).Run(ctx) and let
	// THIS function resolve the run above. Registering only at the kickoff sites
	// therefore left every trigger-originated run uncancellable, and silently:
	// CancelRunContexts returns 0 and the log line is gated on n > 0, so a
	// cancelled cron run looked identical to a cancelled manual one while its
	// container kept going.
	//
	// Registering here is the fix because this is the single point all eleven
	// paths converge on, immediately after the run id exists. The kickoff-site
	// registrations stay: they close the window between creating the run row and
	// entering Run, and the registry holds a SET per run id, so both entries
	// cancel the same work.
	cancelCtx, releaseCancel := RegisterRunCancel(ctx, runID)
	defer releaseCancel()
	ctx = run.WithContext(cancelCtx, runID)
	// Keep the registered owner context separate from the derived deadline
	// context: its cleanup cancel runs before the completion defer below.
	ownerCtx := ctx

	var runErr error
	finalizationHandled = true
	defer func() {
		// The run context is the authority for the whole-run deadline. It must
		// win over an earlier ordinary task failure: with continue-on-failure a
		// later task may consume the remaining run budget, and finalizing with
		// the earlier error would leave that task and its pending siblings
		// non-terminal. Per-task deadlines use child contexts and cannot enter
		// this branch.
		terminationWon := func() bool {
			switch cause := context.Cause(ctx); {
			case runTimeout > 0 && run.IsRunDeadlineError(cause):
				runErr = cause
				err = cause
			case serverShutdown(ownerCtx):
				runErr = runlife.ErrServerShutdown
				err = runErr
			case ownerCtx.Err() == context.Canceled:
				// Sample the owner, never the cleanup-canceled deadline child.
				runErr = run.NewRunCancellationError(context.Cause(ownerCtx))
				err = runErr
			default:
				return false
			}
			return true
		}
		complete := func() error {
			terminationWon()
			if errors.Is(runErr, runlife.ErrServerShutdown) && !run.IsRunDeadlineError(runErr) {
				return runlife.ErrServerShutdown
			}
			return store.Complete(runID, runErr)
		}
		if j.beforeComplete != nil {
			j.beforeComplete(runID)
		}
		completeErr := complete()
		for attempt := 0; errors.Is(completeErr, run.ErrRunHasPendingWork); attempt++ {
			if terminationWon() {
				completeErr = complete()
				break
			}
			// A per-partition retry landed after the DAG finished and before
			// this status write. HTTP kickoff only fires when reopened=true;
			// the run was still running so the handler will not start an
			// engine. Fresh retries are handed to a replacement — preserving
			// every undispatched successor, which the replacement must be
			// allowed to release if the retried partition succeeds — and the
			// retries this engine was started for but could not dispatch are
			// resolved explicitly. Completion callbacks fire from whichever
			// engine finalizes the run. The loop is bounded; its last word is
			// a hand-off, never a return that strands a retry.
			if attempt >= 2 {
				// Last resort, itself retried: a hand-off read can fail
				// transiently, and a refusal can be stale by the time it is
				// examined, so alternate hand-off and completion a few times
				// before conceding the run to an operator.
				for range 3 {
					if terminationWon() {
						completeErr = complete()
						break
					}
					handedOff, handoffErr := j.handOffPendingPartitionRetries(ctx, store, runID, snapshot.Params)
					if terminationWon() {
						completeErr = complete()
						break
					}
					if handedOff {
						return
					}
					if handoffErr != nil {
						runErr = errors.Join(runErr, handoffErr)
					}
					completeErr = complete()
					if !errors.Is(completeErr, run.ErrRunHasPendingWork) {
						break
					}
				}
				if errors.Is(completeErr, run.ErrRunHasPendingWork) {
					log.Error("run could not be finalized or handed off; leaving the run for an operator",
						"job_id", j.id, "run_id", runID)
					return
				}
				break
			}
			handedOff, updatedErr, recoverErr := j.recoverPendingPartitionRetries(ctx, store, runID, snapshot.Params, runErr)
			if terminationWon() {
				completeErr = complete()
				break
			}
			if recoverErr != nil {
				log.Error("run completion refused for a pending partition retry that could not be resolved; leaving the run for an operator",
					"job_id", j.id, "run_id", runID, "error", recoverErr)
				return
			}
			if handedOff {
				return
			}
			runErr = updatedErr
			completeErr = complete()
		}
		if errors.Is(completeErr, runlife.ErrServerShutdown) {
			return // The surviving owner keeps durable work and completion callbacks.
		}
		if completeErr != nil {
			log.Error("run completion persistence failure", "run_id", runID, "error", completeErr)
		}
		if runQuarantined {
			return
		}
		dispatchCtx := context.WithoutCancel(ctx)
		if err := j.dispatchRunCallbacks(dispatchCtx, j.id, runID, runErr); err != nil {
			log.Error("callback dispatch failure", "job_id", j.id, "run_id", runID, "error", err)
		}
	}()
	runTimeout, runTimeoutStartedAt, deadlineErr := store.RunExecutionDeadline(ctx, runID, runTimeout)
	if deadlineErr != nil {
		runErr = fmt.Errorf("resolve run deadline: %w", deadlineErr)
		return runErr
	}
	if runTimeout > 0 {
		var runCancel context.CancelFunc
		ctx, runCancel = context.WithDeadlineCause(ctx, runTimeoutStartedAt.Add(runTimeout), run.NewRunDeadlineError(runTimeout))
		defer runCancel()
	}
	svc := j.atomServiceFactory(ctx)

	var (
		tasks             models.Tasks
		taskOrder         map[uuid.UUID]int
		atomsByTask       map[uuid.UUID]*models.Atom
		tasksByID         map[uuid.UUID]*models.Task
		runners           map[uuid.UUID]*atomRunner
		triggerRuleByTask map[uuid.UUID]string
		adjacency         map[uuid.UUID][]uuid.UUID
		predecessors      map[uuid.UUID][]uuid.UUID
		indegree          map[uuid.UUID]int
	)
	if runQuarantined && executionMode != executionModeDistributed {
		var prepErr error
		tasks, taskOrder, atomsByTask, tasksByID, triggerRuleByTask, adjacency, predecessors, indegree, prepErr = prepareQuarantinedLocalGraph(ctx, j, store, runID)
		if prepErr != nil {
			runErr = prepErr
			return prepErr
		}
		runners = make(map[uuid.UUID]*atomRunner, len(tasks))
		log.Info("running quarantined replay from baseline descriptors", "job_id", j.id, "run_id", runID, "count", len(tasks))
	} else {
		listed, listErr := retryOnContentionDo(ctx, func() (models.Tasks, error) {
			return j.taskServiceFactory(ctx).List(&task.ListRequest{
				JobID:   j.id.String(),
				OrderBy: []string{"position", "created_at"},
			})
		})
		if listErr != nil {
			runErr = listErr
			return listErr
		}
		if len(listed) == 0 {
			runErr = fmt.Errorf("job %s has no tasks", j.id)
			return runErr
		}
		tasks = listed

		log.Info("running job tasks", "job_id", j.id, "count", len(tasks))

		taskOrder = make(map[uuid.UUID]int, len(tasks))
		atomsByTask = make(map[uuid.UUID]*models.Atom, len(tasks))
		tasksByID = make(map[uuid.UUID]*models.Task, len(tasks))
		runners = make(map[uuid.UUID]*atomRunner, len(tasks))
		triggerRuleByTask = make(map[uuid.UUID]string, len(tasks))

		for idx, t := range tasks {
			taskOrder[t.ID] = idx
			tasksByID[t.ID] = t

			rule := t.TriggerRule
			if rule == "" {
				rule = jobdefschema.TriggerRuleAllSuccess
			}
			triggerRuleByTask[t.ID] = rule

			modelAtom, atomErr := retryOnContentionDo(ctx, func() (*models.Atom, error) {
				return svc.Get(t.AtomID)
			})
			if atomErr != nil {
				runErr = atomErr
				return atomErr
			}

			atomsByTask[t.ID] = modelAtom
		}

		edges, edgeErr := retryOnContentionDo(ctx, func() (models.TaskEdges, error) {
			return j.taskEdgeServiceFactory(ctx).List(&taskedge.ListRequest{
				JobID:   j.id.String(),
				OrderBy: []string{"created_at"},
			})
		})
		if edgeErr != nil {
			runErr = edgeErr
			return edgeErr
		}

		adjacency = make(map[uuid.UUID][]uuid.UUID, len(tasks))
		predecessors = make(map[uuid.UUID][]uuid.UUID, len(tasks))
		indegree = make(map[uuid.UUID]int, len(tasks))
		edgeSet := make(map[uuid.UUID]map[uuid.UUID]struct{}, len(tasks))

		for _, t := range tasks {
			adjacency[t.ID] = []uuid.UUID{}
			predecessors[t.ID] = []uuid.UUID{}
			indegree[t.ID] = 0
		}

		addEdge := func(from, to uuid.UUID) {
			if _, ok := adjacency[from]; !ok {
				return
			}
			if _, ok := adjacency[to]; !ok {
				return
			}
			targets, ok := edgeSet[from]
			if !ok {
				targets = make(map[uuid.UUID]struct{})
				edgeSet[from] = targets
			}
			if _, exists := targets[to]; exists {
				return
			}
			adjacency[from] = append(adjacency[from], to)
			predecessors[to] = append(predecessors[to], from)
			indegree[to]++
			targets[to] = struct{}{}
		}

		addedEdges := 0
		for _, edge := range edges {
			addEdge(edge.FromTaskID, edge.ToTaskID)
			addedEdges++
		}

		if addedEdges == 0 && len(tasks) > 1 {
			// No explicit edges; fall back to sequential creation order.
			for idx := 0; idx < len(tasks)-1; idx++ {
				addEdge(tasks[idx].ID, tasks[idx+1].ID)
			}
		}

		registerInputs := make([]run.RegisterTaskInput, 0, len(tasks))
		for _, t := range tasks {
			atomModel := atomsByTask[t.ID]
			registerInputs = append(registerInputs, run.RegisterTaskInput{
				Task:                    t,
				Atom:                    atomModel,
				OutstandingPredecessors: indegree[t.ID],
			})
		}
		if err := store.RegisterTasks(runID, registerInputs); err != nil {
			runErr = err
			return err
		}
	}

	if executionMode == executionModeDistributed {
		runErr = waitForRunCompletion(ctx, store, runID, len(tasks), continueOnFailure, vars.WorkerPollInterval)
		return runErr
	}

	currentRun, err := retryOnContentionDo(ctx, func() (*run.JobRun, error) {
		return store.Get(runID)
	})
	if err != nil {
		runErr = err
		return err
	}

	// The local lane executes from the FROZEN task_runs rows, exactly as the
	// distributed worker does. RegisterTasks snapshots engine/image/command onto
	// each row when the run is registered and skips rows that already exist, so
	// on RE-ENTRY (`caesium run retry`, an owner takeover) the recipe is whatever
	// the run was registered with — not whatever the catalog says now. Building
	// the runners from a live `svc.Get(t.AtomID)` here meant a retry after a
	// `job apply` ran the NEW command locally while a distributed worker
	// (internal/worker/runtime_executor.go, which reads taskRun.Engine,
	// taskRun.Image and parseTaskCommand(taskRun.Command)) replayed the OLD one.
	// To pick up a definition change, trigger a new run.
	if err := buildLocalRunners(ctx, j, svc, store, currentRun, vars.TaskTimeout, atomsByTask, runners); err != nil {
		runErr = err
		return err
	}

	local := &localRun{
		ctx: ctx, j: j, store: store, snapshot: snapshot, currentRun: currentRun,
		tasks: tasks, atomsByTask: atomsByTask, tasksByID: tasksByID, runners: runners,
		taskOrder: taskOrder, triggerRuleByTask: triggerRuleByTask,
		adjacency: adjacency, predecessors: predecessors, indegree: indegree,
		vars: vars, secretResolver: secretResolver, runID: runID,
		runQuarantined: runQuarantined, maxParallel: maxParallel, continueOnFailure: continueOnFailure,
		queue:          make([]uuid.UUID, 0, len(tasks)),
		inQueue:        make(map[uuid.UUID]bool, len(tasks)),
		processed:      make(map[uuid.UUID]bool, len(tasks)),
		taskOutcomes:   make(map[uuid.UUID]run.TaskStatus, len(tasks)),
		taskOutputs:    make(map[uuid.UUID]map[string]string, len(tasks)),
		taskHashes:     make(map[uuid.UUID]string, len(tasks)),
		taskQuarantine: make(map[uuid.UUID]bool, len(tasks)),
		taskAttempts:   make(map[uuid.UUID]int, len(tasks)),
	}
	processed := local.processed
	taskOutcomes := local.taskOutcomes
	taskQuarantine := local.taskQuarantine
	taskAttempts := local.taskAttempts
	imageIdentityChecksRequired := false
	for _, taskState := range currentRun.Tasks {
		imageIdentityChecksRequired = imageIdentityChecksRequired || taskState.CacheEnabled && taskState.CachePinDigests || taskState.HasUnresolvedImageIdentity
	}

	local.imageIdentityChecksRequired = imageIdentityChecksRequired
	for _, taskState := range currentRun.Tasks {
		taskQuarantine[taskState.ID] = taskState.Quarantine || runQuarantined
		taskAttempts[taskState.ID] = max(taskState.Attempt, 1)
		indegree[taskState.ID] = taskState.OutstandingPredecessors
		if taskState.PartitionCount > 0 && !run.IsTerminal(taskState.Status) {
			// The collapsed view carries the FIRST instance's indegree. On
			// re-entry that instance can be a dependent the sweep already
			// skipped with its in-group indegree still recorded, which would
			// park the whole node behind a dependency that no longer matters.
			if minIndegree, ok := pendingGroupIndegree(store, runID, taskState.ID); ok {
				indegree[taskState.ID] = minIndegree
			}
		}
		switch taskState.Status {
		case run.TaskStatusSucceeded, run.TaskStatusCached:
			processed[taskState.ID] = true
			taskOutcomes[taskState.ID] = run.TaskStatusSucceeded
			if len(taskState.Output) > 0 {
				local.setTaskOutput(taskState.ID, taskState.Output)
			}
			local.terminalTasks++
		case run.TaskStatusSkipped:
			processed[taskState.ID] = true
			taskOutcomes[taskState.ID] = run.TaskStatusSkipped
			local.terminalTasks++
		case run.TaskStatusFailed:
			// A failure this re-entry does not reset is a settled outcome, not
			// a reason to abandon the run: whole-run retry never leaves one
			// behind, and a per-partition retry deliberately does — the reset
			// instance (and whatever its success releases) still has to
			// execute, with the run finishing failed on this preserved
			// failure. Bailing here left the accepted retry pending on a
			// terminal run, or — with the completion fence — spawned
			// replacement engines that bailed the same way.
			processed[taskState.ID] = true
			taskOutcomes[taskState.ID] = run.TaskStatusFailed
			local.terminalTasks++
			if runErr == nil {
				runErr = fmt.Errorf("task %s previously failed", taskState.ID)
			}
		}
	}

	returnedErr, completionErr := local.execute(runErr)
	runErr = completionErr
	return returnedErr
}

func normalizeExecutionMode(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case executionModeDistributed:
		return executionModeDistributed
	default:
		return executionModeLocal
	}
}

// A single group can publish hundreds of partition failures or skips.
// Count down to a possible completion, then merge the burst into one read.
// The first hint that reaches the threshold fixes the deadline.
type completionHints struct {
	remaining int
	check     <-chan time.Time
}

func (h *completionHints) taskDone() {
	if h.check != nil {
		return
	}
	h.remaining--
	if h.remaining <= 0 {
		h.check = time.After(10 * time.Millisecond)
	}
}

func waitForRunCompletion(ctx context.Context, store *run.Store, runID uuid.UUID, taskCount int, continueOnFailure bool, pollInterval time.Duration) error {
	if taskCount <= 0 {
		return nil
	}

	if pollInterval <= 0 {
		pollInterval = 1 * time.Second
	}

	var (
		ticker = time.NewTicker(pollInterval)
		ch     <-chan event.Event
		// haltedAt is the failed-task count the last halt sweep was issued
		// for; a failure count above it means a new failure to halt on.
		haltedAt = 0
		// stallTicks counts consecutive ticks that found nothing running and
		// nothing releasable; see the stall check for why one is not enough.
		stallTicks = 0
	)
	defer ticker.Stop()

	if bus := store.Bus(); bus != nil {
		types := []event.Type{event.TypeRunTerminal, event.TypeRunCompleted, event.TypeRunFailed, event.TypeRunCancelled}
		if !store.OwnerMemoryAdvancementEnabled() {
			// SQL workers settle task rows. The driver is responsible for
			// closing the run. In-memory owners already emit a run event.
			types = append(types, event.TypeTaskSucceeded, event.TypeTaskFailed, event.TypeTaskSkipped, event.TypeTaskCached)
		}
		subCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		events, err := bus.Subscribe(subCtx, event.Filter{RunID: runID, Types: types, IncludeQuarantine: true})
		if err == nil {
			ch = events
		}
	}

	// Subscribe before the initial read so a fast task cannot finish in
	// between. Count hints, not identities. Duplicates can cause another
	// read but only the persisted rows can prove completion.
	snapshot, err := retryOnContentionDo(ctx, func() (*run.JobRun, error) { return store.Get(runID) })
	if err != nil {
		return err
	}
	var hints completionHints
	hints.remaining, _, _, err = distributedProgress(snapshot, taskCount)
	if err != nil || hints.remaining == 0 {
		return err
	}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case evt, ok := <-ch:
			if !ok {
				ch = nil
				continue
			}
			if evt.Type == event.TypeRunFailed || evt.Type == event.TypeRunCancelled {
				snapshot, err := store.Get(runID)
				if err != nil {
					return err
				}
				if snapshot.Status == run.StatusCancelled {
					if snapshot.Error != "" {
						return errors.New(snapshot.Error)
					}
					return fmt.Errorf("run %s cancelled", runID)
				}
				if snapshot.Error != "" {
					return errors.New(snapshot.Error)
				}
				return fmt.Errorf("run %s failed", runID)
			}
			if evt.Type == event.TypeRunCompleted || evt.Type == event.TypeRunTerminal {
				snapshot, err := store.Get(runID)
				if err != nil {
					return err
				}
				if snapshot.Status == run.StatusFailed {
					if snapshot.Error != "" {
						return errors.New(snapshot.Error)
					}
					return fmt.Errorf("run %s failed", runID)
				}
				if snapshot.Status == run.StatusCancelled {
					if snapshot.Error != "" {
						return errors.New(snapshot.Error)
					}
					return fmt.Errorf("run %s cancelled", runID)
				}
				return nil
			}
			hints.taskDone()
		case <-hints.check:
			hints.check = nil
			snapshot, err := retryOnContentionDo(ctx, func() (*run.JobRun, error) { return store.Get(runID) })
			if err != nil {
				// A best-effort notification must not fail the run. The usual
				// poll is still responsible for reconciliation and stall checks.
				hints.remaining = 1
				continue
			}
			hints.remaining, _, _, err = distributedProgress(snapshot, taskCount)
			if err != nil || hints.remaining == 0 {
				return err
			}
		case <-ticker.C:
			hints.check = nil
			snapshot, err := store.Get(runID)
			if err != nil {
				return err
			}
			var failed, running int
			hints.remaining, failed, running, err = distributedProgress(snapshot, taskCount)
			if err != nil || hints.remaining == 0 {
				return err
			}
			if failed == 0 {
				continue
			}

			// `halt`: the worker that recorded the failure has already swept
			// the run (runtime_executor.go), so this pass is normally a no-op.
			// It is kept because a failure can be recorded by a path that is
			// not a worker — the owner failing a producer whose expansion could
			// not be planned, say — and because a worker can die between its
			// failure write and its sweep. HaltUnstartedTasks is pending-only,
			// so repeating it is free; it is re-issued whenever the failed
			// count grows so a second failure halts what the first left
			// dispatchable.
			if !continueOnFailure && failed > haltedAt {
				if _, err := store.HaltUnstartedTasks(runID, uuid.Nil, nil); err != nil {
					// Retry on the next tick rather than finalize the run on a
					// transient store error; the worker's own sweep has most
					// likely already done the work.
					log.Warn("failed to halt unstarted tasks; retrying next tick", "run_id", runID, "error", err)
					continue
				}
				haltedAt = failed
				continue
			}

			if running > 0 {
				continue
			}

			// Nothing is running and something has failed. That used to be
			// read as "nothing more will happen", and it fired too early: a
			// failed predecessor releases its rule-tolerant successors in the
			// same transaction that records the failure, and for the moment
			// between that commit and the dispatcher's next tick nothing is
			// running — so the run was finalized, after which the claim
			// predicates' `jr.status = running` refused the released row
			// forever. A pending step whose predecessors are all terminal is
			// exactly what the dispatcher is about to claim (or the cascade
			// about to skip), so it is not a stall; only a run with NO such
			// step is. The store answers that from the run's edges, so the
			// in-memory owner lane, which never decrements the row scalar,
			// gets the same answer as the SQL lanes.
			releasable, err := store.HasReleasablePending(runID)
			if err != nil {
				return err
			}
			if releasable {
				stallTicks = 0
				continue
			}
			// The snapshot and the readiness query are two reads: a pending row
			// can be claimed, run and complete between them, in which case the
			// run is finished, not stalled. Only two consecutive ticks that
			// agree — the second re-reads the snapshot first — count as a stall.
			stallTicks++
			if stallTicks < 2 {
				continue
			}
			return fmt.Errorf("run %s has %d failed task(s) and %d unresolved pending task(s)", runID, failed, hints.remaining)
		}
	}
}

// distributedProgress uses the same collapsed task groups for notifications
// and fallback polls. A partition is not a completed group.
func distributedProgress(snapshot *run.JobRun, taskCount int) (remaining, failed, running int, err error) {
	remaining = max(len(snapshot.Tasks), taskCount)
	cancelled := false
	for _, task := range snapshot.Tasks {
		if run.IsTerminal(task.Status) {
			remaining--
		}
		switch task.Status {
		case run.TaskStatusFailed:
			failed++
		case run.TaskStatusRunning, run.TaskStatusAwaitingApproval:
			running++
		case run.TaskStatusCancelled:
			cancelled = true
		}
	}
	switch {
	case snapshot.Status == run.StatusCancelled && snapshot.Error != "":
		err = errors.New(snapshot.Error)
	case snapshot.Status == run.StatusCancelled || (remaining == 0 && cancelled):
		err = fmt.Errorf("run %s cancelled", snapshot.ID)
	case remaining == 0 && failed > 0:
		err = fmt.Errorf("run %s completed with %d failed task(s)", snapshot.ID, failed)
	}
	return
}
