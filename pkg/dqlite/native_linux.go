//go:build linux

package dqlite

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/caesium-cloud/caesium/internal/metrics"
	"github.com/caesium-cloud/caesium/pkg/env"
	"github.com/caesium-cloud/caesium/pkg/log"
	godqlite "github.com/canonical/go-dqlite/v3"
	dqliteapp "github.com/canonical/go-dqlite/v3/app"
	"github.com/canonical/go-dqlite/v3/client"
)

var (
	appMu      sync.Mutex
	currentApp atomic.Pointer[dqliteapp.App]
)

// Supported reports whether this binary links the native embedded dqlite engine.
func Supported() bool {
	return true
}

// OpenSQLDB opens an additional *sql.DB pool to the named database on the
// already-running native dqlite app.
func OpenSQLDB(ctx context.Context, name string) (*sql.DB, error) {
	dqApp := currentApp.Load()
	if dqApp == nil {
		return nil, ErrNoNativeApp
	}
	return dqApp.Open(ctx, name)
}

func openNativeConn(ctx context.Context, databaseName string) (*sql.DB, error) {
	logFunc := func(l client.LogLevel, format string, a ...any) {
		// log info by default
		fn := log.Info

		switch l {
		case client.LogDebug:
			if !log.DebugEnabled() {
				return
			}
			fn = log.Debug
		case client.LogInfo:
		case client.LogWarn:
			fn = log.Warn
		case client.LogError:
			fn = log.Error
		}

		msg := fmt.Sprintf(format, a...)
		emit, suppressed := shouldLogDqliteWarning(l, msg)
		if !emit {
			return
		}
		fields := dqliteLogFields(l, msg)
		if suppressed > 0 {
			fields = append(fields, "suppressed_count", suppressed)
		}
		fn("dqlite", fields...)
	}

	dqApp, err := nativeApp(ctx, logFunc)
	if err != nil {
		return nil, err
	}

	return dqApp.Open(ctx, databaseName)
}

func nativeApp(ctx context.Context, logFunc func(client.LogLevel, string, ...any)) (*dqliteapp.App, error) {
	if dqApp := currentApp.Load(); dqApp != nil {
		return dqApp, nil
	}

	appMu.Lock()
	defer appMu.Unlock()

	if dqApp := currentApp.Load(); dqApp != nil {
		return dqApp, nil
	}

	vars := env.Variables()
	opts, err := nativeAppOptions(vars, logFunc)
	if err != nil {
		return nil, err
	}

	// A StatefulSet pod keeps its PVC across replacement but not its IP, while
	// dqlite records the node's advertised address inside that PVC. openNativeApp
	// reconciles a data directory created at a different address and puts this
	// node back in the raft configuration before waiting on readiness (#493).
	dqApp, err := openNativeApp(ctx, vars.DatabasePath, vars.NodeAddress, vars.DatabaseNodes, vars.DatabaseBootstrapPeers, opts...)
	if err != nil {
		return nil, err
	}

	currentApp.Store(dqApp)
	return dqApp, nil
}

// nativeAppOptions is the single option set every start of the local dqlite
// node uses, including the restarts openNativeApp performs while repairing a
// changed address.
func nativeAppOptions(vars env.Environment, logFunc func(client.LogLevel, string, ...any)) ([]dqliteapp.Option, error) {
	params, err := snapshotParams(vars.DatabaseSnapshotThreshold, vars.DatabaseSnapshotTrailing)
	if err != nil {
		return nil, err
	}
	return []dqliteapp.Option{
		dqliteapp.WithAddress(vars.NodeAddress),
		dqliteapp.WithCluster(vars.DatabaseNodes),
		dqliteapp.WithVoters(vars.DatabaseVoters),
		dqliteapp.WithStandBys(vars.DatabaseStandbys),
		dqliteapp.WithLogFunc(logFunc),
		dqliteapp.WithBusyTimeout(dqliteBusyTimeout),
		dqliteapp.WithSnapshotParams(params),
	}, nil
}

// snapshotParams bounds the Raft log this node retains. dqlite holds every
// retained entry in memory until a snapshot releases it (and loads everything
// retained on disk when it restarts), so without explicit parameters the node
// ran with dqlite's trailing 8192 entries, a bound of ~1.26 GB at the catalog
// write sizes F2 measured. See env.DefaultDatabaseSnapshotTrailing for the
// budget and the trade-off: a follower that falls more than trailing entries
// behind the leader's latest snapshot is caught up by a full snapshot install.
//
// The strategy is static on purpose. dqlite's dynamic strategy trims only the
// in-memory log; segment files on disk — and so what a restarting node loads
// back into memory — still follow the trailing count.
func snapshotParams(threshold, trailing int) (godqlite.SnapshotParams, error) {
	if threshold == 0 && trailing == 0 {
		// A zero Environment (env.Process never ran) must not silently fall
		// back to dqlite's unbounded-by-memory defaults.
		threshold, trailing = env.DefaultDatabaseSnapshotThreshold, env.DefaultDatabaseSnapshotTrailing
	}
	if err := env.ValidateDatabaseSnapshotParams(threshold, trailing); err != nil {
		return godqlite.SnapshotParams{}, fmt.Errorf("dqlite: %w", err)
	}
	return godqlite.SnapshotParams{
		Threshold: uint64(threshold),
		Trailing:  uint64(trailing),
		Strategy:  godqlite.TrailingStrategyStatic,
	}, nil
}

// Cluster returns the current dqlite cluster membership from the leader.
func Cluster(ctx context.Context) ([]ClusterNode, error) {
	start := time.Now()
	defer func() {
		metrics.DqliteRPCDurationSeconds.WithLabelValues("cluster").Observe(time.Since(start).Seconds())
	}()
	dqApp := currentApp.Load()
	if dqApp == nil {
		return nil, ErrNoNativeApp
	}

	cli, err := dqApp.FindLeader(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = cli.Close() }()

	leader, err := cli.Leader(ctx)
	if err != nil {
		return nil, err
	}
	nodes, err := cli.Cluster(ctx)
	if err != nil {
		return nil, err
	}

	cluster := make([]ClusterNode, 0, len(nodes))
	for _, node := range nodes {
		cluster = append(cluster, ClusterNode{
			ID: node.ID,
			// A single-member cluster whose pod was replaced keeps its previous
			// address in the raft configuration: there is no leader to route a
			// membership change through, and rewriting the configuration
			// locally is never this node's call to make. Nothing dials that
			// entry, but reporting it would be a lie, so substitute the address
			// this node is really listening on for its own ID (#493).
			Address:  localAddress(dqApp, node),
			Role:     node.Role.String(),
			IsLeader: leader != nil && node.ID == leader.ID,
		})
	}
	return cluster, nil
}

// localAddress returns the address a cluster member should be reported at,
// preferring what this process knows about itself over what the raft
// configuration records.
func localAddress(dqApp *dqliteapp.App, node client.NodeInfo) string {
	if dqApp != nil && node.ID == dqApp.ID() {
		return dqApp.Address()
	}
	return node.Address
}

func localNodeAddress(node client.NodeInfo) string {
	return localAddress(currentApp.Load(), node)
}

// IsLocalLeader reports whether this process hosts the current dqlite leader.
func IsLocalLeader(ctx context.Context) (bool, error) {
	start := time.Now()
	defer func() {
		metrics.DqliteRPCDurationSeconds.WithLabelValues("is_local_leader").Observe(time.Since(start).Seconds())
	}()
	dqApp := currentApp.Load()
	if dqApp == nil {
		return false, ErrNoNativeApp
	}

	cli, err := dqApp.FindLeader(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = cli.Close() }()

	leader, err := cli.Leader(ctx)
	if err != nil {
		return false, err
	}
	// Compare node IDs: the ID is this node's stable identity across a pod
	// replacement, while the address recorded in the raft configuration can
	// lag behind it (#493).
	return leader != nil && leader.ID == dqApp.ID(), nil
}
