package run

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/caesium-cloud/caesium/api/middleware"
	"github.com/labstack/echo/v5"
	"gorm.io/datatypes"
	"time"

	"github.com/caesium-cloud/caesium/internal/auth"
	"github.com/caesium-cloud/caesium/internal/auth/policy"
	"github.com/caesium-cloud/caesium/internal/authz"
	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestApprovalFeedAndApprover(t *testing.T) {
	f := newPartitionsFixture(t, 1)
	id := uuid.New()
	require.NoError(t, f.db.Model(&models.TaskRun{}).Where("job_run_id = ?", f.runID).Updates(map[string]any{
		"gate_id": id, "gate_expires_at": time.Now().UTC().Add(time.Hour), "gate_config": `{"type":"approval","approvers":["@data"],"timeout":"1h"}`,
	}).Error)
	u := models.User{ID: uuid.New(), Groups: []byte(`["data"]`), Email: "lead@example.com"}
	require.NoError(t, f.db.Create(&u).Error)
	p := &auth.Principal{UserID: &u.ID, Grants: policy.Grants{"default": models.RoleOperator}}
	selectors, err := approvalSelectors(f.db, p)
	require.NoError(t, err)
	require.Equal(t, []string{"user:" + u.ID.String(), "@data"}, selectors)
	read := func(ns string) []taskApproval {
		ctx := authz.WithAllowedNamespaces(t.Context(), []string{ns})
		q, err := approvalQuery(f.db.WithContext(ctx), p)
		require.NoError(t, err)
		var rows []taskApproval
		require.NoError(t, q.Scan(&rows).Error)
		return rows
	}
	rows := read("default")
	require.Len(t, rows, 1)
	require.Equal(t, f.taskID, rows[0].TaskID)
	require.Equal(t, id, rows[0].GateID)
	require.Equal(t, f.jobID, rows[0].JobID)
	require.Equal(t, f.runID, rows[0].RunID)
	require.True(t, rows[0].ExpiresAt.After(time.Now()))
	require.NoError(t, rows[0].authorize(p, selectors))
	require.True(t, rows[0].CanDecide)
	p.Grants["default"] = models.RoleViewer
	require.NoError(t, rows[0].authorize(p, selectors))
	require.False(t, rows[0].CanDecide)
	require.Empty(t, read("other"))
	p.Scope = []byte(`{"jobs":["other"]}`)
	require.Empty(t, read("default"))
}

func TestTaskApprovalCollectionGuard(t *testing.T) {
	f := newPartitionsFixture(t, 1)
	gate := uuid.New()
	require.NoError(t, f.db.Model(&models.TaskRun{}).Where("job_run_id = ?", f.runID).Updates(map[string]any{
		"gate_id": gate, "gate_expires_at": time.Now().UTC().Add(time.Hour),
		"gate_config": `{"type":"approval","approvers":["@data"],"timeout":"1h"}`,
	}).Error)
	svc := auth.NewService(f.db)
	deps := middleware.AuthDeps{Service: svc, Auditor: auth.NewAuditLogger(f.db), Limiter: auth.NewRateLimiter(1000, time.Minute), RequireCollectionFilter: true}
	handler := middleware.Auth(deps)(func(c *echo.Context) error { return listApprovals(c, f.db) })
	read := func(namespaces string) []taskApproval {
		t.Helper()
		key, err := svc.CreateKey(&auth.CreateKeyRequest{Role: models.RoleViewer, CreatedBy: "test"})
		require.NoError(t, err)
		require.NoError(t, f.db.Model(&models.APIKey{}).Where("id = ?", key.Key.ID).Update("namespaces", datatypes.JSON(namespaces)).Error)
		const path = "/v1/task-approvals"
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+key.Plaintext)
		rec := httptest.NewRecorder()
		c := echo.New().NewContext(req, rec)
		c.InitializeRoute(&echo.RouteInfo{Path: path, Method: http.MethodGet}, &echo.PathValues{})
		require.NoError(t, handler(c))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var rows []taskApproval
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rows))
		return rows
	}
	rows := read(`["default"]`)
	require.Len(t, rows, 1)
	require.Equal(t, gate, rows[0].GateID)
	require.False(t, rows[0].CanDecide)
	require.Empty(t, read(`["finance"]`))
	require.NoError(t, f.db.Model(&models.Job{}).Where("id = ?", f.jobID).Update("namespace", "finance").Error)
	require.Empty(t, read(`["default"]`))
	require.Empty(t, read(`["finance"]`))
	require.Len(t, read(`["default","finance"]`), 1)
}
