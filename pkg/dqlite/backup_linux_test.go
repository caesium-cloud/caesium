//go:build linux

package dqlite

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestNativeBackupImages(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	app := startTunedNode(t, ctx, t.TempDir(), reserveLoopbackAddress(t, ctx, "127.0.0.1"), nil)
	defer func() { require.NoError(t, app.Close()) }()
	names := []string{"caesium", "caesium_hot_00", "caesium_hot_01", "caesium_history"}
	for _, name := range names {
		pool, err := app.Open(ctx, name)
		require.NoError(t, err)
		_, err = pool.ExecContext(ctx, "CREATE TABLE sample (n INTEGER PRIMARY KEY)")
		require.NoError(t, err)
		require.NoError(t, pool.Close())
	}
	// An oversized cluster must fail preflight even if it could not get
	// the final reservation. A busy last shard must release earlier locks.
	history, err := app.Open(ctx, names[len(names)-1])
	require.NoError(t, err)
	history.SetMaxOpenConns(1)
	defer history.Close()
	_, err = history.ExecContext(ctx, "BEGIN IMMEDIATE")
	require.NoError(t, err)
	_, err = history.ExecContext(ctx, "INSERT INTO sample VALUES (2)")
	require.NoError(t, err)
	_, _, err = backupImages(ctx, app, names, 1)
	require.ErrorContains(t, err, "budget")
	partial, _, retry, err := backupAttempt(ctx, app, names, 1<<20)
	require.ErrorContains(t, err, "reserve caesium_history")
	require.True(t, retry)
	require.Nil(t, partial)
	first, err := app.Open(ctx, names[0])
	require.NoError(t, err)
	defer first.Close()
	_, err = first.ExecContext(ctx, "INSERT INTO sample VALUES (3)")
	require.NoError(t, err)

	busy, stop := context.WithTimeout(ctx, 150*time.Millisecond)
	partial, _, err = backupImages(busy, app, names, 1<<20)
	stop()
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Nil(t, partial)
	released := make(chan error, 1)
	go func() {
		time.Sleep(100 * time.Millisecond)
		_, err := history.ExecContext(ctx, "ROLLBACK")
		released <- err
	}()
	images, captured, err := backupImages(ctx, app, names, 1<<20)
	require.NoError(t, <-released)
	require.NoError(t, err)
	require.False(t, captured.IsZero())
	require.Len(t, images, len(names))
	for _, name := range names {
		require.Equal(t, "SQLite format 3\x00", string(images[name][:16]))
		pool, err := app.Open(ctx, name)
		require.NoError(t, err)
		_, err = pool.ExecContext(ctx, "INSERT INTO sample VALUES (1)")
		require.NoError(t, err)
		require.NoError(t, pool.Close())
	}
}

func TestBackupReservationDeadlineReleasesWriter(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	app := startTunedNode(t, ctx, t.TempDir(), reserveLoopbackAddress(t, ctx, "127.0.0.1"), nil)
	defer app.Close()
	pool, err := app.Open(ctx, "caesium")
	require.NoError(t, err)
	defer pool.Close()
	conn, err := pool.Conn(ctx)
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.ExecContext(ctx, "CREATE TABLE sample(n INTEGER)")
	require.NoError(t, err)
	retry, err := withBackupReservations(ctx, []string{"caesium"}, []*sql.Conn{conn}, func(capture context.Context) error {
		deadline, ok := capture.Deadline()
		require.True(t, ok)
		require.LessOrEqual(t, time.Until(deadline)+backupCleanupWindow, 1800*time.Millisecond)
		<-capture.Done()
		return capture.Err()
	})
	require.False(t, retry)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	_, err = pool.ExecContext(ctx, "INSERT INTO sample VALUES (1)")
	require.NoError(t, err)
}
