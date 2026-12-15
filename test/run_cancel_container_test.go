//go:build integration

package test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/moby/moby/client"
)

// A cancelled run must stop its CONTAINER, not just write `cancelled` on the
// row.
//
// The concurrency `replace` admission cancels the older run in one transaction
// (cancelRunTx: every non-terminal task row goes `cancelled`, claimed_by is
// blanked, run_cancelled is published) and PR #275 stopped the orphan's
// eventual exit from resurrecting the row — but the container itself kept
// running to completion, holding a pool slot, a rate-limit token and whatever
// the step does to the outside world. Both lanes now close that:
//
//	local       — the run_cancelled event cancels the engine's registered run
//	              context (internal/job/cancel_registry.go) and the executor's
//	              taskCtx.Done() branch force-stops the atom.
//	distributed — the blanked claimed_by makes the worker's next batched
//	              RenewLeases match fewer rows; the worker cancels that task's
//	              context and monitorTask force-stops the atom.
//
// The container is identified by a unique marker embedded in the step COMMAND
// and read back from Config.Cmd: containers carry no run or task labels
// (pkg/container's Spec.Labels is caller-supplied and neither executor sets
// one) and models.TaskRun records no container id, so the command is the only
// handle the run gives us. Both runs of the job share that command, so the
// FIRST run's container ids are snapshotted before the replacement is
// triggered and the assertion is scoped to exactly those ids.
//
// The distributed lane detects the loss on the WORKER-claim renewal ticker,
// whose period is CAESIUM_WORKER_LEASE_TTL/4 — 7.5 s on this lane, which sets
// it to 30s, and 75 s on the 5 m default. (Not CAESIUM_RUN_LEASE_TTL: that
// governs run-lease ownership, a different ticker.) The liveness check runs on
// every tick regardless of whether a renewal is due, so detection is bounded by
// one tick; the deadline below is generous by design.
const cancelledContainerDeadline = 90 * time.Second

func (s *IntegrationTestSuite) TestReplaceCancelStopsOrphanedContainer() {
	if s.engineType != "" && s.engineType != "docker" {
		s.T().Skipf("the orphaned-container assertion inspects containers over the docker SDK; engine=%s", s.engineType)
	}

	cli := s.dockerClient()
	defer func() { _ = cli.Close() }()

	marker := fmt.Sprintf("caesium-cancel-marker-%d", time.Now().UnixNano())
	job := s.applyConcurrencyJob("replace", fmt.Sprintf("sleep 120 # %s", marker))
	// Whatever the assertions do, do not leave a `sleep 120` container (the
	// REPLACEMENT run's, which is supposed to keep running) on a shared daemon.
	defer s.removeContainersWithMarker(cli, marker)

	firstStatus, firstRunID := s.postConcurrencyRun(job.ID)
	s.Require().Equal(http.StatusAccepted, firstStatus)
	s.Require().NotEmpty(firstRunID)

	// The container has to EXIST before the cancel, or the scenario proves
	// nothing about reaching it.
	var orphanIDs []string
	s.Require().Eventually(func() bool {
		orphanIDs = s.runningContainerIDsWithMarker(cli, marker)
		return len(orphanIDs) > 0
	}, 60*time.Second, time.Second, "the first run never started a container carrying %q", marker)

	secondStatus, secondRunID := s.postConcurrencyRun(job.ID)
	s.Require().Equal(http.StatusAccepted, secondStatus)
	s.Require().NotEmpty(secondRunID)
	s.Require().NotEqual(firstRunID, secondRunID)

	cancelled := s.awaitRunCancelled(job.ID, firstRunID, 30*time.Second)
	s.Equal("cancelled", cancelled.Status)

	s.Require().Eventually(func() bool {
		for _, id := range orphanIDs {
			if s.containerIsRunning(cli, id) {
				return false
			}
		}
		return true
	}, cancelledContainerDeadline, 2*time.Second,
		"the cancelled run's container(s) %v are still running; a cancelled run must reach the container, not only the row", orphanIDs)

	s.retireReplacementRun(cli, marker, orphanIDs, job.ID, secondRunID)
}

// retireReplacementRun tears down the run the `replace` admission STARTED.
//
// It is not tidiness: the replacement is running the same `sleep 120`, the
// distributed lane runs one worker slot (CAESIUM_WORKER_POOL_SIZE=1), and a
// scenario that walks away leaves the next two minutes of that lane with no
// capacity. That is not hypothetical — it is how this scenario's first run took
// TestRetryAfterApplyExecutesRegisteredCommand down with it, as a 120 s
// "timeout waiting for run to complete" that looks nothing like its cause.
//
// The replacement's containers are force-removed (its task then fails, exactly
// as if the container had died) and the run is required to reach a terminal
// status before the scenario returns, so the slot is provably free.
//
// Removal has to be a LOOP rather than a single pass, because a step with a
// `retries` budget answers a dead container by starting another one: killing
// attempt 1 buys `sleep 120` worth of attempt 2. So keep sweeping until the run
// itself is terminal — which is bounded by the step's retry budget, and is the
// only condition that actually means "this run is holding nothing".
func (s *IntegrationTestSuite) retireReplacementRun(cli *client.Client, marker string, orphanIDs []string, jobID, runID string) {
	s.T().Helper()

	orphaned := make(map[string]bool, len(orphanIDs))
	for _, id := range orphanIDs {
		orphaned[id] = true
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	terminal := map[string]bool{"succeeded": true, "failed": true, "cancelled": true}
	sawContainer := false
	deadline := time.Now().Add(3 * time.Minute)
	for time.Now().Before(deadline) {
		for _, id := range s.containerIDsWithMarker(cli, marker) {
			if orphaned[id] {
				continue
			}
			sawContainer = true
			if _, err := cli.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true}); err != nil {
				s.T().Logf("retiring replacement container %s: %v", id, err)
			}
		}
		if terminal[s.fetchRun(jobID, runID).Status] {
			s.True(sawContainer,
				"the replacement run never started a container carrying %q", marker)
			return
		}
		time.Sleep(time.Second)
	}
	s.Failf("replacement run not retired",
		"run %s never reached a terminal status after its marker containers were removed; it is still holding a worker slot", runID)
}

// runningContainerIDsWithMarker returns the ids of RUNNING containers whose
// command carries the marker.
func (s *IntegrationTestSuite) runningContainerIDsWithMarker(cli *client.Client, marker string) []string {
	s.T().Helper()
	var out []string
	for _, id := range s.containerIDsWithMarker(cli, marker) {
		if s.containerIsRunning(cli, id) {
			out = append(out, id)
		}
	}
	return out
}

// containerIDsWithMarker returns every container (running or not) whose
// Config.Cmd mentions the marker.
func (s *IntegrationTestSuite) containerIDsWithMarker(cli *client.Client, marker string) []string {
	s.T().Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	list, err := cli.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		s.T().Logf("container list failed: %v", err)
		return nil
	}
	var out []string
	for _, summary := range list.Items {
		infoResult, err := cli.ContainerInspect(ctx, summary.ID, client.ContainerInspectOptions{})
		info := infoResult.Container
		if err != nil {
			// Raced with removal — which is the outcome this scenario wants.
			continue
		}
		if info.Config == nil {
			continue
		}
		if strings.Contains(strings.Join(info.Config.Cmd, " "), marker) {
			out = append(out, summary.ID)
		}
	}
	return out
}

// containerIsRunning reports whether the container still exists AND is running.
// A removed container (Stop removes it — internal/atom/docker/engine.go) is not
// running.
func (s *IntegrationTestSuite) containerIsRunning(cli *client.Client, id string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	infoResult, err := cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	info := infoResult.Container
	if err != nil {
		return false
	}
	return info.State != nil && info.State.Running
}

func (s *IntegrationTestSuite) removeContainersWithMarker(cli *client.Client, marker string) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	for _, id := range s.containerIDsWithMarker(cli, marker) {
		if _, err := cli.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true}); err != nil {
			s.T().Logf("cleanup: failed to remove container %s: %v", id, err)
		}
	}
}

// TestReplaceCancelStopsTriggerOriginatedContainer is the same contract for a
// run nobody kicked off through a controller.
//
// The cancel registration originally lived only at the six kickoff sites, and
// the trigger paths are not among them: cron (scheduled and catch-up), http,
// event and webhook triggers all call job.New(...).Run(ctx) and let job.Run
// resolve the run id itself. Every trigger-originated run was therefore
// uncancellable — and silently, because CancelRunContexts returns 0 and its log
// line is gated on n > 0, so a cancelled cron run looked exactly like a
// cancelled manual one while its container carried on. Registration now happens
// inside job.Run, and this scenario is what proves it for a run that never
// passed through POST /v1/jobs/:id/run.
func (s *IntegrationTestSuite) TestReplaceCancelStopsTriggerOriginatedContainer() {
	if s.engineType != "" && s.engineType != "docker" {
		s.T().Skipf("the orphaned-container assertion inspects containers over the docker SDK; engine=%s", s.engineType)
	}

	cli := s.dockerClient()
	defer func() { _ = cli.Close() }()

	marker := fmt.Sprintf("caesium-hook-cancel-marker-%d", time.Now().UnixNano())
	alias := fmt.Sprintf("e2e-hook-replace-%d", time.Now().UnixNano())
	hook := fmt.Sprintf("hook-replace-%d", time.Now().UnixNano())
	manifest := fmt.Sprintf(`apiVersion: v1
kind: Job
metadata:
  alias: %s
  concurrency:
    maxRuns: 1
    strategy: replace
trigger:
  type: http
  configuration:
    path: "/hooks/%s"
steps:
  - name: hold
    image: alpine:3.25
    command: ["sh", "-c", %q]
`, alias, hook, fmt.Sprintf("sleep 120 # %s", marker))

	dir := s.writeJobManifest(manifest)
	defer os.RemoveAll(dir)
	s.runCLI("job", "apply", "--path", dir, "--server", s.caesiumURL)
	job := s.requireJobByAlias(alias)
	defer s.removeContainersWithMarker(cli, marker)

	fire := func() {
		req, err := http.NewRequestWithContext(s.T().Context(), http.MethodPost,
			fmt.Sprintf("%s/v1/hooks/%s", s.caesiumURL, hook), strings.NewReader(`{}`))
		s.Require().NoError(err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		s.Require().NoError(err)
		defer resp.Body.Close()
		s.Require().Equal(http.StatusAccepted, resp.StatusCode)
	}

	fire()

	var firstRunID string
	s.Require().Eventually(func() bool {
		runs := s.fetchRuns(job.ID)
		if len(runs) == 0 {
			return false
		}
		firstRunID = runs[0].ID
		return firstRunID != ""
	}, 60*time.Second, 500*time.Millisecond, "the http trigger never started a run")

	var orphanIDs []string
	s.Require().Eventually(func() bool {
		orphanIDs = s.runningContainerIDsWithMarker(cli, marker)
		return len(orphanIDs) > 0
	}, 60*time.Second, time.Second, "the triggered run never started a container carrying %q", marker)

	// A second fire replaces the first run, which is the only cancel route a
	// trigger-originated run has.
	fire()

	cancelled := s.awaitRunCancelled(job.ID, firstRunID, 60*time.Second)
	s.Equal("cancelled", cancelled.Status)

	s.Require().Eventually(func() bool {
		for _, id := range orphanIDs {
			if s.containerIsRunning(cli, id) {
				return false
			}
		}
		return true
	}, cancelledContainerDeadline, 2*time.Second,
		"a cancelled TRIGGER-originated run must reach its container too; %v still running", orphanIDs)

	var secondRunID string
	s.Require().Eventually(func() bool {
		for _, r := range s.fetchRuns(job.ID) {
			if r.ID != firstRunID {
				secondRunID = r.ID
				return true
			}
		}
		return false
	}, 60*time.Second, time.Second, "the replacement run never appeared")
	s.retireReplacementRun(cli, marker, orphanIDs, job.ID, secondRunID)
}

// TestReplaceCancelWithRetriesStopsOrphanedContainer covers the case where the
// cancel used to CREATE the container it was supposed to stop.
//
// Cancelling attempt 1 makes the attempt fail, and a retry budget turned that
// failure into attempt 2: retryTask had no terminal guard, so it flipped the
// cancelled row back to pending, StartTask's own guard then saw a legitimately
// pending row, and a second container started on a run the operator had already
// cancelled. `retries: 1` is the whole point of the fixture.
func (s *IntegrationTestSuite) TestReplaceCancelWithRetriesStopsOrphanedContainer() {
	if s.engineType != "" && s.engineType != "docker" {
		s.T().Skipf("the orphaned-container assertion inspects containers over the docker SDK; engine=%s", s.engineType)
	}

	cli := s.dockerClient()
	defer func() { _ = cli.Close() }()

	marker := fmt.Sprintf("caesium-retry-cancel-marker-%d", time.Now().UnixNano())
	alias := fmt.Sprintf("e2e-retry-replace-%d", time.Now().UnixNano())
	manifest := fmt.Sprintf(`apiVersion: v1
kind: Job
metadata:
  alias: %s
  concurrency:
    maxRuns: 1
    strategy: replace
trigger:
  type: cron
  configuration:
    cron: "0 0 1 1 *"
steps:
  - name: hold
    image: alpine:3.25
    retries: 1
    command: ["sh", "-c", %q]
`, alias, fmt.Sprintf("sleep 120 # %s", marker))

	dir := s.writeJobManifest(manifest)
	defer os.RemoveAll(dir)
	s.runCLI("job", "apply", "--path", dir, "--server", s.caesiumURL)
	job := s.requireJobByAlias(alias)
	defer s.removeContainersWithMarker(cli, marker)

	firstStatus, firstRunID := s.postConcurrencyRun(job.ID)
	s.Require().Equal(http.StatusAccepted, firstStatus)
	s.Require().NotEmpty(firstRunID)

	var orphanIDs []string
	s.Require().Eventually(func() bool {
		orphanIDs = s.runningContainerIDsWithMarker(cli, marker)
		return len(orphanIDs) > 0
	}, 60*time.Second, time.Second, "the first run never started a container carrying %q", marker)

	secondStatus, secondRunID := s.postConcurrencyRun(job.ID)
	s.Require().Equal(http.StatusAccepted, secondStatus)
	s.Require().NotEmpty(secondRunID)

	cancelled := s.awaitRunCancelled(job.ID, firstRunID, 60*time.Second)
	s.Equal("cancelled", cancelled.Status)

	s.Require().Eventually(func() bool {
		for _, id := range orphanIDs {
			if s.containerIsRunning(cli, id) {
				return false
			}
		}
		return true
	}, cancelledContainerDeadline, 2*time.Second,
		"the cancelled run's container(s) %v are still running", orphanIDs)

	// The retry budget must not have been spent: the cancelled run may never
	// start a SECOND container of its own. The replacement run has one, so the
	// count is scoped to containers whose name carries the cancelled run id.
	running := s.runningContainerIDsWithMarker(cli, marker)
	for _, id := range running {
		s.NotContains(s.containerName(cli, id), firstRunID,
			"a cancelled run must not spend its retry budget on a fresh container")
	}

	s.retireReplacementRun(cli, marker, orphanIDs, job.ID, secondRunID)
}

// TestCancelReconcilerSweepsLiveRunsWithoutCancellingThem is the wiring half of
// the cancel-reconciliation sweep (issue #402).
//
// The scenarios above all rely on the run_cancelled EVENT reaching the local
// cancel registry. That event travels on an in-process bus that does not queue:
// Publish's send is a non-blocking select, and a subscriber whose buffer is
// momentarily full loses the message (`caesium_event_bus_dropped_total`). Since
// the registry is the only thing that stops a local container on a cancel,
// losing that one message orphaned the container permanently. A reconciliation
// sweep now re-derives the answer from the run rows every
// CAESIUM_CANCEL_RECONCILE_INTERVAL.
//
// The DROP itself cannot be forced through the real surface — filling one
// specific in-process subscriber's buffer is not something an HTTP client can
// arrange — so the dropped-event path is pinned by
// TestCancelReconcilerCancelsARunWhoseCancelEventWasDropped in
// internal/job/cancel_registry_test.go, against the real *run.Store. What this
// scenario proves is what that unit test cannot: that the loop is actually
// RUNNING inside the shipped binary on the configured interval, and that it is
// safe — a sweep that fired on a healthy in-flight run would kill jobs on a
// timer, a far worse bug than the one it fixes.
//
// Both counters are read from the live /metrics endpoint:
//
//	caesium_run_cancel_reconcile_sweeps_total — must ADVANCE (the loop is alive)
//	caesium_run_cancel_reconciled_total       — must NOT (no false positives)
func (s *IntegrationTestSuite) TestCancelReconcilerSweepsLiveRunsWithoutCancellingThem() {
	if s.engineType != "" && s.engineType != "docker" {
		s.T().Skipf("the in-flight-container assertion inspects containers over the docker SDK; engine=%s", s.engineType)
	}

	cli := s.dockerClient()
	defer func() { _ = cli.Close() }()

	marker := fmt.Sprintf("caesium-reconcile-marker-%d", time.Now().UnixNano())
	job := s.applyConcurrencyJob("replace", fmt.Sprintf("sleep 120 # %s", marker))
	defer s.removeContainersWithMarker(cli, marker)

	status, runID := s.postConcurrencyRun(job.ID)
	s.Require().Equal(http.StatusAccepted, status)
	s.Require().NotEmpty(runID)

	// The sweep only has something to look at once the run has a registered
	// execution context, which is once its container exists.
	s.Require().Eventually(func() bool {
		return len(s.runningContainerIDsWithMarker(cli, marker)) > 0
	}, 60*time.Second, time.Second, "the run never started a container carrying %q", marker)

	sweepsBefore := s.promCounter("caesium_run_cancel_reconcile_sweeps_total")
	reconciledBefore := s.promCounter("caesium_run_cancel_reconciled_total")

	// Two full ticks with a live, healthy run registered. The deadline holds for
	// the 15s default as well as for the shortened interval the integration
	// server is started with.
	s.Require().Eventually(func() bool {
		return s.promCounter("caesium_run_cancel_reconcile_sweeps_total") >= sweepsBefore+2
	}, cancelReconcileSweepDeadline, time.Second,
		"caesium_run_cancel_reconcile_sweeps_total never advanced past %v: the reconciliation loop is not running on this server", sweepsBefore)

	s.Equal(reconciledBefore, s.promCounter("caesium_run_cancel_reconciled_total"),
		"the sweep cancelled a run nobody cancelled: a healthy in-flight run must survive every tick")
	s.Equal("running", s.fetchRun(job.ID, runID).Status,
		"the swept run must still be running")

	s.retireReplacementRun(cli, marker, nil, job.ID, runID)
}

// cancelReconcileSweepDeadline must outlast two ticks of the SLOWEST interval
// any lane runs with — the 15s CAESIUM_CANCEL_RECONCILE_INTERVAL default, used
// by every lane that does not shorten it — plus room for scraping.
const cancelReconcileSweepDeadline = 75 * time.Second

// promCounter reads one unlabelled counter from the live /metrics endpoint.
// A metric that is missing entirely is a failure, not a zero: an unregistered
// counter and a counter that has never been incremented are indistinguishable
// to a caller that defaults to 0, and this scenario's whole job is to tell
// "the loop ran and found nothing" apart from "the loop is not there".
func (s *IntegrationTestSuite) promCounter(name string) float64 {
	s.T().Helper()

	resp, err := s.doRequest(http.MethodGet, s.caesiumURL+"/metrics", nil)
	s.Require().NoError(err)
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	s.Require().NoError(err)
	s.Require().Equal(http.StatusOK, resp.StatusCode, string(body))

	for _, line := range strings.Split(string(body), "\n") {
		rest, ok := strings.CutPrefix(line, name+" ")
		if !ok {
			continue
		}
		value, err := strconv.ParseFloat(strings.TrimSpace(rest), 64)
		s.Require().NoError(err, "unparseable value for %s: %q", name, line)
		return value
	}
	s.Require().Fail("metric not exposed", "%s is absent from /metrics; it is not registered", name)
	return 0
}

// containerName returns a container's name, or "" when it has already gone.
// Container names are "{taskID}-{runID}[-attemptN]" (internal/job/job.go
// atomName), which is what makes a run id findable in them.
func (s *IntegrationTestSuite) containerName(cli *client.Client, id string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	infoResult, err := cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	info := infoResult.Container
	if err != nil {
		return ""
	}
	return info.Name
}
