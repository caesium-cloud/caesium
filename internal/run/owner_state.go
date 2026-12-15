package run

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"time"

	"github.com/caesium-cloud/caesium/internal/models"
	jobdefschema "github.com/caesium-cloud/caesium/pkg/jobdef"
	pkgtask "github.com/caesium-cloud/caesium/pkg/task"
	"github.com/google/uuid"
)

// OwnerTaskState is the per-task state the run owner holds in memory for a run
// it owns (run-owner mode).  It mirrors the subset of task_runs columns the
// owner needs to coordinate dispatch and reconstruct after a crash.
type OwnerTaskState struct {
	Status           TaskStatus `json:"status"`
	Attempt          int        `json:"attempt"`
	ClaimedBy        string     `json:"claimed_by,omitempty"`
	LeaseExpiresAtMs int64      `json:"lease_expires_at_ms,omitempty"`
	// Started distinguishes a task whose container is actually up from one that
	// is merely DISPATCHED — accepted by a peer and sitting in its worker pool
	// with nothing running yet. Both are Status running here (MarkDispatched is
	// the only transition into it), and telling them apart is what lets
	// fail_fast cancel a sibling before it starts instead of watching it start
	// after the group has already failed. See MarkStarted / SyncStartedFromRows;
	// the durable marker is the TaskRun's runtime_id.
	Started bool `json:"started,omitempty"`
	// Queue membership is derived from ready on restore. Keeping it with
	// the task avoids a second UUID index on every state and staged clone.
	inReady bool
	// v1 stores these separately. During execution the task owns its
	// remaining predecessor count and Status doubles as its outcome.
	hasOutcome bool
	// A positive sequence with no skips fits in the padding before indegree
	// for most tasks. Zero means to look in RunState.completions instead.
	completionSeq uint32
	indegree      int
}

// RunTopology is the immutable DAG shape for a run, loaded once at construction.
// Every task ID must appear as a key in Order (it is the authoritative task
// set); Adjacency/Predecessors/TriggerRule may omit tasks with no edges/rule.
type RunTopology struct {
	Adjacency    map[uuid.UUID][]uuid.UUID // task -> direct successors
	Predecessors map[uuid.UUID][]uuid.UUID // task -> direct predecessors
	TriggerRule  map[uuid.UUID]string      // task -> trigger rule ("" = all_success)
	Order        map[uuid.UUID]int         // task -> deterministic dispatch order
}

// SkippedTask records a task the owner transitioned to skipped (a DAG decision,
// never reported by a worker) along with the terminal_sequence stamped on it.
type SkippedTask struct {
	TaskID           uuid.UUID `json:"task_id"`
	TerminalSequence int64     `json:"terminal_sequence"`
	Reason           string    `json:"reason,omitempty"`
}

// CompletionResult is what ApplyCompletion returns: the sequence stamped on the
// completed task, the tasks that newly became ready to dispatch, the tasks the
// owner skipped as a consequence, and whether the run is now complete.
//
// Applied distinguishes a completion this call actually advanced from one that
// was already applied and is being replayed (see ApplyCompletion).  Callers
// decide whether to persist with Durable, never by testing TerminalSequence
// against zero.
type CompletionResult struct {
	TerminalSequence int64
	Ready            []uuid.UUID
	Skipped          []SkippedTask
	Complete         bool
	Applied          bool
}

// Durable reports whether the result carries terminal rows the owner must write:
// a sequence stamped on the completing task, or owner-decided skips.  A result
// that is not Durable must NOT be persisted — CompleteTaskOwner would stamp
// terminal_sequence = 0 on the row, and recovery reads the terminal tail with a
// strictly-greater predicate (`terminal_sequence > ?`), so a zero-stamped row is
// invisible to replay after a takeover.
func (r CompletionResult) Durable() bool {
	return r.TerminalSequence > 0 || len(r.Skipped) > 0
}

// completionRecord is the durable effect one worker completion had: the sequence
// stamped on the completing task plus every skip that completion decided.  It is
// retained per task so a repeat completion for the same task replays the same
// durable write instead of a zero-valued one.
type completionRecord struct {
	TerminalSequence int64         `json:"terminal_sequence"`
	Skipped          []SkippedTask `json:"skipped,omitempty"`
}

// RunState is the run owner's authoritative in-memory DAG state for one run.
//
// It reproduces the advancement semantics of the local executor
// (internal/job): a completion decrements each successor's outstanding
// predecessor count, and when a successor reaches zero it either becomes ready
// (its trigger rule is satisfied by the predecessor outcomes) or is skipped and
// the skip propagates downstream.  The terminal vocabulary and trigger-rule
// evaluation are shared with the local path (run.IsTerminal,
// run.SatisfiesTriggerRule) so the two cannot diverge.
//
// Branch selection (a branch task choosing which successors run) is applied by
// the caller passing the non-selected successor IDs to ApplyCompletion as
// branchSkipped; resolving branch names to task IDs is the owner integration's
// responsibility, not this engine's.
//
// RunState is not safe for concurrent use; the owner serializes mutations.
type RunState struct {
	topo  RunTopology
	tasks ownerTasks
	// A catalog outcome can survive replacement by fan-out instances.
	// Keep only outcomes that cannot be read from a current task.
	detachedOutcomes map[uuid.UUID]TaskStatus
	failures         int
	ready            []uuid.UUID
	seq              int64 // per-run terminal_sequence cursor (monotonic, dense)
	seqExhausted     bool  // a transition needed a sequence past math.MaxInt64; see SequenceExhausted
	terminalCount    int
	total            int
	// Only completions with skips, out-of-range sequences or no remaining
	// task need a separate record. Both forms replay the same durable effect.
	completions map[uuid.UUID]completionRecord
	// Size the v1 completion map by recorded deliveries. A single failure
	// can skip thousands of tasks with no delivery of their own.
	inlineCompletions int

	// Fan-out instance maps. Catalog edges stay on topo; in-group edges live
	// here and are enumerated by traverseSuccessors. Not snapshotted — recovery
	// rebuilds them from TaskRun partition columns.
	catalogOf     map[uuid.UUID]uuid.UUID   // instance TaskRun ID -> catalog Task ID
	instancesOf   map[uuid.UUID][]uuid.UUID // catalog Task ID -> instance TaskRun IDs
	inGroupAdj    map[uuid.UUID][]uuid.UUID // instance -> in-group dependents
	instanceOrder map[uuid.UUID]int
	maxParallel   map[uuid.UUID]int // catalog Task ID -> fanOut.maxParallel (0 = unlimited)
	// partitionKeys is the instance -> partition key index.  It is what makes an
	// owner-mode in-group skip reason read the same as the SQL cascade's
	// ("fan-out dependency <key> failed", internal/run/fanout.go), instead of a
	// TaskRun UUID no operator can map back to a unit of work.
	partitionKeys map[uuid.UUID]string
	// failurePolicy is the catalog Task ID -> fanOut.failurePolicy index. It
	// decides what one instance's failure does to the rest of its group, and it
	// lives only in memory, so recovery re-seeds it from the catalog.
	failurePolicy map[uuid.UUID]string
	// groupNames / groupStarted / groupObserved back the
	// caesium_fanout_group_duration_seconds observation: the owner engine is the
	// only place that knows both when a group's first instance was dispatched
	// and when its last instance reached a terminal state.
	groupNames    map[uuid.UUID]string    // catalog Task ID -> step name
	groupStarted  map[uuid.UUID]time.Time // catalog Task ID -> first instance dispatch
	groupObserved map[uuid.UUID]bool      // catalog Task ID -> duration already reported
}

// ResolvedGroup is one fan-out group that reached a fully terminal state, with
// the wall-clock duration from its first instance's dispatch.  Duration is zero
// when the start is unknown (a group whose first dispatch predates a takeover).
type ResolvedGroup struct {
	TaskID   uuid.UUID
	TaskName string
	Duration time.Duration
}

// ensureFanOutMaps lazily allocates the fan-out bookkeeping maps on first use
// so unfanned DAGs do not allocate ten empty maps per RunState/Clone/Restore.
func (rs *RunState) ensureFanOutMaps() {
	if rs.catalogOf == nil {
		rs.catalogOf = make(map[uuid.UUID]uuid.UUID)
	}
	if rs.instancesOf == nil {
		rs.instancesOf = make(map[uuid.UUID][]uuid.UUID)
	}
	if rs.inGroupAdj == nil {
		rs.inGroupAdj = make(map[uuid.UUID][]uuid.UUID)
	}
	if rs.instanceOrder == nil {
		rs.instanceOrder = make(map[uuid.UUID]int)
	}
	if rs.maxParallel == nil {
		rs.maxParallel = make(map[uuid.UUID]int)
	}
	if rs.partitionKeys == nil {
		rs.partitionKeys = make(map[uuid.UUID]string)
	}
	if rs.failurePolicy == nil {
		rs.failurePolicy = make(map[uuid.UUID]string)
	}
	if rs.groupNames == nil {
		rs.groupNames = make(map[uuid.UUID]string)
	}
	if rs.groupStarted == nil {
		rs.groupStarted = make(map[uuid.UUID]time.Time)
	}
	if rs.groupObserved == nil {
		rs.groupObserved = make(map[uuid.UUID]bool)
	}
}

// NewRunState builds a fresh RunState for a run that has not started executing:
// every task is pending with indegree equal to its predecessor count, and tasks
// with no predecessors are seeded into the ready queue.  startSeq is the
// terminal_sequence to count up from (0 for a new run; the checkpoint's
// sequence_high when seeding before replay).
func NewRunState(topo RunTopology, startSeq int64) *RunState {
	n := len(topo.Order)
	rs := &RunState{
		topo:  topo,
		tasks: newOwnerTasks(topo),
		seq:   startSeq,
		total: n,
	}
	for id, task := range rs.tasks.all {
		if task.inReady {
			rs.ready = append(rs.ready, id)
		}
	}
	if len(rs.ready) > 1 {
		slices.SortStableFunc(rs.ready, func(a, b uuid.UUID) int {
			return topo.Order[a] - topo.Order[b]
		})
	}
	return rs
}

// pushReady adds a pending task to the ready queue (idempotent), keeping the
// queue ordered by the topology's deterministic Order so dispatch is stable.
func (rs *RunState) pushReady(id uuid.UUID) {
	ts := rs.tasks.get(id)
	if ts == nil || ts.inReady || IsTerminal(ts.Status) {
		return
	}
	ts.inReady = true
	targetOrder := rs.orderOf(id)
	if n := len(rs.ready); n == 0 || targetOrder >= rs.orderOf(rs.ready[n-1]) {
		rs.ready = append(rs.ready, id)
		return
	}
	idx := sort.Search(len(rs.ready), func(i int) bool {
		return rs.orderOf(rs.ready[i]) > targetOrder
	})
	rs.ready = slices.Insert(rs.ready, idx, id)
}

func (rs *RunState) orderOf(id uuid.UUID) int {
	if n, ok := rs.instanceOrder[id]; ok {
		return n
	}
	return rs.topo.Order[id]
}

func (rs *RunState) removeReady(id uuid.UUID) {
	ts := rs.tasks.get(id)
	if ts == nil || !ts.inReady {
		return
	}
	ts.inReady = false
	for i, r := range rs.ready {
		if r == id {
			rs.ready = append(rs.ready[:i], rs.ready[i+1:]...)
			return
		}
	}
}

// markTerminal sets a task's terminal status, records its outcome, allocates and
// stamps the next terminal_sequence, removes it from the ready queue, and bumps
// the terminal count.  Returns the stamped sequence.  No-op (returns 0) if the
// task is unknown or already terminal, or if the cursor is exhausted.
func (rs *RunState) markTerminal(id uuid.UUID, status TaskStatus) int64 {
	ts := rs.tasks.get(id)
	if ts == nil || IsTerminal(ts.Status) {
		return 0
	}
	if rs.seq == math.MaxInt64 {
		// Only a corrupted row or checkpoint puts the cursor here. Wrapping to
		// math.MinInt64 would leave the result non-Durable, and the owner would
		// acknowledge a completion it never wrote.
		rs.seqExhausted = true
		return 0
	}
	rs.seq++
	rs.recordOutcome(id, ts, status)
	rs.terminalCount++
	return rs.seq
}

// ApplyCompletion records a worker-reported terminal outcome for taskID and
// advances the DAG.  branchSkipped lists the task's immediate successors that a
// branch decision excluded (nil for non-branch tasks); they are skipped and the
// skip propagates.  Remaining successors have their predecessor count
// decremented and, on reaching zero, are pushed ready or skipped per their
// trigger rule.  Returns the sequence stamped on taskID plus the newly ready and
// skipped tasks, with Applied true.
//
// A completion can be delivered more than once for the same task: a worker
// re-POSTs the identical /internal/complete envelope when the owner answers 503
// after transient dqlite contention, and by then the DAG has already advanced in
// memory even though the durable write did not land.  Such a repeat delivery
// does not advance anything (Applied false) but still returns the sequence and
// skips the first delivery decided, so the caller re-persists the *same* terminal
// rows.  Returning a zero sequence here would let the caller stamp
// terminal_sequence = 0, which recovery's `terminal_sequence > ?` replay filters
// out — the row would be invisible to a future takeover.  Ready is deliberately
// not replayed: the ready queue lives in this state and the dispatch loop polls
// it, so a re-delivery must not look like fresh work.
//
// A completion for a task this state does not know, or one made terminal by
// recovery replay (which adopts the row's stored sequence rather than stamping
// one), has no recorded effect: the result is not Durable and must not be
// persisted.
func (rs *RunState) ApplyCompletion(taskID uuid.UUID, status TaskStatus, branchSkipped []uuid.UUID) CompletionResult {
	var res CompletionResult
	ts := rs.tasks.get(taskID)
	if ts == nil || IsTerminal(ts.Status) {
		rec := rs.completion(taskID, ts)
		res.TerminalSequence = rec.TerminalSequence
		res.Skipped = append([]SkippedTask(nil), rec.Skipped...)
		res.Complete = rs.terminalCount >= rs.total
		return res
	}

	res.Applied = true
	res.TerminalSequence = rs.markTerminal(taskID, status)

	var seedBuf [4]uuid.UUID
	seeds := append(seedBuf[:0], taskID)
	if status == TaskStatusFailed && rs.groupFailsFast(taskID) {
		// fail_fast (the schema DEFAULT — pkg/jobdef validateSteps applies it
		// whenever fanOut.failurePolicy is omitted): the first instance failure
		// stops the whole group. Resolving a sibling here both removes it from
		// the ready queue (so it is never dispatched) and gives it a terminal row
		// carrying its own sequence, so a takeover does not re-dispatch it. This
		// is a superset of the `continue` cascade below, so the two are mutually
		// exclusive.
		//
		// Every sibling that has not STARTED, matching the design ("at first
		// failure, cancelling pending siblings" — docs/design/dynamic-fanout.md:324,
		// :691, :1111) and the SQL lane's failFastSkipSiblingsTx.
		//
		// "Pending" is the design's word for it, but pending is not the whole set
		// this state can still cancel, and reading it literally is what let a
		// sibling start after the group had already failed: with one worker slot
		// the owner had DISPATCHED the next instance (accepted by a peer, queued
		// behind the failing one, no container yet), so it was `running` here and
		// the pending-only filter skipped over it. Its container started seconds
		// after the failure — the exact thing fail_fast exists to prevent, and it
		// surfaced as a scheduling-dependent CI failure rather than a reliable
		// one.
		//
		// A sibling that is genuinely RUNNING is still left alone, unchanged and
		// for the original reason: Caesium cannot kill its container, so marking
		// the row skipped would claim a terminal state for live work and let the
		// worker's later completion contradict it. It runs to its own terminal
		// state, the group resolves failed on that transition, and the fan-in is
		// skipped by its trigger rule — later, but never wrong.
		//
		// Started is refreshed from the durable rows immediately before this runs
		// (OwnerManager.CompleteInstance → SyncStartedFromRows), and the worker
		// refuses to start a row whose claim this skip revoked, so the cancel and
		// the start cannot both win.
		catalogID := rs.catalogOf[taskID]
		for _, sib := range rs.instancesOf[catalogID] {
			if sib == taskID {
				continue
			}
			if !rs.cancellableBeforeStart(sib) {
				continue
			}
			seq := rs.markTerminal(sib, TaskStatusSkipped)
			res.Skipped = append(res.Skipped, SkippedTask{
				TaskID:           sib,
				TerminalSequence: seq,
				Reason:           "fan-out group failed fast",
			})
			seeds = append(seeds, sib)
		}
	} else if status == TaskStatusFailed && len(rs.inGroupAdj[taskID]) > 0 {
		// In-group skip cascade, the owner-side counterpart of
		// skipInGroupDependentsTx: a failed instance skips its *transitive*
		// dependents, not just its direct ones. Walking only one level leaves a
		// grandchild with a decremented counter and a satisfied cross-step
		// trigger rule, so it would be dispatched even though its in-group
		// prerequisite never ran. The reason names the failed instance's
		// partition key for every member of the cascade, byte-identical to the
		// SQL path's single `reason` string.
		reason := fmt.Sprintf("fan-out dependency %s failed", rs.partitionKey(taskID))
		queue := append([]uuid.UUID(nil), rs.inGroupAdj[taskID]...)
		seen := map[uuid.UUID]bool{taskID: true}
		for len(queue) > 0 {
			dep := queue[0]
			queue = queue[1:]
			if seen[dep] {
				continue
			}
			seen[dep] = true
			queue = append(queue, rs.inGroupAdj[dep]...)

			st := rs.tasks.get(dep)
			if st == nil || IsTerminal(st.Status) {
				continue
			}
			seq := rs.markTerminal(dep, TaskStatusSkipped)
			res.Skipped = append(res.Skipped, SkippedTask{
				TaskID:           dep,
				TerminalSequence: seq,
				Reason:           reason,
			})
			seeds = append(seeds, dep)
		}
	}
	for _, b := range branchSkipped {
		st := rs.tasks.get(b)
		if st == nil || IsTerminal(st.Status) {
			continue
		}
		seq := rs.markTerminal(b, TaskStatusSkipped)
		res.Skipped = append(res.Skipped, SkippedTask{
			TaskID:           b,
			TerminalSequence: seq,
			Reason:           "branch not selected",
		})
		seeds = append(seeds, b)
	}

	ready, skipped := rs.advanceSuccessors(seeds)
	res.Ready = ready
	res.Skipped = append(res.Skipped, skipped...)
	res.Complete = rs.terminalCount >= rs.total

	rs.storeCompletion(taskID, ts, completionRecord{
		TerminalSequence: res.TerminalSequence,
		Skipped:          append([]SkippedTask(nil), res.Skipped...),
	})
	return res
}

func (rs *RunState) completion(id uuid.UUID, ts *OwnerTaskState) completionRecord {
	if ts != nil && ts.completionSeq != 0 {
		return completionRecord{TerminalSequence: int64(ts.completionSeq)}
	}
	return rs.completions[id]
}

// Only worker completions carry a durable replay record. A terminal row
// applied during recovery must never gain one just because it has a sequence.
func (rs *RunState) storeCompletion(id uuid.UUID, ts *OwnerTaskState, rec completionRecord) {
	if ts != nil {
		if ts.completionSeq != 0 {
			rs.inlineCompletions--
		}
		if len(rec.Skipped) == 0 && rec.TerminalSequence > 0 && rec.TerminalSequence <= math.MaxUint32 {
			ts.completionSeq = uint32(rec.TerminalSequence)
			rs.inlineCompletions++
			delete(rs.completions, id)
			return
		}
		ts.completionSeq = 0
	}
	if rs.completions == nil {
		rs.completions = make(map[uuid.UUID]completionRecord)
	}
	rs.completions[id] = rec
}

func (rs *RunState) prependCompletionSkips(id uuid.UUID, extra []SkippedTask) {
	if rs == nil || len(extra) == 0 {
		return
	}
	ts := rs.tasks.get(id)
	rec := rs.completion(id, ts)
	rec.Skipped = append(append([]SkippedTask(nil), extra...), rec.Skipped...)
	rs.storeCompletion(id, ts, rec)
}

// advanceSuccessors performs the breadth-first DAG advancement shared by the
// success and skip paths: for each newly-terminal task, decrement each
// non-terminal successor's predecessor count, and when it reaches zero either
// push it ready (trigger rule satisfied) or skip it and enqueue the skip to
// propagate downstream.  This mirrors the local executor's propagateSkipped +
// successor-decrement loops exactly.
type unsatisfiedTriggerPolicy int

const (
	skipUnsatisfied unsatisfiedTriggerPolicy = iota
	leaveUnsatisfiedPending
)

func (rs *RunState) advanceSuccessors(seeds []uuid.UUID) (ready []uuid.UUID, skipped []SkippedTask) {
	return rs.traverseSuccessors(seeds, skipUnsatisfied, true)
}

// traverseSuccessors is the single successor-walk kernel used by live
// ApplyCompletion (skipUnsatisfied) and recovery ApplyTerminalRow
// (leaveUnsatisfiedPending). The unsatisfied-trigger policy stays a parameter
// so replay does not double-handle persisted skips.
func (rs *RunState) traverseSuccessors(seeds []uuid.UUID, policy unsatisfiedTriggerPolicy, collectReady bool) (ready []uuid.UUID, skipped []SkippedTask) {
	var queueBuf [8]uuid.UUID
	queue := append(queueBuf[:0], seeds...)
	// A fan-out group's cross-step edge belongs to the *group*, not to each
	// instance: the successor inherited one indegree unit for the whole group
	// (its catalog predecessor count), so the group must decrement it exactly
	// once, on the transition that resolves the last instance. One traversal can
	// carry several members of the same group — a failed instance plus every
	// dependent its skip cascade resolved — and each one sees a now-resolved
	// group. Without this guard each seed decrements the successor again, so it
	// reaches zero while other predecessors are still running (dispatching it
	// early) and is appended to `ready` once per seed.
	var walkedGroups map[uuid.UUID]bool
	if len(rs.catalogOf) > 0 || len(seeds) > 1 {
		walkedGroups = make(map[uuid.UUID]bool, len(seeds))
	}
	var predBuf [4]TaskStatus
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]

		successors := rs.successorIDs(current, walkedGroups)
		for _, succ := range successors {
			st := rs.tasks.get(succ)
			if st == nil || IsTerminal(st.Status) {
				continue
			}
			if st.indegree > 0 {
				st.indegree--
			}
			if st.indegree != 0 {
				continue
			}

			predStatuses := rs.appendPredecessorStatuses(predBuf[:0], succ)
			rule := rs.triggerRule(succ)
			if SatisfiesTriggerRule(rule, predStatuses) {
				rs.pushReady(succ)
				if collectReady {
					ready = append(ready, succ)
				}
				continue
			}
			if policy == leaveUnsatisfiedPending {
				continue
			}

			seq := rs.markTerminal(succ, TaskStatusSkipped)
			skipped = append(skipped, SkippedTask{
				TaskID:           succ,
				TerminalSequence: seq,
				Reason:           fmt.Sprintf("trigger rule %q not satisfied", rule),
			})
			queue = append(queue, succ)
		}
	}
	return ready, skipped
}

// ApplyTerminalRow applies a terminal task_runs row observed during recovery
// replay.  Unlike ApplyCompletion it does NOT allocate a new sequence (it adopts
// the row's stored sequence) and does NOT auto-skip unsatisfied successors —
// every skip was itself persisted as a terminal row and arrives in sequence
// order, so re-deriving skips here would double-handle them.  It sets the task's
// terminal status, advances the cursor, and pushes any successor whose trigger
// rule is now satisfied.  Returns the newly-ready successors.  Idempotent for a
// task already terminal in the restored snapshot.
func (rs *RunState) ApplyTerminalRow(taskID uuid.UUID, status TaskStatus, storedSeq int64) []uuid.UUID {
	return rs.applyTerminalRow(taskID, status, storedSeq, true)
}

// Bulk replay only consumes the final queue. It can skip constructing a
// throwaway slice of newly ready tasks for every intermediate transition.
func (rs *RunState) applyTerminalRow(taskID uuid.UUID, status TaskStatus, storedSeq int64, collectReady bool) []uuid.UUID {
	if storedSeq > rs.seq {
		rs.seq = storedSeq
	}
	ts := rs.tasks.get(taskID)
	if ts == nil {
		return nil
	}
	wasTerminal := IsTerminal(ts.Status)
	rs.recordOutcome(taskID, ts, status)
	if !wasTerminal {
		rs.terminalCount++
	} else {
		// Already counted in the snapshot; nothing new to advance.
		return nil
	}

	var seedBuf [1]uuid.UUID
	seedBuf[0] = taskID
	ready, _ := rs.traverseSuccessors(seedBuf[:], leaveUnsatisfiedPending, collectReady)
	return ready
}

// RunningTasks returns the IDs of tasks currently in the running state — used
// during recovery to identify in-flight work a dead owner had dispatched, which
// the new owner must re-dispatch.
func (rs *RunState) RunningTasks() []uuid.UUID {
	var out []uuid.UUID
	for id, ts := range rs.tasks.all {
		if ts.Status == TaskStatusRunning {
			out = append(out, id)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		return rs.orderOf(out[i]) < rs.orderOf(out[j])
	})
	return out
}

// requeueRunning moves every task left running (in-flight when the previous
// owner died, with no terminal row) back to pending and onto the ready queue
// with an incremented attempt, returning their IDs in dispatch order.  Recovery
// calls this so lost in-flight work is re-dispatched fresh.
func (rs *RunState) requeueRunning() []uuid.UUID {
	out := rs.RunningTasks()
	for _, id := range out {
		ts := rs.tasks.get(id)
		ts.Status = TaskStatusPending
		ts.Attempt++
		ts.ClaimedBy = ""
		ts.LeaseExpiresAtMs = 0
		ts.Started = false
		rs.pushReady(id)
	}
	return out
}

// MarkStarted records that a dispatched task is genuinely executing — a
// container exists for it, so cancelling it can no longer prevent it from
// running.  Idempotent; a no-op for an unknown or terminal task.
//
// Deliberately unwired in production, and the reason is the whole point of
// SyncStartedFromRows below: the owner never observes a start. MarkDispatched
// fires when a PEER accepts the push, and the worker that eventually creates
// the container reports back only when the task finishes, so there is no
// callback this would hang off. The single reader of Started
// (cancellableBeforeStart, on the fail_fast branch) syncs from the durable rows
// immediately before it reads, which is what makes the flag authoritative
// exactly when it matters. This states the transition directly, for tests and
// for any future seam that does observe one.
func (rs *RunState) MarkStarted(taskID uuid.UUID) {
	ts := rs.tasks.get(taskID)
	if ts == nil || IsTerminal(ts.Status) {
		return
	}
	ts.Started = true
}

// SyncStartedFromRows refreshes the Started flag from durable TaskRun rows.
//
// The owner never observes a start directly: MarkDispatched is called when a
// peer ACCEPTS the push, and the worker that eventually creates the container
// reports back only when the task finishes.  The row's runtime_id is the
// durable record of "a container exists" (StartTask / StartTaskClaimed write it
// with the engine's atom id, and only after Create returned), so it is the
// marker both lanes agree on — deliberately not started_at, which
// ClaimTaskForDispatch stamps at CLAIM time and which therefore cannot tell a
// queued task from a running one on the owner-push path.
//
// Callers sync immediately before a decision that depends on the distinction
// (fail_fast cancellation), so the flag is authoritative exactly when it is
// read rather than continuously.  Rows are matched by instance identity first,
// falling back to the catalog task id for an unfanned step, mirroring how this
// state keys its nodes.
func (rs *RunState) SyncStartedFromRows(rows []models.TaskRun) {
	if rs == nil {
		return
	}
	for i := range rows {
		row := &rows[i]
		id := row.TaskID
		if rs.tasks.has(row.ID) {
			id = row.ID
		}
		ts := rs.tasks.get(id)
		if ts == nil || IsTerminal(ts.Status) {
			continue
		}
		ts.Started = taskRunStarted(row)
	}
}

// cancellableBeforeStart reports whether a task can still be resolved terminal
// without stranding live work: it is pending, or it was dispatched and its
// worker has not created a container yet.
func (rs *RunState) cancellableBeforeStart(id uuid.UUID) bool {
	ts := rs.tasks.get(id)
	if ts == nil {
		return false
	}
	if ts.Status == TaskStatusPending {
		return true
	}
	return ts.Status == TaskStatusRunning && !ts.Started
}

// MarkDispatched records that a ready task was pushed to a worker: it leaves the
// ready queue and becomes running with the given claim metadata.
func (rs *RunState) MarkDispatched(taskID uuid.UUID, claimedBy string, attempt int, leaseExpiresAtMs int64) {
	ts := rs.tasks.get(taskID)
	if ts == nil || IsTerminal(ts.Status) {
		return
	}
	ts.Status = TaskStatusRunning
	ts.ClaimedBy = claimedBy
	ts.Attempt = attempt
	ts.LeaseExpiresAtMs = leaseExpiresAtMs
	// Dispatched is not started: the peer accepted the push and claimed the row,
	// but its worker pool may not have created a container yet. A re-dispatch
	// after a takeover must not inherit the previous attempt's Started.
	ts.Started = false
	rs.removeReady(taskID)
	// A group's clock starts at its first instance's dispatch (the design's
	// "first instance start to group resolve"); TakeResolvedGroups closes it.
	if cat, ok := rs.catalogOf[taskID]; ok {
		if rs.groupStarted == nil {
			rs.groupStarted = make(map[uuid.UUID]time.Time)
		}
		if _, started := rs.groupStarted[cat]; !started {
			rs.groupStarted[cat] = time.Now()
		}
	}
}

// TakeResolvedGroups returns every fan-out group that has become fully terminal
// and has not been reported before, in deterministic dispatch order.  It is the
// owner engine's observation point for caesium_fanout_group_duration_seconds:
// the caller records the duration and this state never reports that group again.
func (rs *RunState) TakeResolvedGroups() []ResolvedGroup {
	if rs == nil || len(rs.instancesOf) == 0 {
		return nil
	}
	var out []ResolvedGroup
	for catalogID := range rs.instancesOf {
		if rs.groupObserved[catalogID] || !rs.groupResolved(catalogID) {
			continue
		}
		if rs.groupObserved == nil {
			rs.groupObserved = make(map[uuid.UUID]bool)
		}
		rs.groupObserved[catalogID] = true
		var d time.Duration
		if start, ok := rs.groupStarted[catalogID]; ok && !start.IsZero() {
			d = time.Since(start)
		}
		out = append(out, ResolvedGroup{
			TaskID:   catalogID,
			TaskName: rs.groupNames[catalogID],
			Duration: d,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		return rs.topo.Order[out[i].TaskID] < rs.topo.Order[out[j].TaskID]
	})
	return out
}

// ReadyTasks returns a copy of the current ready queue in dispatch order,
// applying per-group fanOut.maxParallel so in-flight instances never exceed
// the cap.
func (rs *RunState) ReadyTasks() []uuid.UUID {
	if len(rs.maxParallel) == 0 {
		out := make([]uuid.UUID, len(rs.ready))
		copy(out, rs.ready)
		return out
	}
	inFlight := make(map[uuid.UUID]int, len(rs.maxParallel))
	for id, ts := range rs.tasks.all {
		if ts != nil && ts.Status == TaskStatusRunning {
			cat := id
			if c, ok := rs.catalogOf[id]; ok {
				cat = c
			}
			if rs.maxParallel[cat] > 0 {
				inFlight[cat]++
			}
		}
	}
	out := make([]uuid.UUID, 0, len(rs.ready))
	for _, id := range rs.ready {
		cat := id
		if c, ok := rs.catalogOf[id]; ok {
			cat = c
		}
		if capn := rs.maxParallel[cat]; capn > 0 {
			if inFlight[cat] >= capn {
				continue
			}
			inFlight[cat]++
		}
		out = append(out, id)
	}
	return out
}

// SetGroupFailurePolicy records a fanned step's fanOut.failurePolicy.  The
// owner learns it from the catalog (at expansion and again on recovery), never
// from the checkpoint: two copies of one config can disagree after a partial
// write, and the catalog row is authoritative.
func (rs *RunState) SetGroupFailurePolicy(catalogID uuid.UUID, policy string) {
	if rs == nil || catalogID == uuid.Nil {
		return
	}
	if rs.failurePolicy == nil {
		rs.failurePolicy = make(map[uuid.UUID]string)
	}
	rs.failurePolicy[catalogID] = normalizeFanOutFailurePolicy(policy)
}

// normalizeFanOutFailurePolicy resolves an unset policy to fail_fast, matching
// pkg/jobdef validateSteps, which stamps that default onto the stored config.
// Both lanes must normalize identically or a job that omits the key behaves one
// way locally and another under the run owner.
func normalizeFanOutFailurePolicy(policy string) string {
	if policy == jobdefschema.FanOutFailureContinue {
		return jobdefschema.FanOutFailureContinue
	}
	return jobdefschema.FanOutFailureFailFast
}

// groupFailsFast reports whether a failed instance must stop its whole group.
// False for anything that is not a fan-out instance, so unfanned tasks are
// completely unaffected.
func (rs *RunState) groupFailsFast(id uuid.UUID) bool {
	catalogID, isInstance := rs.catalogOf[id]
	if !isInstance {
		return false
	}
	return normalizeFanOutFailurePolicy(rs.failurePolicy[catalogID]) == jobdefschema.FanOutFailureFailFast
}

// CatalogTaskID maps a ready/running identity back to its catalog task.  ok is
// false when the identity *is* a catalog task (an unfanned step), which is how
// callers tell an instance from a plain task without reaching into the state.
func (rs *RunState) CatalogTaskID(id uuid.UUID) (uuid.UUID, bool) {
	catalogID, ok := rs.catalogOf[id]
	return catalogID, ok
}

// CompletionIdentity resolves the key THIS state stores for a completion that
// names both a catalog task and the row that executed it.
//
// The two sides of the wire disagree about identity on purpose, and this is the
// single place that reconciles them:
//
//   - Dispatch is precise. ReadyForDispatch sets DispatchableTask.TaskRunID only
//     for a real instance and leaves it uuid.Nil for an unfanned step, because
//     that is exactly how this state is keyed — ExpandTask deletes the template
//     node and inserts one node per TaskRunID, and everything else stays keyed by
//     its catalog task id.
//   - Completion is not. ownerSink.send stamps req.TaskRunID = taskRun.ID for
//     every route and every task (internal/worker/completion_sink.go), which is
//     right for the SQL fallback — loadTaskRunByIDOrUnique takes a primary key or
//     a catalog id interchangeably — and is what makes a fanned sibling's
//     completion unambiguous.
//
// Preferring TaskRunID unconditionally therefore looked an unfanned task's
// primary key up in a map keyed by its catalog id, missed, and ApplyCompletion
// reported Applied=false with sequence 0: nothing persisted, no successor
// released, and the run hung until its harness timed out. Every job has an
// unfanned task, so that stalled the entire owner in-memory lane.
//
// Asking the state rather than trusting either side keeps both properties: a
// fanned instance still resolves to its own row (falling back to the catalog id
// there would resolve an arbitrary sibling), and an unfanned task resolves to
// the catalog id this state actually stored. The completions map is consulted
// too so a RE-DELIVERED completion lands on the same key the first delivery
// stamped and replays its sequence instead of starting a second one.
func (rs *RunState) CompletionIdentity(taskID, taskRunID uuid.UUID) uuid.UUID {
	if rs == nil || taskRunID == uuid.Nil || taskRunID == taskID {
		return taskID
	}
	if rs.knows(taskRunID) {
		return taskRunID
	}
	if rs.knows(taskID) {
		return taskID
	}
	// Neither is a node here (a run this owner does not really track). Name the
	// row rather than the catalog task: a catalog id is ambiguous for a fanned
	// group, and the caller's Applied=false path is what handles it.
	return taskRunID
}

// knows reports whether an identity is one this state has a node or a recorded
// completion for.
func (rs *RunState) knows(id uuid.UUID) bool {
	if rs.tasks.has(id) {
		return true
	}
	_, ok := rs.completions[id]
	return ok
}

// TaskState returns a copy of a task's current state, or false if unknown.
func (rs *RunState) TaskState(id uuid.UUID) (OwnerTaskState, bool) {
	ts := rs.tasks.get(id)
	if ts == nil {
		return OwnerTaskState{}, false
	}
	return *ts, true
}

// IsComplete reports whether every task in the run has reached a terminal state.
func (rs *RunState) IsComplete() bool { return rs.terminalCount >= rs.total }

// HasFailures reports whether any task reached the failed terminal state — used
// to decide the run's final status when the DAG completes.
func (rs *RunState) HasFailures() bool {
	return rs.failures > 0
}

func (rs *RunState) detachOutcome(id uuid.UUID, status TaskStatus) {
	if rs.detachedOutcomes == nil {
		rs.detachedOutcomes = make(map[uuid.UUID]TaskStatus)
	}
	rs.detachedOutcomes[id] = status
}

// Replaying a later row may replace an earlier failure. Count the current
// outcomes so the owner can check HasFailures without scanning the whole DAG.
func (rs *RunState) recordOutcome(id uuid.UUID, ts *OwnerTaskState, status TaskStatus) {
	previous := ts.Status
	if !ts.hasOutcome {
		previous = rs.detachedOutcomes[id]
		delete(rs.detachedOutcomes, id)
	}
	if previous == TaskStatusFailed {
		rs.failures--
	}
	if status == TaskStatusFailed {
		rs.failures++
	}
	ts.Status = status
	ts.hasOutcome = true
	ts.ClaimedBy = ""
	ts.LeaseExpiresAtMs = 0
	rs.removeReady(id)
}

// Sequence returns the current terminal_sequence cursor (the highest stamped).
func (rs *RunState) Sequence() int64 { return rs.seq }

// SequenceExhausted reports whether a transition on this state needed a
// terminal_sequence past math.MaxInt64 and was left unapplied.  The caller must
// fail the completion: nothing it staged can be persisted or published.
func (rs *RunState) SequenceExhausted() bool { return rs.seqExhausted }

// ExpandTask replaces the single catalog-keyed entry for taskID with N
// instance-keyed entries (TaskRun IDs), raising total in the same critical
// section. Unfanned runs never call this.
func (rs *RunState) ExpandTask(taskID uuid.UUID, instances []ExpandedInstance) {
	if rs == nil || len(instances) == 0 {
		return
	}
	rs.ensureFanOutMaps()
	rs.removeReady(taskID)
	wasTerminal := false
	if ts := rs.tasks.get(taskID); ts != nil {
		wasTerminal = IsTerminal(ts.Status)
		if ts.completionSeq != 0 {
			// Duplicate delivery still uses the old catalog identity.
			rs.storeCompletion(taskID, nil, rs.completion(taskID, ts))
			rs.inlineCompletions--
		}
		if ts.hasOutcome {
			rs.detachOutcome(taskID, ts.Status)
		}
	}
	tasks := rs.tasks.mutable()
	delete(tasks, taskID)
	if rs.total > 0 {
		rs.total--
	}
	if wasTerminal && rs.terminalCount > 0 {
		rs.terminalCount--
	}
	catalogOrder := rs.topo.Order[taskID]
	ids := make([]uuid.UUID, 0, len(instances))
	slab := make([]OwnerTaskState, len(instances))
	slabIdx := 0
	for _, inst := range instances {
		id := inst.TaskRunID
		if id == uuid.Nil {
			continue
		}
		slab[slabIdx] = OwnerTaskState{Status: TaskStatusPending, Attempt: 1, indegree: inst.OutstandingPredecessors}
		tasks[id] = &slab[slabIdx]
		slabIdx++
		rs.catalogOf[id] = taskID
		rs.instanceOrder[id] = catalogOrder*10000 + inst.PartitionIndex
		rs.partitionKeys[id] = inst.Partition.Key
		rs.total++
		ids = append(ids, id)
		if inst.OutstandingPredecessors == 0 {
			rs.pushReady(id)
		}
	}
	rs.instancesOf[taskID] = ids
}

// rebaseExpansionOutstanding re-derives each instance's cross-step predecessor
// count from THIS state's catalog node rather than from the planner's copy of
// the persisted template row, and rewrites the payload so the durable rows carry
// the same number.
//
// PlanFanOutExpansion seeds every instance with the template TaskRun's
// outstanding_predecessors plus its in-group indegree (internal/run/fanout.go).
// That column is authoritative on the SQL lane, which decrements it on every
// predecessor completion before expansion copies it. It is NOT authoritative
// here: CompleteTaskOwner persists terminal rows and deliberately leaves
// outstanding_predecessors stale (internal/dispatch/dispatch.go trusts the
// owner's readiness decision for exactly that reason).
//
// So for a fanned step with more than one cross-step predecessor, a predecessor
// that is not fanOut.from and completes FIRST was counted twice: the owner
// decremented the catalog node in memory, then expansion deleted that node and
// installed instances carrying the untouched original count. The producer's own
// completion decremented each instance once, leaving every partition one short
// of ready with nothing left to decrement — the whole group stayed pending and
// the run stalled.
//
// The catalog node's REMAINING indegree is the count that is right in either
// order, so it becomes the base and each partition's in-group indegree is added
// back on top of it. Dependents is the same edge set ValidatePartitionGraph
// counted into Indegree, so the in-group half is unchanged. RehydrateInGroupEdges
// already rebases from the in-memory catalog node this way on recovery; this
// makes the live path agree with it.
func (rs *RunState) rebaseExpansionOutstanding(g *ExpandedGroup) {
	if rs == nil || g == nil || len(g.Instances) == 0 {
		return
	}
	// Only when this state actually holds the catalog node the group replaces.
	// For a group whose task this state never tracked, indegree would read 0 and
	// every instance would be dispatched immediately; the planner's counts stand.
	catalog := rs.tasks.get(g.TaskID)
	if catalog == nil {
		return
	}
	base := catalog.indegree
	inGroup := make(map[string]int, len(g.Instances))
	for _, deps := range g.Dependents {
		for _, key := range deps {
			inGroup[key]++
		}
	}
	for i := range g.Instances {
		g.Instances[i].OutstandingPredecessors = base + inGroup[g.Instances[i].Partition.Key]
	}
}

// ApplyExpansion materializes fanned successor groups and in-group adjacency.
//
// It rewrites each instance's OutstandingPredecessors in place before
// materializing it (see rebaseExpansionOutstanding), so the caller's payload —
// which CompleteTaskOwner persists — carries the same counts this state applies.
func (rs *RunState) ApplyExpansion(exp *FanOutExpansion) []SkippedTask {
	if rs == nil || exp == nil {
		return nil
	}
	if len(exp.Groups) > 0 {
		rs.ensureFanOutMaps()
	}
	var skipped []SkippedTask
	for gi := range exp.Groups {
		g := &exp.Groups[gi]
		if g.MaxParallel > 0 {
			rs.maxParallel[g.TaskID] = g.MaxParallel
		}
		if g.TaskName != "" {
			rs.groupNames[g.TaskID] = g.TaskName
		}
		if g.Skipped {
			if ts := rs.tasks.get(g.TaskID); ts != nil && !IsTerminal(ts.Status) {
				seq := rs.markTerminal(g.TaskID, TaskStatusSkipped)
				skipped = append(skipped, SkippedTask{
					TaskID:           g.TaskID,
					TerminalSequence: seq,
					Reason:           "fan-out produced no partitions",
				})
				ready, more := rs.advanceSuccessors([]uuid.UUID{g.TaskID})
				_ = ready
				skipped = append(skipped, more...)
			}
			continue
		}
		if len(g.Instances) == 0 {
			continue
		}
		rs.rebaseExpansionOutstanding(g)
		rs.ExpandTask(g.TaskID, g.Instances)
		keyToID := make(map[string]uuid.UUID, len(g.Instances))
		for _, inst := range g.Instances {
			keyToID[inst.Partition.Key] = inst.TaskRunID
		}
		for fromKey, deps := range g.Dependents {
			fromID := keyToID[fromKey]
			if fromID == uuid.Nil {
				continue
			}
			for _, toKey := range deps {
				toID := keyToID[toKey]
				if toID == uuid.Nil {
					continue
				}
				rs.inGroupAdj[fromID] = append(rs.inGroupAdj[fromID], toID)
			}
		}
	}
	return skipped
}

// successorIDs enumerates the edges leaving `current`: the catalog (step-level)
// successors when `current` is an unfanned task or the transition that resolved
// its whole group, plus its instance-level in-group dependents.  walkedGroups
// (may be nil) records which catalog groups this traversal has already walked,
// so a group contributes its cross-step decrement exactly once.
func (rs *RunState) successorIDs(current uuid.UUID, walkedGroups map[uuid.UUID]bool) []uuid.UUID {
	if len(rs.catalogOf) == 0 && len(rs.instancesOf) == 0 && len(rs.inGroupAdj) == 0 {
		if walkedGroups != nil {
			if walkedGroups[current] {
				return nil
			}
			walkedGroups[current] = true
		}
		return rs.topo.Adjacency[current]
	}
	var out []uuid.UUID
	catalogID, isInstance := rs.catalogOf[current]
	if !isInstance {
		catalogID = current
	}
	walkCatalog := !isInstance
	if isInstance && rs.groupResolved(catalogID) {
		walkCatalog = true
	}
	if walkCatalog && walkedGroups != nil {
		if walkedGroups[catalogID] {
			walkCatalog = false
		} else {
			walkedGroups[catalogID] = true
		}
	}
	if walkCatalog {
		for _, succ := range rs.topo.Adjacency[catalogID] {
			if insts := rs.instancesOf[succ]; len(insts) > 0 {
				out = append(out, insts...)
			} else {
				out = append(out, succ)
			}
		}
	}
	out = append(out, rs.inGroupAdj[current]...)
	return out
}

func (rs *RunState) groupResolved(catalogID uuid.UUID) bool {
	insts := rs.instancesOf[catalogID]
	if len(insts) == 0 {
		ts := rs.tasks.get(catalogID)
		return ts != nil && IsTerminal(ts.Status)
	}
	for _, id := range insts {
		ts := rs.tasks.get(id)
		if ts == nil || !IsTerminal(ts.Status) {
			return false
		}
	}
	return true
}

func (rs *RunState) appendPredecessorStatuses(dst []TaskStatus, id uuid.UUID) []TaskStatus {
	catalogID := id
	if c, ok := rs.catalogOf[id]; ok {
		catalogID = c
	}
	preds := rs.topo.Predecessors[catalogID]
	out := dst
	if cap(out)-len(out) < len(preds) {
		out = make([]TaskStatus, len(dst), len(dst)+len(preds))
		copy(out, dst)
	}
	for _, p := range preds {
		if insts := rs.instancesOf[p]; len(insts) > 0 {
			out = append(out, groupStatusFromCount(len(insts), func(i int) TaskStatus {
				if ts := rs.tasks.get(insts[i]); ts != nil {
					return ts.Status
				}
				return TaskStatusPending
			}))
			continue
		}
		if st, ok := rs.detachedOutcomes[p]; ok {
			out = append(out, st)
			continue
		}
		if ts := rs.tasks.get(p); ts != nil {
			out = append(out, ts.Status)
		}
	}
	return out
}

func (rs *RunState) triggerRule(id uuid.UUID) string {
	catalogID := id
	if c, ok := rs.catalogOf[id]; ok {
		catalogID = c
	}
	return rs.topo.TriggerRule[catalogID]
}

// partitionKey resolves an instance's partition key — the operator-facing name
// for a unit of work.  Falls back to the TaskRun UUID only for an identity this
// state has no expansion for (an unfanned task), which no fan-out message uses.
func (rs *RunState) partitionKey(id uuid.UUID) string {
	if key, ok := rs.partitionKeys[id]; ok && key != "" {
		return key
	}
	return id.String()
}

// RehydrateInGroupEdges rebuilds fan-out maps from durable instance rows.
// Called on recovery after Restore, before replaying the terminal tail.
//
// catalog is the run's catalog Task rows; they carry the FanOutConfig that
// fanOut.maxParallel is re-seeded from (the cap lives only in memory, so
// without this a takeover silently drops it for the rest of the run) and the
// step names the group-duration metric is labelled with.  It may be nil, in
// which case only the edges and partition keys are rebuilt.
func (rs *RunState) RehydrateInGroupEdges(rows []models.TaskRun, catalog []models.Task) error {
	if rs == nil || len(rows) == 0 {
		return nil
	}
	// Validate every dependency list that reconstruction consumes before touching
	// any state, including scheduling metadata. A failed adoption is atomic.
	dependencies := make(map[uuid.UUID][]string, len(rows))
	for i := range rows {
		row := &rows[i]
		if row.PartitionCount == 0 && row.PartitionValue == "" {
			continue
		}
		var deps []string
		if len(row.PartitionDependsOn) > 0 {
			if err := json.Unmarshal(row.PartitionDependsOn, &deps); err != nil {
				return fmt.Errorf("run: decode partition dependencies for task run %s: %w", row.ID, err)
			}
		}
		dependencies[row.ID] = deps
	}
	if rs.catalogOf == nil {
		rs.catalogOf = make(map[uuid.UUID]uuid.UUID)
	}
	if rs.instancesOf == nil {
		rs.instancesOf = make(map[uuid.UUID][]uuid.UUID)
	}
	if rs.inGroupAdj == nil {
		rs.inGroupAdj = make(map[uuid.UUID][]uuid.UUID)
	}
	if rs.instanceOrder == nil {
		rs.instanceOrder = make(map[uuid.UUID]int)
	}
	if rs.maxParallel == nil {
		rs.maxParallel = make(map[uuid.UUID]int)
	}
	if rs.partitionKeys == nil {
		rs.partitionKeys = make(map[uuid.UUID]string)
	}
	if rs.failurePolicy == nil {
		rs.failurePolicy = make(map[uuid.UUID]string)
	}
	if rs.groupNames == nil {
		rs.groupNames = make(map[uuid.UUID]string)
	}
	if rs.groupStarted == nil {
		rs.groupStarted = make(map[uuid.UUID]time.Time)
	}
	if rs.groupObserved == nil {
		rs.groupObserved = make(map[uuid.UUID]bool)
	}

	// Re-seed the scheduling metadata the checkpoint deliberately does not carry:
	// the catalog rows are authoritative for fanOut, so there is only ever one
	// copy of it.
	catalogMaxParallel := make(map[uuid.UUID]int, len(catalog))
	catalogFailurePolicy := make(map[uuid.UUID]string, len(catalog))
	for i := range catalog {
		task := &catalog[i]
		if task.Name != "" {
			rs.groupNames[task.ID] = task.Name
		}
		fo, err := decodeFanOutConfig(task.FanOutConfig)
		if err != nil || fo == nil {
			continue
		}
		catalogFailurePolicy[task.ID] = fo.FailurePolicy
		if fo.MaxParallel <= 0 {
			continue
		}
		catalogMaxParallel[task.ID] = fo.MaxParallel
	}

	grouped := make(map[uuid.UUID][]models.TaskRun)
	for i := range rows {
		row := rows[i]
		if row.PartitionCount == 0 && row.PartitionValue == "" {
			continue
		}
		grouped[row.TaskID] = append(grouped[row.TaskID], row)
	}
	for catalogID, insts := range grouped {
		if len(insts) == 0 {
			continue
		}
		if n := catalogMaxParallel[catalogID]; n > 0 {
			rs.maxParallel[catalogID] = n
		}
		if policy, ok := catalogFailurePolicy[catalogID]; ok {
			rs.SetGroupFailurePolicy(catalogID, policy)
		}
		if task := rs.tasks.get(catalogID); task != nil {
			expanded := make([]ExpandedInstance, 0, len(insts))
			base := task.indegree
			for _, row := range insts {
				deps := dependencies[row.ID]
				indegree := max(len(deps), 0)
				expanded = append(expanded, ExpandedInstance{
					TaskRunID:               row.ID,
					TaskID:                  catalogID,
					PartitionIndex:          row.PartitionIndex,
					Partition:               pkgtask.Partition{Key: row.PartitionValue, Fingerprint: row.PartitionFingerprint, DependsOn: deps},
					OutstandingPredecessors: base + indegree,
				})
			}
			rs.ExpandTask(catalogID, expanded)
			keyToID := make(map[string]uuid.UUID, len(insts))
			for _, row := range insts {
				keyToID[row.PartitionValue] = row.ID
			}
			for _, row := range insts {
				deps := dependencies[row.ID]
				for _, d := range deps {
					if from := keyToID[d]; from != uuid.Nil {
						rs.inGroupAdj[from] = append(rs.inGroupAdj[from], row.ID)
					}
				}
			}
			continue
		}
		ids := make([]uuid.UUID, 0, len(insts))
		keyToID := make(map[string]uuid.UUID, len(insts))
		for _, row := range insts {
			ids = append(ids, row.ID)
			keyToID[row.PartitionValue] = row.ID
			rs.catalogOf[row.ID] = catalogID
			rs.instanceOrder[row.ID] = rs.topo.Order[catalogID]*10000 + row.PartitionIndex
			rs.partitionKeys[row.ID] = row.PartitionValue
		}
		rs.instancesOf[catalogID] = ids
		for _, row := range insts {
			deps := dependencies[row.ID]
			for _, d := range deps {
				from := keyToID[d]
				if from != uuid.Nil {
					rs.inGroupAdj[from] = append(rs.inGroupAdj[from], row.ID)
				}
			}
		}
	}
	return nil
}

const runStateSnapshotVersion = 1

var errUnknownCheckpointVersion = fmt.Errorf("run state: unknown or missing checkpoint version")

// runStateSnapshot is the JSON-serializable form of a RunState's mutable state,
// persisted in a run_checkpoints row.  Topology is NOT serialized — it is
// reloaded from the catalog on recovery (constant for the run's lifetime).
type runStateSnapshot = checkpointState[uuid.UUID, int, TaskStatus, completionRecord]

// Decode into owned UUID maps. The synchronous encoder can borrow pointers
// to existing values, avoiding reflective copies for each sorted map entry.
type checkpointView = checkpointState[string, *int, *TaskStatus, *completionRecord]

type checkpointState[K comparable, Degree, Outcome, Record any] struct {
	Version       int                   `json:"version"`
	Tasks         map[K]*OwnerTaskState `json:"tasks"`
	Indegree      map[K]Degree          `json:"indegree"`
	Outcomes      map[K]Outcome         `json:"outcomes"`
	Ready         []uuid.UUID           `json:"ready"`
	Sequence      int64                 `json:"sequence"`
	TerminalCount int                   `json:"terminal_count"`
	Total         int                   `json:"total"`
	Completions   map[K]Record          `json:"completions,omitempty"`
}

// Snapshot serializes the mutable run state to a checkpoint blob (JSON in v1).
// Project the per-task fields back into the separate v1 maps, formatting each
// UUID once without building another UUID-to-string index.
func (rs *RunState) Snapshot() ([]byte, error) {
	snap := checkpointView{
		Version:       runStateSnapshotVersion,
		Tasks:         make(map[string]*OwnerTaskState, rs.tasks.count()),
		Indegree:      make(map[string]*int, rs.tasks.count()),
		Outcomes:      make(map[string]*TaskStatus, min(rs.terminalCount, rs.tasks.count())),
		Ready:         rs.ready,
		Sequence:      rs.seq,
		TerminalCount: rs.terminalCount,
		Total:         rs.total,
	}
	records := rs.inlineCompletions + len(rs.completions)
	if records > 0 {
		snap.Completions = make(map[string]*completionRecord, records)
	}
	// Give the borrowed pointers one backing array through Marshal.
	completions := make([]completionRecord, 0, records)
	addCompletion := func(key string, rec completionRecord) {
		completions = append(completions, rec)
		snap.Completions[key] = &completions[len(completions)-1]
	}
	for id, ts := range rs.tasks.all {
		key := id.String()
		snap.Tasks[key] = ts
		if ts != nil {
			snap.Indegree[key] = &ts.indegree
			if ts.hasOutcome {
				snap.Outcomes[key] = &ts.Status
			}
		}
		if ts != nil && ts.completionSeq != 0 {
			addCompletion(key, completionRecord{TerminalSequence: int64(ts.completionSeq)})
		} else if rec, ok := rs.completions[id]; ok {
			addCompletion(key, rec)
		}
	}
	for id, status := range rs.detachedOutcomes {
		snap.Outcomes[id.String()] = &status
	}
	// A completion may outlive its catalog node after expansion.
	if len(snap.Completions) != records {
		for id, rec := range rs.completions {
			if !rs.tasks.has(id) {
				addCompletion(id.String(), rec)
			}
		}
	}
	return json.Marshal(snap)
}

// parseRunStateSnapshot decodes and version-checks a checkpoint blob.  It is the
// single acceptance test for a checkpoint: Restore and ValidateCheckpointBlob
// both go through it, so "the validator said yes" and "Restore succeeded" can
// never disagree.
func parseRunStateSnapshot(blob []byte, catalogSize int) (*runStateSnapshot, error) {
	var snap runStateSnapshot
	// A normal checkpoint has a task and an indegree per catalog entry.
	// Bound the hint by the bytes available for UUID keys. Fan-out or a
	// changed catalog may put a different number of tasks in the blob.
	if n := min(catalogSize, len(blob)/36); n > 0 {
		snap.Tasks = make(map[uuid.UUID]*OwnerTaskState, n)
		snap.Indegree = make(map[uuid.UUID]int, n)
	}
	if err := json.Unmarshal(blob, &snap); err != nil {
		// Check whether a version mismatch caused a schema unmarshal failure so
		// callers still receive errUnknownCheckpointVersion for foreign versions.
		var probe struct {
			Version int `json:"version"`
		}
		if probeErr := json.Unmarshal(blob, &probe); probeErr == nil && probe.Version != runStateSnapshotVersion {
			return nil, fmt.Errorf("%w: got %d", errUnknownCheckpointVersion, probe.Version)
		}
		return nil, fmt.Errorf("run state: unmarshal checkpoint: %w", err)
	}
	if snap.Version != runStateSnapshotVersion {
		return nil, fmt.Errorf("%w: got %d", errUnknownCheckpointVersion, snap.Version)
	}
	return &snap, nil
}

// ValidateCheckpointBlob reports whether Restore would accept blob.
//
// A recovering owner must decide this BEFORE it queries the terminal tail.  The
// tail query is filtered by the checkpoint's sequence_high, so if the checkpoint
// is then rejected and recovery falls back to a from-scratch replay with a
// replay start of zero, the rows in hand are still only the post-checkpoint
// tail: every terminal transition at or below sequence_high is silently lost,
// and the run resurrects work it already finished.  Validating first lets the
// caller drop the sequence filter in the same breath it drops the checkpoint.
func ValidateCheckpointBlob(blob []byte) error {
	_, err := parseRunStateSnapshot(blob, 0)
	return err
}

// Restore rebuilds a RunState from a checkpoint blob produced by Snapshot,
// rehydrating the immutable topology from topo (reloaded from the catalog).
func Restore(topo RunTopology, blob []byte) (*RunState, error) {
	snap, err := parseRunStateSnapshot(blob, len(topo.Order))
	if err != nil {
		return nil, err
	}
	rs := &RunState{
		topo:          topo,
		tasks:         ownerTasks{byID: snap.Tasks},
		ready:         snap.Ready,
		seq:           snap.Sequence,
		terminalCount: snap.TerminalCount,
		total:         snap.Total,
		completions:   snap.Completions,
	}
	// Reuse the decoded map for exceptions and release it entirely when
	// all records fit on their tasks.
	for id, rec := range rs.completions {
		rs.storeCompletion(id, rs.tasks.get(id), rec)
	}
	if len(rs.completions) == 0 {
		rs.completions = nil
	}
	for id, count := range snap.Indegree {
		if ts := rs.tasks.get(id); ts != nil {
			ts.indegree = count
		}
	}
	for id, status := range snap.Outcomes {
		if status == TaskStatusFailed {
			rs.failures++
		}
		if ts := rs.tasks.get(id); ts != nil && ts.Status == status && IsTerminal(status) {
			ts.hasOutcome = true
		} else {
			rs.detachOutcome(id, status)
		}
	}
	for _, id := range rs.ready {
		if ts := rs.tasks.get(id); ts != nil {
			ts.inReady = true
		}
	}
	return rs, nil
}

// Clone returns a deep copy of the mutable state: every map, every slice, and
// every *OwnerTaskState is duplicated, so a mutation applied to the copy is
// invisible to the original.  The topology is shared by reference — it is
// immutable for the run's lifetime.
//
// It exists for one reason: the owner must not PUBLISH a DAG transition that
// its durable write then fails to commit.  CompleteInstance used to apply
// ApplyExpansion + ApplyCompletion straight to the authoritative state and only
// then call CompleteTaskOwner.  When that transaction failed, the producer was
// already terminal in memory, so the worker's redelivery took the
// already-terminal branch, skipped expansion re-planning, and re-persisted the
// completion WITHOUT the expansion — while the owner's ready queue held instance
// ids that exist in no row.  Those dispatch forever against a missing row.
// Staging in a clone and swapping it in only after the commit makes the two
// converge: either both the rows and the state advanced, or neither did.
func (rs *RunState) Clone() *RunState {
	if rs == nil {
		return nil
	}
	out := &RunState{
		topo:              rs.topo,
		tasks:             rs.tasks.clone(),
		failures:          rs.failures,
		inlineCompletions: rs.inlineCompletions,
		detachedOutcomes:  maps.Clone(rs.detachedOutcomes),
		ready:             append([]uuid.UUID(nil), rs.ready...),
		seq:               rs.seq,
		seqExhausted:      rs.seqExhausted,
		terminalCount:     rs.terminalCount,
		total:             rs.total,
	}
	if len(rs.completions) > 0 {
		out.completions = make(map[uuid.UUID]completionRecord, len(rs.completions))
		for id, rec := range rs.completions {
			out.completions[id] = completionRecord{
				TerminalSequence: rec.TerminalSequence,
				Skipped:          append([]SkippedTask(nil), rec.Skipped...),
			}
		}
	}
	if len(rs.catalogOf) > 0 {
		out.catalogOf = make(map[uuid.UUID]uuid.UUID, len(rs.catalogOf))
		maps.Copy(out.catalogOf, rs.catalogOf)
	}
	// instancesOf / inGroupAdj are appended to, so the slices must be copied and
	// not merely re-headered: append into a shared backing array would write
	// through to the original.
	if len(rs.instancesOf) > 0 {
		out.instancesOf = make(map[uuid.UUID][]uuid.UUID, len(rs.instancesOf))
		for id, insts := range rs.instancesOf {
			out.instancesOf[id] = append([]uuid.UUID(nil), insts...)
		}
	}
	if len(rs.inGroupAdj) > 0 {
		out.inGroupAdj = make(map[uuid.UUID][]uuid.UUID, len(rs.inGroupAdj))
		for id, deps := range rs.inGroupAdj {
			out.inGroupAdj[id] = append([]uuid.UUID(nil), deps...)
		}
	}
	if len(rs.instanceOrder) > 0 {
		out.instanceOrder = make(map[uuid.UUID]int, len(rs.instanceOrder))
		maps.Copy(out.instanceOrder, rs.instanceOrder)
	}
	if len(rs.maxParallel) > 0 {
		out.maxParallel = make(map[uuid.UUID]int, len(rs.maxParallel))
		maps.Copy(out.maxParallel, rs.maxParallel)
	}
	if len(rs.partitionKeys) > 0 {
		out.partitionKeys = make(map[uuid.UUID]string, len(rs.partitionKeys))
		maps.Copy(out.partitionKeys, rs.partitionKeys)
	}
	if len(rs.failurePolicy) > 0 {
		out.failurePolicy = make(map[uuid.UUID]string, len(rs.failurePolicy))
		maps.Copy(out.failurePolicy, rs.failurePolicy)
	}
	if len(rs.groupNames) > 0 {
		out.groupNames = make(map[uuid.UUID]string, len(rs.groupNames))
		maps.Copy(out.groupNames, rs.groupNames)
	}
	if len(rs.groupStarted) > 0 {
		out.groupStarted = make(map[uuid.UUID]time.Time, len(rs.groupStarted))
		maps.Copy(out.groupStarted, rs.groupStarted)
	}
	if len(rs.groupObserved) > 0 {
		out.groupObserved = make(map[uuid.UUID]bool, len(rs.groupObserved))
		maps.Copy(out.groupObserved, rs.groupObserved)
	}
	return out
}

// RequeueExpiredRows returns the tasks named by rows — in-flight rows whose
// worker claim lease the store just reclaimed — to the ready queue with an
// incremented attempt, and reports which it actually re-queued in dispatch
// order.
//
// It is the in-memory half of owner-side claim reaping.  A worker that dies
// mid-task leaves its row `running` with a lapsed claim_expires_at, and the
// claimer's reaper deliberately skips rows belonging to a LIVE-owned run (the
// owner is supposed to re-dispatch them).  Nothing did: the owner counted the
// instance in flight forever, so a fanOut.maxParallel group wedged and the run
// never completed.  Rows are matched by instance identity first, falling back to
// the catalog task id for an unfanned step, exactly as SyncStartedFromRows does.
// Only tasks this state still believes are running are re-queued, so a row reset
// underneath a completion that already landed is ignored.
func (rs *RunState) RequeueExpiredRows(rows []models.TaskRun) []uuid.UUID {
	if rs == nil || len(rows) == 0 {
		return nil
	}
	var out []uuid.UUID
	for i := range rows {
		row := &rows[i]
		id := row.TaskID
		if rs.tasks.has(row.ID) {
			id = row.ID
		}
		ts := rs.tasks.get(id)
		if ts == nil || ts.Status != TaskStatusRunning {
			continue
		}
		ts.Status = TaskStatusPending
		ts.Attempt++
		ts.ClaimedBy = ""
		ts.LeaseExpiresAtMs = 0
		ts.Started = false
		rs.pushReady(id)
		out = append(out, id)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return rs.orderOf(out[i]) < rs.orderOf(out[j])
	})
	return out
}

// AnyLeaseOverdue reports whether some in-flight task's dispatch lease has
// lapsed — or was never recorded — according to the owner's own bookkeeping.
//
// It is the cheap, allocation-free precondition on the owner-side claim reaper:
// a run with nothing in flight, or with every in-flight lease still fresh, skips
// the reap query entirely.  It is a NECESSARY condition, never a sufficient one.
// The owner's copy of a lease is set once at dispatch and never renewed, while
// the worker renews the durable claim_expires_at without telling the owner — so
// this can say "overdue" about a task that is alive and well (harmless: the
// query then finds nothing), but it cannot say "fresh" about a task whose
// durable claim has already lapsed, because both start from the same deadline.
// A task with no recorded lease at all is treated as overdue so an unbookkept
// dispatch can never wedge the run.
func (rs *RunState) AnyLeaseOverdue(nowMs int64) bool {
	if rs == nil {
		return false
	}
	for _, ts := range rs.tasks.all {
		if ts == nil || ts.Status != TaskStatusRunning {
			continue
		}
		if ts.LeaseExpiresAtMs <= 0 || ts.LeaseExpiresAtMs < nowMs {
			return true
		}
	}
	return false
}
