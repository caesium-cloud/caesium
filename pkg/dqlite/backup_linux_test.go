//go:build linux

package dqlite

import (
	"context"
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
	// A conflicting transaction on the last shard must fail the entire cut
	// and leave the first three databases available for the next capture.
	history, err := app.Open(ctx, names[len(names)-1])
	require.NoError(t, err)
	history.SetMaxOpenConns(1)
	defer history.Close()
	_, err = history.ExecContext(ctx, "BEGIN IMMEDIATE")
	require.NoError(t, err)
	_, err = history.ExecContext(ctx, "INSERT INTO sample VALUES (2)")
	require.NoError(t, err)
	busy, stop := context.WithTimeout(ctx, 2*time.Second)
	partial, _, err := backupImages(busy, app, names, 1<<20)
	stop()
	require.ErrorContains(t, err, "reserve caesium_history")
	require.Nil(t, partial)
	_, err = history.ExecContext(ctx, "ROLLBACK")
	require.NoError(t, err)

	_, _, err = backupImages(ctx, app, names, 1)
	require.ErrorContains(t, err, "budget")
	images, captured, err := backupImages(ctx, app, names, 1<<20)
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
