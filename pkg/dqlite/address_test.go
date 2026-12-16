//go:build linux

package dqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	dqliteapp "github.com/canonical/go-dqlite/v3/app"
	"github.com/canonical/go-dqlite/v3/client"
	"github.com/stretchr/testify/require"
)

func writeYAML(t *testing.T, path string, body string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
}

func readStore(t *testing.T, dir string) []client.NodeInfo {
	t.Helper()
	store, err := client.NewYamlNodeStore(filepath.Join(dir, clusterFileName))
	require.NoError(t, err)
	members, err := store.Get(context.Background())
	require.NoError(t, err)
	return members
}

func TestReconcilePersistedNodeAddressIsANoop(t *testing.T) {
	t.Run("uninitialized data directory", func(t *testing.T) {
		migration, err := reconcilePersistedNodeAddress(t.TempDir(), "10.0.0.1:9001", nil)
		require.NoError(t, err)
		require.Nil(t, migration)
	})

	t.Run("address unchanged", func(t *testing.T) {
		dir := t.TempDir()
		writeYAML(t, filepath.Join(dir, infoFileName), "ID: 42\nAddress: 10.0.0.1:9001\nRole: 0\n")
		writeYAML(t, filepath.Join(dir, clusterFileName), "- ID: 42\n  Address: 10.0.0.1:9001\n  Role: 0\n")

		migration, err := reconcilePersistedNodeAddress(dir, "10.0.0.1:9001", nil)
		require.NoError(t, err)
		require.Nil(t, migration)
	})

	t.Run("no configured address", func(t *testing.T) {
		dir := t.TempDir()
		writeYAML(t, filepath.Join(dir, infoFileName), "ID: 42\nAddress: 10.0.0.1:9001\nRole: 0\n")

		migration, err := reconcilePersistedNodeAddress(dir, "", nil)
		require.NoError(t, err)
		require.Nil(t, migration)
	})
}

func TestReconcilePersistedNodeAddressRewritesIdentityAndStore(t *testing.T) {
	dir := t.TempDir()
	writeYAML(t, filepath.Join(dir, infoFileName), "ID: 42\nAddress: 10.244.0.10:9001\nRole: 0\n")
	writeYAML(t, filepath.Join(dir, clusterFileName), ""+
		"- ID: 7\n  Address: 10.244.0.8:9001\n  Role: 0\n"+
		"- ID: 9\n  Address: 10.244.0.9:9001\n  Role: 2\n"+
		"- ID: 42\n  Address: 10.244.0.10:9001\n  Role: 2\n")

	seeds := []string{
		"caesium-0.caesium-headless.default.svc.cluster.local:9001",
		"10.244.0.9:9001", // already known; must not be duplicated
	}

	migration, err := reconcilePersistedNodeAddress(dir, "10.244.0.45:9001", seeds)
	require.NoError(t, err)
	require.NotNil(t, migration)
	require.Equal(t, uint64(42), migration.ID)
	require.Equal(t, "10.244.0.10:9001", migration.OldAddress)
	require.Equal(t, "10.244.0.45:9001", migration.NewAddress)

	info, ok, err := readNodeIdentity(dir)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, uint64(42), info.ID)
	require.Equal(t, "10.244.0.45:9001", info.Address)

	members := readStore(t, dir)
	addresses := make(map[uint64]string, len(members))
	var seedAddrs []string
	for _, member := range members {
		if member.ID == 0 {
			seedAddrs = append(seedAddrs, member.Address)
			continue
		}
		addresses[member.ID] = member.Address
	}
	require.Equal(t, map[uint64]string{
		7:  "10.244.0.8:9001",
		9:  "10.244.0.9:9001",
		42: "10.244.0.45:9001",
	}, addresses)
	require.Equal(t, []string{"caesium-0.caesium-headless.default.svc.cluster.local:9001"}, seedAddrs)

	// Reconciling again is a no-op now that the identity matches.
	again, err := reconcilePersistedNodeAddress(dir, "10.244.0.45:9001", seeds)
	require.NoError(t, err)
	require.Nil(t, again)
}

func TestReconcilePersistedNodeAddressRejectsHalfInitializedDirectory(t *testing.T) {
	dir := t.TempDir()
	writeYAML(t, filepath.Join(dir, infoFileName), "ID: 42\nAddress: 10.0.0.1:9001\nRole: 0\n")

	_, err := reconcilePersistedNodeAddress(dir, "10.0.0.2:9001", nil)
	require.ErrorContains(t, err, clusterFileName)
}

// startNode boots a bare dqlite app, the way go-dqlite would without any of the
// reconciliation in this package.
func startNode(t *testing.T, ctx context.Context, dir, address string, cluster []string) *dqliteapp.App {
	t.Helper()
	opts := []dqliteapp.Option{dqliteapp.WithAddress(address)}
	if len(cluster) > 0 {
		opts = append(opts, dqliteapp.WithCluster(cluster))
	}
	app, err := dqliteapp.New(dir, opts...)
	require.NoError(t, err)

	readyCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	err = app.Ready(readyCtx)
	if err != nil {
		_ = app.Close()
	}
	require.NoError(t, err)
	return app
}

// restartNode reopens a data directory the way cmd/start does, through the
// reconciliation this package installs.
func restartNode(t *testing.T, ctx context.Context, dir, address string, seeds []string) (*dqliteapp.App, error) {
	t.Helper()
	opts := []dqliteapp.Option{dqliteapp.WithAddress(address)}
	if len(seeds) > 0 {
		opts = append(opts, dqliteapp.WithCluster(seeds))
	}
	openCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	return openNativeApp(openCtx, dir, address, seeds, nil, opts...)
}

func clusterMembers(t *testing.T, ctx context.Context, app *dqliteapp.App) map[uint64]client.NodeInfo {
	t.Helper()
	cli, err := app.FindLeader(ctx)
	require.NoError(t, err)
	defer func() { _ = cli.Close() }()
	members, err := cli.Cluster(ctx)
	require.NoError(t, err)

	byID := make(map[uint64]client.NodeInfo, len(members))
	for _, member := range members {
		byID[member.ID] = member
	}
	return byID
}

// TestDqliteRefusesToStartAtANewAddress pins the upstream behaviour this whole
// file exists for: go-dqlite fails hard when a data directory created at one
// address is handed another. That is what crash-looped a replaced StatefulSet
// pod in issue #493.
func TestDqliteRefusesToStartAtANewAddress(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	dir := t.TempDir()
	app := startNode(t, ctx, dir, "127.0.0.1:9401", nil)
	require.NoError(t, app.Close())

	_, err := dqliteapp.New(dir, dqliteapp.WithAddress("127.0.0.2:9401"))
	require.ErrorContains(t, err, `address "127.0.0.1:9401" in info.yaml does not match "127.0.0.2:9401"`)
}

// TestSoleMemberRejoinsAtNewAddress covers a single-replica deployment whose
// pod is replaced: there is no leader to route a membership change through, so
// the raft configuration has to be rewritten locally.
func TestSoleMemberRejoinsAtNewAddress(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	dir := t.TempDir()
	oldAddr, newAddr := "127.0.0.1:9411", "127.0.0.2:9411"

	app := startNode(t, ctx, dir, oldAddr, nil)
	id := app.ID()
	db, err := app.Open(ctx, "test")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "CREATE TABLE durable (n INT)")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "INSERT INTO durable VALUES (7)")
	require.NoError(t, err)
	require.NoError(t, db.Close())
	require.NoError(t, app.Close())

	app, err = restartNode(t, ctx, dir, newAddr, nil)
	require.NoError(t, err)
	defer func() { _ = app.Close() }()
	require.Equal(t, id, app.ID())

	members := clusterMembers(t, ctx, app)
	require.Len(t, members, 1)
	require.Equal(t, newAddr, members[id].Address)

	db, err = app.Open(ctx, "test")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	var n int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT n FROM durable").Scan(&n))
	require.Equal(t, 7, n)

	// go-dqlite refreshes cluster.yaml from the raft configuration, so a stale
	// self address is not inert: it poisons the discovery cache and the SQL
	// driver above would never find the leader. Leadership is also recognised
	// by node ID rather than by an address that can go stale.
	require.NoFileExists(t, filepath.Join(dir, repairFileName))

	cli, err := app.FindLeader(ctx)
	require.NoError(t, err)
	defer func() { _ = cli.Close() }()
	leader, err := cli.Leader(ctx)
	require.NoError(t, err)
	require.NotNil(t, leader)
	require.Equal(t, id, leader.ID, "leadership must be recognised by node ID")
	require.Equal(t, newAddr, localAddress(app, members[id]))
}

// TestStaleSingletonCacheNeverForcesRecovery is the review finding behind the
// authoritative-membership rule: cluster.yaml is a discovery cache go-dqlite
// refreshes on a 30s timer, so a bootstrap node can still hold a singleton copy
// long after two peers joined and became voters. Replacing that pod must never
// rewrite the raft configuration down to one member — that would fork a live
// cluster — so this test freezes the cache back to a singleton and requires the
// node to rejoin the real three-member cluster instead.
func TestStaleSingletonCacheNeverForcesRecovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	dirs := []string{t.TempDir(), t.TempDir(), t.TempDir()}
	addrs := []string{"127.0.0.1:9441", "127.0.0.1:9442", "127.0.0.1:9443"}
	apps := make([]*dqliteapp.App, len(dirs))
	for idx := range dirs {
		var seeds []string
		if idx > 0 {
			seeds = addrs[:1]
		}
		apps[idx] = startNode(t, ctx, dirs[idx], addrs[idx], seeds)
	}
	defer func() {
		for _, app := range apps {
			if app != nil {
				_ = app.Close()
			}
		}
	}()

	db, err := apps[1].Open(ctx, "test")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	_, err = db.ExecContext(ctx, "CREATE TABLE durable (n INT)")
	require.NoError(t, err)

	bootstrap := apps[0].ID()
	require.Len(t, clusterMembers(t, ctx, apps[1]), 3)

	// Replace the bootstrap node, and hand it back the singleton discovery
	// cache it held before its peers joined.
	require.NoError(t, apps[0].Close())
	apps[0] = nil

	newAddr := "127.0.0.2:9441"
	writeYAML(t, filepath.Join(dirs[0], clusterFileName),
		fmt.Sprintf("- ID: %d\n  Address: %s\n  Role: 0\n", bootstrap, addrs[0]))

	// Seeds are what the chart gives ordinal 0: nothing.
	apps[0], err = restartNode(t, ctx, dirs[0], newAddr, nil)
	require.NoError(t, err)

	// The cluster must still be three members, not two clusters of one and two.
	for _, app := range apps {
		members := clusterMembers(t, ctx, app)
		require.Len(t, members, 3, "membership must never be forced down to a singleton")
		require.Equal(t, newAddr, members[bootstrap].Address)
		require.Equal(t, client.Voter, members[bootstrap].Role)
	}
}

// A migrated voter can remain leader by initiating outbound heartbeats even
// while peers still have its old address. Drive the real repair decision with
// the current leader's ID and a changed address: it must hand leadership to a
// live voter and defer membership mutation until a fresh leader connection.
func TestAddressRepairTransfersLeadershipToAnotherVoter(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	dirs := []string{t.TempDir(), t.TempDir(), t.TempDir()}
	addrs := []string{"127.0.0.1:9491", "127.0.0.1:9492", "127.0.0.1:9493"}
	apps := make([]*dqliteapp.App, len(dirs))
	for idx := range dirs {
		var seeds []string
		if idx > 0 {
			seeds = addrs[:1]
		}
		apps[idx] = startNode(t, ctx, dirs[idx], addrs[idx], seeds)
	}
	defer func() {
		for _, app := range apps {
			_ = app.Close()
		}
	}()

	cli, err := apps[0].FindLeader(ctx)
	require.NoError(t, err)
	leader, err := cli.Leader(ctx)
	require.NoError(t, err)
	require.NotNil(t, leader)
	members, err := cli.Cluster(ctx)
	require.NoError(t, err)
	require.Len(t, members, 3)
	cancelled, cancelTransfer := context.WithCancel(ctx)
	cancelTransfer()
	require.ErrorIs(t, transferLeadershipFromStaleNode(cancelled, cli, members, leader.ID), context.Canceled)
	require.NoError(t, cli.Close())
	leaderIdx := -1
	for idx, app := range apps {
		if app.ID() == leader.ID {
			leaderIdx = idx
			break
		}
	}
	require.NotEqual(t, -1, leaderIdx)
	repaired, err := repairClusterAddress(ctx, dirs[leaderIdx], leader.ID,
		fmt.Sprintf("127.0.0.2:%d", 9491+leaderIdx), addrs)
	require.ErrorIs(t, err, errLeadershipTransferred)
	require.False(t, repaired, "membership must not change on the old leader connection")
	require.NoFileExists(t, filepath.Join(dirs[leaderIdx], repairFileName))

	require.Eventually(t, func() bool {
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		cli, err := apps[0].FindLeader(probeCtx)
		if err != nil {
			return false
		}
		defer func() { _ = cli.Close() }()
		current, err := cli.Leader(probeCtx)
		return err == nil && current != nil && current.ID != leader.ID
	}, 15*time.Second, 100*time.Millisecond)
	after := clusterMembers(t, ctx, apps[0])
	require.Len(t, after, 3)
	require.Equal(t, addrs[leaderIdx], after[leader.ID].Address,
		"the next repair attempt, not the leadership transfer, changes membership")
}

// TestReplacedMemberRejoinsAtNewAddress is the three-replica pod-replacement
// case from issue #493: one member's data directory survives, its address does
// not, and it has to come back as a voting member the rest of the cluster can
// actually reach.
func TestReplacedMemberRejoinsAtNewAddress(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	dirs := []string{t.TempDir(), t.TempDir(), t.TempDir()}
	addrs := []string{"127.0.0.1:9421", "127.0.0.1:9422", "127.0.0.1:9423"}
	apps := make([]*dqliteapp.App, len(dirs))
	for idx := range dirs {
		var seeds []string
		if idx > 0 {
			seeds = addrs[:1]
		}
		apps[idx] = startNode(t, ctx, dirs[idx], addrs[idx], seeds)
	}
	defer func() {
		for _, app := range apps {
			if app != nil {
				_ = app.Close()
			}
		}
	}()

	db, err := apps[0].Open(ctx, "test")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	_, err = db.ExecContext(ctx, "CREATE TABLE durable (n INT)")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "INSERT INTO durable VALUES (1)")
	require.NoError(t, err)

	replaced := apps[2].ID()
	before := clusterMembers(t, ctx, apps[0])
	require.Len(t, before, 3)
	require.Equal(t, client.Voter, before[replaced].Role)

	// The pod is replaced: same PVC, new IP.
	require.NoError(t, apps[2].Close())
	apps[2] = nil

	newAddr := "127.0.0.2:9423"
	apps[2], err = restartNode(t, ctx, dirs[2], newAddr, addrs[:1])
	require.NoError(t, err)
	require.Equal(t, replaced, apps[2].ID(), "node identity must survive the address change")
	require.NoFileExists(t, filepath.Join(dirs[2], repairFileName))

	after := clusterMembers(t, ctx, apps[0])
	require.Len(t, after, 3, "the replaced member must not be duplicated or dropped")
	require.Equal(t, newAddr, after[replaced].Address)
	require.Equal(t, client.Voter, after[replaced].Role, "the member must get its voting role back")

	// Prior data is still readable from the replaced node.
	replacedDB, err := apps[2].Open(ctx, "test")
	require.NoError(t, err)
	defer func() { _ = replacedDB.Close() }()
	var n int
	require.NoError(t, replacedDB.QueryRowContext(ctx, "SELECT n FROM durable").Scan(&n))
	require.Equal(t, 1, n)

	// Quorum proof: with one of the untouched members stopped, a write can only
	// commit if the leader can actually reach the replaced member at its new
	// address.
	require.NoError(t, apps[1].Close())
	apps[1] = nil
	requireEventualWrite(t, ctx, db, "INSERT INTO durable VALUES (2)")

	var total int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM durable").Scan(&total))
	require.Equal(t, 2, total)
}

// A fast rollout can replace every peer before go-dqlite's first periodic
// discovery refresh. The first replacement must be able to find a new leader
// even when none of its original peers' addresses still work.
func TestRapidVoterReplacementKeepsDiscovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	dirs := []string{t.TempDir(), t.TempDir(), t.TempDir()}
	addrs := []string{"127.0.0.1:9501", "127.0.0.1:9502", "127.0.0.1:9503"}
	apps := make([]*dqliteapp.App, len(dirs))
	defer func() {
		for _, app := range apps {
			if app != nil {
				_ = app.Close()
			}
		}
	}()
	for i := range apps {
		apps[i] = startNode(t, ctx, dirs[i], addrs[i], addrs[:min(i, 1)])
	}
	db, err := apps[0].Open(ctx, "rapid")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "CREATE TABLE durable AS SELECT 42 AS n")
	require.NoError(t, err)
	require.NoError(t, db.Close())

	for i := len(apps) - 1; i >= 0; i-- {
		id := apps[i].ID()
		require.NoError(t, apps[i].Close())
		apps[i] = nil
		addrs[i] = fmt.Sprintf("127.0.0.2:%d", 9501+i)
		seeds := addrs[:min(i, 1)]
		apps[i], err = openNativeApp(ctx, dirs[i], addrs[i], seeds, nil,
			dqliteapp.WithAddress(addrs[i]), dqliteapp.WithCluster(seeds),
			dqliteapp.WithRolesAdjustmentFrequency(time.Hour))
		require.NoError(t, err)
		require.Equal(t, id, apps[i].ID())
		self := memberByID(readStore(t, dirs[i]), id)
		require.NotNil(t, self, "replacement %d missing from discovery", i)
		require.Equal(t, addrs[i], self.Address, "replacement %d still caches its old address", i)
	}

	// Open fresh SQL connections only after all original addresses are gone.
	for i, app := range apps {
		members := clusterMembers(t, ctx, app)
		require.Len(t, members, len(apps))
		for j, peer := range apps {
			require.Equal(t, addrs[j], members[peer.ID()].Address)
			require.Equal(t, client.Voter, members[peer.ID()].Role)
		}
		db, err := app.Open(ctx, "rapid")
		require.NoError(t, err, "open through replacement %d", i)
		var n int
		err = db.QueryRowContext(ctx, "SELECT n FROM durable").Scan(&n)
		require.NoError(t, db.Close())
		require.NoError(t, err)
		require.Equal(t, 42, n)
	}
}

// TestInterruptedRepairRestoresVotingRole covers a repair cut short between its
// remove and its re-add — a pod killed mid-migration. Coming back as a
// non-replicating spare while reporting success would leave the cluster a voter
// short, so the next boot has to restore the recorded role before it is done.
func TestInterruptedRepairRestoresVotingRole(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	dirs := []string{t.TempDir(), t.TempDir(), t.TempDir()}
	addrs := []string{"127.0.0.1:9431", "127.0.0.1:9432", "127.0.0.1:9433"}
	apps := make([]*dqliteapp.App, len(dirs))
	for idx := range dirs {
		var seeds []string
		if idx > 0 {
			seeds = addrs[:1]
		}
		apps[idx] = startNode(t, ctx, dirs[idx], addrs[idx], seeds)
	}
	defer func() {
		for _, app := range apps {
			if app != nil {
				_ = app.Close()
			}
		}
	}()

	db, err := apps[0].Open(ctx, "test")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	_, err = db.ExecContext(ctx, "CREATE TABLE durable (n INT)")
	require.NoError(t, err)

	orphan := apps[2].ID()
	require.NoError(t, apps[2].Close())
	apps[2] = nil

	// Exactly what a crash after Remove and before Add leaves behind: the
	// journal on disk and no member in the configuration.
	require.NoError(t, writeYAMLFile(dirs[2], repairFileName, addressRepair{
		ID: orphan, Address: addrs[2], Role: client.Voter,
	}))
	cli, err := apps[0].FindLeader(ctx)
	require.NoError(t, err)
	require.NoError(t, cli.Remove(ctx, orphan))
	require.NoError(t, cli.Close())
	require.NotContains(t, clusterMembers(t, ctx, apps[0]), orphan)

	apps[2], err = restartNode(t, ctx, dirs[2], addrs[2], addrs[:1])
	require.NoError(t, err)
	require.NoFileExists(t, filepath.Join(dirs[2], repairFileName),
		"the journal must only clear once the role is confirmed")

	members := clusterMembers(t, ctx, apps[0])
	require.Contains(t, members, orphan)
	require.Equal(t, addrs[2], members[orphan].Address)
	require.Equal(t, client.Voter, members[orphan].Role,
		"an interrupted repair must not leave a non-replicating spare behind")

	// Quorum proof: stopping another voter immediately must still leave a
	// writable cluster, which only holds if the rejoined member really votes.
	require.NoError(t, apps[1].Close())
	apps[1] = nil
	requireEventualWrite(t, ctx, db, "INSERT INTO durable VALUES (1)")
}

// TestSpareMemberAtStaleAddressStillStarts covers the ordering finding: a spare
// whose address changed cannot be promoted, because promotion needs the leader
// to reach it at an address it no longer has. go-dqlite's startup loop retries
// that promotion forever before reporting ready, so the membership repair has to
// run before readiness is awaited or the node never starts at all.
func TestSpareMemberAtStaleAddressStillStarts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	dirs := []string{t.TempDir(), t.TempDir(), t.TempDir()}
	addrs := []string{"127.0.0.1:9451", "127.0.0.1:9452", "127.0.0.1:9453"}
	apps := make([]*dqliteapp.App, len(dirs))
	for idx := range dirs {
		var seeds []string
		if idx > 0 {
			seeds = addrs[:1]
		}
		apps[idx] = startNode(t, ctx, dirs[idx], addrs[idx], seeds)
	}
	defer func() {
		for _, app := range apps {
			if app != nil {
				_ = app.Close()
			}
		}
	}()

	demoted := apps[2].ID()
	cli, err := apps[0].FindLeader(ctx)
	require.NoError(t, err)
	require.NoError(t, cli.Assign(ctx, demoted, client.Spare))
	require.NoError(t, cli.Close())
	require.Equal(t, client.Spare, clusterMembers(t, ctx, apps[0])[demoted].Role)

	require.NoError(t, apps[2].Close())
	apps[2] = nil

	newAddr := "127.0.0.2:9453"
	type restarted struct {
		app *dqliteapp.App
		err error
	}
	done := make(chan restarted, 1)
	go func() {
		app, err := restartNode(t, ctx, dirs[2], newAddr, addrs[:1])
		done <- restarted{app: app, err: err}
	}()

	select {
	case result := <-done:
		require.NoError(t, result.err)
		apps[2] = result.app
	case <-time.After(3 * time.Minute):
		t.Fatal("a spare whose address changed never finished starting")
	}

	members := clusterMembers(t, ctx, apps[0])
	require.Equal(t, newAddr, members[demoted].Address)
}

// requireEventualWrite retries a write while the cluster settles after a member
// goes away; losing a follower can cost one leader election.
func requireEventualWrite(t *testing.T, ctx context.Context, db *sql.DB, stmt string) {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	var err error
	for time.Now().Before(deadline) {
		if _, err = db.ExecContext(ctx, stmt); err == nil {
			return
		}
		time.Sleep(time.Second)
	}
	require.NoError(t, err, fmt.Sprintf("write never committed: %s", stmt))
}

// shortenAddressRepairBudget keeps a test that deliberately cannot reach a
// leader from spending the production retry budget.
func shortenAddressRepairBudget(t *testing.T, budget, interval time.Duration) {
	t.Helper()
	oldBudget, oldInterval := addressRepairBudget, addressRepairInterval
	addressRepairBudget, addressRepairInterval = budget, interval
	t.Cleanup(func() { addressRepairBudget, addressRepairInterval = oldBudget, oldInterval })
}

// TestUnresolvedRepairFailsStartup covers a repair that fails before it ever
// writes a journal. The node is a voter the leader still records at its old
// address, so go-dqlite has nothing to promote and would report ready — and the
// rollout would then replace the next member and take the quorum with it.
// Startup has to fail instead, journal or no journal.
func TestUnresolvedRepairFailsStartup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	shortenAddressRepairBudget(t, 5*time.Second, 100*time.Millisecond)

	dirs := []string{t.TempDir(), t.TempDir(), t.TempDir()}
	addrs := []string{"127.0.0.1:9471", "127.0.0.1:9472", "127.0.0.1:9473"}
	apps := make([]*dqliteapp.App, len(dirs))
	for idx := range dirs {
		var seeds []string
		if idx > 0 {
			seeds = addrs[:1]
		}
		apps[idx] = startNode(t, ctx, dirs[idx], addrs[idx], seeds)
	}
	replaced := apps[2].ID()
	require.Equal(t, client.Voter, clusterMembers(t, ctx, apps[0])[replaced].Role)

	// Take the whole cluster down, so the replacement cannot reach a leader and
	// the repair fails at the first step — before any journal exists.
	for idx := range apps {
		require.NoError(t, apps[idx].Close())
		apps[idx] = nil
	}

	started := time.Now()
	app, err := restartNode(t, ctx, dirs[2], "127.0.0.2:9473", addrs[:1])
	require.Error(t, err, "a node the cluster cannot reach must not report ready")
	require.Less(t, time.Since(started), 12*time.Second,
		"the five-second repair budget must cancel an in-flight leader search")
	require.Nil(t, app)
	require.ErrorContains(t, err, "could not reconcile this node's cluster membership")
	require.NoFileExists(t, filepath.Join(dirs[2], repairFileName),
		"the failure must be enforced without relying on a journal")
}

// TestNeverPromotedSpareRejoinsAtNewAddress covers a member that was added as a
// spare and never promoted. A spare neither replicates the log nor votes, so it
// holds no raft configuration of its own — membership has to come from the
// leader, or its address is never repaired at all.
func TestNeverPromotedSpareRejoinsAtNewAddress(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	dirs := []string{t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()}
	addrs := []string{"127.0.0.1:9481", "127.0.0.1:9482", "127.0.0.1:9483", "127.0.0.1:9484"}
	apps := make([]*dqliteapp.App, len(dirs))

	// Voters 3 / stand-bys 0 leaves a fourth node nothing to be promoted to, so
	// it joins as a spare and stays one.
	start := func(idx int) *dqliteapp.App {
		opts := []dqliteapp.Option{
			dqliteapp.WithAddress(addrs[idx]),
			dqliteapp.WithVoters(3),
			dqliteapp.WithStandBys(0),
		}
		if idx > 0 {
			opts = append(opts, dqliteapp.WithCluster(addrs[:1]))
		}
		app, err := dqliteapp.New(dirs[idx], opts...)
		require.NoError(t, err)
		readyCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		require.NoError(t, app.Ready(readyCtx))
		return app
	}
	for idx := range dirs {
		apps[idx] = start(idx)
	}
	restartSpare := func(address string) (*dqliteapp.App, error) {
		openCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		return openNativeApp(openCtx, dirs[3], address, addrs[:1], nil,
			dqliteapp.WithAddress(address), dqliteapp.WithCluster(addrs[:1]),
			dqliteapp.WithVoters(3), dqliteapp.WithStandBys(0))
	}
	defer func() {
		for _, app := range apps {
			if app != nil {
				_ = app.Close()
			}
		}
	}()

	spare := apps[3].ID()
	require.Equal(t, client.Spare, clusterMembers(t, ctx, apps[0])[spare].Role,
		"the fourth node must never have been promoted")

	// It holds no configuration of its own, which is what makes the leader the
	// only place its membership can be read from.
	_, localErr := localClusterConfiguration(ctx, apps[3])
	require.ErrorIs(t, localErr, ErrNoLocalConfiguration)

	require.NoError(t, apps[3].Close())
	apps[3] = nil

	newAddr := "127.0.0.2:9484"
	var err error
	apps[3], err = restartSpare(newAddr)
	require.NoError(t, err)
	require.Equal(t, spare, apps[3].ID())
	require.NoFileExists(t, filepath.Join(dirs[3], repairFileName))

	members := clusterMembers(t, ctx, apps[0])
	require.Len(t, members, 4)
	require.Equal(t, newAddr, members[spare].Address,
		"a never-promoted spare must still be repaired onto its new address")
	require.Equal(t, client.Spare, members[spare].Role)

	// Simulate a second pod replacement after an interrupted repair removed
	// this spare but before it re-added it. The journal names the previous
	// replacement address, yet its role still belongs to this stable node ID.
	require.NoError(t, apps[3].Close())
	apps[3] = nil
	require.NoError(t, writeYAMLFile(dirs[3], repairFileName, addressRepair{
		ID: spare, Address: newAddr, Role: client.Spare,
	}))
	cli, err := apps[0].FindLeader(ctx)
	require.NoError(t, err)
	require.NoError(t, cli.Remove(ctx, spare))
	require.NoError(t, cli.Close())
	latestAddr := "127.0.0.3:9484"
	apps[3], err = restartSpare(latestAddr)
	require.NoError(t, err)
	require.NoFileExists(t, filepath.Join(dirs[3], repairFileName))
	members = clusterMembers(t, ctx, apps[0])
	require.Equal(t, latestAddr, members[spare].Address)
	require.Equal(t, client.Spare, members[spare].Role,
		"a superseded repair address must not turn an absent spare into a voter")

	// A spare still has no committed configuration after this repair. If all
	// voters disappear before its next replacement, neither it nor a leader can
	// prove where the cluster records its address. It must not advertise
	// readiness merely because its own info.yaml can be rewritten.
	_, localErr = localClusterConfiguration(ctx, apps[3])
	require.ErrorIs(t, localErr, ErrNoLocalConfiguration)
	for idx := range apps {
		require.NoError(t, apps[idx].Close())
		apps[idx] = nil
	}
	app, err := restartSpare("127.0.0.4:9484")
	require.Error(t, err)
	require.Nil(t, app)
	require.ErrorContains(t, err, "could not read cluster membership from the local node or the leader")
}

func TestLocalClusterConfigurationBoundsStalledAttempt(t *testing.T) {
	origTimeout := localConfigurationTimeout
	origAttempt := localConfigurationAttemptTimeout
	origRetry := localConfigurationRetry
	localConfigurationTimeout = 350 * time.Millisecond
	localConfigurationAttemptTimeout = 100 * time.Millisecond
	localConfigurationRetry = 25 * time.Millisecond
	t.Cleanup(func() {
		localConfigurationTimeout = origTimeout
		localConfigurationAttemptTimeout = origAttempt
		localConfigurationRetry = origRetry
	})

	// Blackhole TCP listener: accepts connections and never replies, matching a
	// wedged local dqlite event loop.
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()

	done := make(chan struct{})
	defer close(done)
	go func() {
		var conns []net.Conn
		defer func() {
			for _, c := range conns {
				_ = c.Close()
			}
		}()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			conns = append(conns, c)
		}
	}()

	addr := ln.Addr().String()
	start := time.Now()
	// Call with context.Background() (as production startup does) to prove the
	// internal per-attempt timeout bounds the stalled RPC instead of hanging.
	_, err = queryLocalClusterConfiguration(context.Background(), func(ctx context.Context) (*client.Client, error) {
		return client.New(ctx, addr)
	})
	elapsed := time.Since(start)
	require.Error(t, err)
	require.ErrorContains(t, err, "read local raft configuration")
	require.Less(t, elapsed, 2*time.Second, "stalled local dqlite RPC must not hang past localConfigurationTimeout")
}

func TestResolveStartupMembershipFailsFastOnLocalError(t *testing.T) {
	leaderCalled := false
	localErr := errors.New("read local raft configuration: context deadline exceeded")
	members, localProof, err := resolveStartupMembership(
		t.Context(),
		1,
		"127.0.0.1:9001",
		[]string{"127.0.0.1:9002"},
		func(context.Context) ([]client.NodeInfo, error) {
			return nil, localErr
		},
		func(context.Context, []string) ([]client.NodeInfo, error) {
			leaderCalled = true
			return []client.NodeInfo{{ID: 1, Address: "127.0.0.1:9001"}}, nil
		},
	)
	require.ErrorIs(t, err, localErr)
	require.Nil(t, members)
	require.False(t, localProof)
	require.False(t, leaderCalled, "a local RPC failure must not mask a wedged node via leader fallback")

	// A definitive empty local configuration (never-promoted spare) still falls
	// back to the leader.
	want := []client.NodeInfo{{ID: 1, Address: "127.0.0.1:9001"}}
	members, localProof, err = resolveStartupMembership(
		t.Context(),
		1,
		"127.0.0.1:9001",
		[]string{"127.0.0.1:9002"},
		func(context.Context) ([]client.NodeInfo, error) {
			return nil, ErrNoLocalConfiguration
		},
		func(context.Context, []string) ([]client.NodeInfo, error) {
			leaderCalled = true
			return want, nil
		},
	)
	require.NoError(t, err)
	require.Equal(t, want, members)
	require.False(t, localProof)
	require.True(t, leaderCalled)
}
