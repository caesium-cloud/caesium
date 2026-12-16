// Package dispatch: dispatch loop — per-node goroutine that checks owned runs
// for ready tasks and pushes them to workers via PostDispatch.
//
// The loop runs only when CAESIUM_RUN_OWNER_ENABLED=true.  When disabled, the
// field in start.go stays nil and the system behaves byte-identically to Phase 1.
//
// Design decisions:
//   - Per-node (not per-run): one goroutine reconciles all owned runs per tick;
//     no per-run goroutines are spawned.
//   - Round-robin peer selection for Phase A2: least-loaded requires a
//     worker-status RPC that doesn't exist yet.  The local node is included in
//     the rotation so single-node setups work.
//   - On PostDispatch returns false (network error or 409): leave the task
//     untouched (claimed_by="", status=pending) so ClaimNext recovery picks it up.
//   - Batch cap (CAESIUM_RUN_OWNER_DISPATCH_BATCH, default 64): prevents a huge
//     fan-out from stalling the tick loop.
//   - Skip-when-quiet: if no peers are discovered yet (cluster bootstrapping),
//     or no owned runs exist, exit the tick early without writing anything.

package dispatch

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/caesium-cloud/caesium/internal/event"
	jobdefruntime "github.com/caesium-cloud/caesium/internal/jobdef/runtime"
	"github.com/caesium-cloud/caesium/internal/metrics"
	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/caesium-cloud/caesium/internal/ratelimit"
	"github.com/caesium-cloud/caesium/internal/run"
	"github.com/caesium-cloud/caesium/pkg/log"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// DispatchRejectionReason labels for caesium_dispatch_rejected_total.
const (
	DispatchReasonNetworkError       = "network_error"
	DispatchReasonWorkerRejected     = "worker_rejected"
	DispatchReasonNoPeers            = "no_peers"             // peer discovery returned empty list (bootstrap)
	DispatchReasonPeerDiscoveryError = "peer_discovery_error" // peer discovery RPC failed
)

// PeerLister provides the current set of dispatch-eligible peer node addresses.
// The production implementation delegates to the dqlite cluster member list;
// tests inject a stub.  Addresses are returned as "host:dqlitePort" strings —
// the same format as CAESIUM_NODE_ADDRESS / dqlite.Cluster results.
type PeerLister interface {
	DispatchPeers(ctx context.Context) ([]string, error)
}

// PeerListerFunc is a function-valued implementation of PeerLister.
type PeerListerFunc func(context.Context) ([]string, error)

func (f PeerListerFunc) DispatchPeers(ctx context.Context) ([]string, error) {
	return f(ctx)
}

// OwnerReader provides run-lease ownership queries used by the dispatch loop.
//
// OwnedRunsWithGenerations returns owned runIDs mapped to their current
// lease generation in a single query, optionally scoped to the supplied
// run IDs. Used per tick to avoid an N+1
// GetLease pattern as the owned set grows.
type OwnerReader interface {
	OwnedRunsWithGenerations(ctx context.Context, ownerNode string, runIDs ...uuid.UUID) (map[uuid.UUID]int64, error)
	// AcquireExpiredLeases takes over leases whose owner let them expire,
	// reassigning them to ownerNode with an incremented generation.  Used by the
	// in-memory failover sweep so a peer recovers a dead owner's runs.  Leases
	// this node already owns are not matched.
	AcquireExpiredLeases(ctx context.Context, newOwner string, ttl time.Duration) (int64, error)
	// AcquireOwnExpiredLeases reclaims this node's own expired leases except
	// the runs in held, which this process is already driving in memory.  An
	// empty held reclaims every expired lease still in this node's name, which
	// is a process that restarted after its lease lapsed.
	AcquireOwnExpiredLeases(ctx context.Context, owner string, ttl time.Duration, held []uuid.UUID) (int64, error)
}

// peer pairs a peer's canonical node identity (host:dqlitePort — matches the
// receiving handler's nodeID, derived from CAESIUM_NODE_ADDRESS) with the HTTP
// base URL the dispatch loop POSTs to (http://host:apiPort). The receiving
// handler validates `req.WorkerNode == h.nodeID`; using the dqlite-port
// identity here is what makes that validation pass.
type peer struct {
	nodeID  string
	baseURL string
}

// TaskPendingReader provides pending-task queries used by the dispatch loop.
type TaskPendingReader interface {
	PendingTasksForDispatch(ctx context.Context, runID uuid.UUID, limit int) ([]models.TaskRun, error)
}

// RateLimiter consumes durable resource tokens before a task is dispatched.
type RateLimiter interface {
	Acquire(ctx context.Context, resource string, units, limit int, window time.Duration) (bool, error)
}

type namespaceRateLimiter interface {
	AcquireInNamespace(ctx context.Context, namespace, resource string, units, limit int, window time.Duration) (bool, error)
}

type pendingDispatchReader interface {
	HasPendingDispatchRows(context.Context, uuid.UUID, []uuid.UUID) (bool, error)
}

type dispatchFanOutLimiter interface {
	LimitDispatchFanOut(context.Context, uuid.UUID, []models.TaskRun) ([]models.TaskRun, error)
}

type runningTasksByNamespaceReader interface {
	RunningTasksByNamespace(ctx context.Context) (map[string]int64, error)
}

type rateLimitTaskUpdater interface {
	RateLimitTask(ctx context.Context, runID, taskID uuid.UUID, retryAfter time.Time) error
}

// expiredClaimReclaimer is the optional store capability the SQL dispatch lane
// uses to return a dead worker's in-flight rows to the dispatchable pool.
// Declared as an optional interface, like rateLimitTaskUpdater above, so the
// production *run.Store satisfies it with no wiring change and a test's minimal
// stub store simply opts out.
type expiredClaimReclaimer interface {
	ReclaimOwnerExpiredClaims(runID uuid.UUID, ownerGeneration int64) ([]models.TaskRun, error)
}

// DispatchLoopConfig holds all parameters for the dispatch loop goroutine.
type DispatchLoopConfig struct {
	// NodeID is this node's canonical address (CAESIUM_NODE_ADDRESS).  Used
	// as the identity for OwnedRuns and included in the round-robin peer list.
	NodeID string
	// APIPort is the HTTP API port (CAESIUM_PORT).  Used to build the dispatch
	// URL from peer node addresses when InternalPort is unset (tests / non-mTLS).
	APIPort int
	// InternalPort is the dedicated internal mTLS listener port
	// (CAESIUM_INTERNAL_PORT).  When > 0, peer and owner base URLs are built as
	// https://host:InternalPort so dispatch/complete traffic flows over the
	// mutually-authenticated internal listener instead of the public API port.
	InternalPort int
	// Token is the CAESIUM_INTERNAL_WAKEUP_TOKEN bearer token.
	Token string
	// Bus supplies local hints after task registration and completion.
	Bus event.Bus
	// LocalPool can wake a single-node owner after an executed task frees a slot.
	LocalPool interface {
		Completed() <-chan struct{}
		Returned() <-chan struct{}
		Available() int
	}
	// Interval is the fallback polling interval (CAESIUM_RUN_OWNER_DISPATCH_INTERVAL).
	Interval time.Duration
	// BatchSize caps the number of tasks dispatched per sweep per run
	// (CAESIUM_RUN_OWNER_DISPATCH_BATCH).
	BatchSize int
	// Deadline is added to time.Now() to produce the DispatchRequest.Deadline
	// (CAESIUM_RUN_OWNER_DISPATCH_DEADLINE).
	Deadline time.Duration
	// WorkerLeaseTTL is the worker claim lease TTL (CAESIUM_WORKER_LEASE_TTL).
	// When set and shorter than Deadline, it bounds the in-memory lease expiry
	// recorded on MarkDispatched so ReclaimExpiredClaims detects dead workers on
	// the worker lease budget rather than waiting for the full dispatch deadline.
	WorkerLeaseTTL time.Duration
	// ProgressDeadline bounds how long a ready task may go on being refused for
	// worker capacity before the loop surfaces it as a stall — a warn log plus
	// caesium_dispatch_stalled_total (CAESIUM_RUN_OWNER_DISPATCH_PROGRESS_DEADLINE,
	// default 10m).  It does not cancel or fail the task: dispatch keeps
	// retrying on the backoff schedule, because capacity usually does return.
	ProgressDeadline time.Duration
	// LeaseTTL is the run-lease TTL (CAESIUM_RUN_LEASE_TTL), used as the new
	// expiry when this node takes over an expired lease in the failover sweep.
	LeaseTTL time.Duration
	// LeaseStore provides ownership queries.
	LeaseStore OwnerReader
	// Store provides pending-task queries.
	Store TaskPendingReader
	// RateLimitDB is the catalog DB used to resolve persisted task/job
	// rate-limit metadata. Nil disables rate limiting for tests.
	RateLimitDB *gorm.DB
	// RateLimiter enforces declared resource limits before worker dispatch.
	RateLimiter RateLimiter
	// Peers resolves the current peer list.
	Peers PeerLister
	// PeerBaseURL maps a raw peer node address (host:dqlitePort) to the HTTP
	// base URL the dispatch loop POSTs to (http://host:apiPort). Optional;
	// tests override it to route multiple distinct peer node IDs to a single
	// mux server. Production leaves it nil and the loop falls back to the
	// default (build URL from APIPort).
	PeerBaseURL func(nodeAddr string) string
	// OwnerManager, when set (CAESIUM_RUN_OWNER_IN_MEMORY=true), is the source of
	// truth for ready tasks: the loop dispatches from the in-memory ready queue
	// and records dispatches/recoveries on it, instead of polling the DB for
	// pending tasks.  Nil keeps the proven B2 DB-poll path.
	OwnerManager *run.OwnerManager
}

// DispatchLoop is the per-node push-dispatch goroutine for Phase A2.
// Call Run(ctx) in a goroutine; it exits cleanly when ctx is cancelled.
type DispatchLoop struct {
	cfg     DispatchLoopConfig
	counter atomic.Uint64 // round-robin counter; used modulo peer count
	// ownerBaseURL is this node's own API base URL, stamped onto every
	// DispatchRequest.OwnerBaseURL so the receiving worker knows where to POST
	// its completion.  Computed once from NodeID + APIPort.
	ownerBaseURL string

	// benchedPeers circuit-breaks peers that fail a dispatch with a network
	// error (connection refused / timeout), keyed by nodeID → bench-expiry time.
	// Peer discovery returns the raw dqlite cluster membership, which keeps
	// listing a crashed node (with its old IP) until the cluster reconciles —
	// with ephemeral storage and dynamic pod IPs that can linger indefinitely.
	// Benching such a peer keeps the round-robin from burning a full
	// dispatchPostTimeout on it every tick; the bench lapses after a cooldown so
	// a transiently-blipped peer recovers and a genuinely dead one costs only one
	// timeout per cooldown.  A 409 (worker_rejected) does NOT bench: that peer is
	// alive and merely declined.
	benchMu      sync.Mutex
	benchedPeers map[string]time.Time

	// In-memory owner mode does not poll PendingTasksForDispatch, so it needs a
	// local mirror of rate-limit retry-after times to avoid re-dispatch spin.
	rateLimitDelayMu sync.Mutex
	rateLimitDelays  map[uuid.UUID]map[uuid.UUID]time.Time

	// capacityMu guards capacityBackoff, the per-task cooldown applied when a
	// worker refuses a dispatch for lack of a free execution slot.  Nothing
	// about a capacity rejection is task-specific — the pool is simply full —
	// so without it a saturated cluster re-posts every ready task on every
	// single tick: one owner-memory CI run logged 327 rejections for one task
	// in 162s, exactly the 500ms tick rate, until the suite timed out.
	// Keyed run → execution ref (the same instance-vs-catalog identity
	// dispatchTaskRef resolves), so one parked fan-out instance never holds
	// back its siblings.
	capacityMu      sync.Mutex
	capacityBackoff map[uuid.UUID]map[uuid.UUID]*capacityState
	// The refill set is separate from cooldown history. Value is the last
	// posting order, so a busy run cannot always take the first free slot.
	waitingRuns map[uuid.UUID]uint64
	refillOrder uint64

	// capacityBackoffBase / capacityBackoffMax bound the exponential schedule.
	// Fields rather than constants only so tests can compress the schedule.
	capacityBackoffBase time.Duration
	capacityBackoffMax  time.Duration

	// lastReclaim throttles the SQL lane's expired-claim sweep to one query per
	// run per ownerReclaimInterval.  The in-memory lane keeps this per-run clock
	// on the OwnerManager, where it can also consult the owner's own lease
	// bookkeeping first; the SQL lane has no in-memory state to consult, so the
	// interval is the whole gate.
	reclaimMu   sync.Mutex
	lastReclaim map[uuid.UUID]time.Time

	// iso holds the isolation-context bookkeeping (isolation.go): per-run
	// namespaces, peer capability probes and rate-limited wait warnings.
	iso *isolationState

	// rwoPinned remembers, per run, which worker opened each shared
	// ReadWriteOnce volume. A claim is cleared when the task is reclaimed, so
	// the catalog alone would let the next placement move the volume. The map
	// is this process's memory of a choice it already made.
	rwoMu     sync.Mutex
	rwoPinned map[uuid.UUID]map[string]string

	// memberPeers is the last full membership, including peers healthyPeers
	// has benched. A shared volume stays on a benched peer; only a peer that
	// has left the cluster is treated as gone.
	memberMu      sync.Mutex
	memberPeers   []peer
	memberRefresh time.Time

	// fairMu guards fairNsCursor, the namespace that went first on the previous
	// multi-namespace dispatch tick. Rotating past it keeps a noisy namespace
	// from saturating worker pools ahead of quieter namespaces.
	fairMu       sync.Mutex
	fairNsCursor string
}

// ownerReclaimInterval is the floor between expired-claim sweeps for one run in
// the SQL lane.  It mirrors the OwnerManager's default so both lanes recover a
// dead worker's task on the same timescale.
const ownerReclaimInterval = 15 * time.Second

// peerBenchCooldown is how long a peer stays benched after a network-error
// dispatch failure.  Comfortably larger than the dispatch tick interval (so a
// dead peer is skipped across many ticks) but short enough that a recovered or
// transiently-unreachable peer rejoins the rotation quickly.
const peerBenchCooldown = 10 * time.Second

// Capacity backoff schedule.  The first retry is deliberately well under the
// default 1s tick — a pool slot often frees within milliseconds, and a task
// must not pay a long penalty for arriving during a momentary burst.  The cap
// bounds the opposite case: under sustained saturation a task waits at most
// capacityBackoffMax after capacity returns, which is also the most this
// backoff can ever add to a task's start latency.
const (
	capacityBackoffBase = 250 * time.Millisecond
	capacityBackoffMax  = 5 * time.Second
)

// defaultProgressDeadline is how long a task may be refused for capacity before
// the loop surfaces it as a stall.  Long enough that ordinary saturation (a
// queue draining through a small pool) never trips it, short enough that a
// genuinely wedged cluster is visible well inside an on-call window.
const defaultProgressDeadline = 10 * time.Minute

// capacityState is one task's capacity-rejection bookkeeping.
type capacityState struct {
	// delay is the cooldown applied after the most recent rejection; it doubles
	// per consecutive rejection up to capacityBackoffMax.
	delay time.Duration
	// retryAt is when the task becomes dispatchable again.
	retryAt time.Time
	// firstAt is the first rejection of the current unaccepted streak — the
	// clock the progress deadline measures.  Cleared on acceptance.
	firstAt time.Time
	// stalledAt is when the stall was last surfaced, so one wedged task logs
	// and counts once per deadline window instead of once per attempt.
	stalledAt time.Time
}

// NewDispatchLoop constructs a DispatchLoop from cfg.
func NewDispatchLoop(cfg DispatchLoopConfig) *DispatchLoop {
	if cfg.Interval <= 0 {
		cfg.Interval = time.Second
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 64
	}
	if cfg.Deadline <= 0 {
		cfg.Deadline = 5 * time.Minute
	}
	if cfg.APIPort <= 0 {
		cfg.APIPort = 8080
	}
	if cfg.ProgressDeadline <= 0 {
		cfg.ProgressDeadline = defaultProgressDeadline
	}
	l := &DispatchLoop{
		cfg:                 cfg,
		benchedPeers:        make(map[string]time.Time),
		rateLimitDelays:     make(map[uuid.UUID]map[uuid.UUID]time.Time),
		lastReclaim:         make(map[uuid.UUID]time.Time),
		capacityBackoff:     make(map[uuid.UUID]map[uuid.UUID]*capacityState),
		waitingRuns:         make(map[uuid.UUID]uint64),
		capacityBackoffBase: capacityBackoffBase,
		capacityBackoffMax:  capacityBackoffMax,
		iso:                 newIsolationState(),
		rwoPinned:           make(map[uuid.UUID]map[string]string),
	}
	// Reuse the same nodeAddr→baseURL logic the peer list uses so the owner's
	// own base URL is built identically (and honors the PeerBaseURL test hook).
	l.ownerBaseURL = l.nodeAddrToBaseURL(cfg.NodeID)
	return l
}

// A burst of registrations or completions needs one sweep. Start the timer
// on the first event so sustained traffic cannot postpone dispatch forever.
const (
	dispatchCoalesce = 25 * time.Millisecond
	maxHintRuns      = 500 // Bound the lease query and pending map. Polls cover overflow.
)

// Run serializes event-driven dispatch with periodic reconciliation. Local
// events are hints only. A missed event or a remote transition is picked up
// by the regular tick, which also owns expired-lease takeover.
func (l *DispatchLoop) Run(ctx context.Context) {
	ticker := time.NewTicker(l.cfg.Interval)
	defer ticker.Stop()

	var hints <-chan event.Event
	if l.cfg.Bus != nil && l.cfg.Interval > dispatchCoalesce {
		types := []event.Type{event.TypeTaskReady}
		if l.cfg.OwnerManager != nil {
			// The in-memory owner advances successors without persisting task_ready.
			types = append(types, event.TypeTaskSucceeded, event.TypeTaskFailed, event.TypeTaskSkipped, event.TypeTaskCached)
		}
		events, err := l.cfg.Bus.Subscribe(ctx, event.Filter{Types: types, IncludeQuarantine: true})
		if err != nil {
			log.Warn("dispatch loop: event subscription failed, continuing to poll", "error", err)
		} else {
			hints = events
		}
	}
	var completed <-chan struct{}
	if l.cfg.LocalPool != nil && l.cfg.Interval > dispatchCoalesce {
		completed = l.cfg.LocalPool.Completed()
	}
	// Only listen to unused reservations while a genuine completion is
	// waiting on a pull lookup. An empty poll cannot initiate a refill.
	var returned <-chan struct{}
	var refill bool
	pending := make(map[uuid.UUID]struct{})
	var wake <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-completed:
			if !ok {
				completed = nil
				continue
			}
			returned = nil
			if !l.hasLocalWaiters() {
				continue
			}
			refill = true
			if wake == nil {
				wake = time.After(dispatchCoalesce)
			}
		case _, ok := <-returned:
			returned = nil
			if ok && l.hasLocalWaiters() {
				refill = true
				if wake == nil {
					wake = time.After(dispatchCoalesce)
				}
			}
		case evt, ok := <-hints:
			if !ok {
				hints = nil
				continue
			}
			if evt.RunID == uuid.Nil || len(pending) >= maxHintRuns {
				continue
			}
			pending[evt.RunID] = struct{}{}
			if wake == nil {
				wake = time.After(dispatchCoalesce)
			}
		case <-ticker.C:
			// The poll covers ready events but cannot retry inside a cooldown.
			if !refill {
				wake = nil
			}
			clear(pending)
			l.tick(ctx)
		case <-wake:
			wake = nil
			slots := 0
			if refill && l.hasLocalWaiters() {
				slots = l.cfg.LocalPool.Available()
				if slots == 0 {
					// A concurrent pull may have reserved the last slot. Its
					// eventual return resumes this wake even after a slow lookup.
					returned = l.cfg.LocalPool.Returned()
				} else {
					l.addWaitingRuns(pending)
				}
			}
			if len(pending) > 0 {
				l.dispatchReady(ctx, slices.Collect(maps.Keys(pending)), slots)
			}
			refill = false
			clear(pending)
		}
	}
}

// tick executes one dispatch sweep: discover peers, find owned runs with ready
// tasks, and POST a DispatchRequest for each task up to BatchSize.
func (l *DispatchLoop) tick(ctx context.Context) {
	start := time.Now()
	defer func() {
		metrics.OwnerDispatchTickDurationSeconds.Observe(time.Since(start).Seconds())
	}()
	// 0. Failover sweep (in-memory mode only): take over any lease whose owner
	//    let it expire, so a dead owner's runs get a live owner that recovers and
	//    resumes them.  This runs FIRST, before peer discovery — taking over a
	//    lease is a catalog write independent of cluster membership, and peer
	//    discovery is exactly what fails during the dqlite quorum disruption an
	//    owner crash causes.  Gating takeover behind it would mean the very event
	//    that needs failover also blocks it.  In SQL mode, ClaimNext recovery
	//    handles this instead.
	//
	//    A lease this process still owns is included only when the in-memory
	//    owner is not tracking that run.  That is a restart: the new process
	//    has the same node id and none of the dead process's state.  A live
	//    owner whose own renewal stalled still tracks the run, and bumping its
	//    generation would leave that state on the old one.
	if l.cfg.OwnerManager != nil {
		n, takeErr := l.takeOverExpiredLeases(ctx)
		if takeErr != nil {
			if ctx.Err() == nil {
				log.Warn("dispatch loop: expired-lease takeover failed", "error", takeErr)
			}
		} else if n > 0 {
			log.Info("dispatch loop: took over expired run leases", "count", n, "new_owner", l.cfg.NodeID)
		}
	}

	l.dispatchReady(ctx, nil, 0)
}

// A slot here says nothing about capacity on other nodes. Check the full
// membership, including benched peers, again after discovery in dispatchReady.
func (l *DispatchLoop) hasLocalWaiters() bool {
	l.capacityMu.Lock()
	waiting := len(l.waitingRuns) > 0
	l.capacityMu.Unlock()
	if !waiting {
		return false
	}
	members := l.currentMembers(nil)
	return l.onlyLocalMember(members)
}

func (l *DispatchLoop) onlyLocalMember(members []peer) bool {
	return len(members) == 1 && members[0].nodeID == l.cfg.NodeID
}

// Look up waiting runs together. A stale, quota-limited or already hinted
// run must not consume the only free slot. Polls cover any overflow.
func (l *DispatchLoop) addWaitingRuns(pending map[uuid.UUID]struct{}) {
	l.capacityMu.Lock()
	defer l.capacityMu.Unlock()
	for id := range l.waitingRuns {
		if len(pending) >= maxHintRuns {
			break
		}
		pending[id] = struct{}{}
	}
}

// Candidate selection is serial. Only charge a slot once placement, fan-out,
// namespace quotas and rate limits have all allowed the post.
type dispatchSweep struct {
	*DispatchLoop
	refill bool
	slots  int
}

func (l *dispatchSweep) holdRetry(runID, ref uuid.UUID) bool {
	if !l.refill || l.slots > 0 {
		return false
	}
	l.capacityMu.Lock()
	defer l.capacityMu.Unlock()
	return l.capacityBackoff[runID][ref] != nil
}

func (l *dispatchSweep) chargeSlot(runID uuid.UUID) {
	if !l.refill || l.slots == 0 {
		return
	}
	l.slots--
	l.capacityMu.Lock()
	defer l.capacityMu.Unlock()
	if _, waiting := l.waitingRuns[runID]; waiting {
		l.refillOrder++
		l.waitingRuns[runID] = l.refillOrder
	}
}

func (l *DispatchLoop) dispatchReady(ctx context.Context, hints []uuid.UUID, slots int) {
	// A partial lease result must never evict backoff, affinity or isolation
	// state belonging to a different run. Only a full poll reconciles it.
	owned, err := l.cfg.LeaseStore.OwnedRunsWithGenerations(ctx, l.cfg.NodeID, hints...)
	if err != nil {
		if ctx.Err() == nil {
			log.Warn("dispatch loop: OwnedRunsWithGenerations failed", "error", err)
		}
		return
	}
	if len(hints) == 0 {
		l.forgetUnownedRuns(owned)
	}
	if len(owned) == 0 && len(hints) > 0 {
		return
	}
	members := l.dispatchMembers(ctx, len(hints) > 0)
	if len(members) > 0 && len(owned) > 0 {
		sweep := dispatchSweep{DispatchLoop: l}
		if slots > 0 && l.onlyLocalMember(members) {
			sweep.refill = true
			sweep.slots = slots
		}
		sweep.dispatchOwnedRuns(ctx, owned, l.healthyPeers(members))
	}
}

// Full polls always refresh membership. Closely spaced event sweeps can
// reuse the last successful discovery, including benched members for
// volume affinity. The healthy peer filter still runs on every sweep.
func (l *DispatchLoop) dispatchMembers(ctx context.Context, allowCache bool) []peer {
	if allowCache {
		l.memberMu.Lock()
		members, at := l.memberPeers, l.memberRefresh
		l.memberMu.Unlock()
		if len(members) > 0 && time.Since(at) < 250*time.Millisecond {
			return members
		}
	}
	// Discover peers (includes self).
	rawPeers, err := l.cfg.Peers.DispatchPeers(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		log.Warn("dispatch loop: peer discovery failed", "error", err)
		// Distinct from no_peers (empty list = normal bootstrap) so dashboards
		// can alert on real RPC failures separately.
		// This run-set-wide control-plane metric has no per-task quarantine context.
		metrics.DispatchRejectedTotal.WithLabelValues(DispatchReasonPeerDiscoveryError).Inc()
		return nil
	}
	// Normalise peers to {nodeID, baseURL} pairs; include self in the rotation.
	// Snapshot membership before the healthy filter. A benched peer is still a
	// member, and a shared ReadWriteOnce volume must not move off it.
	members := l.buildPeers(rawPeers)
	l.setMemberPeers(members)
	if len(members) == 0 {
		// This run-set-wide control-plane metric has no per-task quarantine context.
		metrics.DispatchRejectedTotal.WithLabelValues(DispatchReasonNoPeers).Inc()
		return nil
	}
	return members
}

type ownedRunEntry struct {
	runID      uuid.UUID
	generation int64
}

type preparedRunBatch struct {
	runID          uuid.UUID
	generation     int64
	namespace      string
	isolation      *jobdefruntime.IsolationContext
	runQuarantined bool
	bindings       map[uuid.UUID]rwoBinding
	candidates     []dispatchCandidate
}

type nsDispatchQueue struct {
	namespace string
	hasQuota  bool
	remaining int
	batches   []*preparedRunBatch
	runIdx    int
	candIdx   []int
}

func (q *nsDispatchQueue) nextCandidate() (*preparedRunBatch, dispatchCandidate, bool) {
	for range len(q.batches) {
		idx := q.runIdx % len(q.batches)
		q.runIdx = (idx + 1) % len(q.batches)
		if q.candIdx[idx] < len(q.batches[idx].candidates) {
			batch := q.batches[idx]
			cand := batch.candidates[q.candIdx[idx]]
			q.candIdx[idx]++
			return batch, cand, true
		}
	}
	return nil, dispatchCandidate{}, false
}

type plannedDispatch struct {
	batch     *preparedRunBatch
	candidate dispatchCandidate
}

func (l *DispatchLoop) ownedRunNamespace(ctx context.Context, runID uuid.UUID) string {
	info, err := l.runIsolationInfo(ctx, runID)
	if err != nil {
		return models.DefaultNamespace
	}
	return models.NamespaceOrDefault(strings.TrimSpace(info.namespace))
}

func rotateNamespacesAfter(sorted []string, cursor string) []string {
	if len(sorted) == 0 || cursor == "" {
		return sorted
	}
	idx, _ := slices.BinarySearch(sorted, cursor)
	if idx < len(sorted) && sorted[idx] == cursor {
		idx++
	}
	idx %= len(sorted)
	return append(slices.Clone(sorted[idx:]), sorted[:idx]...)
}

func (l *DispatchLoop) reclaimOwnedRunExpiredClaims(ctx context.Context, runID uuid.UUID, generation int64) {
	if l.cfg.OwnerManager != nil {
		mgr := l.cfg.OwnerManager
		if !mgr.Owns(runID) {
			if _, err := mgr.Recover(runID, generation); err != nil {
				if ctx.Err() == nil {
					log.Warn("dispatch loop: owner recover failed", "run_id", runID, "error", err)
				}
				return
			}
		}
		if requeued := mgr.ReclaimExpiredClaims(runID); len(requeued) > 0 {
			log.Warn("dispatch loop: re-queued tasks whose worker claim lease expired",
				"run_id", runID, "count", len(requeued))
		}
		return
	}
	l.reclaimExpiredClaims(runID, generation)
}

func (l *dispatchSweep) dispatchOwnedRuns(ctx context.Context, ownedRuns map[uuid.UUID]int64, peers []peer) {
	if run.NamespacePolicyPending() {
		return
	}

	byNS := make(map[string][]ownedRunEntry)
	for runID, generation := range ownedRuns {
		ns := l.ownedRunNamespace(ctx, runID)
		byNS[ns] = append(byNS[ns], ownedRunEntry{runID: runID, generation: generation})
	}
	for ns := range byNS {
		slices.SortFunc(byNS[ns], func(a, b ownedRunEntry) int {
			return strings.Compare(a.runID.String(), b.runID.String())
		})
	}

	taskQuotas := run.TaskQuotaNamespaces()
	l.fairMu.Lock()
	order := rotateNamespacesAfter(slices.Sorted(maps.Keys(byNS)), l.fairNsCursor)
	if len(order) > 1 {
		l.fairNsCursor = order[0]
	}
	l.fairMu.Unlock()

	// Fast path: single namespace with no task quota keeps the exact per-run
	// concurrent dispatch flow with zero extra bookkeeping queries.
	if !l.refill && len(order) == 1 && taskQuotas[order[0]] <= 0 {
		for _, entry := range byNS[order[0]] {
			if ctx.Err() != nil {
				return
			}
			l.dispatchRun(ctx, entry.runID, entry.generation, peers)
		}
		return
	}

	var budgets map[string]int
	if len(taskQuotas) > 0 {
		// Reclaim expired worker claims for owned runs in quota-capped
		// namespaces BEFORE counting running tasks. Otherwise a crashed worker
		// holding the last slot in a maxConcurrentTasks=1 namespace would keep
		// budgets[ns] == 0 on every tick and skip collectRunCandidates forever.
		for _, ns := range order {
			if taskQuotas[ns] <= 0 {
				continue
			}
			for _, entry := range byNS[ns] {
				if ctx.Err() != nil {
					return
				}
				l.reclaimOwnedRunExpiredClaims(ctx, entry.runID, entry.generation)
			}
		}

		var running map[string]int64
		if reader, ok := l.cfg.Store.(runningTasksByNamespaceReader); ok {
			counts, err := reader.RunningTasksByNamespace(ctx)
			if err != nil {
				if ctx.Err() == nil {
					log.Warn("dispatch loop: RunningTasksByNamespace failed", "error", err)
				}
				return
			}
			running = counts
		}
		budgets = make(map[string]int, len(taskQuotas))
		for ns, limit := range taskQuotas {
			rem := limit - int(running[ns])
			if rem < 0 {
				rem = 0
			}
			budgets[ns] = rem
		}
	}

	queues := make([]*nsDispatchQueue, 0, len(order))
	for _, ns := range order {
		if ctx.Err() != nil {
			return
		}
		hasQuota := taskQuotas[ns] > 0
		rem := -1
		if hasQuota {
			rem = budgets[ns]
			if rem <= 0 {
				continue
			}
		}
		var batches []*preparedRunBatch
		for _, entry := range byNS[ns] {
			if ctx.Err() != nil {
				return
			}
			batch := l.prepareRunBatch(ctx, entry.runID, entry.generation, ns, peers)
			if batch != nil && len(batch.candidates) > 0 {
				batches = append(batches, batch)
			}
		}
		if len(batches) == 0 {
			continue
		}
		if l.refill {
			// Round robin within a sweep, least recently served first across
			// sweeps. Fresh-only batches keep their original order.
			l.capacityMu.Lock()
			slices.SortStableFunc(batches, func(a, b *preparedRunBatch) int {
				aOrder, aWaiting := l.waitingRuns[a.runID]
				bOrder, bWaiting := l.waitingRuns[b.runID]
				if aWaiting != bWaiting {
					if aWaiting {
						return -1
					}
					return 1
				}
				return cmp.Compare(aOrder, bOrder)
			})
			l.capacityMu.Unlock()
		}
		queues = append(queues, &nsDispatchQueue{
			namespace: ns,
			hasQuota:  hasQuota,
			remaining: rem,
			batches:   batches,
			candIdx:   make([]int, len(batches)),
		})
	}
	if len(queues) == 0 {
		return
	}

	// Dispatch round-robin across active namespaces (and runs within each
	// namespace) through the bounded concurrent pool. Checking worker
	// capability/placement before rate-limit acquisition ensures unschedulable
	// tasks never spend tokens, and decrementing a namespace's task budget only
	// after both checks pass ensures rate-limited or unschedulable candidates
	// never waste a maxConcurrentTasks slot.
	l.dispatchRoundRobinQueues(ctx, queues, peers)
}

func (l *dispatchSweep) dispatchRoundRobinQueues(ctx context.Context, queues []*nsDispatchQueue, peers []peer) {
	const maxConcurrent = 16
	total := 0
	for _, q := range queues {
		for _, b := range q.batches {
			total += len(b.candidates)
		}
	}
	if total == 0 {
		return
	}
	sem := make(chan struct{}, min(total, maxConcurrent))
	members := l.currentMembers(peers)
	var wg sync.WaitGroup

roundLoop:
	for {
		progressed := false
		for _, q := range queues {
			if ctx.Err() != nil {
				break roundLoop
			}
			if q.hasQuota && q.remaining <= 0 {
				continue
			}
			batch, cand, ok := q.nextCandidate()
			if !ok {
				continue
			}
			progressed = true
			if l.holdRetry(batch.runID, cand.executionRef) {
				continue
			}
			select {
			case <-ctx.Done():
				break roundLoop
			case sem <- struct{}{}:
			}
			if ctx.Err() != nil {
				<-sem
				break roundLoop
			}
			// Refresh healthy peers right before building each request so a
			// peer benched by an earlier network failure in this tick is
			// skipped immediately.
			activePeers := l.healthyPeers(members)
			req, p, buildOK := l.buildDispatchRequest(ctx, batch, cand, activePeers)
			if !buildOK {
				<-sem
				continue
			}
			if !l.acquireRateLimit(ctx, batch.runID, req.TaskID, cand.executionRef) {
				<-sem
				continue
			}
			l.chargeSlot(batch.runID)
			if q.hasQuota {
				q.remaining--
			}
			wg.Add(1)
			go func(p peer, req DispatchRequest, runID uuid.UUID, quarantine bool) {
				defer wg.Done()
				defer func() { <-sem }()
				l.postOne(ctx, runID, p, req, quarantine)
			}(p, req, batch.runID, cand.quarantine)
		}
		if !progressed {
			break
		}
	}
	wg.Wait()
}

// takeOverExpiredLeases sweeps expired run leases for the in-memory owner.
// Peer leases and this node's own untracked leases are separate updates, so a
// failure of one leaves the other committed.  The next tick retries whatever
// is still expired.
func (l *DispatchLoop) takeOverExpiredLeases(ctx context.Context) (int64, error) {
	n, err := l.cfg.LeaseStore.AcquireExpiredLeases(ctx, l.cfg.NodeID, l.cfg.LeaseTTL)
	if err != nil {
		return 0, err
	}
	if l.cfg.OwnerManager == nil {
		return n, nil
	}
	own, ownErr := l.cfg.LeaseStore.AcquireOwnExpiredLeases(ctx, l.cfg.NodeID, l.cfg.LeaseTTL, l.cfg.OwnerManager.HeldRunIDs())
	if ownErr != nil {
		return n, ownErr
	}
	return n + own, nil
}

// dispatchRun dispatches up to BatchSize ready tasks for a single owned run.
// Each task's PostDispatch fires in a worker goroutine bounded by BatchSize/4
// (capped at 16) so slow or unreachable workers don't serialise the tick.
func (l *dispatchSweep) dispatchRun(ctx context.Context, runID uuid.UUID, generation int64, peers []peer) {
	candidates := l.collectRunCandidates(ctx, runID, generation)
	if len(candidates) == 0 {
		return
	}
	l.dispatchCandidates(ctx, runID, generation, candidates, peers)
}

func (l *dispatchSweep) collectRunCandidates(ctx context.Context, runID uuid.UUID, generation int64) []dispatchCandidate {
	// In-memory mode: dispatch from the owner's RunState ready queue rather than
	// polling the DB.  Adopt-or-recover the run lazily on first sight.
	if l.cfg.OwnerManager != nil {
		return l.collectRunCandidatesInMemory(ctx, runID, generation)
	}

	// Return any in-flight row whose worker died to the dispatchable pool BEFORE
	// polling, so a reclaimed task is re-dispatched on this same tick.
	//
	// The SQL lane needs this for exactly the reason the in-memory lane does:
	// Claimer.ReclaimExpired's live-lease guard skips rows belonging to a run
	// whose owner is alive, and PendingTasksForDispatch only ever returns
	// `pending` rows — so a row left `running` with a lapsed claim was invisible
	// to both and the task was never re-run.  Here the reset is the whole fix: a
	// row back at pending is picked up by the very next poll, with no in-memory
	// state to keep in step.
	l.reclaimExpiredClaims(runID, generation)

	tasks, err := l.cfg.Store.PendingTasksForDispatch(ctx, runID, l.cfg.BatchSize)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		log.Warn("dispatch loop: PendingTasksForDispatch failed",
			"run_id", runID, "error", err)
		return nil
	}
	if l.refill {
		l.refreshWaiter(ctx, runID, tasks)
	}
	if len(tasks) == 0 {
		return nil
	}

	// Hold back rows still inside their capacity cooldown.  The SQL lane keeps
	// re-reading them because a rejected dispatch leaves the row `pending`, which
	// is exactly the spin the cooldown exists to damp; the filter is in-memory,
	// so a parked row costs nothing beyond the poll that was happening anyway.
	now := time.Now().UTC()
	dispatchable := tasks[:0]
	for i := range tasks {
		if !l.refill && l.capacityDelayed(runID, tasks[i].ID, now) {
			continue
		}
		dispatchable = append(dispatchable, tasks[i])
	}
	tasks = dispatchable
	if len(tasks) == 0 {
		return nil
	}

	if limiter, ok := l.cfg.Store.(dispatchFanOutLimiter); ok {
		tasks, err = limiter.LimitDispatchFanOut(ctx, runID, tasks)
		if err != nil {
			if ctx.Err() == nil {
				log.Warn("dispatch loop: fan-out capacity lookup failed", "run_id", runID, "error", err)
			}
			return nil
		}
	}

	candidates := make([]dispatchCandidate, 0, len(tasks))
	for _, task := range tasks {
		candidates = append(candidates, dispatchCandidate{taskID: task.TaskID, taskRunID: task.ID, executionRef: task.ID, attempt: task.Attempt, quarantine: task.Quarantine})
	}
	return candidates
}

// collectRunCandidatesInMemory collects a run's ready tasks from the owner's
// in-memory RunState.  It lazily adopts/recovers the run on first sight.
func (l *dispatchSweep) collectRunCandidatesInMemory(ctx context.Context, runID uuid.UUID, generation int64) []dispatchCandidate {
	mgr := l.cfg.OwnerManager
	if !mgr.OwnsGeneration(runID, generation) {
		if _, err := mgr.RecoverForOwner(runID, l.cfg.NodeID, generation); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			log.Warn("dispatch loop: owner recover failed", "run_id", runID, "error", err)
			return nil
		}
	}

	// Return any in-flight task whose worker died (its claim lease lapsed) to the
	// ready queue before reading it.  The claimer's reaper deliberately skips
	// rows of a live-owned run, so this is the only thing that recovers them
	// while the owner is healthy.  Cheap: the manager skips the query entirely
	// unless the run holds an in-flight lease that looks overdue AND its reap
	// interval has elapsed, so a quiet run costs nothing per tick.
	if requeued := mgr.ReclaimExpiredClaims(runID); len(requeued) > 0 {
		log.Warn("dispatch loop: re-queued tasks whose worker claim lease expired",
			"run_id", runID, "count", len(requeued))
	}

	if l.refill {
		l.refreshWaiter(ctx, runID, nil)
	}
	ready := mgr.ReadyForDispatch(runID)
	if len(ready) == 0 {
		return nil
	}
	now := time.Now().UTC()
	filtered := ready[:0]
	for _, dt := range ready {
		// Rate-limit parking is per *row*: RateLimitTask stamps
		// rate_limit_retry_after on one instance, so one parked sibling must not
		// hold back the rest of its group.
		if l.rateLimitDelayed(runID, dt.ExecutionRef(), now) {
			continue
		}
		// Same per-row reasoning for a worker that had no free slot: the ready
		// queue is the owner's own memory, so without this the task is re-posted
		// on every single tick for as long as the pool stays full.
		if !l.refill && l.capacityDelayed(runID, dt.ExecutionRef(), now) {
			continue
		}
		filtered = append(filtered, dt)
	}
	ready = filtered
	if len(ready) == 0 {
		return nil
	}
	if len(ready) > l.cfg.BatchSize {
		ready = ready[:l.cfg.BatchSize]
	}

	candidates := make([]dispatchCandidate, 0, len(ready))
	for _, dt := range ready {
		candidates = append(candidates, dispatchCandidate{taskID: dt.TaskID, taskRunID: dt.TaskRunID, executionRef: dt.ExecutionRef(), attempt: dt.Attempt})
	}
	return candidates
}

// dispatchCandidate keeps the worker row identity separate from rate-limit bookkeeping.
type dispatchCandidate struct {
	taskID, taskRunID, executionRef uuid.UUID
	attempt                         int
	quarantine                      bool
}

// The ready page can omit a pending row because of a rate limit or batch
// boundary. Only retire a hint when the owner or store confirms that none of
// the refused tasks still need it. Never hold capacityMu over a store read.
func (l *DispatchLoop) refreshWaiter(ctx context.Context, runID uuid.UUID, page []models.TaskRun) {
	l.capacityMu.Lock()
	if _, waiting := l.waitingRuns[runID]; !waiting {
		l.capacityMu.Unlock()
		return
	}
	for i := range page {
		if l.capacityBackoff[runID][page[i].ID] != nil {
			l.capacityMu.Unlock()
			return
		}
	}
	refs := slices.Collect(maps.Keys(l.capacityBackoff[runID]))
	l.capacityMu.Unlock()

	if mgr := l.cfg.OwnerManager; mgr != nil {
		for _, ref := range refs {
			if mgr.Dispatchable(runID, ref) {
				return
			}
		}
	} else {
		reader, ok := l.cfg.Store.(pendingDispatchReader)
		if !ok {
			return
		}
		if pending, err := reader.HasPendingDispatchRows(ctx, runID, refs); err != nil || pending {
			return
		}
	}
	l.capacityMu.Lock()
	delete(l.waitingRuns, runID)
	l.capacityMu.Unlock()
}

func (l *dispatchSweep) prepareRunBatch(ctx context.Context, runID uuid.UUID, generation int64, namespace string, peers []peer) *preparedRunBatch {
	candidates := l.collectRunCandidates(ctx, runID, generation)
	if len(candidates) == 0 {
		return nil
	}
	isolation, runQuarantined, ok := l.runIsolationContext(ctx, runID)
	if !ok {
		return nil
	}
	if !isolation.Default() {
		l.probeCapabilities(ctx, peers)
	}
	bindings, bindErr := l.rwoBindings(ctx, runID)
	if bindErr != nil {
		if ctx.Err() == nil {
			log.Warn("dispatch loop: ReadWriteOnce placement lookup failed", "run_id", runID, "error", bindErr)
		}
		return nil
	}
	return &preparedRunBatch{
		runID:          runID,
		generation:     generation,
		namespace:      namespace,
		isolation:      isolation,
		runQuarantined: runQuarantined,
		bindings:       bindings,
		candidates:     candidates,
	}
}

func (l *DispatchLoop) dispatchCandidates(ctx context.Context, runID uuid.UUID, generation int64, candidates []dispatchCandidate, peers []peer) {
	// The run's isolation context, resolved once for this tick's dispatches
	// from one policy revision (nil: this owner serves no policy file). A run
	// whose context cannot be resolved yet waits.
	isolation, runQuarantined, ok := l.runIsolationContext(ctx, runID)
	if !ok {
		return
	}
	if !isolation.Default() {
		l.probeCapabilities(ctx, peers)
	}
	// Shared ReadWriteOnce volumes are host-local. Placement is decided here,
	// before any post, so two steps selected in one tick cannot land apart.
	// A store that cannot see atom specs returns no bindings and the loop
	// stays on round-robin, which is what every test double does.
	bindings, bindErr := l.rwoBindings(ctx, runID)
	if bindErr != nil {
		if ctx.Err() == nil {
			log.Warn("dispatch loop: ReadWriteOnce placement lookup failed", "run_id", runID, "error", bindErr)
		}
		return
	}
	l.dispatchPreparedBatch(ctx, &preparedRunBatch{
		runID:          runID,
		generation:     generation,
		isolation:      isolation,
		runQuarantined: runQuarantined,
		bindings:       bindings,
	}, candidates, peers)
}

func (l *DispatchLoop) dispatchPreparedBatch(ctx context.Context, batch *preparedRunBatch, candidates []dispatchCandidate, peers []peer) {
	planned := make([]plannedDispatch, len(candidates))
	for i, c := range candidates {
		planned[i] = plannedDispatch{batch: batch, candidate: c}
	}
	l.dispatchPlanned(ctx, planned, peers)
}

func (l *DispatchLoop) currentMembers(fallback []peer) []peer {
	l.memberMu.Lock()
	members := l.memberPeers
	l.memberMu.Unlock()
	if len(members) == 0 {
		return fallback
	}
	return members
}

func (l *DispatchLoop) dispatchPlanned(ctx context.Context, planned []plannedDispatch, peers []peer) {
	const maxConcurrent = 16
	sem := make(chan struct{}, min(len(planned), maxConcurrent))
	members := l.currentMembers(peers)
	var wg sync.WaitGroup
dispatchLoop:
	for _, item := range planned {
		if ctx.Err() != nil {
			break
		}
		select {
		case <-ctx.Done():
			break dispatchLoop
		case sem <- struct{}{}:
		}
		if ctx.Err() != nil {
			<-sem
			break
		}
		// Refresh healthy peers right before building each request so a peer
		// benched by an earlier network failure in this tick is skipped
		// immediately rather than selected again.
		activePeers := l.healthyPeers(members)
		req, p, ok := l.buildDispatchRequest(ctx, item.batch, item.candidate, activePeers)
		if !ok {
			<-sem
			continue
		}
		wg.Add(1)
		go func(p peer, req DispatchRequest, item plannedDispatch) {
			defer wg.Done()
			defer func() { <-sem }()
			if !l.acquireRateLimit(ctx, item.batch.runID, req.TaskID, item.candidate.executionRef) {
				return
			}
			l.postOne(ctx, item.batch.runID, p, req, item.candidate.quarantine)
		}(p, req, item)
	}
	wg.Wait()
}

func (l *DispatchLoop) buildDispatchRequest(ctx context.Context, batch *preparedRunBatch, candidate dispatchCandidate, peers []peer) (DispatchRequest, peer, bool) {
	isolated := !batch.isolation.Default()
	binding := batch.bindings[candidate.executionRef]
	pinnedWorker, conflict := l.bindingWorker(batch.runID, binding)
	// Advance the rotation even when this task is pinned, so a later
	// task with no shared volume keeps today's round-robin position.
	idx := l.counter.Add(1) - 1
	if conflict != "" {
		l.failColocatedTask(ctx, batch.runID, candidate, errors.New(conflict))
		return DispatchRequest{}, peer{}, false
	}
	var p peer
	var workerNode string
	if pinnedWorker != "" {
		found, present := l.findMemberPeer(pinnedWorker, peers)
		if !present {
			l.failColocatedTask(ctx, batch.runID, candidate, missingRWOWorkerError(pinnedWorker, binding.volumes))
			return DispatchRequest{}, peer{}, false
		}
		if isolated {
			// The volume is already on this peer. A peer that has not
			// advertised isolation_v1 cannot take the task, and moving it
			// would open the volume on another node, so the task waits.
			quarantined := candidate.quarantine || batch.runQuarantined
			capability := l.peerCapabilityOf(found.nodeID)
			if !capability.isolation {
				if capability.answered && !quarantined {
					metrics.DispatchIncompatibleWorkerTotal.Inc()
				}
				l.warnNoCapablePeer(batch.runID, candidate.executionRef, batch.isolation.Namespace)
				return DispatchRequest{}, peer{}, false
			}
			workerNode = IsolationWorkerNode(found.nodeID)
		} else {
			workerNode = found.nodeID
		}
		p = found
	} else {
		p = peers[idx%uint64(len(peers))]
		workerNode = p.nodeID
		if isolated {
			// Never dispatch an isolated task to a peer that does not
			// advertise isolation_v1: take the first capable peer from the
			// round-robin position, counting each one that answered without
			// it; with none, the task waits for the next tick.
			quarantined := candidate.quarantine || batch.runQuarantined
			found := false
			for k := range uint64(len(peers)) {
				next := peers[(idx+k)%uint64(len(peers))]
				capability := l.peerCapabilityOf(next.nodeID)
				if capability.isolation {
					p, found = next, true
					break
				}
				if capability.answered && !quarantined {
					metrics.DispatchIncompatibleWorkerTotal.Inc()
				}
			}
			if !found {
				l.warnNoCapablePeer(batch.runID, candidate.executionRef, batch.isolation.Namespace)
				return DispatchRequest{}, peer{}, false
			}
			workerNode = IsolationWorkerNode(p.nodeID)
		}
	}
	if len(binding.volumes) > 0 {
		l.rememberRWO(batch.runID, binding.volumes, p.nodeID)
	}
	return DispatchRequest{
		RunID:           batch.runID,
		TaskID:          candidate.taskID,
		TaskRunID:       candidate.taskRunID,
		OwnerGeneration: batch.generation,
		Attempt:         candidate.attempt,
		WorkerNode:      workerNode,
		OwnerBaseURL:    l.ownerBaseURL,
		Deadline:        time.Now().UTC().Add(l.cfg.Deadline),
		Isolation:       batch.isolation,
	}, p, true
}

// reclaimExpiredClaims resets this run's rows whose worker claim lease lapsed
// back to pending, fenced on the owner generation, at most once per
// ownerReclaimInterval per run.  A store that does not implement the capability,
// or a run swept too recently, is a no-op.
func (l *DispatchLoop) reclaimExpiredClaims(runID uuid.UUID, generation int64) {
	reclaimer, ok := l.cfg.Store.(expiredClaimReclaimer)
	if !ok {
		return
	}
	if !l.dueForReclaim(runID, time.Now()) {
		return
	}
	rows, err := reclaimer.ReclaimOwnerExpiredClaims(runID, generation)
	if err != nil {
		log.Warn("dispatch loop: expired-claim reap failed", "run_id", runID, "error", err)
		return
	}
	if len(rows) > 0 {
		log.Warn("dispatch loop: re-queued tasks whose worker claim lease expired",
			"run_id", runID, "generation", generation, "count", len(rows))
	}
}

// dueForReclaim reports whether runID's expired-claim sweep is due, stamping the
// clock when it is.  A run seen for the first time is always due, so a lease
// that lapsed while this node was not the owner is recovered on the tick that
// adopts it rather than an interval later.
func (l *DispatchLoop) dueForReclaim(runID uuid.UUID, now time.Time) bool {
	l.reclaimMu.Lock()
	defer l.reclaimMu.Unlock()
	if last, seen := l.lastReclaim[runID]; seen && now.Sub(last) < ownerReclaimInterval {
		return false
	}
	l.lastReclaim[runID] = now
	return true
}

// forgetUnownedRuns drops per-run loop state for runs this node no longer owns,
// so the maps track the owned set rather than growing for the life of the
// process.  Every per-run map the loop keeps is swept here: a run that finishes
// or moves to another owner never comes back to clean up after itself, and a
// task parked by a rate limit or a capacity rejection when that happened would
// otherwise leave its entry behind forever.
func (l *DispatchLoop) forgetUnownedRuns(owned map[uuid.UUID]int64) {
	l.reclaimMu.Lock()
	for runID := range l.lastReclaim {
		if _, still := owned[runID]; !still {
			delete(l.lastReclaim, runID)
		}
	}
	l.reclaimMu.Unlock()

	l.capacityMu.Lock()
	for runID := range l.capacityBackoff {
		if _, still := owned[runID]; !still {
			delete(l.capacityBackoff, runID)
			delete(l.waitingRuns, runID)
		}
	}
	l.capacityMu.Unlock()

	l.rateLimitDelayMu.Lock()
	for runID := range l.rateLimitDelays {
		if _, still := owned[runID]; !still {
			delete(l.rateLimitDelays, runID)
		}
	}
	l.rateLimitDelayMu.Unlock()

	l.forgetIsolation(owned)
	l.forgetRWO(owned)
}

// acquireRateLimit resolves and consumes the task's declared rate-limit budget.
//
// taskID must be the *catalog* task id: ratelimit.RuleForTask joins task_runs to
// tasks on task_id, so an instance id matches no row and the limit is silently
// skipped.  execRef is the row to park when the budget is exhausted — the
// instance for a fanned task, the catalog task otherwise — so one parked
// instance does not delay its siblings.
func (l *DispatchLoop) acquireRateLimit(ctx context.Context, runID, taskID, execRef uuid.UUID) bool {
	if l.cfg.RateLimiter == nil || l.cfg.RateLimitDB == nil {
		return true
	}
	if execRef == uuid.Nil {
		execRef = taskID
	}
	rule, ok, err := ratelimit.RuleForTask(ctx, l.cfg.RateLimitDB, runID, taskID)
	if err != nil {
		if ctx.Err() == nil {
			log.Warn("dispatch loop: rate limit lookup failed", "run_id", runID, "task_id", taskID, "error", err)
		}
		return false
	}
	if !ok {
		return true
	}
	var acquired bool
	if nsLimiter, ok := l.cfg.RateLimiter.(namespaceRateLimiter); ok {
		acquired, err = nsLimiter.AcquireInNamespace(ctx, rule.Namespace, rule.Resource, rule.Units, rule.Limit, rule.Window)
	} else {
		acquired, err = l.cfg.RateLimiter.Acquire(ctx, rule.Resource, rule.Units, rule.Limit, rule.Window)
	}
	if err != nil {
		if ctx.Err() == nil {
			log.Warn("dispatch loop: rate limit acquire failed", "run_id", runID, "task_id", taskID, "resource", rule.Resource, "error", err)
		}
		return false
	}
	if acquired {
		return true
	}

	updater, ok := l.cfg.Store.(rateLimitTaskUpdater)
	if !ok {
		log.Warn("dispatch loop: rate limit rejected task but store cannot requeue", "run_id", runID, "task_id", taskID, "resource", rule.Resource)
		return false
	}
	now := time.Now().UTC()
	retryAfter := now.Add(ratelimit.RetryAfter(now, rule.Window))
	if err := updater.RateLimitTask(ctx, runID, execRef, retryAfter); err != nil {
		if ctx.Err() == nil {
			log.Warn("dispatch loop: rate limit requeue failed", "run_id", runID, "task_id", taskID, "resource", rule.Resource, "error", err)
		}
		return false
	}
	if l.cfg.OwnerManager != nil {
		l.rememberRateLimitDelay(runID, execRef, retryAfter)
	}
	metrics.RunSkippedTotal.WithLabelValues(rule.JobAlias, "rate_limit").Inc()
	log.Info("dispatch loop: task delayed by rate limit", "run_id", runID, "task_id", taskID, "resource", rule.Resource, "retry_after", retryAfter)
	return false
}

func (l *DispatchLoop) rememberRateLimitDelay(runID, taskID uuid.UUID, retryAfter time.Time) {
	if retryAfter.IsZero() {
		return
	}
	l.rateLimitDelayMu.Lock()
	defer l.rateLimitDelayMu.Unlock()
	tasks := l.rateLimitDelays[runID]
	if tasks == nil {
		tasks = make(map[uuid.UUID]time.Time)
		l.rateLimitDelays[runID] = tasks
	}
	tasks[taskID] = retryAfter.UTC()
}

func (l *DispatchLoop) rateLimitDelayed(runID, taskID uuid.UUID, now time.Time) bool {
	l.rateLimitDelayMu.Lock()
	defer l.rateLimitDelayMu.Unlock()
	tasks := l.rateLimitDelays[runID]
	if tasks == nil {
		return false
	}
	retryAfter, ok := tasks[taskID]
	if !ok {
		return false
	}
	if retryAfter.After(now.UTC()) {
		return true
	}
	delete(tasks, taskID)
	if len(tasks) == 0 {
		delete(l.rateLimitDelays, runID)
	}
	return false
}

// noteCapacityRejection records that a worker refused this task for lack of
// execution capacity and returns the cooldown now applied to it, plus whether
// the task just crossed the progress deadline without ever having been
// accepted (the caller surfaces that as a stall).
//
// The delay doubles per scheduled rejection from capacityBackoffBase to
// capacityBackoffMax.  Note what the growth is NOT allowed to do: the entry is
// cleared the moment a worker accepts the task (clearCapacityBackoff), and the
// cap bounds the wait once capacity returns to one backoff step, so a task
// never pays for a long-past burst.  While the delay is still under the tick
// interval the task is retried every tick as before — which is what keeps a
// multi-peer rotation trying other, possibly idle, peers early.
func (l *DispatchLoop) noteCapacityRejection(runID, taskID uuid.UUID, sentAt, now time.Time) (time.Duration, bool) {
	now = now.UTC()
	l.capacityMu.Lock()
	defer l.capacityMu.Unlock()

	tasks := l.capacityBackoff[runID]
	if tasks == nil {
		tasks = make(map[uuid.UUID]*capacityState)
		l.capacityBackoff[runID] = tasks
	}
	if _, waiting := l.waitingRuns[runID]; !waiting && l.cfg.LocalPool != nil {
		l.refillOrder++
		l.waitingRuns[runID] = l.refillOrder
	}
	st := tasks[taskID]
	if st == nil {
		st = &capacityState{}
		tasks[taskID] = st
	}

	// An opportunistic post must not push the next scheduled retry back.
	// Compare send time even if the reply arrives after the deadline.
	if !sentAt.Before(st.retryAt) {
		if st.delay <= 0 {
			st.delay = l.capacityBackoffBase
		} else {
			st.delay *= 2
		}
		st.delay = min(st.delay, l.capacityBackoffMax)
		st.retryAt = now.Add(st.delay)
	}
	if st.firstAt.IsZero() {
		st.firstAt = now
	}

	// Re-arm once per deadline window: a wedged task should be visible without
	// re-logging on every attempt for as long as it stays wedged.
	stalled := false
	if now.Sub(st.firstAt) >= l.cfg.ProgressDeadline &&
		(st.stalledAt.IsZero() || now.Sub(st.stalledAt) >= l.cfg.ProgressDeadline) {
		st.stalledAt = now
		stalled = true
	}
	return max(0, st.retryAt.Sub(now)), stalled
}

// clearCapacityBackoff forgets a task's capacity bookkeeping.  Called when a
// worker accepts the task: the next rejection then starts again at the base
// delay and the progress-deadline clock restarts, because the task did make
// progress.
func (l *DispatchLoop) clearCapacityBackoff(runID, taskID uuid.UUID) {
	l.capacityMu.Lock()
	defer l.capacityMu.Unlock()
	tasks := l.capacityBackoff[runID]
	if tasks == nil {
		return
	}
	delete(tasks, taskID)
	if len(tasks) == 0 {
		delete(l.capacityBackoff, runID)
		delete(l.waitingRuns, runID)
	}
}

// capacityDelayed reports whether a task is still inside its capacity cooldown.
//
// A lapsed entry is deliberately NOT deleted here: the retry it permits is the
// next attempt of the same unaccepted streak, and dropping the state would
// restart the schedule at the base delay every time — turning the exponential
// backoff back into a fixed one-tick retry.  Acceptance (clearCapacityBackoff)
// and losing the run (forgetUnownedRuns) are what remove entries.
func (l *DispatchLoop) capacityDelayed(runID, taskID uuid.UUID, now time.Time) bool {
	l.capacityMu.Lock()
	defer l.capacityMu.Unlock()
	tasks := l.capacityBackoff[runID]
	if tasks == nil {
		return false
	}
	st := tasks[taskID]
	if st == nil {
		return false
	}
	return st.retryAt.After(now.UTC())
}

// rejectionLabel maps a peer's rejection code onto the fixed label set
// caesium_dispatch_rejected_total (and the stall counter) may carry.  An unknown
// or absent code — an older peer, a body the client could not parse — collapses
// to the historical worker_rejected bucket, so a peer can never widen the
// metric's cardinality and a mixed-version cluster still reports something
// meaningful.
func rejectionLabel(code string) string {
	switch code {
	case ReasonNoCapacity, ReasonTaskNotRunning, ReasonWrongWorker, ReasonAmbiguousTask, ReasonMalformed, ReasonNamespaceTaskQuota:
		return code
	default:
		return DispatchReasonWorkerRejected
	}
}

// postOne does the actual HTTP call + metric/log accounting for one dispatch.
func (l *DispatchLoop) postOne(ctx context.Context, runID uuid.UUID, p peer, req DispatchRequest, quarantined bool) {
	// execRef is the row this dispatch addresses (instance for a fanned task,
	// catalog task otherwise) — the identity RunState is keyed by and the key
	// every per-task cooldown here uses.
	execRef := dispatchTaskRef(req)

	// The ready set was snapshotted at the top of the tick and this goroutine may
	// have queued behind up to BatchSize others since.  A task that went terminal
	// in that window (a cancel, or a fail-fast skip propagated from a sibling's
	// failure) must not be posted: the worker either rejects it — a dispatch that
	// could only ever be refused — or, if the owner's terminal row has not landed
	// yet, claims it and actually executes work the owner has already resolved.
	// The ready queue itself never holds a terminal task (RunState.markTerminal
	// removes it and pushReady refuses to re-add one); this window between the
	// snapshot and the post is the one place a resolved task can still go out.
	if l.cfg.OwnerManager != nil && !l.cfg.OwnerManager.Dispatchable(runID, execRef) {
		log.Debug("dispatch loop: skipping task that is no longer dispatchable",
			"run_id", runID,
			"task_id", req.TaskID,
			"task_run_id", req.TaskRunID,
		)
		return
	}

	dispatchURL := p.baseURL + "/internal/dispatch"
	sentAt := time.Now()
	accepted, reason, postErr := PostDispatch(ctx, dispatchURL, l.cfg.Token, req)
	if errors.Is(postErr, ErrDispatchTooLarge) {
		// Nothing was sent and the peer is fine; the bound on a valid policy
		// file makes this unreachable, so it is loud rather than retried
		// quietly.
		log.Error("dispatch loop: dispatch envelope exceeds the internal size limit; task held",
			"run_id", runID, "task_id", req.TaskID, "task_run_id", req.TaskRunID, "limit", MaxDispatchBodyBytes)
		return
	}
	if postErr != nil {
		if ctx.Err() != nil {
			return
		}
		// Network error = peer unreachable. Bench it so the next ticks skip it
		// rather than spending dispatchPostTimeout on it again.
		l.benchPeer(p.nodeID)
		log.Warn("dispatch loop: PostDispatch network error; benching peer",
			"run_id", runID,
			"task_id", req.TaskID,
			"task_run_id", req.TaskRunID,
			"peer", p.nodeID,
			"cooldown", peerBenchCooldown,
			"error", postErr,
		)
		if !quarantined {
			metrics.DispatchRejectedTotal.WithLabelValues(DispatchReasonNetworkError).Inc()
		}
		return
	}
	if !accepted {
		// The rejection's own code is the metric's reason, so backpressure
		// (no_capacity) is separable from a dispatch that was simply wrong
		// (task_not_running, wrong_worker, …).  Both were previously bucketed
		// as worker_rejected, which made a saturated pool and a stale claim
		// indistinguishable on the dashboard — and made "how much is THIS
		// workload being refused for capacity" unanswerable.
		label := rejectionLabel(reason)
		if reason == ReasonWrongWorker && strings.HasPrefix(req.WorkerNode, isolationWorkerNodePrefix) {
			// The peer refused an isolated task: it is older than the
			// isolation context or withdrew the capability. Re-probe it.
			l.forgetPeerCapability(p.nodeID)
		}
		// Only a capacity rejection is backed off.  Every other rejection says
		// this dispatch was wrong (wrong worker, claim lost, ambiguous identity),
		// and those are answered by retrying immediately — the round-robin picks
		// a different peer, or the owner's state has already moved on.
		if reason == ReasonNoCapacity {
			delay, stalled := l.noteCapacityRejection(runID, execRef, sentAt, time.Now())
			log.Warn("dispatch loop: worker had no capacity; backing task off",
				"run_id", runID,
				"task_id", req.TaskID,
				"task_run_id", req.TaskRunID,
				"peer", p.nodeID,
				"retry_in", delay,
			)
			if stalled {
				// Not a new task state: the task stays ready and dispatch keeps
				// retrying.  This only makes the lack of progress loud, because a
				// steady trickle of ordinary capacity rejections looks identical to
				// one task that has been unable to start for the whole window.
				log.Warn("dispatch loop: task has not been accepted by any worker within the progress deadline",
					"run_id", runID,
					"task_id", req.TaskID,
					"task_run_id", req.TaskRunID,
					"progress_deadline", l.cfg.ProgressDeadline,
					"reason", ReasonNoCapacity,
				)
				if !quarantined {
					metrics.DispatchStalledTotal.WithLabelValues(ReasonNoCapacity).Inc()
				}
			}
		} else {
			log.Warn("dispatch loop: worker rejected dispatch",
				"run_id", runID,
				"task_id", req.TaskID,
				"task_run_id", req.TaskRunID,
				"peer", p.nodeID,
				"reason", label,
			)
		}
		if !quarantined {
			metrics.DispatchRejectedTotal.WithLabelValues(label).Inc()
		}
		return
	}
	// Accepted: the task made progress, so its backoff and progress-deadline
	// clock both start from scratch if it ever comes back here.
	l.clearCapacityBackoff(runID, execRef)
	if !quarantined {
		metrics.DispatchSentTotal.Inc()
	}
	// In-memory mode: record the dispatch in the owner's RunState so the task
	// leaves the ready queue and becomes running (re-dispatched on lease expiry).
	if l.cfg.OwnerManager != nil {
		leaseMs := time.Now().Add(l.claimLeaseTTL()).UnixMilli()
		// RunState is keyed by instance identity for a fanned task; marking the
		// catalog task would leave the instance on the ready queue and
		// re-dispatch it every tick.
		l.cfg.OwnerManager.MarkDispatched(runID, execRef, p.nodeID, req.Attempt, leaseMs)
	}
	log.Debug("dispatch loop: task dispatched",
		"run_id", runID,
		"task_id", req.TaskID,
		"task_run_id", req.TaskRunID,
		"peer", p.nodeID,
	)
}

func (l *DispatchLoop) claimLeaseTTL() time.Duration {
	ttl := l.cfg.Deadline
	if l.cfg.WorkerLeaseTTL > 0 && l.cfg.WorkerLeaseTTL < ttl {
		return l.cfg.WorkerLeaseTTL
	}
	return ttl
}

// benchPeer marks a peer unreachable for peerBenchCooldown.  Self is never
// benched: the local node is presumed reachable, and benching it would only
// push work onto the all-benched fallback for no benefit.
func (l *DispatchLoop) benchPeer(nodeID string) {
	if nodeID == l.cfg.NodeID {
		return
	}
	l.benchMu.Lock()
	l.benchedPeers[nodeID] = time.Now().Add(peerBenchCooldown)
	l.benchMu.Unlock()
}

// healthyPeers returns peers not currently benched, dropping bench entries whose
// cooldown has lapsed so the peer is retried.  If filtering would leave no peers
// (every candidate benched), it returns the input unchanged so dispatch never
// starves on a transient cluster-wide blip.
func (l *DispatchLoop) healthyPeers(peers []peer) []peer {
	now := time.Now()
	l.benchMu.Lock()
	defer l.benchMu.Unlock()

	// Drop every expired bench entry (not just ones in `peers`), so a peer that
	// was benched and then permanently removed from cluster membership doesn't
	// leak its entry forever.  Sweeping the whole map here is what bounds it: a
	// peer that left the cluster stops appearing in `peers`, so the per-peer loop
	// below would never reach its (now-expired) entry to delete it.
	for nodeID, until := range l.benchedPeers {
		if !now.Before(until) {
			delete(l.benchedPeers, nodeID)
		}
	}

	out := make([]peer, 0, len(peers))
	for _, p := range peers {
		if _, benched := l.benchedPeers[p.nodeID]; benched {
			continue
		}
		out = append(out, p)
	}
	// Fallback: only triggers when healthyPeers is called with a peer list that
	// excludes self (e.g. in unit tests).  Via tick(), buildPeers always appends
	// self and benchPeer never benches self, so out is never empty in production
	// and this branch does not fire there.  Kept as harmless defense-in-depth.
	if len(out) == 0 {
		return peers
	}
	return out
}

// buildPeers normalises raw peer addresses (host:dqlitePort) into peer pairs
// of {nodeID = host:dqlitePort, baseURL = http://host:apiPort}.  Self is
// always appended at the end so the round-robin always has at least one target.
func (l *DispatchLoop) buildPeers(rawPeers []string) []peer {
	seen := make(map[string]struct{}, len(rawPeers)+1)
	out := make([]peer, 0, len(rawPeers)+1)

	add := func(addr string) {
		canonical := strings.TrimSpace(addr)
		if canonical == "" || strings.HasPrefix(canonical, "@") {
			return
		}
		if _, ok := seen[canonical]; ok {
			return
		}
		baseURL := l.nodeAddrToBaseURL(canonical)
		if baseURL == "" {
			return
		}
		seen[canonical] = struct{}{}
		out = append(out, peer{nodeID: canonical, baseURL: baseURL})
	}

	for _, addr := range rawPeers {
		add(addr)
	}
	// Always include self so single-node setups dispatch to themselves.
	add(l.cfg.NodeID)

	return out
}

// nodeAddrToBaseURL converts "host:dqlitePort" (the dqlite / CAESIUM_NODE_ADDRESS
// format) to "http://host:apiPort".  Returns "" on parse failure. The config's
// PeerBaseURL override takes precedence when set.
func (l *DispatchLoop) nodeAddrToBaseURL(nodeAddr string) string {
	if l.cfg.PeerBaseURL != nil {
		return l.cfg.PeerBaseURL(nodeAddr)
	}
	host, _, err := net.SplitHostPort(nodeAddr)
	if err != nil {
		host = strings.TrimSpace(nodeAddr)
	}
	if host == "" || strings.HasPrefix(host, "@") {
		return ""
	}
	scheme, port := "http", l.cfg.APIPort
	if l.cfg.InternalPort > 0 {
		scheme, port = "https", l.cfg.InternalPort
	}
	return (&url.URL{
		Scheme: scheme,
		Host:   net.JoinHostPort(host, strconv.Itoa(port)),
	}).String()
}
