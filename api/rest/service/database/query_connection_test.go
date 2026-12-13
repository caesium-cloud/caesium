package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestQueryLeavesPoolWritable(t *testing.T) {
	for _, tc := range []struct {
		name        string
		cancelQuery bool
		refuseReset bool
		wantStage   string
	}{
		{"healthy query", false, false, ""},
		{"canceled query", true, false, queryStageExecute},
		{"reset failed after reading rows", false, true, queryStageCleanup},
		{"reset failed after query error", true, true, queryStageExecute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gdb, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "catalog.db")), &gorm.Config{})
			require.NoError(t, err)
			pool, err := gdb.DB()
			require.NoError(t, err)
			t.Cleanup(func() { _ = pool.Close() })
			pool.SetMaxOpenConns(1)
			_, err = pool.ExecContext(t.Context(), "CREATE TABLE probe (value INTEGER)")
			require.NoError(t, err)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			conn, err := pool.Conn(ctx)
			require.NoError(t, err)
			var original *sqlite3.SQLiteConn
			require.NoError(t, conn.Raw(func(raw any) error {
				original = raw.(*sqlite3.SQLiteConn)
				original.RegisterAuthorizer(func(op int, name, arg, _ string) int {
					if tc.cancelQuery && op == sqlite3.SQLITE_SELECT {
						cancel()
						return sqlite3.SQLITE_DENY
					}
					if tc.refuseReset && op == sqlite3.SQLITE_PRAGMA && name == "query_only" && strings.EqualFold(arg, "off") {
						return sqlite3.SQLITE_DENY
					}
					return sqlite3.SQLITE_OK
				})
				return nil
			}))
			require.NoError(t, conn.Close())

			resp, err := NewWithDB(ctx, gdb).Query(QueryRequest{SQL: "SELECT 1"})
			if tc.wantStage == "" {
				require.NoError(t, err)
				require.Equal(t, 1, resp.RowCount)
			} else {
				require.Equal(t, tc.wantStage, QueryStage(err))
				require.Nil(t, resp)
			}
			_, err = pool.ExecContext(t.Context(), "INSERT INTO probe VALUES (1)")
			require.NoError(t, err, "the next pool user must be able to write")
			next, err := pool.Conn(t.Context())
			require.NoError(t, err)
			defer next.Close()
			require.NoError(t, next.Raw(func(raw any) error {
				require.Equal(t, !tc.refuseReset, raw == original, "reuse only a restored connection")
				return nil
			}))
		})
	}
}

type badConnScriptConnector struct {
	onPragma func(attempt int32) error
	onQuery  func(attempt int32) error
	onReset  func(attempt int32) error
	attempts atomic.Int32
	resets   atomic.Int32
}

func (c *badConnScriptConnector) Connect(context.Context) (driver.Conn, error) {
	return &badConnScriptConn{connector: c}, nil
}

func (c *badConnScriptConnector) Driver() driver.Driver { return nil }

type badConnScriptConn struct {
	connector *badConnScriptConnector
}

func (c *badConnScriptConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *badConnScriptConn) Close() error                        { return nil }
func (c *badConnScriptConn) Begin() (driver.Tx, error)           { return nil, errors.New("unused") }

func (c *badConnScriptConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	if strings.EqualFold(strings.TrimSpace(query), "PRAGMA query_only = OFF") {
		c.connector.resets.Add(1)
		if c.connector.onReset != nil {
			if err := c.connector.onReset(c.connector.attempts.Load()); err != nil {
				return nil, err
			}
		}
		return driver.RowsAffected(0), nil
	}
	attempt := c.connector.attempts.Add(1)
	if c.connector.onPragma != nil {
		if err := c.connector.onPragma(attempt); err != nil {
			return nil, err
		}
	}
	return driver.RowsAffected(0), nil
}

func (c *badConnScriptConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(strings.ToLower(query), "sqlite_version") {
		return &singleStringRows{value: "3.45.0"}, nil
	}
	attempt := c.connector.attempts.Load()
	if c.connector.onQuery != nil {
		if err := c.connector.onQuery(attempt); err != nil {
			return nil, err
		}
	}
	return &singleIntRows{value: int64(attempt)}, nil
}

type singleStringRows struct {
	value string
	done  bool
}

func (r *singleStringRows) Columns() []string { return []string{"sqlite_version()"} }
func (r *singleStringRows) Close() error      { return nil }
func (r *singleStringRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = r.value
	return nil
}

type singleIntRows struct {
	value int64
	done  bool
}

func (r *singleIntRows) Columns() []string { return []string{"value"} }
func (r *singleIntRows) Close() error      { return nil }
func (r *singleIntRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = r.value
	return nil
}

func TestQueryRetriesDriverErrBadConnOnly(t *testing.T) {
	lockedErr := errors.New("database is locked")

	for _, tc := range []struct {
		name         string
		onPragma     func(int32) error
		onQuery      func(int32) error
		onReset      func(int32) error
		wantAttempts int32
		wantResets   int32
		wantErr      error
		wantResetErr error
		wantStage    string
		wantVal      int64
	}{
		{
			name: "recovers after bad conn on pragma",
			onPragma: func(attempt int32) error {
				if attempt == 1 {
					return driver.ErrBadConn
				}
				return nil
			},
			wantAttempts: 2,
			wantResets:   1,
			wantVal:      2,
		},
		{
			name: "recovers after two bad conns on query without resetting dead conns",
			onQuery: func(attempt int32) error {
				if attempt <= 2 {
					return driver.ErrBadConn
				}
				return nil
			},
			wantAttempts: 3,
			wantResets:   1,
			wantVal:      3,
		},
		{
			name: "fails after retry budget exhausted",
			onPragma: func(int32) error {
				return driver.ErrBadConn
			},
			wantAttempts: 3,
			wantResets:   0,
			wantErr:      driver.ErrBadConn,
			wantStage:    queryStageGuard,
		},
		{
			name: "does not retry non-ErrBadConn errors",
			onQuery: func(int32) error {
				return lockedErr
			},
			wantAttempts: 1,
			wantResets:   1,
			wantErr:      lockedErr,
			wantStage:    queryStageExecute,
		},
		{
			name: "does not retry a locked query after a bad conn during reset",
			onQuery: func(attempt int32) error {
				if attempt == 1 {
					return lockedErr
				}
				return nil
			},
			onReset: func(attempt int32) error {
				if attempt == 1 {
					return driver.ErrBadConn
				}
				return nil
			},
			wantAttempts: 1,
			wantResets:   1,
			wantErr:      lockedErr,
			wantResetErr: driver.ErrBadConn,
			wantStage:    queryStageExecute,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			connector := &badConnScriptConnector{
				onPragma: tc.onPragma,
				onQuery:  tc.onQuery,
				onReset:  tc.onReset,
			}
			sqlDB := sql.OpenDB(connector)
			t.Cleanup(func() { _ = sqlDB.Close() })

			gdb, err := gorm.Open(sqlite.Dialector{Conn: sqlDB}, &gorm.Config{})
			require.NoError(t, err)

			resp, err := NewWithDB(t.Context(), gdb).Query(QueryRequest{SQL: "SELECT 1"})
			require.Equal(t, tc.wantAttempts, connector.attempts.Load())
			require.Equal(t, tc.wantResets, connector.resets.Load())
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				if tc.wantResetErr != nil {
					require.ErrorIs(t, err, tc.wantResetErr)
					require.Equal(t, "failed to execute query (execute, cleanup:bad_connection)", FailedQueryMessage(err))
				}
				require.Equal(t, tc.wantStage, QueryStage(err))
				require.Nil(t, resp)
				return
			}
			require.NoError(t, err)
			require.Equal(t, 1, resp.RowCount)
			require.Equal(t, [][]any{{tc.wantVal}}, resp.Rows)
		})
	}
}
