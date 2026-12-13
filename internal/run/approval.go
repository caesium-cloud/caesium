package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/caesium-cloud/caesium/pkg/jobdef"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	GateApproved = "approved"
	GateRejected = "rejected"
	GateExpired  = "timed_out"
	GateSkipped  = "timed_out_skip"
)

// GateSkipReason is sent via the failure sink. Only the owner can convert
// it to a skip after checking the durable, server-written timeout decision.
const GateSkipReason = "approval timed out (skip)"

var ErrGateClosed = errors.New("approval is no longer pending")

// PendingApprovals is shared by the feed and the compare-and-set decision.
// A terminal run or a cancelled task cannot acquire a decision.
func PendingApprovals(db *gorm.DB, now time.Time) *gorm.DB {
	return db.Model(&models.TaskRun{}).
		Where("task_runs.gate_decision = '' AND task_runs.gate_expires_at > ?", now.UTC()).
		Where("task_runs.status IN ?", []TaskStatus{TaskStatusPending, TaskStatusRunning}).
		Where("EXISTS (SELECT 1 FROM job_runs WHERE job_runs.id = task_runs.job_run_id AND job_runs.status = ?)", StatusRunning)
}

func DecideApproval(db *gorm.DB, rowID, gateID uuid.UUID, actor string, approve bool) error {
	decision := GateRejected
	if approve {
		decision = GateApproved
	}
	return withStoreBusyRetryContext(db.Statement.Context, func() error {
		now := time.Now().UTC()
		result := PendingApprovals(db.Session(&gorm.Session{}), now).Where("id = ? AND gate_id = ?", rowID, gateID).
			Updates(map[string]any{"gate_decision": decision, "gate_actor": actor, "gate_decided_at": now})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrGateClosed
		}
		return nil
	})
}

// PollApproval opens a ready task's gate once, across worker takeovers.
// A zero decision asks the caller to poll again. Only the opening writer
// receives a notification ID. Never renew the deadline on re-entry.
func (s *Store) PollApproval(ctx context.Context, runID, taskID uuid.UUID, claimedBy string) (decision string, opened uuid.UUID, err error) {
	err = withStoreBusyRetryContext(ctx, func() error {
		db := s.db.WithContext(ctx)
		query := func() *gorm.DB {
			q := db.Model(&models.TaskRun{}).Where("job_run_id = ? AND task_id = ? AND claimed_by = ?", runID, taskID, claimedBy).
				Where("EXISTS (SELECT 1 FROM job_runs WHERE job_runs.id = task_runs.job_run_id AND job_runs.status = ?)", StatusRunning)
			if claimedBy != "" {
				return q.Where("status = ?", TaskStatusRunning)
			}
			return q.Where("status = ?", TaskStatusPending)
		}
		var row models.TaskRun
		if e := query().Select("id", "gate_id", "gate_config", "gate_expires_at", "gate_decision").Take(&row).Error; e != nil {
			return e
		}
		var gate jobdef.ApprovalGate
		if e := json.Unmarshal(row.GateConfig, &gate); e != nil {
			return fmt.Errorf("invalid approval gate: %w", e)
		}
		if e := gate.Validate(); e != nil {
			return e
		}
		now := time.Now().UTC()
		if row.GateID == nil {
			id := uuid.New()
			timeout, _ := time.ParseDuration(gate.Timeout)
			res := query().Where("id = ? AND gate_id IS NULL", row.ID).Updates(map[string]any{"gate_id": id, "gate_expires_at": now.Add(timeout)})
			if res.Error == nil && res.RowsAffected == 1 {
				opened = id
			}
			return res.Error
		}
		if row.GateExpiresAt == nil {
			return errors.New("approval has no expiry")
		}
		decision = row.GateDecision
		if decision == "" && !now.Before(*row.GateExpiresAt) {
			outcome := GateExpired
			if gate.OnTimeout == "skip" {
				outcome = GateSkipped
			}
			res := query().Where("id = ? AND gate_id = ? AND gate_decision = ''", row.ID, *row.GateID).
				Updates(map[string]any{"gate_decision": outcome, "gate_decided_at": now})
			if res.Error == nil && res.RowsAffected == 1 {
				decision = outcome
			}
			return res.Error
		}
		return nil
	})
	return
}
