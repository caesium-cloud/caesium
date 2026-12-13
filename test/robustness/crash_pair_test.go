//go:build integration

package robustness

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/caesium-cloud/caesium/test/robustness/cluster"
	"github.com/caesium-cloud/caesium/test/robustness/history"
)

const crashPairKind = "two_voter_crash_loop"

// Keep both kubelets stopped until the host has confirmed both deaths. On
// the first restart wait only for new processes, not readiness or an election.
func (sr *soakRunner) crashPair(t *testing.T, ep SoakEpisode, rec *episodeRecord, id string) {
	before, err := sr.waitHealthy(t.Context(), time.Minute)
	if err != nil {
		sr.blockf(t, rec, "initial voter agreement: %v", err)
	}
	rec.Observations["before"] = before
	initial := sr.members()
	pair := []cluster.Member{sr.leader()}
	for _, m := range initial {
		if m.Name != before.LeaderPod && (len(pair) == 1 || m.Name < pair[1].Name) {
			pair = append(pair[:1], m)
		}
	}
	want := sr.checkPairHistory(t, rec, id, "before", nil)
	for round := 1; round <= 2; round++ {
		sr.crashRound(t, &ep, rec, pair, id, round)
	}
	var after soakMembership
	for _, m := range pair {
		after, err = sr.waitRejoin(t.Context(), m, 3*time.Minute)
		if err != nil {
			sr.blockf(t, rec, "rejoin %s: %v", m.Name, err)
		}
	}
	final := cluster.Topology{Members: sr.members()}
	for _, old := range initial {
		back, ok := final.ByName(old.Name)
		if !ok || !samePairStorage(old, back) {
			sr.blockf(t, rec, "identity changed on %s after rejoin", old.Name)
		}
		if old.Name != pair[0].Name && old.Name != pair[1].Name && old.ContainerID != back.ContainerID {
			sr.blockf(t, rec, "survivor %s also restarted", old.Name)
		}
		rec.Observations["rejoined_container_"+old.Name] = back.ContainerID
	}
	rec.Observations["after"] = after
	if !slices.Equal(before.Members, after.Members) {
		sr.failf(t, rec, "Raft membership changed across process crashes")
	}
	sr.hostSample(t, "pair-rejoined")
	sr.checkPairHistory(t, rec, id, "after", want)
	rec.Observations["progress_after_heal"] = sr.progressProbe(t, ep, rec, "pair", 0)
}

func samePairStorage(old, current cluster.Member) bool {
	return old.Name == current.Name && old.Node == current.Node && old.UID == current.UID &&
		old.IP == current.IP && old.VolumeName != "" && old.VolumeName == current.VolumeName
}

func (sr *soakRunner) crashRound(t *testing.T, ep *SoakEpisode, rec *episodeRecord, pair []cluster.Member, id string, round int) {
	if round > 1 {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		err := cluster.Poll(ctx, time.Second, func() (bool, error) {
			for _, old := range pair {
				back, err := cluster.RefreshMember(ctx, sr.fe.kube, sr.fe.env.Namespace, old.Name)
				if err != nil || back.VolumeName == "" || back.ContainerID == "" || back.ContainerID == old.ContainerID {
					return false, nil
				}
				if !samePairStorage(old, back) {
					return false, fmt.Errorf("%s changed pod, address, node or volume", old.Name)
				}
				cs, err := cluster.CaesiumContainerStatus(&back.Pod)
				if err != nil || cs.State.Running == nil {
					return false, nil
				}
			}
			return true, nil
		})
		if err != nil {
			sr.blockf(t, rec, "waiting for both new processes: %v", err)
		}
	}
	for i, old := range pair {
		// Even a failed kill acknowledgement may leave the kubelet stopped.
		defer func() {
			if err := sr.restartNode(ep, old); err != nil {
				t.Errorf("restart %s: %v", old.Name, err)
			}
		}()
		dead, at := sr.killMember(t, ep, rec, old, id)
		if !samePairStorage(old, dead) || (round > 1 && dead.ContainerID == old.ContainerID) {
			sr.blockf(t, rec, "unexpected victim identity for %s in round %d", old.Name, round)
		}
		pair[i] = dead
		rec.Observations[fmt.Sprintf("kill_%d_%s", round, dead.Name)] = map[string]any{
			"pod_uid": dead.UID, "volume": dead.VolumeName, "container_id": dead.ContainerID, "confirmed_at": at,
		}
	}
	// Force a sample inside the overlap even if it falls between ticker ticks.
	reads := make(map[string]*witnessReads)
	sr.sampleWitness(t.Context(), id, reads)
	rec.Observations[fmt.Sprintf("both_down_%d", round)] = reads
	for name, r := range reads {
		if r.FirstRegression != "" {
			sr.failf(t, rec, "round %d via %s: %s", round, name, r.FirstRegression)
		}
	}
}

// Compare immutable event identities. Dispatch flags and timestamps can
// legitimately change while the bus drains. HTTP SQL can route to the leader,
// so this proves observable history, not byte equality of local database files.
func (sr *soakRunner) checkPairHistory(t *testing.T, rec *episodeRecord, id, phase string, want []history.Persisted) []history.Persisted {
	reads := make(map[string]*witnessReads)
	sr.sampleWitness(t.Context(), id, reads)
	rec.Observations[phase+"_reads"] = reads
	for _, m := range sr.members() {
		r := reads[m.Name]
		if r == nil || r.Succeeded != 1 {
			sr.failf(t, rec, "%s expected successful GET for %s via %s, got %+v", phase, id, m.Name, r)
		}
	}
	for _, m := range sr.members() {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		rows, scope, err := readPersistedEvents(ctx, sr.fe.httpAPI, m.HTTPBase(), id, 2000)
		cancel()
		if err != nil || !scope.Complete {
			sr.blockf(t, rec, "%s history via %s incomplete: %v", phase, m.Name, err)
		}
		events := toHistoryPersisted(rows)
		rec.Observations[phase+"_events_"+m.Name] = events
		if !validPairHistory(id, events, want) {
			sr.failf(t, rec, "%s history via %s missing or changed", phase, m.Name)
		}
		want = events
	}
	return want
}

func validPairHistory(id string, events, want []history.Persisted) bool {
	if len(events) == 0 || (want != nil && !slices.Equal(events, want)) {
		return false
	}
	for i, e := range events {
		if e.RunID != id || e.Type == "" || (i > 0 && e.Sequence <= events[i-1].Sequence) {
			return false
		}
	}
	return true
}

func TestCrashPairRequiresStableHistoryAndStorage(t *testing.T) {
	old := cluster.Member{Name: "one", UID: "pod", IP: "192.0.2.1", Node: "worker", ContainerID: "first", VolumeName: "data"}
	back := old
	back.ContainerID = "second"
	if !samePairStorage(old, back) {
		t.Fatal("process restart rejected")
	}
	for _, volume := range []string{"", "new"} {
		back.VolumeName = volume
		if samePairStorage(old, back) {
			t.Fatalf("accepted volume %q", volume)
		}
	}
	want := []history.Persisted{{Sequence: 1, RunID: "r", Type: "started"}, {Sequence: 3, RunID: "r", Type: "succeeded", TaskID: "task"}}
	if !validPairHistory("r", want, nil) || !validPairHistory("r", slices.Clone(want), want) {
		t.Fatal("stable history rejected")
	}
	changed := slices.Clone(want)
	changed[1].TaskID = "different"
	if validPairHistory("r", nil, nil) || validPairHistory("wrong", want, nil) || validPairHistory("r", want[:1], want) || validPairHistory("r", changed, want) {
		t.Fatal("accepted missing, foreign, shortened or altered history")
	}
}
