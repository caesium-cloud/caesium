package database

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	dbsvc "github.com/caesium-cloud/caesium/api/rest/service/database"
	"github.com/caesium-cloud/caesium/internal/testutil"
	"github.com/caesium-cloud/caesium/pkg/db"
	"github.com/caesium-cloud/caesium/pkg/env"
	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/require"
)

func TestQueryCompletesWithDqliteWriterCheckedOut(t *testing.T) {
	const childEnv = "CAESIUM_TEST_QUERY_NATIVE_CHILD"
	if os.Getenv(childEnv) != "1" {
		// The native app and default router are process-wide singletons.
		binary, err := os.Executable()
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()
		child := exec.CommandContext(ctx, binary, "-test.run=^TestQueryCompletesWithDqliteWriterCheckedOut$")
		for _, entry := range os.Environ() {
			if !strings.HasPrefix(entry, "CAESIUM_") {
				child.Env = append(child.Env, entry)
			}
		}
		child.Env = append(child.Env, childEnv+"=1",
			"CAESIUM_DATABASE_TYPE=internal",
			"CAESIUM_DATABASE_PATH="+t.TempDir(),
			"CAESIUM_NODE_ADDRESS="+testutil.FreeLoopbackAddress(t))
		output, err := child.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return
	}

	require.NoError(t, env.Process())
	router := db.DefaultRouter()
	t.Cleanup(func() { require.NoError(t, router.Close()) })
	writer, err := router.Catalog().DB()
	require.NoError(t, err)
	require.Equal(t, 1, writer.Stats().MaxOpenConnections)
	conn, err := writer.Conn(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	_, err = conn.ExecContext(t.Context(), "CREATE TABLE probe (value INTEGER)")
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), "INSERT INTO probe VALUES (42)")
	require.NoError(t, err)

	e := echo.New()
	e.POST("/v1/database/query", Query)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/database/query",
		strings.NewReader(`{"sql":"SELECT value FROM probe"}`))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "%s", rec.Body.String())
	var reply dbsvc.QueryResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &reply))
	require.True(t, reply.ReadOnly)
	require.Equal(t, [][]any{{float64(42)}}, reply.Rows)

	// A native statement failure must identify its stage and result code
	// without disclosing the table name from the driver error.
	missing := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/database/query",
		strings.NewReader(`{"sql":"SELECT * FROM private_missing_table"}`))
	missing.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	failure := httptest.NewRecorder()
	e.ServeHTTP(failure, missing)
	require.Equal(t, http.StatusInternalServerError, failure.Code)
	require.JSONEq(t, `{"message":"failed to execute query (execute:dqlite_1)"}`, failure.Body.String())

	// Sever the idle read connection's underlying dqlite session without
	// informing database/sql so the pool serves a stale connection (matching a
	// post-failover / reset socket). POST /v1/database/query must discard it
	// on driver.ErrBadConn and succeed on a fresh connection.
	readPool, err := db.ReadConnectionPool(router.Catalog())
	require.NoError(t, err)
	staleConn, err := readPool.Conn(t.Context())
	require.NoError(t, err)
	require.NoError(t, staleConn.Raw(func(raw any) error {
		return raw.(driver.Conn).Close()
	}))
	require.NoError(t, staleConn.Close())

	retryReq := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/database/query",
		strings.NewReader(`{"sql":"SELECT value FROM probe"}`))
	retryReq.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	retryRec := httptest.NewRecorder()
	e.ServeHTTP(retryRec, retryReq)
	require.Equal(t, http.StatusOK, retryRec.Code, "%s", retryRec.Body.String())
	var retryReply dbsvc.QueryResponse
	require.NoError(t, json.Unmarshal(retryRec.Body.Bytes(), &retryReply))
	require.True(t, retryReply.ReadOnly)
	require.Equal(t, [][]any{{float64(42)}}, retryReply.Rows)

	_, err = conn.ExecContext(t.Context(), "INSERT INTO probe VALUES (43)")
	require.NoError(t, err, "the writer remains available to its holder after inspection")
}
