// Package replay implements the quarantined replay REST endpoint.
package replay

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	authmw "github.com/caesium-cloud/caesium/api/middleware"
	"github.com/caesium-cloud/caesium/api/rest/namespaceadmission"
	jsvc "github.com/caesium-cloud/caesium/api/rest/service/job"
	replaysvc "github.com/caesium-cloud/caesium/api/rest/service/replay"
	runsvc "github.com/caesium-cloud/caesium/api/rest/service/run"
	iauth "github.com/caesium-cloud/caesium/internal/auth"
	"github.com/caesium-cloud/caesium/internal/authz"
	"github.com/caesium-cloud/caesium/internal/models"
	replaycore "github.com/caesium-cloud/caesium/internal/replay"
	"github.com/caesium-cloud/caesium/internal/runlife"
	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"gorm.io/gorm"
)

const (
	maxReplayRequestBodyBytes = 64 * 1024
	maxReplaySetEntries       = 256
	maxReplaySetKeyBytes      = 1024
	maxReplaySetValueBytes    = 1024
)

// PostRequest is the only accepted body for POST /v1/jobs/:id/runs/:run_id/replay.
type PostRequest struct {
	Set map[string]string `json:"set,omitempty"`
}

// PostResponse returns the materialized replay run id.
type PostResponse struct {
	RunID      uuid.UUID `json:"run_id"`
	Status     string    `json:"status"`
	Quarantine bool      `json:"quarantine"`
}

// Post handles POST /v1/jobs/:id/runs/:run_id/replay.
func Post(c *echo.Context) error {
	ctx := c.Request().Context()

	jobID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "bad request").Wrap(err)
	}
	baselineRunID, err := uuid.Parse(c.Param("run_id"))
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "bad request").Wrap(err)
	}

	idempotencyKey := strings.TrimSpace(c.Request().Header.Get("Idempotency-Key"))
	if idempotencyKey == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "Idempotency-Key header is required")
	}

	req, err := decodePostRequest(c)
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			return echo.NewHTTPError(http.StatusRequestEntityTooLarge, "request body too large").Wrap(err)
		}
		return echo.NewHTTPError(http.StatusBadRequest, "bad request").Wrap(err)
	}

	if err = jsvc.Service(ctx).CheckExists(jobID); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return echo.ErrNotFound
		}
		return echo.NewHTTPError(http.StatusInternalServerError, "internal server error").Wrap(err)
	}

	baseline, err := runsvc.New(ctx).Get(baselineRunID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return echo.ErrNotFound
		}
		return echo.NewHTTPError(http.StatusInternalServerError, "internal server error").Wrap(err)
	}
	if baseline.JobID != jobID {
		return echo.ErrNotFound
	}
	// A blanket `PartitionCount > 0 → 409` used to sit here. It is gone because
	// replay now re-expands a fanned group from the partition list frozen on its
	// producer's descriptor. The refusal itself is NOT gone — it moved to the one
	// layer that can tell a replayable fanned baseline from an unreplayable one
	// (internal/replay's groupBaselineTasks, still ErrFannedBaseline → 409
	// below). Re-introducing a pre-check here would silently shadow that
	// decision, since this collapsed view carries no descriptors.

	principal := authmw.GetPrincipal(c)
	replayReq := replaysvc.Request{
		JobID:          jobID,
		BaselineRunID:  baselineRunID,
		Set:            req.Set,
		IdempotencyKey: idempotencyKey,
		Principal:      principal,
	}
	// A namespace-confined caller needs runner in the namespace of the replay
	// run it acts on, checked inside the replay service before anything is
	// written, resumed or dispatched: an idempotent retry returns the replay
	// recorded under its fingerprint (identity, not grants), which may sit in
	// a namespace the job has left, and a new replay is created in the job's
	// namespace as Prepare reads it, which may differ from the one the
	// middleware authorised (identity-and-access A3, D9). Unrestricted callers
	// get no guard.
	if principal != nil && !iauth.HasRole(principal.ClusterRole(), models.RoleRunner) {
		replayReq.NamespaceGuard = func(namespace string) error {
			return authz.RequireRoleIn(principal, models.RoleRunner, namespace)
		}
	}
	result, err := replaysvc.New(ctx).Replay(replayReq)
	if err != nil {
		if _, denied := errors.AsType[*authz.Denial](err); denied {
			return err
		}
		// A replay that would execute consumes its namespace's run quota.
		if handled, writeErr := namespaceadmission.WriteConflict(c, err); handled {
			return writeErr
		}
		return replayError(err)
	}

	return c.JSON(http.StatusAccepted, PostResponse{
		RunID:      result.Run.ID,
		Status:     string(result.Run.Status),
		Quarantine: result.Run.Quarantine,
	})
}

func decodePostRequest(c *echo.Context) (PostRequest, error) {
	var req PostRequest
	body := c.Request().Body
	if body == nil {
		return req, nil
	}

	body = http.MaxBytesReader(c.Response(), body, maxReplayRequestBodyBytes)
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		if errors.Is(err, io.EOF) {
			return req, nil
		}
		return req, err
	}

	var extra struct{}
	if err := dec.Decode(&extra); err != nil {
		if errors.Is(err, io.EOF) {
			return req, validatePostRequest(req)
		}
		return req, err
	}
	return req, errors.New("request body must contain a single JSON object")
}

func validatePostRequest(req PostRequest) error {
	if len(req.Set) > maxReplaySetEntries {
		return fmt.Errorf("set may contain at most %d entries", maxReplaySetEntries)
	}
	for key, value := range req.Set {
		if strings.TrimSpace(key) == "" {
			return errors.New("set keys must be non-empty")
		}
		if len(key) > maxReplaySetKeyBytes {
			return fmt.Errorf("set key %q exceeds %d bytes", key, maxReplaySetKeyBytes)
		}
		if len(value) > maxReplaySetValueBytes {
			return fmt.Errorf("set value for %q exceeds %d bytes", key, maxReplaySetValueBytes)
		}
	}
	return nil
}

func replayError(err error) error {
	switch {
	case errors.Is(err, runlife.ErrClosed), errors.Is(err, runlife.ErrMissing):
		return echo.NewHTTPError(http.StatusServiceUnavailable, err.Error()).Wrap(err)
	case errors.Is(err, replaysvc.ErrMissingIdempotencyKey):
		return echo.NewHTTPError(http.StatusBadRequest, "Idempotency-Key header is required")
	case errors.Is(err, replaysvc.ErrReplayRequiresDistributedMode):
		return echo.NewHTTPError(http.StatusConflict, err.Error())
	case errors.Is(err, gorm.ErrRecordNotFound):
		return echo.ErrNotFound
	case errors.Is(err, replaycore.ErrReplayUnsafe):
		return echo.NewHTTPError(http.StatusUnprocessableEntity, err.Error())
	case errors.Is(err, replaycore.ErrUnavailableBaselineProof):
		return echo.NewHTTPError(http.StatusConflict, err.Error())
	case errors.Is(err, replaycore.ErrMissingDescriptor):
		return echo.NewHTTPError(http.StatusUnprocessableEntity, err.Error())
	case errors.Is(err, replaycore.ErrUnsupportedDescriptor):
		return echo.NewHTTPError(http.StatusUnprocessableEntity, err.Error())
	case errors.Is(err, replaycore.ErrQuarantinedBaseline):
		return echo.NewHTTPError(http.StatusConflict, err.Error())
	case errors.Is(err, replaycore.ErrFannedBaseline):
		// Fail-closed refusal, not a server fault: without it this would fall
		// through to the 500 default and the operator would never learn that the
		// baseline contains a fan-out group.
		return echo.NewHTTPError(http.StatusConflict, err.Error())
	case errors.Is(err, replaycore.ErrBaselineNotTerminal):
		return echo.NewHTTPError(http.StatusConflict, err.Error())
	case errors.Is(err, replaycore.ErrSecretIdentity):
		return echo.NewHTTPError(http.StatusUnprocessableEntity, err.Error())
	case errors.Is(err, replaycore.ErrDispatchRequired):
		return echo.NewHTTPError(http.StatusInternalServerError, "internal server error").Wrap(err)
	default:
		return echo.NewHTTPError(http.StatusInternalServerError, "internal server error").Wrap(fmt.Errorf("replay: %w", err))
	}
}
