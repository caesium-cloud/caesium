//go:build linux

package dqlite

import (
	"context"
	"net"
	"testing"
	"time"

	dqliteapp "github.com/canonical/go-dqlite/v3/app"
	"github.com/canonical/go-dqlite/v3/client"
	"github.com/stretchr/testify/require"
)

func reserveLoopbackAddress(t *testing.T, ctx context.Context, host string) string {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", net.JoinHostPort(host, "0"))
	require.NoError(t, err)
	addr := listener.Addr().String()
	require.NoError(t, listener.Close())
	return addr
}

// TestLeaderCloseImmediatelyAfterCommitSurvivesRestart exercises the native
// Go/cgo/libuv/libdqlite shutdown-after-commit and address-repair restart path
// behind issue #587 (deterministic delayed-append shutdown coverage lives in
// build/patches/dqlite-append-truncate.patch's
// replication/closeLeaderWithPendingCommittedAppend test).
func TestLeaderCloseImmediatelyAfterCommitSurvivesRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()

	dirs := []string{t.TempDir(), t.TempDir(), t.TempDir()}
	addrs := []string{
		reserveLoopbackAddress(t, ctx, "127.0.0.1"),
		reserveLoopbackAddress(t, ctx, "127.0.0.1"),
		reserveLoopbackAddress(t, ctx, "127.0.0.1"),
	}
	apps := make([]*dqliteapp.App, len(dirs))
	defer func() {
		for _, app := range apps {
			if app != nil {
				_ = app.Close()
			}
		}
	}()
	for idx := range dirs {
		var seeds []string
		if idx > 0 {
			seeds = addrs[:1]
		}
		apps[idx] = startNode(t, ctx, dirs[idx], addrs[idx], seeds)
	}

	// Discover the leader before the write burst so Close() runs immediately
	// after the final commit without extra discovery round trips giving the
	// leader's local disk append extra time to drain.
	cli, err := apps[1].FindLeader(ctx)
	require.NoError(t, err)
	leader, err := cli.Leader(ctx)
	require.NoError(t, err)
	require.NoError(t, cli.Close())
	require.NotNil(t, leader)

	leaderIdx := -1
	for idx, app := range apps {
		if app.ID() == leader.ID {
			leaderIdx = idx
			break
		}
	}
	require.NotEqual(t, -1, leaderIdx)
	leaderID := apps[leaderIdx].ID()

	db, err := apps[1].Open(ctx, "leader_close_commit")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	_, err = db.ExecContext(ctx, "CREATE TABLE items (n INT)")
	require.NoError(t, err)
	for i := 1; i <= 5; i++ {
		_, err = db.ExecContext(ctx, "INSERT INTO items VALUES (?)", i)
		require.NoError(t, err)
	}

	require.NoError(t, apps[leaderIdx].Close())
	apps[leaderIdx] = nil

	// Restart the closed leader at a new address and confirm the cluster heals
	// with all committed rows intact.
	newAddr := reserveLoopbackAddress(t, ctx, "127.0.0.2")
	var seeds []string
	for idx, addr := range addrs {
		if idx != leaderIdx {
			seeds = append(seeds, addr)
		}
	}
	apps[leaderIdx], err = restartNode(t, ctx, dirs[leaderIdx], newAddr, seeds)
	require.NoError(t, err)

	members := clusterMembers(t, ctx, apps[leaderIdx])
	require.Len(t, members, 3)
	require.Equal(t, newAddr, members[leaderID].Address)
	require.Equal(t, client.Voter, members[leaderID].Role)

	rejoinedDB, err := apps[leaderIdx].Open(ctx, "leader_close_commit")
	require.NoError(t, err)
	defer func() { _ = rejoinedDB.Close() }()

	var count int
	require.NoError(t, rejoinedDB.QueryRowContext(ctx, "SELECT count(*) FROM items").Scan(&count))
	require.Equal(t, 5, count)
}
