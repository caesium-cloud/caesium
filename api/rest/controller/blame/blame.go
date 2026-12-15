// Package blame implements the DAG blame endpoint:
//
//	GET /v1/jobs/:id/blame[?task=<name>&from=<commit>&to=<commit>]
package blame

import (
	"errors"
	"net/http"

	authmw "github.com/caesium-cloud/caesium/api/middleware"
	blamesvc "github.com/caesium-cloud/caesium/api/rest/service/blame"
	jsvc "github.com/caesium-cloud/caesium/api/rest/service/job"
	"github.com/caesium-cloud/caesium/internal/authz"
	blamequery "github.com/caesium-cloud/caesium/internal/blame"
	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"gorm.io/gorm"
)

// Get handles GET /v1/jobs/:id/blame[?task=<name>&from=<commit>&to=<commit>].
func Get(c *echo.Context) error {
	ctx := c.Request().Context()

	jobID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "bad request").Wrap(err)
	}

	if err = jsvc.Service(ctx).CheckExists(jobID); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return echo.ErrNotFound
		}
		return echo.NewHTTPError(http.StatusInternalServerError, "internal server error").Wrap(err)
	}

	// Blame is computed over the snapshots the caller may read (B7), so an
	// element is attributed to the first readable snapshot that introduces it
	// and a commit only an unreadable snapshot carries is not found.
	result, err := blamesvc.New(authz.WithHistoryScope(ctx, authmw.GetPrincipal(c))).Blame(jobID, blamequery.Options{
		Task:       c.QueryParam("task"),
		FromCommit: c.QueryParam("from"),
		ToCommit:   c.QueryParam("to"),
	})
	if err != nil {
		switch {
		case errors.Is(err, blamequery.ErrCommitNotFound):
			return echo.ErrNotFound
		case errors.Is(err, blamequery.ErrInvalidRange):
			return echo.NewHTTPError(http.StatusBadRequest, "bad request").Wrap(err)
		default:
			return echo.NewHTTPError(http.StatusInternalServerError, "internal server error").Wrap(err)
		}
	}

	return c.JSON(http.StatusOK, result)
}
