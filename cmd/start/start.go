package start

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/signal"
	"runtime/pprof"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/caesium-cloud/caesium/api"
	authmw "github.com/caesium-cloud/caesium/api/middleware"
	agentsvc "github.com/caesium-cloud/caesium/api/rest/service/agent"
	connectorsvc "github.com/caesium-cloud/caesium/api/rest/service/connector"
	incidentsvc "github.com/caesium-cloud/caesium/api/rest/service/incident"
	jsvc "github.com/caesium-cloud/caesium/api/rest/service/job"
	runsvc "github.com/caesium-cloud/caesium/api/rest/service/run"
	triggersvc "github.com/caesium-cloud/caesium/api/rest/service/trigger"
	"github.com/caesium-cloud/caesium/internal/auth"
	authldap "github.com/caesium-cloud/caesium/internal/auth/ldap"
	authoidc "github.com/caesium-cloud/caesium/internal/auth/oidc"
	"github.com/caesium-cloud/caesium/internal/auth/policy"
	authsaml "github.com/caesium-cloud/caesium/internal/auth/saml"
	"github.com/caesium-cloud/caesium/internal/cache"
	connectorcore "github.com/caesium-cloud/caesium/internal/connector"
	"github.com/caesium-cloud/caesium/internal/dbbackup"
	"github.com/caesium-cloud/caesium/internal/dispatch"
	dispatchpki "github.com/caesium-cloud/caesium/internal/dispatch/pki"
	"github.com/caesium-cloud/caesium/internal/event"
	"github.com/caesium-cloud/caesium/internal/executor"
	"github.com/caesium-cloud/caesium/internal/freshness"
	"github.com/caesium-cloud/caesium/internal/imagecheck"
	"github.com/caesium-cloud/caesium/internal/incident"
	"github.com/caesium-cloud/caesium/internal/job"
	"github.com/caesium-cloud/caesium/internal/jobdef"
	"github.com/caesium-cloud/caesium/internal/jobdef/git"
	"github.com/caesium-cloud/caesium/internal/jobdef/runtime"
	"github.com/caesium-cloud/caesium/internal/lineage"
	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/caesium-cloud/caesium/internal/notification"
	"github.com/caesium-cloud/caesium/internal/ratelimit"
	"github.com/caesium-cloud/caesium/internal/run"
	"github.com/caesium-cloud/caesium/internal/runlife"
	"github.com/caesium-cloud/caesium/internal/runqueue"
	triggerevent "github.com/caesium-cloud/caesium/internal/trigger/event"
	triggerhttp "github.com/caesium-cloud/caesium/internal/trigger/http"
	"github.com/caesium-cloud/caesium/internal/worker"
	"github.com/caesium-cloud/caesium/pkg/db"
	"github.com/caesium-cloud/caesium/pkg/dqlite"
	"github.com/caesium-cloud/caesium/pkg/env"
	"github.com/caesium-cloud/caesium/pkg/log"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"gorm.io/gorm"
)

// dqliteDispatchPeerResolver returns a PeerLister that discovers all dqlite
// cluster members (excluding abstract-unix and empty addresses) and converts
// them to node-address strings for the dispatch loop.  The loop itself
// converts these to base HTTP URLs using the API port.
func dqliteDispatchPeerResolver() dispatch.PeerLister {
	return dispatch.PeerListerFunc(func(ctx context.Context) ([]string, error) {
		nodes, err := dqlite.Cluster(ctx)
		if err != nil {
			return nil, err
		}
		peers := make([]string, 0, len(nodes))
		for _, node := range nodes {
			if node.Address == "" || strings.HasPrefix(node.Address, "@") {
				continue
			}
			peers = append(peers, node.Address)
		}
		return peers, nil
	})
}

// derivedRunRetryBackoffs bounds the freshness launcher's two post-admission
// reads: the job lookup and the pre-execution status fence. The run row is
// already committed by the time the launcher runs, so a transient contention
// error must neither cost the run nor be mistaken for an answer; a persistent
// one must still terminalize it rather than spin forever.
var derivedRunRetryBackoffs = []time.Duration{
	50 * time.Millisecond,
	250 * time.Millisecond,
	time.Second,
}

// freshnessRunLauncher executes a freshness-derived run's DAG.
//
// The evaluator admits the run through the shared run store (the same
// startRun → admit seam cron, HTTP, event and manual runs use) but cannot
// execute it itself: internal/job depends on internal/freshness, so the
// executor is injected here. This mirrors the run-queue dequeuer's launch path
// and the manual-run controller: reserve owned work, register cancellation
// before lookup, and hand the run id to job.Run to build and dispatch the DAG.
func freshnessRunLauncher(store *run.Store) freshness.RunLauncher {
	return newFreshnessRunLauncher(
		store,
		func(ctx context.Context, jobID uuid.UUID) (*models.Job, error) {
			return jsvc.Service(ctx).Get(jobID)
		},
		func(ctx context.Context, j *models.Job, r *run.JobRun) error {
			return job.New(
				j,
				job.WithRunStoreFactory(func() *run.Store { return store }),
				job.WithParams(r.Params),
			).Run(ctx)
		},
	)
}

// recoveredRunAdopter re-enters a run whose driver stopped. The run is admitted
// and its row may be all that remains, so this takes the same execution
// reservation and cancel registration every other kickoff does. A refused
// reservation means this server is stopping; the run's heartbeat then lapses for
// whichever server sweeps next.
func recoveredRunAdopter(store *run.Store) func(context.Context, uuid.UUID, uuid.UUID) error {
	return func(ctx context.Context, jobID, runID uuid.UUID) error {
		j, err := retainedJob(ctx, store.DB(), jobID)
		if err != nil {
			return err
		}
		recorded, err := store.Get(runID)
		if err != nil {
			return err
		}
		workCtx, release, err := runlife.FromContext(ctx).Reserve(ctx)
		if err != nil {
			return err
		}
		cancelCtx, releaseCancel := job.RegisterRunCancel(workCtx, runID)
		go func() {
			defer release()
			defer releaseCancel()
			if err := job.New(j, job.WithTriggerID(nil), job.WithParams(recorded.Params)).Run(run.WithContext(cancelCtx, runID)); err != nil {
				log.Error("adopted run failure", "job_id", jobID, "run_id", runID, "error", err)
			}
		}()
		return nil
	}
}

// retainedJob reads a run's job even if it was deleted. Deleting a job with a
// run in flight is allowed and only soft-deletes it, leaving its tasks in place,
// so the run can still finish and free what it holds.
func retainedJob(ctx context.Context, conn *gorm.DB, jobID uuid.UUID) (*models.Job, error) {
	var j models.Job
	if err := conn.WithContext(ctx).Unscoped().First(&j, "id = ?", jobID).Error; err != nil {
		return nil, err
	}
	return &j, nil
}

// newFreshnessRunLauncher is freshnessRunLauncher with its job lookup and its
// executor injected, so the post-admission failure path is testable without a
// container runtime or the global database handle.
func newFreshnessRunLauncher(
	store *run.Store,
	loadJob func(context.Context, uuid.UUID) (*models.Job, error),
	execute func(context.Context, *models.Job, *run.JobRun) error,
) freshness.RunLauncher {
	return func(ctx context.Context, r *run.JobRun) {
		if r == nil {
			return
		}
		// Detached from the evaluator's tick context on purpose: the run
		// outlives the evaluation that derived it.
		//
		// Register the run's cancellation BEFORE the job lookup, not after.
		// job.Run registers too — the registry holds a SET per run id, so both
		// entries cancel the same work — but its registration is on the far side
		// of loadDerivedRunJob's retry schedule. The admitted run is already
		// visible to CancelRun and to the concurrency `replace` admission, so a
		// cancel landing in that window would otherwise reach no registered
		// context and the DAG would start anyway. This is the same reason the
		// other kickoff sites register: to close the gap between the run row
		// existing and Run being entered (internal/job/job.go).
		workCtx, releaseWork, err := freshness.TakeRunReservation(ctx)
		if errors.Is(err, freshness.ErrNoRunReservation) {
			owner := runlife.FromContext(ctx)
			workCtx, releaseWork, err = owner.Reserve(ctx)
			if err != nil {
				if errors.Is(err, runlife.ErrClosed) && errors.Is(owner.Cause(), runlife.ErrServerShutdown) {
					log.Info("freshness: shutdown refused execution ownership; leaving admitted run for takeover", "run_id", r.ID)
					return
				}
				// This direct caller already admitted the row but acquired no
				// execution ownership. Settle that exact row without dispatch.
				cause := fmt.Errorf("freshness: derived run submission refused: %w", err)
				if _, completeErr := store.CompleteIfActive(r.ID, cause); completeErr != nil {
					log.Error("freshness: refused derived run could not be finalized; leaving it for an operator",
						"job_id", r.JobID, "run_id", r.ID, "error", completeErr)
				}
			}
		}
		if err != nil {
			// A consumed evaluator token may be a duplicate invocation while
			// the first launcher still owns execution. Never finalize its run.
			log.Warn("freshness: derived run submission refused", "run_id", r.ID, "error", err)
			return
		}
		cancelCtx, releaseCancel := job.RegisterRunCancel(workCtx, r.ID)
		runCtx := run.WithContext(cancelCtx, r.ID)
		go func() {
			defer releaseWork()
			defer releaseCancel()
			launchDerivedRun(runCtx, store, r, loadJob, execute)
		}()
	}
}

// launchDerivedRun is the synchronous body of the freshness launcher.
func launchDerivedRun(
	ctx context.Context,
	store *run.Store,
	r *run.JobRun,
	loadJob func(context.Context, uuid.UUID) (*models.Job, error),
	execute func(context.Context, *models.Job, *run.JobRun) error,
) {
	if errors.Is(runlife.CancellationCause(ctx), runlife.ErrServerShutdown) {
		return
	}
	j, err := loadDerivedRunJob(ctx, r.JobID, loadJob)
	if err != nil {
		if errors.Is(runlife.CancellationCause(ctx), runlife.ErrServerShutdown) {
			return
		}
		// The run row and its `derived` audit are already committed. job.Run —
		// whose aborted-resume finalizer would normally terminalize a run that
		// never reached an engine — is never entered on this path, so a bare
		// log would leave exactly the stranded `running`-with-no-tasks row this
		// launcher exists to prevent: the evaluator would then report
		// skipped_active_run forever, and a maxRuns policy would refuse every
		// later arrival. Finalize it here instead. CompleteIfActive is the
		// conditional transition — it is a no-op on an already-terminal run.
		log.Error("freshness: derived run could not load its job; failing the run",
			"job_id", r.JobID, "run_id", r.ID, "error", err)
		cause := fmt.Errorf("freshness: derived run could not load job %s: %w", r.JobID, err)
		if _, completeErr := store.CompleteIfActive(r.ID, cause); completeErr != nil {
			log.Error("freshness: derived run could not be finalized after a failed job lookup; leaving it for an operator",
				"job_id", r.JobID, "run_id", r.ID, "error", completeErr)
		}
		return
	}
	if errors.Is(runlife.CancellationCause(ctx), runlife.ErrServerShutdown) {
		return
	}
	// Fence before the engine: the run may have been cancelled or replaced while
	// the lookup ran. job.Run resolves a run id from the context without
	// checking its status, and RegisterTasks has no parent-status guard, so
	// without this the local executor would launch containers for a cancelled
	// run — the cancel reconciler stops them later, but a short task finishes
	// its side effects first.
	switch verdict, reason := derivedRunFence(ctx, store, r); verdict {
	case fenceStop:
		if ctx.Err() != nil {
			cause := fmt.Errorf("freshness: derived execution canceled before dispatch: %w", context.Cause(ctx))
			if _, completeErr := store.CompleteIfActive(r.ID, cause); completeErr != nil {
				log.Error("freshness: canceled derived run could not be finalized; leaving it for an operator",
					"job_id", r.JobID, "run_id", r.ID, "error", completeErr)
			}
		}
		log.Info("freshness: derived run is no longer launchable; not executing",
			"job_id", r.JobID, "run_id", r.ID, "reason", reason)
		return
	case fenceUnresolved:
		if errors.Is(runlife.CancellationCause(ctx), runlife.ErrServerShutdown) {
			return
		}
		// Fail CLOSED. A cancellation that landed before this launcher
		// registered is visible only in the row, so an unreadable status cannot
		// be read as "still active" — that is precisely the case where
		// proceeding executes a cancelled run. Terminalize conditionally so the
		// run is not stranded either; if it was already cancelled this is a
		// no-op, and if the database is this unwell the run could not have
		// executed anyway.
		log.Error("freshness: could not confirm a derived run is still active; failing it instead of executing",
			"job_id", r.JobID, "run_id", r.ID, "reason", reason)
		cause := fmt.Errorf("freshness: could not confirm derived run %s is still active: %s", r.ID, reason)
		if _, completeErr := store.CompleteIfActive(r.ID, cause); completeErr != nil {
			log.Error("freshness: derived run could not be finalized after an unresolved status fence; leaving it for an operator",
				"job_id", r.JobID, "run_id", r.ID, "error", completeErr)
		}
		return
	}
	if err := execute(ctx, j, r); err != nil {
		log.Error("freshness: derived job run failure",
			"job_id", r.JobID, "run_id", r.ID, "error", err)
	}
}

// fenceVerdict is the pre-execution status fence's answer.
type fenceVerdict int

const (
	// fenceLaunch means the run was CONFIRMED still active.
	fenceLaunch fenceVerdict = iota
	// fenceStop means the run is cancelled or otherwise terminal.
	fenceStop
	// fenceUnresolved means the run's status could not be established. It is
	// deliberately distinct from fenceLaunch: "I could not check" is not
	// "it is fine".
	fenceUnresolved
)

// derivedRunFence decides whether an admitted derived run may still be handed
// to an engine.
//
// Two independent checks, because they cover different windows: ctx.Err()
// catches a cancellation delivered through the in-process registry, and the
// store read catches one that landed BEFORE this launcher registered, or whose
// run_cancelled event the non-blocking bus dropped (the reason
// StartRunCancelReconciler exists at all). The store read is the only evidence
// for that second window, so a transient failure to perform it is retried on a
// bounded schedule and, if it never succeeds, reported as unresolved rather
// than waved through.
func derivedRunFence(ctx context.Context, store *run.Store, r *run.JobRun) (fenceVerdict, string) {
	if err := ctx.Err(); err != nil {
		return fenceStop, err.Error()
	}
	var lastErr error
	for attempt := 0; ; attempt++ {
		current, err := store.Get(r.ID)
		switch {
		case err != nil:
			lastErr = err
		case current == nil:
			lastErr = fmt.Errorf("run %s not found", r.ID)
		default:
			switch current.Status {
			case run.StatusCancelled, run.StatusSucceeded, run.StatusFailed, run.StatusSkipped:
				return fenceStop, "run is " + string(current.Status)
			}
			return fenceLaunch, ""
		}
		// A row that is genuinely gone will not reappear; do not burn the
		// schedule on it.
		if errors.Is(lastErr, gorm.ErrRecordNotFound) || attempt >= len(derivedRunRetryBackoffs) {
			return fenceUnresolved, lastErr.Error()
		}
		select {
		case <-ctx.Done():
			return fenceStop, ctx.Err().Error()
		case <-time.After(derivedRunRetryBackoffs[attempt]):
		}
	}
}

// loadDerivedRunJob reads the job behind an already-admitted derived run,
// retrying on a bounded schedule so transient database contention does not
// terminalize a run that is otherwise perfectly launchable.
func loadDerivedRunJob(
	ctx context.Context,
	jobID uuid.UUID,
	loadJob func(context.Context, uuid.UUID) (*models.Job, error),
) (*models.Job, error) {
	var lastErr error
	for attempt := 0; ; attempt++ {
		j, err := loadJob(ctx, jobID)
		if err == nil {
			if j == nil {
				return nil, fmt.Errorf("job %s not found", jobID)
			}
			return j, nil
		}
		lastErr = err
		if errors.Is(err, gorm.ErrRecordNotFound) || attempt >= len(derivedRunRetryBackoffs) {
			return nil, lastErr
		}
		select {
		case <-ctx.Done():
			return nil, lastErr
		case <-time.After(derivedRunRetryBackoffs[attempt]):
		}
	}
}

const (
	usage   = "start"
	short   = "Start a caesium scheduling instance"
	long    = "This command starts a caesium scheduling instance"
	example = "caesium start"

	dqliteWakeupPeerCacheTTL = 5 * time.Second
)

var (
	// Cmd is the start command.
	Cmd = &cobra.Command{
		Use:        usage,
		Args:       cobra.NoArgs,
		Short:      short,
		Long:       long,
		Aliases:    []string{"s"},
		SuggestFor: []string{"launch", "boot", "up", "run", "begin"},
		Example:    example,
		RunE:       start,
	}
)

func validateDatabasePlatform(databaseType string, dqliteSupported bool) error {
	if usesInternalDqlite(databaseType) && !dqliteSupported {
		return dqlite.ErrUnsupportedPlatform
	}
	return nil
}

func start(cmd *cobra.Command, args []string) error {
	vars := env.Variables()
	if err := validateDatabasePlatform(vars.DatabaseType, dqlite.Supported()); err != nil {
		cmd.SilenceUsage = true
		return err
	}

	backups, err := dbbackup.New(vars)
	if err != nil {
		cmd.SilenceUsage = true
		return fmt.Errorf("database backup configuration: %w", err)
	}

	// The server logs to stdout (main() defaulted the CLI to stderr). Restore
	// stdout BEFORE CaptureStderr redirects fd 2 through a pipe back into the
	// logger — routing logs to stderr here would feed that pipe in a loop.
	log.ToStdout()

	if err := log.CaptureStderr(); err != nil {
		log.Warn("failed to capture stderr for unified logging", "error", err)
	}

	if err := loadConnectorFile(vars); err != nil {
		return err
	}

	configureRuntimeProfiles(vars)
	ctx, cancelFunc := context.WithCancel(context.Background())
	supervisor := runlife.New(context.WithoutCancel(ctx))
	ctx = runlife.WithSupervisor(ctx, supervisor)
	var internalSrv *dispatch.InternalServer
	var pprofSrv *pprofServer
	shutdownCoordinator := newShutdownCoordinator(shutdownConfig{
		cancel:      cancelFunc,
		supervisor:  supervisor,
		gracePeriod: vars.ShutdownGracePeriod,
		internalShutdown: func(ctx context.Context) error {
			if internalSrv == nil {
				return nil
			}
			return internalSrv.Shutdown(ctx)
		},
		pprofShutdown: func(ctx context.Context) error {
			return pprofSrv.Shutdown(ctx)
		},
	})
	deactivateShutdown := activateShutdownCoordinator(shutdownCoordinator)
	defer deactivateShutdown()
	defer func() {
		if err := shutdown(); err != nil {
			log.Error("graceful shutdown failed", "error", err)
		}
	}()

	runAsync := shutdownCoordinator.runAsync
	errs := make(chan error, 1)
	reportErr := func(err error) {
		if err == nil || ctx.Err() != nil {
			return
		}
		select {
		case errs <- err:
		default:
			log.Error("background routine exited after an error was already reported", "error", err)
		}
	}

	signalCtx, stopSignals := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()

	signalChan := make(chan os.Signal, 1)
	signal.Notify(signalChan, syscall.SIGUSR1)
	defer signal.Stop(signalChan)
	runAsync(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case s := <-signalChan:
				if s != syscall.SIGUSR1 {
					continue
				}
				log.Info("dumping stack traces due to SIGUSR1 signal")
				if profile := pprof.Lookup("goroutine"); profile != nil {
					if err := profile.WriteTo(os.Stdout, 1); err != nil {
						log.Error("write goroutine profile", "error", err)
					}
				}
			}
		}
	})

	if strings.TrimSpace(vars.PprofAddr) != "" {
		var err error
		pprofSrv, err = startPprofServer(ctx, vars.PprofAddr)
		if err != nil {
			return fmt.Errorf("start pprof listener: %w", err)
		}
		runAsync(func() {
			if err := pprofSrv.Serve(); err != nil && ctx.Err() == nil {
				reportErr(err)
			}
		})
	}

	log.Info("migrating database")
	if err := db.Migrate(); err != nil {
		log.Fatal("database migration failure", "error", err)
	}
	if err := backups.Start(ctx, runAsync, reportErr); err != nil {
		return err
	}
	if vars.ConnectorsEnabled {
		if err := confirmCatalogEpoch(ctx); err != nil {
			log.Fatal("connector catalog unreadable", "error", err)
		}
	}
	event.StartIngestRetentionPruner(ctx, event.NewIngestStore(db.Connection()), vars.EventRetention)
	event.StartWebhookEventRetentionPruner(ctx, event.NewWebhookEventStore(db.Connection()), vars.WebhookEventRetention)
	if vars.DataAssertionsEnabled {
		// Dataset metrics are only written while the circuit breaker is on, so
		// the pruner is gated on the same master flag rather than a knob of its
		// own (arc convention 1: one feature gate).
		run.StartDatasetMetricRetentionPruner(ctx, db.Connection(), vars.DatasetMetricRetention)
		// caesium_dataset_holds_active is a gauge over PERSISTED state, so it
		// is seeded from the table here: a node that restarts while datasets
		// are held would otherwise report zero until the next open or release
		// moved it.
		run.SyncDatasetHoldsActive(ctx, db.Connection())
	}
	if vars.CacheEnabled {
		runAsync(func() {
			cache.RefreshEntriesMetric(ctx, db.Connection(), 15*time.Second)
		})
	}
	if vars.RateLimitPrunerEnabled {
		runAsync(func() {
			log.Info("launching rate limit token pruner", "interval", vars.RateLimitPruneInterval)
			ratelimit.NewPruner(db.Connection()).Run(ctx, vars.RateLimitPruneInterval)
		})
	}

	bus := event.New()
	runStore := run.Default()
	runStore.SetBus(bus)
	jsvc.Service(ctx).SetBus(bus)
	runsvc.New(ctx).SetBus(bus)
	// Make a cancelled run reach the LOCAL executor's containers: CancelRun and
	// the concurrency `replace` admission both publish run_cancelled, and this
	// subscriber turns it into a context cancel for every in-process engine
	// driving that run (internal/job/cancel_registry.go). The distributed lane's
	// half is claim-loss detection in internal/worker.
	job.SubscribeRunCancellations(ctx, bus)
	// …and make that reach the container even when the event does not. The bus
	// is non-blocking: Publish drops run_cancelled on a full subscriber buffer,
	// and the subscriber above is the only thing listening, so one dropped event
	// used to orphan a local container for the rest of its natural life. The
	// reconciler re-derives the answer from the run rows on a timer, so a lost
	// event costs one interval instead of the whole run.
	job.StartRunCancelReconciler(ctx, runStore, vars.CancelReconcileInterval)
	// Bring a run whose server stopped to an outcome, whatever triggers its job
	// has. It needs nothing above the store, so it starts with the executors.
	job.StartRunDriverHeartbeat(ctx, runStore, vars.RunLeaseTTL)
	job.StartRunRecovery(ctx, job.RunRecoveryConfig{
		Store:         runStore,
		TTL:           vars.RunLeaseTTL,
		ExecutionMode: vars.ExecutionMode,
		Adopt:         recoveredRunAdopter(runStore),
	})
	// A namespace run quota parks trigger starts in run_queue whatever the
	// queue flags say, so a configured access policy file (the only source of
	// quotas; an invalid one is fatal in initAuth) always starts the
	// dequeuer. With both flags off it runs quota-only: it drains rows the
	// quota holds and leaves every ordinary queue row exactly as before. The
	// dequeuer reads the policy at each tick, so quotas a reload adds drain.
	// Rows a since-removed file parked also start it (runQueueDrainMode).
	// initAuth installs the file only after the dequeuer and the freshness
	// evaluator start, so until then the namespace gate refuses (and the
	// dequeuer claims nothing) rather than admitting past an unread quota.
	run.ExpectNamespacePolicy(strings.TrimSpace(vars.AuthPolicyFile) != "")
	if startDequeuer, quotaOnly := runQueueDrainMode(ctx, vars, runStore.HasQuotaHeldRuns); startDequeuer {
		dequeuer := runqueue.NewDequeuer(runqueue.Config{
			DB:                  db.Connection(),
			Store:               runStore,
			NodeID:              vars.NodeAddress,
			Interval:            vars.RunQueueDequeueInterval,
			StaleClaimThreshold: vars.RunQueueClaimStaleAfter,
			LeaderCheck:         dequeuerLeaderCheck(vars.DatabaseType),
			QuotaOnly:           quotaOnly,
		})
		runAsync(func() {
			log.Info("launching run queue dequeuer", "interval", vars.RunQueueDequeueInterval, "stale_claim_after", vars.RunQueueClaimStaleAfter, "max_depth", vars.RunQueueMaxDepth, "quota_only", quotaOnly)
			dequeuer.Run(ctx)
		})
	}
	// The data circuit breaker's `park` disposition (metadata.onUpstreamHold:
	// park) owns its own leader-gated release-drain loop, independent of the
	// concurrency dequeuer and CAESIUM_RUN_QUEUE_ENABLED. It always runs (even
	// when CAESIUM_DATA_ASSERTIONS_ENABLED is false and the queue is empty at
	// startup) so a disabled replacement follower that takes over leadership
	// during a rolling disable drains any dataset_hold row the old enabled
	// leader parked before rolling out. Idle ticks do zero writes on followers
	// and only read indexed dataset_hold rows on the leader.
	holdDrainer := newHoldDrainer(db.Connection(), runStore, bus, vars, dequeuerLeaderCheck(vars.DatabaseType))
	runAsync(func() {
		log.Info("launching dataset hold release drainer",
			"interval", vars.RunQueueDequeueInterval,
			"stale_claim_after", vars.RunQueueClaimStaleAfter,
			"force_start_buffer", vars.HoldParkForceStartBuffer,
			"p95_samples", vars.HoldParkP95Samples)
		holdDrainer.Run(ctx)
	})
	if vars.FreshnessEnabled {
		conn := db.Connection()
		// Wire the process-wide arrival observer (used by the ingest/webhook
		// controllers) to the bus so an accepted arrival advance publishes
		// dataset_advanced, waking the evaluator without a timer tick.
		freshness.DefaultArrivalObserver().SetBus(bus)
		// Freeze each run's consumed-input watermarks onto the run row as it is
		// created, so a completion is only ever credited with the view the run
		// actually started from.
		run.SetStartParamsEnricher(freshness.EnrichStartParams)
		// ...and bind that view to the namespace the run is admitted in.
		run.SetStartParamsFence(freshness.FenceStartParams)
		capturer := freshness.NewCapturer(bus, conn)
		evaluator := freshness.NewEvaluator(freshness.Config{
			DB:                    conn,
			Bus:                   bus,
			RunStore:              runStore,
			LaunchRun:             freshnessRunLauncher(runStore),
			Interval:              vars.FreshnessEvalInterval,
			MaxDerivationsPerTick: vars.FreshnessMaxDerivationsPerTick,
			MaxTriggerDepth:       vars.MaxTriggerDepth,
			LeaderCheck:           dqlite.IsLocalLeader,
		})
		runAsync(func() {
			log.Info("launching freshness capturer")
			if err := capturer.Start(ctx); err != nil && ctx.Err() == nil {
				log.Error("freshness capturer exited", "error", err)
			}
		})
		runAsync(func() {
			log.Info("launching freshness evaluator", "interval", vars.FreshnessEvalInterval, "max_derivations_per_tick", vars.FreshnessMaxDerivationsPerTick)
			evaluator.Run(ctx)
		})
	}

	distributedMode := strings.EqualFold(strings.TrimSpace(vars.ExecutionMode), "distributed")
	wakeupSignaler := worker.NewWakeupSignaler()
	var distributedWakeups *worker.DistributedWakeups
	var internalWakeupHandler api.InternalWakeupHandler
	if distributedMode {
		if strings.TrimSpace(vars.InternalWakeupToken) != "" {
			distributedWakeups = worker.NewDistributedWakeups(worker.DistributedWakeupConfig{
				Token:      vars.InternalWakeupToken,
				FanoutMode: vars.WakeupFanoutMode,
				Signaler:   wakeupSignaler,
				Resolver: worker.NewCachedWakeupPeerResolver(
					dqliteWakeupPeerResolver(vars.NodeAddress, vars.Port),
					dqliteWakeupPeerCacheTTL,
				),
			})
			internalWakeupHandler = func(ctx context.Context, id string, ttl int) {
				distributedWakeups.HandleRemote(ctx, worker.WakeupMessage{ID: id, TTL: ttl})
			}
			runAsync(func() {
				log.Info("launching distributed wakeup fanout", "mode", vars.WakeupFanoutMode)
				if err := distributedWakeups.Start(ctx, bus); err != nil && ctx.Err() == nil {
					log.Error("distributed wakeup fanout exited", "error", err)
				}
			})
		} else {
			log.Warn("distributed wakeups disabled; set CAESIUM_INTERNAL_WAKEUP_TOKEN to enable cross-node wakeups")
		}
	}

	// --- Phase 2: Run-Owner Coordination ---
	//
	// When CAESIUM_RUN_OWNER_ENABLED=true, every new run is assigned an owner
	// node that holds its DAG coordination state and dispatches work to workers
	// via /internal/dispatch.  Workers push results back via /internal/complete.
	//
	// When the flag is false (default), this block is a no-op and the system
	// behaves byte-identically to Phase 1.
	var distributedPool *worker.Pool
	if vars.WorkerEnabled && distributedMode {
		distributedPool = worker.NewPool(vars.WorkerPoolSize)
	}
	var ownerDispatchHandler *dispatch.Handler
	var ownerInternalServerTLS *tls.Config
	if vars.RunOwnerEnabled {
		mtls := dispatch.MTLSConfig{
			CAFile:   vars.InternalMTLSCA,
			CertFile: vars.InternalMTLSCert,
			KeyFile:  vars.InternalMTLSKey,
		}
		configuredFields := 0
		for _, value := range []string{mtls.CAFile, mtls.CertFile, mtls.KeyFile} {
			if strings.TrimSpace(value) != "" {
				configuredFields++
			}
		}
		if configuredFields > 0 && !mtls.Configured() {
			return fmt.Errorf("run-owner mode: set all explicit mTLS material paths (CAESIUM_INTERNAL_MTLS_CA/CERT/KEY) or leave all three unset for automatic provisioning")
		}

		var holder *dispatchpki.MaterialHolder
		if mtls.Configured() {
			var err error
			holder, err = dispatchpki.NewStaticMaterialHolder(mtls.CAFile, mtls.CertFile, mtls.KeyFile)
			if err != nil {
				return fmt.Errorf("run-owner mode: load explicit internal mTLS material: %w", err)
			}
		} else {
			mtlsToken := strings.TrimSpace(vars.InternalMTLSToken)
			if mtlsToken == "" {
				mtlsToken = strings.TrimSpace(vars.InternalWakeupToken)
			}
			if mtlsToken == "" {
				return fmt.Errorf("run-owner mode requires either explicit mTLS material (CAESIUM_INTERNAL_MTLS_CA/CERT/KEY) or a shared token (CAESIUM_INTERNAL_WAKEUP_TOKEN) for automatic provisioning")
			}
			if len(mtlsToken) < 32 {
				log.Warn("CAESIUM_INTERNAL_WAKEUP_TOKEN/CAESIUM_INTERNAL_MTLS_TOKEN is shorter than 32 bytes; use a high-entropy random token for internal mTLS auto-provisioning")
			}
			provisioner, err := dispatchpki.NewProvisioner(dispatchpki.Config{
				Store:             dispatchpki.NewStore(db.Connection()),
				NodeID:            vars.NodeAddress,
				Token:             mtlsToken,
				CATTL:             vars.InternalMTLSCATTL,
				LeafTTL:           vars.InternalMTLSLeafTTL,
				LeafRenewBefore:   vars.InternalMTLSLeafRenewBefore,
				CARenewBefore:     vars.InternalMTLSCARenewBefore,
				EnrollmentTimeout: vars.InternalMTLSEnrollmentTimeout,
				LeaderCheck:       dqlite.IsLocalLeader,
			})
			if err != nil {
				return fmt.Errorf("run-owner mode: configure internal mTLS auto-provisioning: %w", err)
			}
			log.Info("provisioning internal mTLS material", "node_address", vars.NodeAddress)
			if err := provisioner.Bootstrap(ctx); err != nil {
				return fmt.Errorf("run-owner mode: auto-provision internal mTLS: %w", err)
			}
			holder = provisioner.Holder()
			runAsync(func() {
				log.Info("launching internal mTLS auto-provisioner")
				if err := provisioner.Run(ctx); err != nil && ctx.Err() == nil {
					reportErr(err)
				}
			})
		}

		clientTLS, err := dispatch.ClientTLSConfigFromHolder(holder)
		if err != nil {
			return fmt.Errorf("run-owner mode: build internal client TLS: %w", err)
		}
		dispatch.ConfigureInternalMTLS(clientTLS)
		ownerInternalServerTLS, err = dispatch.ServerTLSConfigFromHolder(holder)
		if err != nil {
			return fmt.Errorf("run-owner mode: build internal server TLS: %w", err)
		}

		// Warn if the bearer token is missing — dispatch endpoints reject every
		// request without it, making run-owner mode silently inert.
		dispatch.WarnIfNoToken(vars.InternalWakeupToken)

		leaseStore := run.NewLeaseStore(db.Connection())
		runStore.WithLeaseStore(leaseStore)

		token := strings.TrimSpace(vars.InternalWakeupToken)
		ownerDispatchHandler = dispatch.NewHandler(runStore, leaseStore, vars.NodeAddress, token).
			WithClaimLeaseTTL(vars.WorkerLeaseTTL)

		// B3: when the in-memory advancement flag is on, build the OwnerManager
		// and route both completion application (handler) and dispatch (loop)
		// through it.  Off by default — completions take the proven SQL path.
		var ownerManager *run.OwnerManager
		if vars.RunOwnerInMemory {
			ownerManager = run.NewOwnerManager(runStore, run.CheckpointConfig{
				Events:   vars.RunCheckpointEvents,
				Interval: vars.RunCheckpointInterval,
			}).WithOwnerNode(vars.NodeAddress)
			ownerDispatchHandler = ownerDispatchHandler.WithOwnerManager(ownerManager)
		}

		log.Info(
			"run-owner mode enabled",
			"node_address", vars.NodeAddress,
			"in_memory", vars.RunOwnerInMemory,
			"run_lease_ttl", vars.RunLeaseTTL,
			"dispatch_interval", vars.RunOwnerDispatchInterval,
			"dispatch_batch", vars.RunOwnerDispatchBatch,
			"dispatch_deadline", vars.RunOwnerDispatchDeadline,
			"dispatch_progress_deadline", vars.RunOwnerDispatchProgressDeadline,
		)

		// --- Phase A2: Executor-side dispatch loop ---
		//
		// Wakes on local task events and polls owned runs for work. Pushes via
		// PostDispatch.  If PostDispatch returns false (worker rejected or network
		// error), the task is left unclaimed and ClaimNext recovery picks it up.
		dispatchConfig := dispatch.DispatchLoopConfig{
			Bus:              bus,
			NodeID:           vars.NodeAddress,
			APIPort:          vars.Port,
			InternalPort:     vars.InternalPort,
			Token:            token,
			Interval:         vars.RunOwnerDispatchInterval,
			BatchSize:        vars.RunOwnerDispatchBatch,
			Deadline:         vars.RunOwnerDispatchDeadline,
			WorkerLeaseTTL:   vars.WorkerLeaseTTL,
			ProgressDeadline: vars.RunOwnerDispatchProgressDeadline,
			LeaseTTL:         vars.RunLeaseTTL,
			LeaseStore:       leaseStore,
			Store:            runStore,
			RateLimitDB:      db.Connection(),
			RateLimiter:      ratelimit.NewLimiter(db.Connection()),
			Peers:            dqliteDispatchPeerResolver(),
			OwnerManager:     ownerManager,
		}
		if distributedPool != nil {
			dispatchConfig.LocalPool = distributedPool
		}
		dispatchLoop := dispatch.NewDispatchLoop(dispatchConfig)
		runAsync(func() {
			log.Info("launching owner dispatch loop",
				"node_address", vars.NodeAddress,
				"interval", vars.RunOwnerDispatchInterval,
			)
			dispatchLoop.Run(ctx)
		})
	}

	// --- Authentication & Authorization ---
	// Providers first: the group refresher (identity-and-access E2) redeems
	// grants through those of them that can.
	ssoProviders := initSSOProviders(ctx, vars)
	authSvc, auditor, limiter, sessions, sso := initAuth(ctx, vars, runAsync, groupRefreshers(ssoProviders))

	log.Info(
		"execution configuration",
		"max_parallel_tasks",
		vars.MaxParallelTasks,
		"task_failure_policy",
		vars.TaskFailurePolicy,
		"task_timeout",
		vars.TaskTimeout,
		"execution_mode",
		vars.ExecutionMode,
		"worker_enabled",
		vars.WorkerEnabled,
		"worker_pool_size",
		vars.WorkerPoolSize,
		"worker_poll_interval",
		vars.WorkerPollInterval,
		"worker_reclaim_interval",
		vars.WorkerReclaimInterval,
		"worker_lease_ttl",
		vars.WorkerLeaseTTL,
		"database_voters",
		vars.DatabaseVoters,
		"database_standbys",
		vars.DatabaseStandbys,
		"wakeup_fanout_mode",
		vars.WakeupFanoutMode,
		"node_labels",
		vars.NodeLabels,
	)
	if vars.OpenLineageEnabled {
		transport, err := lineage.BuildTransport(lineage.Config{
			Enabled:       vars.OpenLineageEnabled,
			Transport:     vars.OpenLineageTransport,
			URL:           vars.OpenLineageURL,
			Namespace:     vars.OpenLineageNamespace,
			Headers:       vars.OpenLineageHeaders,
			FilePath:      vars.OpenLineageFilePath,
			Timeout:       vars.OpenLineageTimeout,
			RetryAttempts: vars.OpenLineageRetryAttempts,
		})
		if err != nil {
			log.Error("openlineage transport configuration failure, disabling integration", "error", err)
		} else {
			lineage.RegisterMetrics()
			sub := lineage.NewSubscriber(bus, transport, vars.OpenLineageNamespace, db.Connection())
			sub.SetTransportName(vars.OpenLineageTransport)
			runAsync(func() {
				log.Info("launching openlineage subscriber",
					"transport", vars.OpenLineageTransport,
					"namespace", vars.OpenLineageNamespace,
				)
				if err := sub.Start(ctx); err != nil && ctx.Err() == nil {
					log.Error("openlineage subscriber exited", "error", err)
				}
			})
		}
	}

	// --- Notification Subscriber & Watcher ---
	{
		notification.RegisterMetrics()
		conn := db.Connection()
		notifSub := notification.NewSubscriber(bus, conn)
		notifSub.RegisterSender(models.ChannelTypeWebhook, notification.NewWebhookSender())
		notifSub.RegisterSender(models.ChannelTypeSlack, notification.NewSlackSender())
		notifSub.RegisterSender(models.ChannelTypeEmail, notification.NewEmailSender())
		notifSub.RegisterSender(models.ChannelTypePagerDuty, notification.NewPagerDutySender())
		// ai_agent dispatch channel (agent-in-the-loop D3): a policy-driven second
		// path into the incident manager. Only registered when the remediation
		// feature is enabled, so an ai_agent channel configured without the master
		// gate never silently opens incidents. Leader-gated (like the incident
		// subscriber) so an N-node cluster opens one incident per matched event.
		if vars.AgentRemediationEnabled {
			notifSub.RegisterSender(models.ChannelTypeAIAgent, notification.NewAIAgentSender(conn, dqlite.IsLocalLeader, vars.AgentIncidentCooldown))
		}
		runAsync(func() {
			log.Info("launching notification subscriber")
			if err := notifSub.Start(ctx); err != nil && ctx.Err() == nil {
				log.Error("notification subscriber exited", "error", err)
			}
		})

		watcher := notification.NewWatcher(conn, bus, event.NewStore(conn), vars.NotificationWatcherInterval)
		runAsync(func() {
			log.Info("launching notification watcher (timeout/SLA)")
			if err := watcher.Start(ctx); err != nil && ctx.Err() == nil {
				log.Error("notification watcher exited", "error", err)
			}
		})
	}

	resolver, err := runtime.BuildSecretResolver(vars)
	if err != nil {
		log.Fatal("secret resolver configuration failure", "error", err)
	}

	// --- Agent-in-the-Loop Remediation (Phase 0 incident substrate) ---
	//
	// The whole feature is gated behind CAESIUM_AGENT_REMEDIATION_ENABLED; a
	// deployment that never enables it starts none of the incident subscriber, the
	// timer sweeper or the approved-action redrive sweeper, and pays nothing. All
	// three are leader-gated (dqlite.IsLocalLeader, like the run-queue dequeuer) so
	// an N-node cluster opens exactly one incident per failure, fires each durable
	// timer once, and redrives each stranded approved action once.
	if vars.AgentRemediationEnabled {
		incConn := db.Connection()
		incEventStore := event.NewStore(incConn)

		// The action executor backs the deterministic Phase-0 remediation and the
		// durable snooze_retry timer with the admit-aware retry entry point. It is
		// shared by the subscriber (deterministic rules on incident open) and the
		// timer sweeper (RegisterTimerHandlers), so the snooze_retry handler fires
		// instead of being claimed-and-skipped. The ops adapter takes the event sink
		// too: `escalate` DELIVERS by publishing incident_escalated, which the
		// notification subscriber routes to a channel.
		incExecutor := incident.NewExecutor(incident.NewStore(incConn), newIncidentActionOps(incConn, bus, incEventStore))
		// The approval/execution lifecycle rides the shared event stream, persisted
		// first so approval_requested / agent_action_executed survive a restart.
		incExecutor.SetEventSink(bus, incEventStore)
		// The Git-PR route of apply_jobdef_patch. With no write credential
		// configured it is inert: a git-synced patch degrades to escalate.
		incExecutor.SetProvenanceRouter(incident.NewProvenanceRouter(incident.ProvenanceConfig{
			GitSyncEnabled: vars.JobdefGitEnabled,
			Sources:        vars.JobdefGitSources,
			Credentials:    vars.GitWriteCredentials,
			Resolver:       resolver,
			SyncTenancy:    newSyncTenancyCheck(incConn),
		}))

		// --- Tier-3 approval pipeline, both ends (trust-the-substrate C4 + C7) ---
		//
		// Proposal end: without this the agent tool surface records a bare
		// `proposed` row with no tier evaluation and no ApprovalRequest, so a
		// tier-3 proposal is unapprovable. Decision end: without this an approved
		// action is marked `approved` and nothing ever runs it. Both setters are
		// inside the master gate, so a deployment with remediation disabled wires
		// neither and the services keep their inert fallbacks.
		agentsvc.SetActionExecutor(newAgentActionExecutor(incConn, incExecutor))
		incidentsvc.SetApprovedActionExecutor(incExecutor)

		incidentSub := incident.NewSubscriber(bus, incConn, dqlite.IsLocalLeader, vars.AgentIncidentCooldown)
		// Same event sink as incExecutor above: persisted first so
		// incident_opened survives a restart and is queryable from /v1/events,
		// mirroring approval_requested / agent_action_executed (#419).
		incidentSub.SetEventSink(incEventStore)
		incidentSub.SetRemediator(incExecutor, incident.DefaultRuleSet())
		runAsync(func() {
			log.Info("launching incident subscriber", "cooldown", vars.AgentIncidentCooldown)
			if err := incidentSub.Start(ctx); err != nil && ctx.Err() == nil {
				log.Error("incident subscriber exited", "error", err)
			}
		})
		// The subscriber is leader-gated but the bus is per-node: an event
		// published on a follower is marked dispatched without reaching the
		// leader. For a hold that would strand its incident, so the leader also
		// converges incidents on hold state.
		if vars.DataAssertionsEnabled {
			runAsync(func() {
				log.Info("launching dataset hold incident reconciler", "interval", vars.AgentHoldReconcileInterval)
				incidentSub.RunHoldReconciler(ctx, vars.AgentHoldReconcileInterval)
			})
		}

		timerSweeper := incident.NewTimerSupervisor(incConn, dqlite.IsLocalLeader, 0)
		incExecutor.RegisterTimerHandlers(timerSweeper)
		runAsync(func() {
			log.Info("launching incident timer sweeper")
			timerSweeper.Run(ctx)
		})

		// The decision commits before the dispatch runs (approvals.go explains why
		// they are not one transaction), so a process death in between strands the
		// action `approved` with nobody able to re-drive it — re-approving is
		// refused by the pending-only guard. This sweeper is the recovery path;
		// ExecuteApproved's approved → executing claim is what keeps it and the
		// synchronous fast path from both dispatching the same action.
		approvalRedriver := incident.NewApprovalRedriver(incConn, incExecutor, dqlite.IsLocalLeader,
			vars.AgentApprovalRedriveInterval, vars.AgentApprovalRedriveGrace)
		runAsync(func() {
			log.Info("launching approved-action redrive sweeper",
				"interval", vars.AgentApprovalRedriveInterval,
				"grace", vars.AgentApprovalRedriveGrace,
			)
			approvalRedriver.Run(ctx)
		})

		// --- Agent session supervisor (Stream C: agent runtime) ---
		//
		// The supervisor drives a profile image through the existing atom.Engine
		// as an AgentSession (deliberately NOT a JobRun), minting a scoped,
		// short-lived credential per session and enforcing the concurrent-session
		// caps against the shared store (leader-node placement in v1). It is
		// registered process-wide; the incident manager / action executor (Streams
		// B, E) obtain it to dispatch a triage session once a playbook admits one.
		sessionSupervisor := incident.NewSupervisor(incConn, authSvc, incident.DefaultEngineFactory, incident.SupervisorConfig{
			APIBaseURL:               strings.TrimSpace(vars.APIExternalURL),
			SessionTimeout:           vars.AgentSessionTimeout,
			MaxConcurrentSessions:    vars.AgentMaxConcurrentSessions,
			PerJobConcurrentSessions: 1,
		})
		incident.SetSessionSupervisor(sessionSupervisor)
		log.Info("agent session supervisor ready",
			"max_concurrent_sessions", vars.AgentMaxConcurrentSessions,
			"session_timeout", vars.AgentSessionTimeout,
			"default_profile", vars.AgentDefaultProfile,
		)
	}

	importer := jobdef.NewImporter(db.Connection())
	var connectorRuntime *connectorsvc.Runtime
	if vars.ConnectorsEnabled {
		cfg, fingerprint, _ := connectorcore.Current()
		connectorRuntime = connectorsvc.New(ctx, db.Connection(), cfg, fingerprint, vars.ConnectorsConfigPreviousFingerprint, resolver, vars.AuthKeyHashSecret)
		if err := connectorRuntime.Ready(ctx); err != nil {
			log.Warn("connectors unavailable; local service remains ready", "error", err)
		}
		runAsync(func() { <-ctx.Done(); connectorRuntime.Close() })
	}
	triggerhttp.SetSecretResolver(resolver)
	// Registry credentials for image digest resolution (cache.pinDigests):
	// CAESIUM_REGISTRY_AUTH maps registry hosts to secret:// references that the
	// same provider chain resolves. Installed on the shared resolver so both the
	// local and worker execution lanes authenticate the same way.
	imagecheck.Default().SetCredentials(imagecheck.CredentialsFromSecrets(vars.RegistryAuth, resolver))
	if len(vars.RegistryAuth) > 0 {
		hosts := slices.Sorted(maps.Keys(vars.RegistryAuth))
		log.Info("registry credentials configured for image digest resolution", "registries", hosts)
	}
	eventRouter := triggerevent.ConfigureDefaultRouter(db.Connection())
	if err := eventRouter.Reload(ctx); err != nil {
		log.Fatal("event trigger router initial load failure", "error", err)
	}
	lifecycleEvents, err := eventRouter.SubscribeLifecycleBridge(ctx, bus)
	if err != nil {
		log.Fatal("event trigger lifecycle bridge subscription failure", "error", err)
	}
	runAsync(func() {
		log.Info("launching event trigger lifecycle bridge")
		if err := eventRouter.RunLifecycleBridge(ctx, lifecycleEvents); err != nil && ctx.Err() == nil {
			log.Error("event trigger lifecycle bridge exited", "error", err)
		}
	})
	runAsync(func() {
		log.Info("launching event bus dispatcher")
		if err := event.NewBusDispatcher(event.NewStore(db.Connection()), bus).Start(ctx); err != nil && ctx.Err() == nil {
			log.Error("event bus dispatcher exited", "error", err)
		}
	})
	reloadEventRouter := func(reloadCtx context.Context) error {
		return eventRouter.Reload(reloadCtx)
	}
	triggersvc.SetMutationHook(reloadEventRouter)
	jobdef.SetTriggerMutationHook(reloadEventRouter)

	watches, err := runtime.BuildGitWatches(vars, resolver)
	if err != nil {
		log.Fatal("git sync configuration failure", "error", err)
	}

	for _, watch := range watches {
		runAsync(func() {
			log.Info("starting job definition git sync", "url", watch.Source.URL, "ref", watch.Source.Ref, "once", watch.Once, "interval", watch.Interval)
			opts := git.WatchOptions{Source: watch.Source, Interval: watch.Interval, Once: watch.Once}
			if err := git.Watch(ctx, importer, opts); err != nil && ctx.Err() == nil {
				log.Error("job definition git sync exited", "url", watch.Source.URL, "error", err)
				reportErr(err)
			}
		})
	}

	// Construct the distributed worker synchronously (cheap, no I/O) so that,
	// when run-owner mode is on, its dispatched-task submit seam can be wired
	// into the dispatch handler BEFORE the API starts serving /internal/dispatch.
	// Wiring it before api.Start avoids a data race on the handler's submitter
	// field and guarantees a dispatch can never arrive at a handler with no
	// worker attached.
	var distributedWorker *worker.Worker
	if distributedPool != nil {
		log.Info(
			"launching distributed worker",
			"node_address",
			vars.NodeAddress,
			"node_labels",
			vars.NodeLabels,
			"pool_size",
			distributedPool.Size(),
			"poll_interval",
			vars.WorkerPollInterval,
			"reclaim_interval",
			vars.WorkerReclaimInterval,
			"lease_ttl",
			vars.WorkerLeaseTTL,
		)

		claimer := worker.NewClaimer(vars.NodeAddress, runStore, vars.WorkerLeaseTTL, worker.ParseNodeLabels(vars.NodeLabels)).
			WithRateLimiter(ratelimit.NewLimiter(db.Connection()))
		executorFn := worker.NewRuntimeExecutor(runStore, vars.TaskTimeout, vars.TaskFailurePolicy, resolver)
		wakeups := worker.SubscribeWakeups(ctx, bus, wakeupSignaler.C())
		distributedWorker = worker.NewWorker(claimer, distributedPool, vars.WorkerPollInterval, executorFn).
			WithReclaimInterval(vars.WorkerReclaimInterval).
			WithWakeups(wakeups).
			WithLeaseRenewal(runStore, vars.WorkerLeaseTTL, vars.WorkerLeaseRenewInterval)

		// Phase 2: piggyback run-lease renewal on the same worker goroutine
		// when owner mode is enabled, and enable the inbound dispatch path so
		// dispatched tasks flow onto this worker's shared pool.
		if vars.RunOwnerEnabled && runStore.LeaseStore() != nil {
			distributedWorker = distributedWorker.
				WithRunLeaseRenewal(runStore.LeaseStore(), vars.RunLeaseTTL, vars.NodeAddress).
				WithInboundDispatch(strings.TrimSpace(vars.InternalWakeupToken))

			// Hand the dispatch handler the worker's submit seam so accepted
			// dispatches flow onto the worker's pool (the dispatch→execute step).
			if ownerDispatchHandler != nil {
				ownerDispatchHandler = ownerDispatchHandler.WithWorkerSubmitter(distributedWorker)
			}
		}

		if usesInternalDqlite(vars.DatabaseType) {
			distributedWorker = distributedWorker.WithReclaimGate(worker.ReclaimGateFunc(func(ctx context.Context) (bool, error) {
				return dqlite.IsLocalLeader(ctx)
			}))
		}
	} else {
		log.Info(
			"distributed worker disabled",
			"worker_enabled",
			vars.WorkerEnabled,
			"execution_mode",
			vars.ExecutionMode,
		)
	}

	// A run owner with no worker still holds the lease of every run it starts
	// or takes over, and the worker is what renews run leases. Renew them here
	// instead, or each lease lapses one CAESIUM_RUN_LEASE_TTL in.
	if distributedWorker == nil && vars.RunOwnerEnabled && runStore.LeaseStore() != nil {
		leases := runStore.LeaseStore()
		runAsync(func() {
			log.Info("launching run lease renewal without a worker", "node_address", vars.NodeAddress, "run_lease_ttl", vars.RunLeaseTTL)
			worker.RenewRunLeases(ctx, leases, vars.RunLeaseTTL, vars.NodeAddress)
		})
	}

	// Run-owner coordination endpoints live on a dedicated mutually
	// authenticated TLS listener, separate from the public API.  Start it after
	// the worker submitter is wired into the handler (above) so a dispatch can
	// never arrive at a handler with no worker attached.
	if ownerDispatchHandler != nil && ownerInternalServerTLS != nil {
		internalAddr := fmt.Sprintf(":%d", vars.InternalPort)
		internalSrv = dispatch.NewInternalServer(ownerDispatchHandler, internalAddr, ownerInternalServerTLS)
		runAsync(func() {
			log.Info("spinning up internal mTLS listener", "addr", internalAddr)
			if err := internalSrv.Run(ctx); err != nil && ctx.Err() == nil {
				reportErr(err)
			}
		})
	}

	runAsync(func() {
		log.Info("spinning up api")
		if err := api.Start(ctx, bus, authSvc, auditor, limiter, sessions, sso, ssoProviders, internalWakeupHandler, connectorRuntime); err != nil && ctx.Err() == nil {
			reportErr(err)
		}
	})

	runAsync(func() {
		log.Info("launching execution routine")
		if err := executor.Start(ctx); err != nil && ctx.Err() == nil {
			reportErr(err)
		}
	})

	if distributedWorker != nil {
		runAsync(func() {
			if err := distributedWorker.Run(ctx); err != nil && ctx.Err() == nil {
				reportErr(err)
			}
		})
	}

	select {
	case err := <-errs:
		_ = shutdown()
		return err
	case <-signalCtx.Done():
		log.Info("gracefully shutting down due to OS signal")
		return shutdown()
	}
}

// runQueueDrainMode decides whether this server runs the run-queue dequeuer,
// and whether quota-only. Either queue flag runs the full dequeuer; a
// configured access policy file runs it quota-only. With neither, it still
// runs quota-only when run_queue holds quota-held rows: a policy file that
// parked them and was then removed would otherwise leave those accepted
// requests queued forever although their namespace is now unlimited. A
// deployment that never had a policy pays one indexed LIMIT 1 query and starts
// nothing. If the check fails, the quota-only dequeuer starts anyway: idle it
// only reads, and a stranded request is the worse failure.
func runQueueDrainMode(ctx context.Context, vars env.Environment, hasQuotaHeld func(context.Context) (bool, error)) (start, quotaOnly bool) {
	if vars.RunQueueEnabled || vars.RunQueueDequeuerEnabled {
		return true, false
	}
	if strings.TrimSpace(vars.AuthPolicyFile) != "" {
		return true, true
	}
	held, err := hasQuotaHeld(ctx)
	if err != nil {
		log.Warn("could not check run_queue for quota-held runs; starting the quota-only dequeuer", "error", err)
		return true, true
	}
	if held {
		log.Info("run_queue holds runs a namespace quota parked and no access policy file is configured; starting the quota-only dequeuer to drain them")
	}
	return held, true
}

// newHoldDrainer constructs the leader-gated dataset-hold release drainer.
// It is started unconditionally so rolling feature disables never leave a
// successor leader without a drainer when the previous enabled leader parked
// rows after the replacement member booted.
func newHoldDrainer(
	conn *gorm.DB,
	runStore *run.Store,
	bus event.Bus,
	vars env.Environment,
	leaderCheck runqueue.LeaderCheck,
) *runqueue.HoldDrainer {
	return runqueue.NewHoldDrainer(runqueue.HoldDrainerConfig{
		DB:                  conn,
		Store:               runStore,
		Bus:                 bus,
		NodeID:              vars.NodeAddress,
		Interval:            vars.RunQueueDequeueInterval,
		StaleClaimThreshold: vars.RunQueueClaimStaleAfter,
		ForceStartBuffer:    vars.HoldParkForceStartBuffer,
		P95Samples:          vars.HoldParkP95Samples,
		LeaderCheck:         leaderCheck,
	})
}

// dequeuerLeaderCheck gates the run-queue dequeuer on dqlite leadership. A
// PostgreSQL deployment has no dqlite app (IsLocalLeader would fail every
// tick and strand every queued run), so — like the cron scheduler — every
// node drains there: claims are atomic and admission, with the namespace
// gate's advisory lock, is the authority.
func dequeuerLeaderCheck(databaseType string) runqueue.LeaderCheck {
	if usesInternalDqlite(databaseType) {
		return dqlite.IsLocalLeader
	}
	return nil
}

func usesInternalDqlite(databaseType string) bool {
	switch strings.ToLower(strings.TrimSpace(databaseType)) {
	case "", "internal", "dqlite":
		return true
	default:
		return false
	}
}

func dqliteWakeupPeerResolver(localNodeAddress string, apiPort int) worker.WakeupPeerResolver {
	return worker.WakeupPeerResolverFunc(func(ctx context.Context) ([]string, error) {
		nodes, err := dqlite.Cluster(ctx)
		if err != nil {
			return nil, err
		}

		peers := make([]string, 0, len(nodes))
		for _, node := range nodes {
			if node.Address == "" || node.Address == localNodeAddress {
				continue
			}
			wakeupURL, err := worker.WakeupURLForNodeAddress(node.Address, apiPort)
			if err != nil {
				log.Warn("skipping dqlite peer for wakeup fanout", "address", node.Address, "error", err)
				continue
			}
			peers = append(peers, wakeupURL)
		}
		return peers, nil
	})
}

func initSSOProviders(ctx context.Context, vars env.Environment) api.SSOProviders {
	var providers api.SSOProviders

	if vars.AuthOIDCEnabled {
		provider, err := authoidc.New(ctx, authoidc.ConfigFromEnv(vars))
		if err != nil {
			log.Fatal("failed to initialize OIDC provider", "error", err)
		}
		providers.OIDC = provider
	}
	if vars.AuthSAMLEnabled {
		providers.SAML = initSAMLProvider(ctx, vars)
	}
	if vars.AuthLDAPEnabled {
		provider, err := authldap.New(authldap.ConfigFromEnv(vars))
		if err != nil {
			log.Fatal("failed to initialize LDAP provider", "error", err)
		}
		providers.LDAP = provider
	}

	return providers
}

// groupRefreshers returns the configured providers that can refresh a
// user's groups from a stored grant (OIDC, LDAP; SAML cannot).
func groupRefreshers(providers api.SSOProviders) []auth.GroupRefresher {
	var out []auth.GroupRefresher
	for _, p := range []any{providers.OIDC, providers.SAML, providers.LDAP} {
		if r, ok := p.(auth.GroupRefresher); ok && r != nil {
			out = append(out, r)
		}
	}
	return out
}

func initSAMLProvider(ctx context.Context, vars env.Environment) auth.RedirectAuthenticator {
	cfg := authsaml.ConfigFromEnv(vars)
	cfg.ReplayCache = authsaml.NewReplayStore(db.Connection())
	provider, err := authsaml.New(ctx, cfg)
	if err != nil {
		log.Fatal("failed to initialize SAML provider", "error", err)
	}
	return provider
}

// newPolicySource returns the grant source for SSO logins and session
// principals, and the policy holder behind /v1/auth/policy and namespace
// settings.
//
// With CAESIUM_AUTH_POLICY_FILE set, the file is read and fully validated (any
// error names it) and the holder is the grant source in api-key mode, with or
// without SSO; in any other mode there is no grant source, but the holder still
// serves the file's namespace settings.
//
// With no file, the grant source is exactly what it was before the file
// existed: CAESIUM_AUTH_ROLE_MAPPING and CAESIUM_AUTH_DEFAULT_ROLE translated
// into cluster-wide bindings, parsed only when SSO is enabled in api-key mode
// (an unused mapping was never a startup error), and nil otherwise. The holder
// then only renders that translation (or the empty policy).
func newPolicySource(ctx context.Context, vars env.Environment, knownGroups policy.KnownGroupsFunc) (policy.Source, *policy.Holder, error) {
	if path := strings.TrimSpace(vars.AuthPolicyFile); path != "" {
		if strings.TrimSpace(vars.AuthRoleMapping) != "" {
			return nil, nil, errors.New("CAESIUM_AUTH_POLICY_FILE and CAESIUM_AUTH_ROLE_MAPPING are both set; move the mapping into the policy file")
		}
		defaultRole := models.Role(strings.TrimSpace(vars.AuthDefaultRole))
		if defaultRole != "" && !models.ValidRole(string(defaultRole)) {
			return nil, nil, fmt.Errorf("invalid CAESIUM_AUTH_DEFAULT_ROLE %q", defaultRole)
		}
		holder, err := policy.LoadFile(ctx, policy.HolderOptions{
			Path:                 path,
			DefaultRole:          defaultRole,
			TrustedEmailProvider: vars.AuthOIDCEnabled,
			KnownGroups:          knownGroups,
		})
		if err != nil {
			return nil, nil, err
		}
		if vars.AuthMode != "api-key" {
			return nil, holder, nil
		}
		return holder, holder, nil
	}

	if vars.AuthMode != "api-key" || !vars.SSOEnabled() {
		return nil, policy.NewEnvHolder(policy.EmptyPolicy(), "", nil), nil
	}
	mapper, err := auth.NewRoleMapper(vars.AuthRoleMapping, vars.AuthDefaultRole)
	if err != nil {
		return nil, nil, err
	}
	view, fallback := mapper.Translated()
	// Return the mapper only on success: a nil *RoleMapper inside the
	// interface would not compare equal to nil.
	return mapper, policy.NewEnvHolder(view, fallback, mapper), nil
}

// initAuth sets up authentication services based on CAESIUM_AUTH_MODE.
// Returns nil services when auth is disabled so callers can pass them through safely.
func initAuth(ctx context.Context, vars env.Environment, runAsync func(func()), refreshers []auth.GroupRefresher) (*auth.Service, *auth.AuditLogger, *auth.RateLimiter, *auth.SessionStore, *auth.SSOService) {
	conn := db.Connection()
	policySource, policyHolder, err := newPolicySource(ctx, vars, auth.KnownUserGroups(conn))
	if err != nil {
		if strings.TrimSpace(vars.AuthPolicyFile) != "" {
			log.Fatal("invalid CAESIUM_AUTH_POLICY_FILE", "error", err)
		}
		log.Fatal("invalid CAESIUM_AUTH_ROLE_MAPPING", "error", err)
	}
	// Namespace settings (declared namespaces, secret rules, quotas) are read
	// process-wide, in every auth mode.
	policy.SetProcessHolder(policyHolder)
	auditor := auth.NewAuditLogger(conn)
	serviceOpts := []auth.ServiceOption{
		auth.WithKeyHashSecret(vars.AuthKeyHashSecret),
		auth.WithPolicySource(policySource),
		auth.WithPolicyHolder(policyHolder),
		auth.WithUserKeyTTL(vars.AuthCLIKeyTTL),
	}
	sessionOpts := []auth.SessionStoreOption{
		auth.WithSessionHashSecret(vars.AuthKeyHashSecret),
		auth.WithSessionTTLs(vars.AuthSessionIdleTTL, vars.AuthSessionAbsoluteTTL),
		auth.WithSAMLSessionAbsoluteTTL(vars.AuthSAMLSessionAbsoluteTTL),
	}
	// Group refresh and the maximum staleness (identity-and-access §11.1)
	// apply to every session and user-bound key wherever they can exist,
	// with or without a provider able to refresh: a user nobody can refresh
	// reaches the staleness bound and must sign in again. Plain API keys
	// never reach it.
	if vars.AuthMode == "api-key" {
		freshness, err := auth.NewGroupRefreshService(ctx, conn, auth.GroupRefreshConfig{
			Interval:     vars.AuthGroupRefreshInterval,
			MaxStaleness: vars.AuthGroupMaxStaleness,
			Timeout:      vars.AuthGroupRefreshTimeout,
			Node:         vars.NodeAddress,
		},
			auth.WithGroupRefreshGrantSecret(vars.AuthKeyHashSecret),
			auth.WithGroupRefreshAuditor(auditor),
			auth.WithGroupRefreshers(refreshers...),
		)
		if err != nil {
			log.Fatal("invalid group refresh configuration", "error", err)
		}
		// Shutdown waits for in-flight refreshes (each bounded by the
		// timeout) before the catalog closes, so an outcome a refresh
		// already obtained (a rotated grant) is recorded.
		runAsync(func() {
			<-ctx.Done()
			freshness.Wait()
		})
		serviceOpts = append(serviceOpts, auth.WithGroupFreshness(freshness))
		sessionOpts = append(sessionOpts, auth.WithSessionGroupFreshness(freshness))
	}
	authSvc := auth.NewService(conn, serviceOpts...)
	limiter := auth.NewRateLimiter(vars.AuthRateLimitPerMinute, time.Minute)
	var sessions *auth.SessionStore
	var sso *auth.SSOService

	// Reloads are audited in every auth mode; each node polls its own copy of
	// the file. The poller starts only after the startup load succeeded.
	// Every node serving the file also fences unfinished task rows under it
	// (at startup and after each changed reload), so a reload that isolates
	// a namespace keeps its existing rows from workers that cannot honour
	// the isolation context, with or without run owners (design §10.1).
	auditReload := auth.PolicyReloadAuditor(auditor)
	fence := run.NewIsolationFence(run.Default(), policyHolder, vars.AuthPolicyReloadInterval)
	run.SetProcessIsolationFence(fence)
	policyHolder.SetObserver(func(event policy.ReloadEvent) {
		auditReload(event)
		fence.Observe(event)
	})
	if policyHolder.FileBacked() {
		runAsync(func() {
			policyHolder.Run(ctx, vars.AuthPolicyReloadInterval)
		})
		runAsync(func() {
			fence.Run(ctx)
		})
	}

	switch vars.AuthMode {
	case "none", "":
		if vars.SSOEnabled() {
			log.Fatal("SSO providers require authentication to be enabled (set CAESIUM_AUTH_MODE=api-key)")
		}
		log.Warn("authentication is disabled — all endpoints are publicly accessible")
		return authSvc, auditor, limiter, nil, nil

	case "api-key":
		log.Info("authentication enabled", "mode", vars.AuthMode)

		if strings.TrimSpace(vars.AuthKeyHashSecret) == "" {
			log.Fatal(
				"CAESIUM_AUTH_KEY_HASH_SECRET must be set when API-key authentication is enabled. " +
					"Use a long random secret so newly created keys are stored with a keyed hash",
			)
		}
		if len(strings.TrimSpace(vars.AuthKeyHashSecret)) < 32 {
			log.Fatal(
				"CAESIUM_AUTH_KEY_HASH_SECRET must be at least 32 characters — " +
					"use a cryptographically random value (e.g. openssl rand -hex 32)",
			)
		}

		// TLS requirement check.
		if vars.AuthRequireTLS {
			hasTLS := vars.TLSCert != "" && vars.TLSKey != ""
			hasProxy, err := hasTrustedProxyTLSPath(vars.TrustedProxies)
			if err != nil {
				log.Fatal("invalid CAESIUM_TRUSTED_PROXIES", "error", err)
			}
			if !hasTLS && !hasProxy {
				log.Fatal(
					"TLS is required when authentication is enabled. " +
						"Set CAESIUM_TLS_CERT/CAESIUM_TLS_KEY or CAESIUM_TRUSTED_PROXIES, " +
						"or set CAESIUM_AUTH_REQUIRE_TLS=false to disable this check",
				)
			}
		}

		// Bootstrap: generate initial admin key if none exist.
		plaintext, err := authSvc.Bootstrap()
		if err != nil {
			log.Fatal("auth bootstrap failure", "error", err)
		}
		if plaintext != "" {
			// Print to stdout only — not to structured logs.
			fmt.Println("==========================================================")
			fmt.Println("  BOOTSTRAP ADMIN API KEY (shown once, save it now):")
			fmt.Printf("  %s\n", plaintext)
			fmt.Println("==========================================================")
		} else {
			// Verify at least one admin key exists.
			exists, err := authSvc.AdminKeyExists()
			if err != nil {
				log.Fatal("failed to verify admin key existence", "error", err)
			}
			if !exists {
				log.Fatal("no admin API key found — cannot start with authentication enabled")
			}
		}

		sessions = auth.NewSessionStore(conn, sessionOpts...)
		if vars.SSOEnabled() {
			sso = auth.NewSSOService(auth.NewUserStore(conn, auth.WithRefreshGrantSecret(vars.AuthKeyHashSecret)), sessions, policySource, auth.WithSSOAuditLogger(auditor))
			runAsync(func() {
				sessions.RunLastSeenFlusher(ctx)
			})
			runAsync(func() {
				sessions.RunReaper(ctx)
			})
		}

		runAsync(func() {
			authSvc.RunLastUsedFlusher(ctx)
		})
		runAsync(func() {
			limiter.RunCleanup(ctx.Done())
		})
		return authSvc, auditor, limiter, sessions, sso

	default:
		log.Fatal("unknown CAESIUM_AUTH_MODE value", "mode", vars.AuthMode)
		return nil, nil, nil, nil, nil // unreachable
	}
}

func hasTrustedProxyTLSPath(raw string) (bool, error) {
	if strings.TrimSpace(raw) == "" {
		return false, nil
	}
	ranges, err := authmw.ParseTrustedProxyRangesStrict(raw)
	if err != nil {
		return false, err
	}
	return len(ranges) > 0, nil
}
