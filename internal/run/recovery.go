package run

import (
	"math"

	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/google/uuid"
)

// maxReportedSequenceGaps bounds RecoveryResult.SequenceGaps. An owner crash
// strands only the few sequences it had allocated but not yet persisted, so
// real gaps are a handful. A terminal_sequence that jumps by billions comes
// from a corrupted row or checkpoint, and listing every missing value would
// exhaust memory mid-takeover: a fatal runtime error rather than a recoverable
// panic, repeated by every owner that tries the run next.
const maxReportedSequenceGaps = 1024

// RecoveryResult summarizes what a recovering owner must do after reconstructing
// a run's state from a checkpoint plus the post-checkpoint terminal rows.
type RecoveryResult struct {
	// Ready are pending tasks whose predecessors are satisfied — dispatch them.
	Ready []uuid.UUID
	// ReDispatch are tasks left running by the previous owner with no terminal
	// row, i.e. in-flight work whose worker outcome never reached the owner.
	// They are re-dispatched with attempt+1 and a fresh claim.
	ReDispatch []uuid.UUID
	// MaxSequence is the highest terminal_sequence observed (checkpoint or row);
	// the recovered owner continues allocating from here.
	MaxSequence int64
	// SequenceGaps are missing terminal_sequence values between the checkpoint
	// and the highest observed row.  A gap means the previous owner allocated a
	// sequence but crashed before persisting the row; the affected task is
	// treated as never-completed and recovered via ReDispatch.  Reported for
	// observability; not an error.  Lists at most maxReportedSequenceGaps.
	SequenceGaps []int64
	// Complete is true when every task is already terminal (nothing to do).
	Complete bool
}

// RecoverRunState reconstructs a RunState for an owned run after an ownership
// change.  topo is reloaded from the catalog; checkpoint is the latest full
// snapshot (nil to replay from scratch); terminalRows are the post-checkpoint
// terminal task_runs rows ordered by terminal_sequence ascending (from
// Store.TerminalTaskRunsSince).
//
// It restores the snapshot (or a fresh state), replays each terminal row to
// advance the DAG, then classifies the leftover non-terminal tasks: running
// tasks become ReDispatch (their worker outcome was lost), and ready tasks
// become Ready.  Wall-clock time is never consulted; ordering is by
// terminal_sequence so recovery is deterministic and clock-skew-safe.
func RecoverRunState(topo RunTopology, checkpoint *models.RunCheckpoint, terminalRows []models.TaskRun) (*RunState, RecoveryResult, error) {
	return RecoverRunStateWithFanOut(topo, checkpoint, terminalRows, nil, nil)
}

// RecoverRunStateWithInstances additionally rebuilds fan-out in-group edges from
// the run's instance rows.  Prefer RecoverRunStateWithFanOut: without the
// catalog rows the recovered state cannot re-seed fanOut.maxParallel.
func RecoverRunStateWithInstances(topo RunTopology, checkpoint *models.RunCheckpoint, terminalRows, instanceRows []models.TaskRun) (*RunState, RecoveryResult, error) {
	return RecoverRunStateWithFanOut(topo, checkpoint, terminalRows, instanceRows, nil)
}

// RecoverRunStateWithFanOut is the full recovery entry point.  catalog carries
// the run's catalog Task rows so the rehydrated state re-seeds the fan-out
// scheduling metadata (maxParallel, step names) the checkpoint deliberately does
// not snapshot — the catalog is its single source of truth.
func RecoverRunStateWithFanOut(
	topo RunTopology,
	checkpoint *models.RunCheckpoint,
	terminalRows, instanceRows []models.TaskRun,
	catalog []models.Task,
) (*RunState, RecoveryResult, error) {
	var (
		rs    *RunState
		start int64
		err   error
	)
	if checkpoint != nil {
		start = checkpoint.SequenceHigh
		rs, err = Restore(topo, checkpoint.StateBlob)
		if err != nil {
			// Corrupt checkpoint: fall back to a from-scratch replay over all
			// terminal rows (the design's "rebuild from terminal rows only").
			rs = NewRunState(topo, 0)
			start = 0
		}
	} else {
		rs = NewRunState(topo, 0)
	}

	return recoverRunStateFromBase(rs, start, terminalRows, instanceRows, catalog)
}

func recoverRunStateFromBase(
	rs *RunState,
	start int64,
	terminalRows, instanceRows []models.TaskRun,
	catalog []models.Task,
) (*RunState, RecoveryResult, error) {
	if err := rs.RehydrateInGroupEdges(instanceRows, catalog); err != nil {
		return nil, RecoveryResult{}, err
	}

	var res RecoveryResult
	expected := nextSequence(start)
	for i := range terminalRows {
		row := &terminalRows[i]
		id := row.TaskID
		if row.ID != uuid.Nil && (row.PartitionCount > 0 || row.PartitionValue != "") {
			id = row.ID
		}
		rs.applyTerminalRow(id, TaskStatus(row.Status), row.TerminalSequence, false)

		// Dense-sequence gap check: every persisted terminal_sequence should be
		// the next after the previous. A hole means a sequence was allocated but
		// its row never landed (owner crashed mid-write). Past the report bound,
		// expected jumps over the remaining holes instead of walking them.
		for expected < row.TerminalSequence && len(res.SequenceGaps) < maxReportedSequenceGaps {
			res.SequenceGaps = append(res.SequenceGaps, expected)
			expected++
		}
		if row.TerminalSequence >= expected {
			expected = nextSequence(row.TerminalSequence)
		}
	}

	res.MaxSequence = rs.Sequence()
	// Re-queue tasks the previous owner left running (no terminal row): they move
	// back onto the ready queue with attempt+1 so the new owner re-dispatches
	// them.  After this, the ready queue is authoritative — it holds every
	// dispatchable task (roots, tail-freed successors, and re-dispatches).
	res.ReDispatch = rs.requeueRunning()
	res.Ready = rs.ReadyTasks()
	res.Complete = rs.IsComplete()
	return rs, res, nil
}

// nextSequence is s+1, saturating at math.MaxInt64: a corrupted maximal
// sequence must not wrap the gap check's cursor to math.MinInt64 and report
// every value below the next row as missing.
func nextSequence(s int64) int64 {
	if s == math.MaxInt64 {
		return s
	}
	return s + 1
}
