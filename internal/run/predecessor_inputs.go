package run

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// PredecessorInputs captures the distinct output, cache and descriptor
// projections from one successful execution-input snapshot.
type PredecessorInputs struct {
	OutputsByName     map[string]map[string]string
	Hashes            []string
	DescriptorOutputs map[uuid.UUID]map[string]string
	DescriptorHashes  map[uuid.UUID]string
}

// PredecessorExecutionInputs acquires all predecessor inputs in one transaction.
// An empty graph or absent output is valid; acquisition or decoding failures
// return no partial inputs. Legacy status/trigger readers remain best-effort.
func (s *Store) PredecessorExecutionInputs(ctx context.Context, runID, taskID uuid.UUID) (PredecessorInputs, error) {
	return s.InstanceExecutionInputs(ctx, runID, taskID, "", "")
}

// PartitionMatchFrom reads the frozen edge semantics, including on retry and
// replay. Descriptors predating matched fan-in retain aggregate semantics.
func PartitionMatchFrom(raw []byte) string {
	// Run detail and event conversion also walk these rows. Avoid decoding
	// the runtime recipe or allocating for ordinary tasks.
	if !bytes.Contains(raw, []byte(`"matchFrom"`)) {
		return ""
	}
	var d struct{ DAG struct{ MatchFrom string } }
	if json.Unmarshal(raw, &d) != nil {
		return ""
	}
	return d.DAG.MatchFrom
}

// InstanceExecutionInputs projects one direct predecessor onto this instance.
// The group barrier still determines readiness. Restrict the read itself so a
// wide group never has to fit in the fan-in output budget for a matched edge.
func (s *Store) InstanceExecutionInputs(ctx context.Context, runID, taskID uuid.UUID, matchFrom, partition string) (PredecessorInputs, error) {
	var result PredecessorInputs
	options := []*sql.TxOptions{{ReadOnly: true}}
	if s.db.Name() == "postgres" {
		// READ COMMITTED would let the graph/name and output queries observe
		// different commits. SQLite/dqlite already keep one read view per txn.
		options[0].Isolation = sql.LevelRepeatableRead
	}
	err := withStoreBusyRetryContext(ctx, func() error {
		// A failed commit can leave a complete but uncommitted projection.
		// Reacquire every read and reset all fields before the next transaction.
		result = PredecessorInputs{}
		return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			refs, err := s.resolvePredecessorsWithPolicyTx(tx, runID, taskID, true)
			if err != nil {
				return err
			}
			var matched uuid.UUID
			if matchFrom != "" {
				for _, ref := range refs {
					if ref.Name == matchFrom {
						matched = ref.TaskID
					}
				}
				if matched == uuid.Nil || partition == "" {
					return fmt.Errorf("cannot match predecessor %q for partition %q", matchFrom, partition)
				}
				tx = tx.Where("(task_id <> ? OR partition_value = ?)", matched, partition)
			}
			if len(refs) == 0 {
				return nil
			}
			rows, err := predecessorTaskRunsTx(tx, runID, refs,
				"task_id", "id", "output", "hash", "effective_hash", "status",
				"partition_value", "partition_index", "partition_count")
			if err != nil {
				return fmt.Errorf("load predecessor execution rows: %w", err)
			}
			// Present exactly one successful row as a scalar predecessor
			// to every projection, including the independent cache hash list.
			if matched != uuid.Nil {
				found := false
				for i := range rows {
					row := &rows[i]
					if row.TaskID != matched {
						continue
					}
					if found || !isFanOutInstance(row) || !IsTerminalSuccess(TaskStatus(row.Status)) {
						return fmt.Errorf("expected one successful %q partition %q", matchFrom, partition)
					}
					found = true
					row.PartitionCount = 0
					row.PartitionValue = ""
				}
				if !found {
					return fmt.Errorf("missing %q partition %q", matchFrom, partition)
				}
			}
			byTask := groupTaskRunsByTaskID(rows)
			result.OutputsByName = make(map[string]map[string]string, len(refs))
			result.DescriptorOutputs = make(map[uuid.UUID]map[string]string, len(byTask))
			result.DescriptorHashes = make(map[uuid.UUID]string, len(byTask))
			for _, ref := range refs {
				group := byTask[ref.TaskID]
				output, ok, err := predecessorGroupOutputWithPolicy(ref.Name, group, true)
				if err != nil {
					return err
				}
				if ok && len(output) > 0 {
					result.OutputsByName[ref.Name] = output
					result.DescriptorOutputs[ref.TaskID] = output
				}
				successes := make([]models.TaskRun, 0, len(group))
				for i := range group {
					if IsTerminalSuccess(TaskStatus(group[i].Status)) {
						successes = append(successes, group[i])
					}
				}
				if hash := predecessorGroupHash(successes); hash != "" {
					result.DescriptorHashes[ref.TaskID] = hash
				}
			}
			// Cache identity intentionally excludes rows with an empty original hash,
			// even if their effective hash is present; descriptor identity does not.
			cacheRows := make([]models.TaskRun, 0, len(rows))
			for i := range rows {
				if IsTerminalSuccess(TaskStatus(rows[i].Status)) && rows[i].Hash != "" {
					cacheRows = append(cacheRows, rows[i])
				}
			}
			result.Hashes = predecessorHashList(cacheRows)
			if len(result.OutputsByName) == 0 {
				result.OutputsByName = nil
			}
			return ctx.Err()
		}, options...)
	})
	if err != nil {
		return PredecessorInputs{}, err
	}
	if err := ctx.Err(); err != nil {
		return PredecessorInputs{}, err
	}
	return result, nil
}
