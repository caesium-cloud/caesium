package run

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	authmw "github.com/caesium-cloud/caesium/api/middleware"
	jsvc "github.com/caesium-cloud/caesium/api/rest/service/job"
	runsvc "github.com/caesium-cloud/caesium/api/rest/service/run"
	"github.com/caesium-cloud/caesium/internal/authz"
	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"gorm.io/gorm"
)

const (
	// defaultPageSize / maxPageSize are shared by run and partition lists:
	// a documented
	// default and ceiling instead of an unbounded query or a limit that gets
	// silently clamped.
	defaultPageSize = 100
	maxPageSize     = 1000

	// runListHeaderTotalCount / runListHeaderNextOffset carry the pagination
	// contract on RESPONSE HEADERS rather than in the JSON body. The body
	// must stay a bare run array: ui/src/lib/api.ts's getJobRuns decodes it
	// as JobRun[], and every test/*.go helper (fetchRuns, listJobRunSummaries,
	// tryFetchRuns, ...) decodes `/v1/jobs/:id/runs` straight into
	// []runResponse. Wrapping the body in an envelope the way ListPartitions
	// does would silently break all of them; headers add the continuation
	// contract without changing what already parses today.
	runListHeaderTotalCount = "X-Caesium-Total-Count"
	runListHeaderNextOffset = "X-Caesium-Next-Offset"
)

func List(c *echo.Context) error {
	// The job is authorised on its current namespace; its runs are history
	// and keep their persisted namespace, so a confined caller sees (and
	// counts) only runs in namespaces it may read (B4).
	ctx := authz.WithHistoryScope(c.Request().Context(), authmw.GetPrincipal(c))

	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "bad request").Wrap(err)
	}

	if err = jsvc.Service(ctx).CheckExists(id); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return echo.ErrNotFound
		}

		return echo.NewHTTPError(http.StatusInternalServerError, "internal server error").Wrap(err)
	}

	limit, offset, err := pageBounds(c.QueryParam("limit"), c.QueryParam("offset"))
	if err != nil {
		return err
	}

	runs, total, hasMore, err := runsvc.New(ctx).List(id, limit, offset)
	if err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "internal server error").Wrap(err)
	}

	c.Response().Header().Set(runListHeaderTotalCount, strconv.FormatInt(total, 10))
	// hasMore comes from the store's own page query (a limit+1 probe), not
	// from comparing len(runs) against total: those are two separate reads
	// with no shared snapshot, and a run committed between them could shift
	// the page enough that the comparison silently missed real remaining
	// history. See Store.List's doc comment for the race this replaced.
	if hasMore {
		c.Response().Header().Set(runListHeaderNextOffset, strconv.Itoa(offset+len(runs)))
	}

	return c.JSON(http.StatusOK, runs)
}

// pageBounds parses and validates the page window for run and partition lists:
// an unparseable or out-of-range limit is a 400
// rather than a silent fallback — a client that asked for 5000 runs and got
// 100 without being told has an incomplete view it believes is complete.
// Absent params default to defaultPageSize.
func pageBounds(limitParam, offsetParam string) (limit, offset int, err error) {
	limit = defaultPageSize
	if raw := strings.TrimSpace(limitParam); raw != "" {
		parsed, convErr := strconv.Atoi(raw)
		if convErr != nil || parsed <= 0 || parsed > maxPageSize {
			return 0, 0, echo.NewHTTPError(http.StatusBadRequest,
				fmt.Sprintf("limit must be an integer between 1 and %d", maxPageSize))
		}
		limit = parsed
	}
	if raw := strings.TrimSpace(offsetParam); raw != "" {
		parsed, convErr := strconv.Atoi(raw)
		if convErr != nil || parsed < 0 {
			return 0, 0, echo.NewHTTPError(http.StatusBadRequest, "offset must be a non-negative integer")
		}
		offset = parsed
	}
	return limit, offset, nil
}
