//go:build integration

package test

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	dqliteclient "github.com/canonical/go-dqlite/v3/client"
	dqlitedriver "github.com/canonical/go-dqlite/v3/driver"
	"github.com/stretchr/testify/require"
)

// TestDBBackupDisasterRecovery runs in the normal sharded integration suite.
// Only the executable is shared with the suite server. Neither generation of
// the drill inherits the runner's cluster, storage or API configuration.
func (s *IntegrationTestSuite) TestDBBackupDisasterRecovery() {
	t := s.T()
	dir := t.TempDir()
	key := drillKey(t, filepath.Join(dir, "key"))
	archive := filepath.Join(dir, "backup")
	original := newDrillCluster(t, s.cliPath, dir, "original", key)
	original.start(t, "")

	// Allocate fresh addresses while all the original ports are still bound.
	recovered := newDrillCluster(t, s.cliPath, dir, "recovered", key)
	before := original.apply(t, 0, "before-backup")
	original.checkJobs(t, 2, before)
	original.shardMarkers(t, true)
	original.db(t, true, "backup", "--socket", original.nodes[1].socket, "--output", archive)
	after := original.apply(t, 2, "after-backup")
	original.checkJobs(t, 0, before, after)

	// Simulate losing every volume. Recovery must have no way to read any
	// source data except the independent archive.
	original.stop(t)
	for _, n := range original.nodes {
		require.NoError(t, os.RemoveAll(n.data))
	}

	bad := filepath.Join(dir, "tampered")
	payload, err := os.ReadFile(archive)
	require.NoError(t, err)
	require.NotEmpty(t, payload)
	payload[len(payload)/2] ^= 1
	require.NoError(t, os.WriteFile(bad, payload, 0600))
	wrongKey := drillKey(t, filepath.Join(dir, "wrong-key"))
	seed := recovered.nodes[0].data
	restore := func(input, keyFile string, success bool) {
		t.Helper()
		recovered.db(t, success, "restore", "--input", input, "--key-file", keyFile, "--data-dir", seed)
	}
	restore(archive, wrongKey, false)
	require.NoDirExists(t, seed)
	restore(bad, key, false)
	require.NoDirExists(t, seed)
	restore(archive, key, true)
	require.DirExists(t, seed)
	restore(archive, key, false) // Never replace an existing member.

	scheduled := filepath.Join(dir, "scheduled")
	require.NoError(t, os.Mkdir(scheduled, 0700))
	recovered.start(t, scheduled)
	recovered.shardMarkers(t, false)
	for i := range recovered.nodes {
		recovered.checkJobs(t, i, before)
	}
	fresh := recovered.apply(t, 1, "after-restore")
	recovered.checkJobs(t, 2, before, fresh)
	recovered.waitScheduled(t, "success", 2)
	require.Eventually(t, func() bool {
		files, err := filepath.Glob(filepath.Join(scheduled, "*.cdb"))
		return err == nil && len(files) == 2
	}, 10*time.Second, 100*time.Millisecond, "expected two retained backups")
	oldFailures := recovered.scheduledCount(t, "failure")
	// Make the target unusable even for a root runner. Check that the
	// scheduler reports a failed export and the cluster still serves reads.
	require.NoError(t, os.Rename(scheduled, scheduled+".saved"))
	require.NoError(t, os.WriteFile(scheduled, nil, 0600))
	recovered.waitScheduled(t, "failure", oldFailures)
	recovered.checkJobs(t, 0, before, fresh)
	files, err := filepath.Glob(filepath.Join(scheduled+".saved", "*.cdb"))
	require.NoError(t, err)
	require.NotEmpty(t, files)
	recovered.db(t, true, "restore", "--input", files[len(files)-1], "--key-file", key, "--data-dir", filepath.Join(dir, "scheduled-restore"))
}

// An empty shard created by startup migrations can look like a successful
// restore. Use distinct durable values in every physical database as well as
// the user-visible catalog assertions above.
func (c *drillCluster) shardMarkers(t *testing.T, seed bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	store := dqliteclient.NewInmemNodeStore()
	require.NoError(t, store.Set(ctx, []dqliteclient.NodeInfo{{ID: 1, Address: c.nodes[0].addr, Role: dqliteclient.Voter}}))
	driver, err := dqlitedriver.New(store)
	require.NoError(t, err)
	for _, name := range []string{"caesium", "caesium_hot_00", "caesium_hot_01", "caesium_history"} {
		connector, err := driver.OpenConnector(name)
		require.NoError(t, err)
		pool := sql.OpenDB(connector)
		if seed {
			_, err = pool.ExecContext(ctx, "CREATE TABLE drill_marker (value TEXT PRIMARY KEY)")
			require.NoError(t, err)
			_, err = pool.ExecContext(ctx, "INSERT INTO drill_marker VALUES (?)", name)
			require.NoError(t, err)
		}
		var got string
		require.NoError(t, pool.QueryRowContext(ctx, "SELECT value FROM drill_marker").Scan(&got))
		require.Equal(t, name, got)
		require.NoError(t, pool.Close())
	}
}

func drillKey(t *testing.T, path string) string {
	t.Helper()
	var key [32]byte
	_, err := rand.Read(key[:])
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte(hex.EncodeToString(key[:])+"\n"), 0600))
	return path
}

type drillNode struct {
	addr, url, data, socket string
	cmd                     *exec.Cmd
}

type drillCluster struct {
	binary, dir, key string
	nodes            [3]drillNode
}

func newDrillCluster(t *testing.T, binary, dir, name, key string) *drillCluster {
	t.Helper()
	c := &drillCluster{binary: binary, dir: dir, key: key}
	used := map[string]bool{}
	allocate := func() string {
		for {
			addr := freeLoopbackAddress(t)
			if !used[addr] {
				used[addr] = true
				return addr
			}
		}
	}
	for i := range c.nodes {
		base := filepath.Join(dir, fmt.Sprintf("%s-%d", name, i))
		c.nodes[i] = drillNode{addr: allocate(), url: "http://" + allocate(), data: base, socket: base + ".sock"}
	}
	t.Cleanup(func() { c.stop(t) })
	return c
}

func (c *drillCluster) command(ctx context.Context, i int, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, c.binary, args...)
	cmd.Dir = c.dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + c.dir, "LD_LIBRARY_PATH=" + os.Getenv("LD_LIBRARY_PATH"),
		"CAESIUM_NODE_ADDRESS=" + c.nodes[i].addr, "CAESIUM_DATABASE_SHARDS=2",
	}
	return cmd
}

func (c *drillCluster) start(t *testing.T, scheduled string) {
	t.Helper()
	var want []string
	for i := range c.nodes {
		n := &c.nodes[i]
		require.NoError(t, os.MkdirAll(n.data, 0700))
		want = append(want, n.addr)
		cmd := c.command(t.Context(), i, "start")
		cmd.Env = append(cmd.Env,
			"CAESIUM_PORT="+strings.TrimPrefix(n.url, "http://127.0.0.1:"),
			"CAESIUM_DATABASE_PATH="+n.data,
			"CAESIUM_DATABASE_VOTERS=3", "CAESIUM_DATABASE_STANDBYS=0",
			"CAESIUM_BACKUP_KEY_FILE="+c.key, "CAESIUM_BACKUP_SOCKET="+n.socket,
		)
		if i > 0 {
			cmd.Env = append(cmd.Env, "CAESIUM_DATABASE_NODES="+c.nodes[0].addr)
		}
		if scheduled != "" {
			cmd.Env = append(cmd.Env, "CAESIUM_BACKUP_SCHEDULE=@every 3s",
				"CAESIUM_BACKUP_DESTINATION="+scheduled, "CAESIUM_BACKUP_KEEP=2")
		}
		log, err := os.Create(n.data + ".log")
		require.NoError(t, err)
		cmd.Stdout, cmd.Stderr = log, log
		err = cmd.Start()
		_ = log.Close()
		require.NoError(t, err)
		n.cmd = cmd
		require.Eventually(t, func() bool {
			return drillRead(t, n.url+"/health/ready") != nil
		}, 90*time.Second, 500*time.Millisecond, "starting %s", n.addr)
	}
	slices.Sort(want)
	for _, n := range c.nodes {
		require.Eventually(t, func() bool {
			var h healthEnvelope
			if json.Unmarshal(drillRead(t, n.url+"/health"), &h) != nil || h.Checks.Cluster == nil {
				return false
			}
			view := h.Checks.Cluster
			var got []string
			for _, member := range view.Members {
				got = append(got, member.Address)
			}
			slices.Sort(got)
			return view.Observed && view.Status == "healthy" && view.Quorum.Available &&
				view.Quorum.TotalVoters == 3 && view.Quorum.ReachableVoters == 3 && slices.Equal(got, want)
		}, 90*time.Second, time.Second, "waiting for %s to observe three live voters %v", n.addr, want)
	}
}

func (c *drillCluster) stop(t *testing.T) {
	t.Helper()
	for i := range c.nodes {
		n := &c.nodes[i]
		if n.cmd == nil {
			continue
		}
		_ = n.cmd.Process.Kill()
		_ = n.cmd.Wait()
		n.cmd = nil
		if t.Failed() {
			b, _ := os.ReadFile(n.data + ".log")
			t.Logf("%s log tail: %s", n.addr, b[max(0, len(b)-4096):])
		}
	}
}

func drillRead(t *testing.T, url string) []byte {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		return nil
	}
	return body
}

func (c *drillCluster) db(t *testing.T, success bool, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := c.command(ctx, 0, append(append([]string{"db"}, args...), "--json")...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.Output()
	require.NoError(t, ctx.Err())
	if !success {
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit, "db %v unexpectedly succeeded: %s", args, stdout)
		require.Positive(t, exit.ExitCode(), "db %v terminated by a signal", args)
		return
	}
	require.NoError(t, err, "db %v: %s", args, stderr.String())
	var result struct {
		Shards    int      `json:"shards"`
		Databases []string `json:"databases"`
	}
	require.NoError(t, decodeCLIJSONStdout(stdout, &result))
	require.Equal(t, 2, result.Shards)
	require.ElementsMatch(t, []string{"caesium", "caesium_hot_00", "caesium_hot_01", "caesium_history"}, result.Databases)
}

func (c *drillCluster) apply(t *testing.T, i int, alias string) jobSummary {
	t.Helper()
	path := filepath.Join(c.dir, alias+".job.yaml")
	manifest := fmt.Sprintf(`apiVersion: v1
kind: Job
metadata: {alias: %s}
trigger: {type: http, configuration: {path: %s}}
steps:
  - name: checkpoint
    image: alpine:3.25
    command: ["echo", "checkpoint"]
`, alias, alias)
	require.NoError(t, os.WriteFile(path, []byte(manifest), 0600))
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	out, err := c.command(ctx, i, "job", "apply", "--path", path, "--server", c.nodes[i].url).CombinedOutput()
	require.NoError(t, err, "%s", out)
	for _, job := range c.jobs(t, i) {
		if job.Alias == alias {
			require.NotEmpty(t, job.ID)
			return job
		}
	}
	t.Fatalf("missing job %s", alias)
	return jobSummary{}
}

func (c *drillCluster) jobs(t *testing.T, i int) []jobSummary {
	t.Helper()
	var jobs []jobSummary
	require.NoError(t, json.Unmarshal(drillRead(t, c.nodes[i].url+"/v1/jobs"), &jobs))
	return jobs
}

func (c *drillCluster) checkJobs(t *testing.T, i int, expected ...jobSummary) {
	t.Helper()
	require.ElementsMatch(t, expected, c.jobs(t, i))
}

func (c *drillCluster) scheduledCount(t *testing.T, result string) float64 {
	prefix := fmt.Sprintf(`caesium_db_backups_total{mode="scheduled",result="%s"} `, result)
	var total float64
	for _, n := range c.nodes {
		for line := range strings.SplitSeq(string(drillRead(t, n.url+"/metrics")), "\n") {
			if value, ok := strings.CutPrefix(line, prefix); ok {
				count, err := strconv.ParseFloat(value, 64)
				if err == nil {
					total += count
				}
			}
		}
	}
	return total
}

func (c *drillCluster) waitScheduled(t *testing.T, result string, previous float64) {
	t.Helper()
	require.Eventually(t, func() bool {
		return c.scheduledCount(t, result) > previous
	}, 45*time.Second, time.Second, "scheduled backup %s counter did not increase", result)
}
