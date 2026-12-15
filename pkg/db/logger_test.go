package db

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/caesium-cloud/caesium/internal/metrics"
	metrictestutil "github.com/caesium-cloud/caesium/internal/metrics/testutil"
	"github.com/caesium-cloud/caesium/pkg/dbtrace"
	"github.com/caesium-cloud/caesium/pkg/log"
	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func TestLoggerTraceSkipsSQLRenderWhenTraceAndDebugDisabled(t *testing.T) {
	dbtrace.Reset()
	prevTrace := dbtrace.Enabled()
	prevLevel := log.GetLevel()
	t.Cleanup(func() {
		dbtrace.SetEnabled(prevTrace)
		dbtrace.Reset()
		_ = log.SetConsoleLevel("")
		_ = log.SetLevel(prevLevel.String())
	})

	require.NoError(t, log.SetConsoleLevel(""))
	require.NoError(t, log.SetLevel("info"))
	dbtrace.SetEnabled(false)

	l := NewLogger().LogMode(gormlogger.Warn)
	called := 0
	fc := func() (string, int64) {
		called++
		return "SELECT 1", 1
	}

	l.Trace(context.Background(), time.Now(), fc, nil)
	require.Equal(t, 0, called, "fast query with trace/debug off must not call fc")
	require.Empty(t, dbtrace.Recent(4))

	l.Trace(context.Background(), time.Now(), fc, gorm.ErrRecordNotFound)
	require.Equal(t, 0, called, "record not found with trace/debug off must not call fc")

	// Enabling dbtrace renders and records without requiring debug logging.
	dbtrace.SetEnabled(true)
	l.Trace(context.Background(), time.Now(), fc, nil)
	require.Equal(t, 1, called)
	recent := dbtrace.Recent(4)
	require.Len(t, recent, 1)
	require.Equal(t, "SELECT 1", recent[0].SQL)

	// Slow queries and real errors still render when dbtrace is off.
	dbtrace.SetEnabled(false)
	l.Trace(context.Background(), time.Now().Add(-time.Second), fc, nil)
	require.Equal(t, 2, called)

	l.Trace(context.Background(), time.Now(), fc, errors.New("boom"))
	require.Equal(t, 3, called)
}

func TestClassifySQLOpAndPoolMetrics(t *testing.T) {
	require.Equal(t, "select", classifySQLOp("  select * from jobs"))
	require.Equal(t, "insert", classifySQLOp("INSERT INTO jobs VALUES (1)"))
	require.Equal(t, "update", classifySQLOp("UPDATE jobs SET paused = 1"))
	require.Equal(t, "delete", classifySQLOp("DELETE FROM jobs"))
	require.Equal(t, "begin", classifySQLOp("BEGIN IMMEDIATE"))
	require.Equal(t, "other", classifySQLOp("PRAGMA user_version"))
	require.Equal(t, "other", classifySQLOp("SELECTIVE"))

	sqlDB, err := sql.Open("sqlite3", ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })

	pool := newRWSplitConnPool(sqlDB, sqlDB)
	beforeRead := metrictestutil.CounterValue(t, metrics.DBPoolStatementsTotal, "read", "select")
	beforeWrite := metrictestutil.CounterValue(t, metrics.DBPoolStatementsTotal, "write", "other")

	rows, err := pool.QueryContext(context.Background(), "SELECT 1")
	require.NoError(t, err)
	require.NoError(t, rows.Close())

	_, err = pool.ExecContext(context.Background(), "CREATE TABLE t (id INTEGER)")
	require.NoError(t, err)

	require.Equal(t, beforeRead+1, metrictestutil.CounterValue(t, metrics.DBPoolStatementsTotal, "read", "select"))
	require.Equal(t, beforeWrite+1, metrictestutil.CounterValue(t, metrics.DBPoolStatementsTotal, "write", "other"))
}
