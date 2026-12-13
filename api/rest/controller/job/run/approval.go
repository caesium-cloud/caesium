package run

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/caesium-cloud/caesium/api/middleware"
	"github.com/caesium-cloud/caesium/internal/auth"
	"github.com/caesium-cloud/caesium/internal/authz"
	"github.com/caesium-cloud/caesium/internal/models"
	storage "github.com/caesium-cloud/caesium/internal/run"
	"github.com/caesium-cloud/caesium/pkg/jobdef"
	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"gorm.io/gorm"
)

type taskApproval struct {
	RowID        uuid.UUID `json:"-"`
	JobNamespace string    `json:"-"`
	Config       []byte    `json:"-"`
	JobID        uuid.UUID `json:"job_id"`
	RunID        uuid.UUID `json:"run_id"`
	TaskID       uuid.UUID `json:"task_id"`
	GateID       uuid.UUID `json:"gate_id"`
	TaskName     string    `json:"task_name"`
	Namespace    string    `json:"namespace"`
	ExpiresAt    time.Time `json:"expires_at"`
	Approvers    []string  `json:"approvers" gorm:"-"`
	CanDecide    bool      `json:"can_decide" gorm:"-"`
}

func approvalQuery(db *gorm.DB, p *auth.Principal) (*gorm.DB, error) {
	_, aliases, err := middleware.ReadConfinement(p)
	if err != nil {
		return nil, err
	}
	q := storage.PendingApprovals(db, time.Now()).
		Select(`task_runs.id AS row_id, task_runs.task_id, task_runs.gate_id, task_runs.gate_config AS config,
 task_runs.gate_expires_at AS expires_at, tasks.name AS task_name, jr.id AS run_id,
 jr.job_id, jr.namespace, jobs.namespace AS job_namespace`).
		Joins("JOIN job_runs jr ON jr.id = task_runs.job_run_id").
		Joins("JOIN jobs ON jobs.id = jr.job_id AND jobs.deleted_at IS NULL").
		Joins("JOIN tasks ON tasks.id = task_runs.task_id")
	q = authz.NamespaceFilter(authz.NamespaceFilter(q, "jr.namespace"), "jobs.namespace")
	if len(aliases) > 0 {
		q = q.Where("jobs.alias IN ?", aliases)
	}
	return q, nil
}

// The first selector is always a stable audit identity. A user-bound API
// key has the same identity and current groups as that user's session.
func approvalSelectors(db *gorm.DB, p *auth.Principal) ([]string, error) {
	if p.UserID != nil {
		var u models.User
		if err := db.Select("email", "email_verified", "groups").Where("id = ? AND disabled_at IS NULL", *p.UserID).Take(&u).Error; err != nil {
			return nil, err
		}
		ids := []string{"user:" + p.UserID.String()}
		if u.EmailVerified && u.Email != "" {
			ids = append(ids, u.Email)
		}
		var groups []string
		if len(u.Groups) > 0 {
			if err := json.Unmarshal(u.Groups, &groups); err != nil {
				return nil, err
			}
		}
		for _, g := range groups {
			ids = append(ids, "@"+g)
		}
		return ids, nil
	}
	if p.KeyID != nil {
		return []string{"key:" + p.KeyID.String()}, nil
	}
	return nil, echo.ErrForbidden
}

func (a *taskApproval) authorize(p *auth.Principal, selectors []string) error {
	var gate jobdef.ApprovalGate
	if err := json.Unmarshal(a.Config, &gate); err != nil {
		return err
	}
	if err := gate.Validate(); err != nil {
		return err
	}
	a.Namespace = models.NamespaceOrDefault(a.Namespace)
	a.Approvers = gate.Approvers
	level := models.RoleLevel(models.RoleOperator)
	a.CanDecide = models.RoleLevel(p.RoleIn(a.Namespace)) >= level &&
		models.RoleLevel(p.RoleIn(models.NamespaceOrDefault(a.JobNamespace))) >= level &&
		slices.ContainsFunc(selectors, func(id string) bool { return slices.Contains(gate.Approvers, id) })
	return nil
}

func ListApprovals(c *echo.Context) error {
	return listApprovals(c, storage.Default().DB())
}

func listApprovals(c *echo.Context, db *gorm.DB) error {
	p := middleware.GetPrincipal(c)
	if p == nil {
		return echo.ErrUnauthorized
	}
	db = db.WithContext(c.Request().Context())
	q, err := approvalQuery(db, p)
	if err != nil {
		return err
	}
	selectors, err := approvalSelectors(db, p)
	if err != nil {
		return err
	}
	rows := make([]taskApproval, 0)
	if err := q.Order("task_runs.gate_expires_at, task_runs.id").Scan(&rows).Error; err != nil {
		return err
	}
	for i := range rows {
		if err := rows[i].authorize(p, selectors); err != nil {
			return err
		}
	}
	return c.JSON(http.StatusOK, rows)
}

func ApproveTask(c *echo.Context) error { return decideTask(c, true) }
func RejectTask(c *echo.Context) error  { return decideTask(c, false) }

func decideTask(c *echo.Context, approve bool) error {
	p := middleware.GetPrincipal(c)
	if p == nil {
		return echo.ErrUnauthorized
	}
	jobID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		return echo.ErrBadRequest
	}
	runID, err := uuid.Parse(c.Param("run_id"))
	if err != nil {
		return echo.ErrBadRequest
	}
	taskID, err := uuid.Parse(c.Param("task_id"))
	if err != nil {
		return echo.ErrBadRequest
	}
	var body struct {
		GateID uuid.UUID `json:"gate_id"`
	}
	if err := json.NewDecoder(c.Request().Body).Decode(&body); err != nil || body.GateID == uuid.Nil {
		return echo.ErrBadRequest
	}
	db := storage.Default().DB().WithContext(c.Request().Context())
	q, err := approvalQuery(db, p)
	if err != nil {
		return err
	}
	var a taskApproval
	res := q.Where("jr.job_id = ? AND jr.id = ? AND task_runs.task_id = ? AND task_runs.gate_id = ?", jobID, runID, taskID, body.GateID).Scan(&a)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		return echo.NewHTTPError(http.StatusConflict, storage.ErrGateClosed.Error())
	}
	selectors, err := approvalSelectors(db, p)
	if err != nil {
		return err
	}
	if err := a.authorize(p, selectors); err != nil {
		return err
	}
	if !a.CanDecide {
		return echo.ErrForbidden
	}
	if err := storage.DecideApproval(db, a.RowID, a.GateID, selectors[0], approve); err != nil {
		if errors.Is(err, storage.ErrGateClosed) {
			return echo.NewHTTPError(http.StatusConflict, storage.ErrGateClosed.Error())
		}
		return err
	}
	return c.NoContent(http.StatusNoContent)
}
