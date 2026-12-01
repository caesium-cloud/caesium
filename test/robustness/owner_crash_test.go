//go:build integration

package robustness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/caesium-cloud/caesium/pkg/jobdef"
	"github.com/caesium-cloud/caesium/test/robustness/cluster"
	"github.com/caesium-cloud/caesium/test/robustness/recorder"
	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
)

func TestOwnerCrash(t *testing.T) {
	ctx := context.Background()
	env, err := cluster.LoadEnv()
	if err != nil {
		t.Fatalf("environment: %v", err)
	}
	kube, err := cluster.InClusterClient()
	if err != nil {
		t.Fatalf("kube client: %v", err)
	}
	sink := recorder.New()
	if err := sink.Start(); err != nil {
		t.Fatalf("recorder listen %s: %v", recorder.ListenAddr, err)
	}
	t.Cleanup(func() {
		_ = sink.Close(context.Background())
	})
	if err := cluster.EnsureRecorderService(ctx, kube, env.Namespace); err != nil {
		t.Fatalf("recorder service: %v", err)
	}

	httpAPI := cluster.NewHTTP(env.ManualKey)
	topo := mustReadyTopology(t, ctx, kube, env)
	for _, m := range topo.Members {
		if err := httpAPI.Health(ctx, m.HTTPBase()); err != nil {
			t.Fatalf("pod %s /health: %v", m.Name, err)
		}
	}
	addrs := dqliteAddresses(topo)
	memberCtx, memberCancel := context.WithTimeout(ctx, 2*time.Minute)
	defer memberCancel()
	membership, err := cluster.WaitMembership(memberCtx, addrs)
	if err != nil {
		t.Fatalf("dqlite membership: %v", err)
	}
	t.Logf("dqlite leader=%s members=%d", membership.Leader.Address, len(membership.Members))
	if raw, err := httpAPI.SystemNodes(ctx, topo.Members[0].HTTPBase()); err != nil {
		t.Logf("GET /v1/system/nodes diagnostic: %v", err)
	} else {
		t.Logf("GET /v1/system/nodes diagnostic: %s", raw)
	}

	probeID := "probe-" + uuid.NewString()
	probeAlias := "robustness-probe-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	if err := httpAPI.Apply(ctx, topo.Members[0].HTTPBase(), []jobdef.Definition{cluster.ProbeDefinition(probeAlias, probeID, env.TaskImage)}); err != nil {
		t.Fatalf("apply probe job: %v", err)
	}
	probeJob, err := httpAPI.JobByAlias(ctx, topo.Members[0].HTTPBase(), probeAlias)
	if err != nil {
		t.Fatalf("read probe job after apply: %v", err)
	}
	if _, _, err := httpAPI.TriggerRun(ctx, topo.Members[0].HTTPBase(), probeJob.ID); err != nil {
		t.Fatalf("trigger probe job: %v", err)
	}
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := cluster.WaitProbe(probeCtx, sink, probeID); err != nil {
		t.Fatalf("task/sink connectivity probe missing (inconclusive): %v", err)
	}
	t.Logf("connectivity probe %s observed", probeID)

	t.Run("cron_single_admission", func(t *testing.T) {
		runCronSingleAdmission(t, kube, httpAPI, env)
	})
	t.Run("graceful_trigger_shutdown", func(t *testing.T) {
		runGracefulTriggerShutdown(t, kube, httpAPI, sink, env)
	})

	t.Run("owner_is_leader", func(t *testing.T) {
		runOwnerCrash(t, kube, httpAPI, sink, env, true)
	})
	t.Run("owner_is_not_leader", func(t *testing.T) {
		runOwnerCrash(t, kube, httpAPI, sink, env, false)
	})

	doneCtx, doneCancel := context.WithTimeout(ctx, 30*time.Second)
	defer doneCancel()
	if _, err := cluster.RequestHost(doneCtx, kube, env.Namespace, cluster.HostRequest{
		RequestID: uuid.NewString(),
		Action:    cluster.ActionDone,
	}); err != nil {
		t.Logf("host done: %v", err)
	}
	if err := cluster.WriteRecords(ctx, kube, env.Namespace, "events", sink.Events()); err != nil {
		t.Fatalf("inconclusive: persist recorder events: %v", err)
	}
}

func runOwnerCrash(t *testing.T, kube *kubernetes.Clientset, httpAPI *cluster.HTTP, sink *recorder.Sink, env cluster.Env, wantLeader bool) {
	ctx := context.Background()
	name := "owner_is_not_leader"
	if wantLeader {
		name = "owner_is_leader"
	}

	readyCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := cluster.Poll(readyCtx, time.Second, func() (bool, error) {
		_, err := cluster.RequireReadyTopology(readyCtx, kube, env.Namespace, env.CandidateDigest)
		return err == nil, nil
	}); err != nil {
		t.Fatalf("cluster not ready for %s: %v", name, err)
	}
	topo := mustReadyTopology(t, ctx, kube, env)
	memberCtx, memberCancel := context.WithTimeout(ctx, 2*time.Minute)
	defer memberCancel()
	membership, err := cluster.WaitMembership(memberCtx, dqliteAddresses(topo))
	if err != nil {
		t.Fatalf("dqlite membership before %s: %v", name, err)
	}
	leader, ok := topo.ByIP(cluster.HostIP(membership.Leader.Address))
	if !ok {
		t.Fatalf("dqlite leader %s is not a caesium pod", membership.Leader.Address)
	}

	var owner cluster.Member
	if wantLeader {
		owner = leader
	} else {
		survivors := topo.Survivors(leader)
		if len(survivors) == 0 {
			t.Fatalf("no non-leader member")
		}
		owner = survivors[0]
	}
	if cluster.IsControlPlaneNode(owner.Node) {
		t.Fatalf("owner pod %s is on control-plane node %s", owner.Name, owner.Node)
	}

	alias := fmt.Sprintf("robustness-%s-%s", strings.ReplaceAll(name, "_", "-"), strings.ReplaceAll(uuid.NewString(), "-", "")[:8])
	def := cluster.FixtureDefinition(alias, env.TaskImage)
	if err := def.Validate(); err != nil {
		t.Fatalf("fixture invalid: %v", err)
	}
	if err := httpAPI.Apply(ctx, owner.HTTPBase(), []jobdef.Definition{def}); err != nil {
		t.Fatalf("apply fixture: %v", err)
	}
	job, err := httpAPI.JobByAlias(ctx, owner.HTTPBase(), alias)
	if err != nil {
		t.Fatalf("read applied job: %v", err)
	}

	cordonCtx, cordonCancel := context.WithTimeout(ctx, 60*time.Second)
	defer cordonCancel()
	cordonAck, err := cluster.RequestHost(cordonCtx, kube, env.Namespace, cluster.HostRequest{
		RequestID:     uuid.NewString(),
		Action:        cluster.ActionCordon,
		OwnerPod:      owner.Name,
		OwnerKindNode: owner.Node,
	})
	if err != nil {
		t.Fatalf("cordon %s: %v", owner.Node, err)
	}
	t.Logf("cordon ack: %s", cordonAck.Evidence)
	restartAcknowledged := false
	t.Cleanup(func() {
		if restartAcknowledged {
			return
		}
		restartCtx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		if _, err := cluster.RequestHost(restartCtx, kube, env.Namespace, cluster.HostRequest{
			RequestID:     uuid.NewString(),
			Action:        cluster.ActionRestart,
			OwnerPod:      owner.Name,
			OwnerKindNode: owner.Node,
		}); err != nil {
			t.Logf("cleanup restart/uncordon %s: %v", owner.Node, err)
		}
	})

	run, raw, err := httpAPI.TriggerRun(ctx, owner.HTTPBase(), job.ID)
	if err != nil {
		t.Fatalf("DT-ADMIT-01 trigger against %s: %v", owner.HTTPBase(), err)
	}
	t.Logf("admitted run %s via %s body=%s", run.ID, owner.Name, truncate(raw, 256))

	survivors := topo.Survivors(owner)
	if len(survivors) == 0 {
		t.Fatalf("no survivor to query lease")
	}
	leaseBase := survivors[0].HTTPBase()
	leaseCtx, leaseCancel := context.WithTimeout(ctx, 90*time.Second)
	defer leaseCancel()
	lease, err := cluster.WaitLease(leaseCtx, httpAPI, leaseBase, run.ID, owner.NodeAddress)
	if err != nil {
		t.Fatalf("lease before kill: %v", err)
	}
	t.Logf("lease owner_node=%s generation=%d expires=%s", lease.OwnerNode, lease.Generation, lease.LeaseExpiresAt)

	startCtx, startCancel := context.WithTimeout(ctx, 90*time.Second)
	defer startCancel()
	if err := cluster.Poll(startCtx, 500*time.Millisecond, func() (bool, error) {
		return len(sink.StartsFor(run.ID, cluster.BlockStep)) > 0, nil
	}); err != nil {
		t.Fatalf("blocked-effect start missing before kill (inconclusive): %v events=%s", err, eventsJSON(sink))
	}
	if n := len(sink.StartsFor(run.ID, cluster.SuccessorStep)); n != 0 {
		t.Fatalf("successor started while block was held (pre-fault starts=%d events=%s)", n, eventsJSON(sink))
	}

	placeCtx, placeCancel := context.WithTimeout(ctx, 60*time.Second)
	defer placeCancel()
	if err := cluster.Poll(placeCtx, time.Second, func() (bool, error) {
		pods, err := cluster.ListTaskPods(placeCtx, kube, env.Namespace)
		if err != nil {
			return false, nil
		}
		var fixture []corev1.Pod
		for _, p := range pods {
			if !strings.Contains(p.Name, run.ID) {
				continue
			}
			if strings.Contains(strings.ToLower(p.Name), "probe") {
				continue
			}
			fixture = append(fixture, p)
		}
		if len(fixture) == 0 {
			return false, nil
		}
		var bound []corev1.Pod
		for _, p := range fixture {
			if p.Spec.NodeName == "" {
				return false, nil
			}
			bound = append(bound, p)
		}
		if err := cluster.RequireTasksOnSurvivors(bound, owner); err != nil {
			return false, err
		}
		return true, nil
	}); err != nil {
		t.Fatalf("fixture task placement: %v", err)
	}

	refreshCtx, refreshCancel := context.WithTimeout(ctx, 30*time.Second)
	defer refreshCancel()
	refreshed, err := cluster.DiscoverMembership(refreshCtx, dqliteAddresses(topo))
	if err != nil {
		t.Fatalf("refresh leader before kill: %v", err)
	}
	leaderNow, ok := topo.ByIP(cluster.HostIP(refreshed.Leader.Address))
	if !ok {
		t.Fatalf("refreshed leader %s is not a caesium pod", refreshed.Leader.Address)
	}
	ownerIsLeaderNow := owner.Name == leaderNow.Name
	if ownerIsLeaderNow != wantLeader {
		t.Fatalf("invalidated %s: owner/leader relationship changed (owner=%s leader=%s)", name, owner.Name, leaderNow.Name)
	}
	liveOwner, err := cluster.RefreshMember(ctx, kube, env.Namespace, owner.Name)
	if err != nil {
		t.Fatalf("refresh owner container: %v", err)
	}
	if liveOwner.ContainerID == "" {
		t.Fatalf("owner %s missing container id", owner.Name)
	}

	killCtx, killCancel := context.WithTimeout(ctx, 60*time.Second)
	defer killCancel()
	killAck, err := cluster.RequestHost(killCtx, kube, env.Namespace, cluster.HostRequest{
		RequestID:        uuid.NewString(),
		Action:           cluster.ActionKill,
		OwnerPod:         owner.Name,
		OwnerKindNode:    owner.Node,
		OwnerContainerID: liveOwner.ContainerID,
		RunID:            run.ID,
	})
	if err != nil {
		t.Fatalf("kill owner: %v", err)
	}
	if strings.TrimSpace(killAck.Evidence) == "" {
		t.Fatalf("absent kill evidence")
	}
	if !killEvidenceShowsDeath(killAck.Evidence, liveOwner.ContainerID) {
		t.Fatalf("kill evidence did not show process exit/stopped task for %s:\n%s", liveOwner.ContainerID, killAck.Evidence)
	}
	t.Logf("kill evidence accepted for %s on %s", liveOwner.ContainerID, owner.Node)

	sink.Release(run.ID)
	recoveryStart := time.Now()
	recoverCtx, recoverCancel := context.WithTimeout(ctx, 120*time.Second)
	defer recoverCancel()

	var final cluster.Run
	var recovered cluster.Lease
	var leaseReads recoveryReads[cluster.Lease]
	var runStatusReads recoveryReads[string]
	if err := cluster.Poll(recoverCtx, time.Second, func() (bool, error) {
		got, err := httpAPI.QueryLease(recoverCtx, leaseBase, run.ID)
		leaseReads.observe(got, err)
		if err != nil || got.Generation <= lease.Generation {
			return false, nil
		}
		newOwner, ok := topo.ByNodeAddress(got.OwnerNode)
		if !ok || newOwner.Name == owner.Name {
			return false, nil
		}
		recovered = got
		detail, err := httpAPI.GetRun(recoverCtx, leaseBase, job.ID, run.ID)
		runStatusReads.observe(detail.Status, err)
		if err != nil || !strings.EqualFold(detail.Status, "succeeded") {
			return false, nil
		}
		final = detail
		return true, nil
	}); err != nil {
		t.Logf("DT-RECOVER-01 watchdog run=%s observer=%s (%s) initial_lease=%+v lease_reads=%s run_status_reads=%s",
			run.ID, survivors[0].Name, leaseBase, lease, leaseReads, runStatusReads)
		// Capture both survivors before cleanup restarts the killed member.
		// A final public status can still be informative if every lease read failed.
		probe := httpAPI.WithTimeout(3 * time.Second)
		for _, member := range survivors {
			got, leaseErr := probe.QueryLease(ctx, member.HTTPBase(), run.ID)
			detail, runErr := probe.GetRun(ctx, member.HTTPBase(), job.ID, run.ID)
			t.Logf("post-watchdog survivor=%s (%s) run=%s lease=%+v lease_err=%v public_run=%q status=%q run_err=%v",
				member.Name, member.HTTPBase(), run.ID, got, leaseErr, detail.ID, detail.Status, runErr)
		}
		t.Fatalf("DT-RECOVER-01 takeover/completion while kubelet stopped: %v events=%s", err, eventsJSON(sink))
	}
	measured := time.Since(recoveryStart)
	t.Logf("DT-RECOVER-01 watchdog_s=120 measured_s=%.3f generation %d -> %d owner %s -> %s",
		measured.Seconds(), lease.Generation, recovered.Generation, lease.OwnerNode, recovered.OwnerNode)
	if measured > 120*time.Second {
		t.Fatalf("recovery exceeded 120s watchdog: %s", measured)
	}
	if recovered.OwnerNode == owner.NodeAddress {
		t.Fatalf("surviving owner was not recorded")
	}

	blockStarts := sink.StartsFor(run.ID, cluster.BlockStep)
	blockDone := sink.CompletionsFor(run.ID, cluster.BlockStep)
	succStarts := sink.StartsFor(run.ID, cluster.SuccessorStep)
	succDone := sink.CompletionsFor(run.ID, cluster.SuccessorStep)
	if err := checkSuccessorOrdering(sink.Events(), run.ID, cluster.BlockStep, cluster.SuccessorStep); err != nil {
		t.Fatalf("successor ordering: %v events=%s", err, eventsJSON(sink))
	}
	if len(blockStarts) > 1 {
		t.Logf("duplicate block attempts retained: %d", len(blockStarts))
	}
	if !strings.EqualFold(final.Status, "succeeded") {
		t.Fatalf("public run status %s, want succeeded", final.Status)
	}
	if final.ID != run.ID {
		t.Fatalf("public run id changed from %s to %s", run.ID, final.ID)
	}
	catalog, err := httpAPI.ListJobTasks(ctx, leaseBase, job.ID)
	if err != nil {
		t.Fatalf("list job tasks for nonce correlation: %v", err)
	}
	nameByTaskID := map[string]string{}
	for _, ct := range catalog {
		if ct.ID != "" && ct.Name != "" {
			nameByTaskID[ct.ID] = ct.Name
		}
	}
	correlateSink(t, final, nameByTaskID, blockStarts, cluster.BlockStep)
	correlateSink(t, final, nameByTaskID, succStarts, cluster.SuccessorStep)
	correlateSink(t, final, nameByTaskID, blockDone, cluster.BlockStep)
	correlateSink(t, final, nameByTaskID, succDone, cluster.SuccessorStep)
	var pub []publicTask
	for _, tr := range final.Tasks {
		pub = append(pub, publicTask{Step: nameByTaskID[tr.TaskID], Status: tr.Status})
	}
	if err := checkPublicTerminalAgreement(pub, cluster.BlockStep, cluster.SuccessorStep); err != nil {
		t.Fatalf("public terminal task states: %v", err)
	}

	// The host waits (bounded at 75s) for the node to be Ready, heartbeating
	// and schedulable before it acks, so the next scenario cannot bind its
	// task pod to a node whose kubelet is not serving yet (#611).
	restartCtx, restartCancel := context.WithTimeout(ctx, 120*time.Second)
	defer restartCancel()
	restartAck, err := cluster.RequestHost(restartCtx, kube, env.Namespace, cluster.HostRequest{
		RequestID:     uuid.NewString(),
		Action:        cluster.ActionRestart,
		OwnerPod:      owner.Name,
		OwnerKindNode: owner.Node,
	})
	if err != nil {
		t.Fatalf("restart/rejoin: %v", err)
	}
	restartAcknowledged = true
	t.Logf("restart ack: %s", restartAck.Evidence)

	rejoinCtx, rejoinCancel := context.WithTimeout(ctx, 2*time.Minute)
	defer rejoinCancel()
	var rejoinedContainerID string
	if err := cluster.Poll(rejoinCtx, time.Second, func() (bool, error) {
		topoNow, err := cluster.RequireReadyTopology(rejoinCtx, kube, env.Namespace, env.CandidateDigest)
		if err != nil {
			return false, nil
		}
		back, ok := topoNow.ByName(owner.Name)
		if !ok {
			return false, fmt.Errorf("owner pod %s missing from ready topology", owner.Name)
		}
		if back.UID != owner.UID {
			return false, fmt.Errorf("pod UID changed on rejoin: %s -> %s", owner.UID, back.UID)
		}
		if back.VolumeName != owner.VolumeName {
			return false, fmt.Errorf("PVC volume changed: %s -> %s", owner.VolumeName, back.VolumeName)
		}
		if back.IP != owner.IP {
			return false, fmt.Errorf("pod IP changed: %s -> %s (sandbox not retained)", owner.IP, back.IP)
		}
		// Ready can still describe the killed container until kubelet publishes a new status.
		if back.ContainerID == liveOwner.ContainerID {
			return false, nil
		}
		_, err = cluster.DiscoverMembership(rejoinCtx, dqliteAddresses(topoNow))
		if err != nil {
			return false, nil
		}
		rejoinedContainerID = back.ContainerID
		return true, nil
	}); err != nil {
		t.Fatalf("member %s failed to rejoin in a new container after killing %s: %v", owner.Name, liveOwner.ContainerID, err)
	}

	if err := cluster.WriteRecords(ctx, kube, env.Namespace, name, map[string]any{
		"subtest":            name,
		"run_id":             run.ID,
		"owner_pod":          owner.Name,
		"owner_node":         owner.Node,
		"owner_address":      owner.NodeAddress,
		"leader_before":      leader.Name,
		"lease_before":       lease,
		"lease_after":        recovered,
		"recovery_seconds":   measured.Seconds(),
		"block_starts":       len(blockStarts),
		"block_completions":  len(blockDone),
		"successor_starts":   len(succStarts),
		"successor_complete": len(succDone),
		"public_status":      final.Status,
		"kill_evidence":      killAck.Evidence,
		"killed_container":   liveOwner.ContainerID,
		"rejoined_container": rejoinedContainerID,
	}); err != nil {
		t.Fatalf("inconclusive: persist %s records: %v", name, err)
	}
}

// Keep the last successful read and the last actionable error independently.
// A final request cancelled by the watchdog must not erase a prior SQL or HTTP failure.
type recoveryReads[T any] struct {
	successes int
	failures  int
	lastValue T
	lastError error
}

func (r *recoveryReads[T]) observe(value T, err error) {
	if err == nil {
		r.successes++
		r.lastValue = value
		return
	}
	r.failures++
	if r.lastError == nil || (!errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)) {
		r.lastError = err
	}
}

func (r recoveryReads[T]) String() string {
	value := "unobserved"
	if r.successes > 0 {
		value = fmt.Sprintf("%+v", r.lastValue)
	}
	return fmt.Sprintf("{ok=%d errors=%d last_value=%s last_error=%v}", r.successes, r.failures, value, r.lastError)
}

func correlateSink(t *testing.T, run cluster.Run, nameByTaskID map[string]string, events []recorder.Event, step string) {
	t.Helper()
	if len(events) == 0 {
		t.Fatalf("no sink events to correlate for step %s", step)
	}
	var matching []cluster.Task
	for _, tr := range run.Tasks {
		if nameByTaskID[tr.TaskID] == step {
			matching = append(matching, tr)
		}
	}
	if len(matching) == 0 {
		t.Fatalf("sink step %s has no public task-run identity (catalog names=%v public tasks=%d)", step, nameByTaskID, len(run.Tasks))
	}
	ids := make([]string, 0, len(matching))
	for _, tr := range matching {
		ids = append(ids, fmt.Sprintf("%s/attempt=%d/status=%s", tr.ID, tr.Attempt, tr.Status))
	}
	seenNonce := map[string]struct{}{}
	for _, ev := range events {
		if strings.TrimSpace(ev.Nonce) == "" {
			t.Fatalf("sink %s event missing nonce", step)
		}
		if ev.Step != "" && ev.Step != step {
			t.Fatalf("sink event step %s != %s", ev.Step, step)
		}
		if ev.RunID != run.ID {
			t.Fatalf("sink nonce %s run_id %s != public run %s", ev.Nonce, ev.RunID, run.ID)
		}
		seenNonce[ev.Nonce] = struct{}{}
		t.Logf("correlated nonce=%s step=%s with public task-runs %s", ev.Nonce, step, strings.Join(ids, ","))
	}
	if len(seenNonce) != len(events) {
		t.Logf("duplicate sink nonces for step %s retained (%d events, %d unique)", step, len(events), len(seenNonce))
	}
}

func mustReadyTopology(t *testing.T, ctx context.Context, kube *kubernetes.Clientset, env cluster.Env) cluster.Topology {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var topo cluster.Topology
	if err := cluster.Poll(wait, time.Second, func() (bool, error) {
		got, err := cluster.RequireReadyTopology(wait, kube, env.Namespace, env.CandidateDigest)
		if err != nil {
			return false, nil
		}
		topo = got
		return true, nil
	}); err != nil {
		t.Fatalf("ready topology: %v", err)
	}
	return topo
}

func dqliteAddresses(topo cluster.Topology) []string {
	out := make([]string, 0, len(topo.Members))
	for _, m := range topo.Members {
		out = append(out, m.DqliteAddr())
	}
	return out
}

func eventsJSON(sink *recorder.Sink) string {
	b, _ := json.Marshal(sink.Events())
	return string(b)
}

func truncate(b []byte, n int) string {
	s := string(b)
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func TestOwnerCrashRecoveryReadHistory(t *testing.T) {
	var reads recoveryReads[string]
	for _, tc := range []struct {
		value string
		err   error
		want  string
	}{
		{"", errors.New("lease query status 500"), "{ok=0 errors=1 last_value=unobserved last_error=lease query status 500}"},
		{"old-owner", nil, "{ok=1 errors=1 last_value=old-owner last_error=lease query status 500}"},
		{"survivor", nil, "{ok=2 errors=1 last_value=survivor last_error=lease query status 500}"},
		{"", fmt.Errorf("watchdog: %w", context.DeadlineExceeded), "{ok=2 errors=2 last_value=survivor last_error=lease query status 500}"},
	} {
		reads.observe(tc.value, tc.err)
		if got := reads.String(); got != tc.want {
			t.Errorf("after observe(%q, %v): got %s, want %s", tc.value, tc.err, got, tc.want)
		}
	}
}
