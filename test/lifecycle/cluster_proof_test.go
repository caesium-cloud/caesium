//go:build integration

package lifecycle

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/caesium-cloud/caesium/test/robustness/cluster"
	"github.com/caesium-cloud/caesium/test/robustness/recorder"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestReadSnapshotDisputedWriteKeepsAmbiguousCommitUnknown(t *testing.T) {
	const jobID = "9aa0a5d2-1095-4e47-9d78-b6307c13f763"
	committed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/jobs/"+jobID {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"id":"` + jobID + `","annotations":{"snapshot_write":"006099"}}`))
	}))
	defer committed.Close()
	stale := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":"` + jobID + `","annotations":{"snapshot_write":"006098"}}`))
	}))
	defer stale.Close()
	unavailable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer unavailable.Close()

	rows := readSnapshotDisputedWrite(t.Context(), cluster.NewHTTP(""), map[string]string{
		"caesium-1": stale.URL, "caesium-0": committed.URL,
		"caesium-2": unavailable.URL, "missing-address": "",
	}, jobID, "006099", 25*time.Millisecond)
	require.Len(t, rows, 4)
	require.Equal(t, "caesium-0", rows[0].Pod)
	require.Equal(t, http.StatusOK, rows[0].HTTPStatus)
	require.NotNil(t, rows[0].MatchesAttempted)
	require.True(t, *rows[0].MatchesAttempted)
	require.Equal(t, "006098", rows[1].Annotation)
	require.NotNil(t, rows[1].MatchesAttempted)
	require.False(t, *rows[1].MatchesAttempted)
	require.Contains(t, rows[2].Error, "deadline exceeded")
	require.Nil(t, rows[2].MatchesAttempted)
	require.Equal(t, "survivor has no observable HTTP address", rows[3].Error)
	require.Nil(t, rows[3].MatchesAttempted)
	encoded, err := json.Marshal(rows[2])
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"matches_attempted":null`)
}

func TestSnapshotReadbackBasesRetainsMissingSurvivor(t *testing.T) {
	pod := func(name, ip string) corev1.Pod {
		return corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: corev1.PodStatus{PodIP: ip}}
	}
	expected := []corev1.Pod{pod("caesium-0", "10.0.0.1"), pod("caesium-1", "10.0.0.2")}
	bases := snapshotReadbackBases(expected, []corev1.Pod{pod("caesium-1", "10.0.0.3"), pod("caesium-2", "10.0.0.4")})
	require.Equal(t, map[string]string{"caesium-0": "", "caesium-1": "http://10.0.0.3:8080"}, bases)
	rows := readSnapshotDisputedWrite(t.Context(), cluster.NewHTTP(""), snapshotReadbackBases(expected, nil), "job", "000001", time.Second)
	require.Len(t, rows, 2)
	for _, row := range rows {
		require.Equal(t, "survivor has no observable HTTP address", row.Error)
		require.Nil(t, row.MatchesAttempted)
	}
}

func TestReadSnapshotDisputedWriteSerializesUnannotatedJob(t *testing.T) {
	const jobID = "9aa0a5d2-1095-4e47-9d78-b6307c13f763"
	for _, annotations := range []string{"", `,"annotations":null`, `,"annotations":{}`, `,"annotations":{"snapshot_write":""}`} {
		t.Run(annotations, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"id":"` + jobID + `"` + annotations + `}`))
			}))
			defer server.Close()
			rows := readSnapshotDisputedWrite(t.Context(), cluster.NewHTTP(""), map[string]string{"caesium-0": server.URL}, jobID, "000001", time.Second)
			require.Len(t, rows, 1)
			require.Empty(t, rows[0].Error)
			require.Equal(t, jobID, rows[0].JobID)
			require.Empty(t, rows[0].Annotation)
			require.NotNil(t, rows[0].MatchesAttempted)
			require.False(t, *rows[0].MatchesAttempted)
			encoded, err := json.Marshal(rows[0])
			require.NoError(t, err)
			require.Contains(t, string(encoded), `"annotation":""`)
			require.Contains(t, string(encoded), `"job_id":"`+jobID+`"`)
		})
	}
}

func TestResolvePodNameBySourceIP(t *testing.T) {
	const podName = "148d4542-8df5-4bf2-8ff4-d542af055498-7c39392d-d1bf-43fc-b803-fce7d606141f-attempt1-bd606dbc-2d65-4ef4-a0d2-d795606e2673"
	caller := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: podName},
		Status: corev1.PodStatus{PodIP: "10.244.0.42", Phase: corev1.PodRunning}}
	other := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "other"},
		Status: corev1.PodStatus{PodIP: "10.244.0.43", Phase: corev1.PodRunning}}
	name, err := resolvePodNameBySourceIP("10.244.0.42:53535", []corev1.Pod{caller, other})
	require.NoError(t, err)
	require.Equal(t, podName, name, "lookup must retain the full name beyond kubelet's 63-character hostname")
	deleting := caller.DeepCopy()
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	stopped := caller.DeepCopy()
	stopped.Status.Phase = corev1.PodSucceeded
	for _, tc := range []struct {
		name   string
		remote string
		pods   []corev1.Pod
	}{
		{"invalid remote", "not-an-ip:5000", []corev1.Pod{caller}},
		{"missing pod", "10.244.0.44:5000", []corev1.Pod{caller}},
		{"ambiguous IP", "10.244.0.42:5000", []corev1.Pod{caller, caller}},
		{"deleting pod", "10.244.0.42:5000", []corev1.Pod{*deleting}},
		{"stopped pod", "10.244.0.42:5000", []corev1.Pod{*stopped}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := resolvePodNameBySourceIP(tc.remote, tc.pods)
			require.Error(t, err)
		})
	}
}

func TestHeldRecorderStartRequiresQueuedRunIdentity(t *testing.T) {
	const queuedID = "689add98-8ea4-46c4-aa6b-faa12169f45c"
	makeEvent := func(runID, step, kind, nonce, pod string) recorder.Event {
		body, err := json.Marshal(rawAttemptEffect{RunID: runID, Step: step, Event: kind, Nonce: nonce, PodName: pod})
		require.NoError(t, err)
		return recorder.Event{RunID: runID, Step: step, Kind: kind, Nonce: nonce, Raw: string(body)}
	}
	start := makeEvent(queuedID, "hold", "start", "queued-start", "full-queued-pod-name")
	require.True(t, hasHeldRecorderStart(queuedID, []recorder.Event{start}))
	for _, tc := range []struct {
		name   string
		events []recorder.Event
	}{
		{"predecessor start", []recorder.Event{makeEvent("dc37ca3b-12a1-4917-ab2f-01685a1df2b4", "hold", "start", "predecessor-start", "predecessor-pod")}},
		{"completion only", []recorder.Event{makeEvent(queuedID, "hold", "complete", "queued-start", "full-queued-pod-name")}},
		{"different step", []recorder.Event{makeEvent(queuedID, "history", "start", "queued-start", "full-queued-pod-name")}},
		{"no pod identity", []recorder.Event{makeEvent(queuedID, "hold", "start", "queued-start", "")}},
		{"raw identity disagrees", []recorder.Event{{RunID: queuedID, Step: "hold", Kind: "start", Nonce: "other", Raw: start.Raw}}},
		{"no start", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.False(t, hasHeldRecorderStart(queuedID, tc.events),
				"the queued barrier must not be released from unrelated raw evidence")
		})
	}
}

func TestQueuedPreReleaseRequiresCurrentDurableAttempt(t *testing.T) {
	const (
		runID     = "689add98-8ea4-46c4-aa6b-faa12169f45c"
		jobID     = "9aa0a5d2-1095-4e47-9d78-b6307c13f763"
		publicID  = "148d4542-8df5-4bf2-8ff4-d542af055498"
		durableID = "45b15c10-f7ea-4987-9fcd-d05e0522bbd9"
		token     = "queued-test"
	)
	stalePod := publicID + "-" + runID + "-attempt1-bd606dbc-2d65-4ef4-a0d2-d795606e2673"
	currentPod := publicID + "-" + runID + "-attempt2-97675795-84e0-4aea-a36f-cc97ac70663b"
	var run apiRun
	require.NoError(t, json.Unmarshal([]byte(`{"id":"`+runID+`","job_id":"`+jobID+`","status":"running","params":{"TOKEN":"`+token+`"},"tasks":[{"id":"`+publicID+`","status":"running","attempt":2}]}`), &run))
	proof := clusterTaskProof{ID: durableID, RunID: runID, TaskID: publicID,
		Status: "running", Attempt: 2, ClaimAttempt: 2, RuntimeID: currentPod}
	rawStart := func(nonce, podName string) recorder.Event {
		body, err := json.Marshal(rawAttemptEffect{RunID: runID, Step: "hold", Event: "start", Nonce: nonce, PodName: podName})
		require.NoError(t, err)
		return recorder.Event{RunID: runID, Step: "hold", Kind: "start", Nonce: nonce, Raw: string(body)}
	}
	started := func(attempt, claim int, podName string) eventTuple {
		payload, err := json.Marshal(taskStartedAttempt{DurableID: durableID, RunID: runID, TaskID: publicID,
			RuntimeID: podName, Attempt: attempt, ClaimAttempt: claim})
		require.NoError(t, err)
		return eventTuple{Type: "task_started", TaskID: publicID, Payload: string(payload)}
	}
	staleRaw := rawStart("stale-start", stalePod)
	currentRaw := rawStart("current-start", currentPod)
	taskEvents := []eventTuple{started(1, 1, stalePod), started(2, 2, currentPod)}
	require.True(t, hasHeldRecorderStart(runID, []recorder.Event{staleRaw}),
		"the old start reaches the coarse run-level barrier")
	_, err := verifyQueuedHeldAttempt(run, runID, jobID, token, proof, []recorder.Event{staleRaw}, taskEvents)
	require.ErrorContains(t, err, "current runtime", "a stale attempt-1 start cannot release running attempt 2")
	nonces, err := verifyQueuedHeldAttempt(run, runID, jobID, token, proof,
		[]recorder.Event{staleRaw, currentRaw}, taskEvents)
	require.NoError(t, err)
	require.Equal(t, []string{"current-start"}, nonces, "snapshot only the current durable runtime's nonce")
	_, err = verifyQueuedHeldAttempt(run, runID, jobID, token, proof,
		[]recorder.Event{staleRaw, currentRaw}, taskEvents[:1])
	require.Error(t, err, "a raw start without the current persisted task_started event cannot release")
	wrongPublic := run
	wrongPublic.Tasks = append(wrongPublic.Tasks[:0:0], run.Tasks...)
	wrongPublic.Tasks[0].Attempt = 1
	_, err = verifyQueuedHeldAttempt(wrongPublic, runID, jobID, token, proof,
		[]recorder.Event{staleRaw, currentRaw}, taskEvents)
	require.Error(t, err, "the public and durable current attempts must agree")
}

func TestReadClusterTaskProofQueriesPublicIdentity(t *testing.T) {
	const (
		runID     = "7c39392d-d1bf-43fc-b803-fce7d606141f"
		publicID  = "148d4542-8df5-4bf2-8ff4-d542af055498"
		durableID = "45b15c10-f7ea-4987-9fcd-d05e0522bbd9"
	)
	type queryRequest struct {
		SQL   string `json:"sql"`
		Limit int    `json:"limit"`
	}
	requests := make(chan queryRequest, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request queryRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		requests <- request
		_ = json.NewEncoder(w).Encode(cluster.QueryResponse{RowCount: 1, Rows: [][]any{{
			durableID, runID, publicID, "10.244.3.6:9001", 2, 1, 1, "task-pod", "running", nil,
		}}})
	}))
	defer server.Close()

	proof, err := readClusterTaskProof(context.Background(), cluster.NewHTTP(""), server.URL, runID, publicID)
	require.NoError(t, err)
	request := <-requests
	require.Equal(t, durableID, proof.ID)
	require.Equal(t, 2, request.Limit, "two rows must be visible to reject an ambiguous public task")
	require.Contains(t, request.SQL, "WHERE job_run_id = '"+runID+"' AND task_id = '"+publicID+"' LIMIT 2")
	require.NotContains(t, request.SQL, "AND id =")
}

func TestParseClusterTaskProofIdentity(t *testing.T) {
	const (
		runID     = "7c39392d-d1bf-43fc-b803-fce7d606141f"
		publicID  = "148d4542-8df5-4bf2-8ff4-d542af055498"
		durableID = "45b15c10-f7ea-4987-9fcd-d05e0522bbd9"
		otherID   = "6000f2af-5260-4ad2-947c-788e4535b329"
	)
	row := []any{durableID, runID, publicID, "10.244.3.6:9001", float64(2), float64(1), float64(1), "task-pod", "succeeded", `{"recorder_nonce":"effect-1","recorder_pod":"task-pod"}`}
	valid := cluster.QueryResponse{RowCount: 1, Rows: [][]any{row}}
	proof, err := parseClusterTaskProof(valid, runID, publicID)
	require.NoError(t, err)
	require.Equal(t, durableID, proof.ID, "public task identity must resolve to the durable row")
	require.Equal(t, runID, proof.RunID)
	require.Equal(t, publicID, proof.TaskID)
	require.Equal(t, "effect-1", proof.RecorderNonce)
	require.Equal(t, "task-pod", proof.RecorderPod)
	require.Equal(t, "task-pod", proof.RuntimeID)
	require.Equal(t, 1, proof.ClaimAttempt)
	require.Equal(t, int64(2), proof.OwnerGeneration)
	require.Equal(t, 1, proof.Attempt)

	for _, tc := range []struct {
		name string
		resp cluster.QueryResponse
	}{
		{"missing", cluster.QueryResponse{}},
		{"duplicate public task", cluster.QueryResponse{RowCount: 2, Rows: [][]any{row, {otherID, runID, publicID, "", float64(2), float64(1), float64(1), "task-pod", "running", nil}}}},
		{"inconsistent row count", cluster.QueryResponse{RowCount: 2, Rows: [][]any{row}}},
		{"wrong run", cluster.QueryResponse{RowCount: 1, Rows: [][]any{{durableID, otherID, publicID, "", float64(2), float64(1), float64(1), "task-pod", "running", nil}}}},
		{"wrong public task", cluster.QueryResponse{RowCount: 1, Rows: [][]any{{durableID, runID, otherID, "", float64(2), float64(1), float64(1), "task-pod", "running", nil}}}},
		{"invalid durable id", cluster.QueryResponse{RowCount: 1, Rows: [][]any{{"not-a-uuid", runID, publicID, "", float64(2), float64(1), float64(1), "task-pod", "running", nil}}}},
		{"missing column", cluster.QueryResponse{RowCount: 1, Rows: [][]any{row[:9]}}},
		{"invalid output", cluster.QueryResponse{RowCount: 1, Rows: [][]any{{durableID, runID, publicID, "", float64(2), float64(1), float64(1), "task-pod", "succeeded", `{"recorder_nonce":`}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseClusterTaskProof(tc.resp, runID, publicID)
			require.Error(t, err)
		})
	}
}

func TestRetainedClusterTaskIdentityRejectsReplacement(t *testing.T) {
	const (
		runID     = "7c39392d-d1bf-43fc-b803-fce7d606141f"
		publicID  = "148d4542-8df5-4bf2-8ff4-d542af055498"
		durableID = "45b15c10-f7ea-4987-9fcd-d05e0522bbd9"
		otherID   = "6000f2af-5260-4ad2-947c-788e4535b329"
	)
	seed := clusterTaskProof{ID: durableID, RunID: runID, TaskID: publicID, Attempt: 1, Status: "running"}
	terminal := seed
	terminal.Status = "succeeded"
	require.NoError(t, verifyRetainedTaskIdentity(seed, terminal, runID, publicID),
		"the same durable row may change from running to succeeded")
	terminal.Attempt = 2
	require.NoError(t, verifyRetainedTaskIdentity(seed, terminal, runID, publicID),
		"a held run may retry on the same durable row")
	terminalSeed := seed
	terminalSeed.Status = "succeeded"
	regressedSeed := seed
	regressedSeed.Attempt = 2

	for _, tc := range []struct {
		name    string
		seed    clusterTaskProof
		current clusterTaskProof
	}{
		{"replacement row with same visible attempt", seed, clusterTaskProof{ID: otherID, RunID: runID, TaskID: publicID, Attempt: 1, Status: "succeeded"}},
		{"changed terminal attempt", terminalSeed, terminal},
		{"regressed held attempt", regressedSeed, clusterTaskProof{ID: durableID, RunID: runID, TaskID: publicID, Attempt: 1, Status: "succeeded"}},
		{"missing baseline", clusterTaskProof{}, terminal},
		{"wrong baseline run", clusterTaskProof{ID: durableID, RunID: otherID, TaskID: publicID, Attempt: 1}, terminal},
		{"wrong baseline public task", clusterTaskProof{ID: durableID, RunID: runID, TaskID: otherID, Attempt: 1}, terminal},
		{"wrong current run", seed, clusterTaskProof{ID: durableID, RunID: otherID, TaskID: publicID, Attempt: 1}},
		{"wrong current public task", seed, clusterTaskProof{ID: durableID, RunID: runID, TaskID: otherID, Attempt: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Error(t, verifyRetainedTaskIdentity(tc.seed, tc.current, runID, publicID))
		})
	}
	_, err := readRetainedClusterTaskProof(context.Background(), nil, "", nil, runID, publicID)
	require.ErrorContains(t, err, "no pre-upgrade durable task proof")
}

func TestVerifySeedHeldAttemptRequiresCurrentRuntimeStart(t *testing.T) {
	const (
		runID     = "7c39392d-d1bf-43fc-b803-fce7d606141f"
		publicID  = "148d4542-8df5-4bf2-8ff4-d542af055498"
		durableID = "45b15c10-f7ea-4987-9fcd-d05e0522bbd9"
	)
	oldPod := publicID + "-" + runID + "-attempt1-bd606dbc-2d65-4ef4-a0d2-d795606e2673"
	currentPod := publicID + "-" + runID + "-attempt2-97675795-84e0-4aea-a36f-cc97ac70663b"
	proof := clusterTaskProof{ID: durableID, RunID: runID, TaskID: publicID, Status: "running",
		Attempt: 2, ClaimAttempt: 2, RuntimeID: currentPod}
	raw := func(kind, nonce, podName string) recorder.Event {
		body, err := json.Marshal(rawAttemptEffect{RunID: runID, Step: "hold", Nonce: nonce, PodName: podName, Event: kind})
		require.NoError(t, err)
		return recorder.Event{RunID: runID, Step: "hold", Kind: kind, Nonce: nonce, Raw: string(body)}
	}
	payload, err := json.Marshal(taskStartedAttempt{DurableID: durableID, RunID: runID, TaskID: publicID,
		RuntimeID: currentPod, Attempt: 2, ClaimAttempt: 2})
	require.NoError(t, err)
	events := []eventTuple{{Sequence: 9, Type: "task_started", TaskID: publicID, Payload: string(payload)}}
	currentStart := raw("start", "current-start", currentPod)
	oldStart := raw("start", "old-start", oldPod)
	require.NoError(t, verifySeedHeldAttempt(proof, []recorder.Event{oldStart, currentStart}, events))
	require.ErrorContains(t, verifySeedHeldAttempt(proof, []recorder.Event{oldStart}, events), "has no raw start",
		"an old raw start cannot qualify a newly advanced durable runtime at Seed")
	require.Error(t, verifySeedHeldAttempt(proof, []recorder.Event{oldStart, currentStart}, nil),
		"raw effects cannot replace a persisted task_started identity")
	require.ErrorContains(t, verifySeedHeldAttempt(proof,
		[]recorder.Event{oldStart, currentStart, raw("complete", "current-start", currentPod)}, events),
		"already emitted a completion")
}

func TestReconcileRetainedAttemptEffects(t *testing.T) {
	const (
		runID     = "7c39392d-d1bf-43fc-b803-fce7d606141f"
		publicID  = "148d4542-8df5-4bf2-8ff4-d542af055498"
		durableID = "45b15c10-f7ea-4987-9fcd-d05e0522bbd9"
	)
	pod := func(claim int, suffix string) string {
		return publicID + "-" + runID + "-attempt" + string(rune('0'+claim)) + "-" + suffix
	}
	seedPod := pod(1, "bd606dbc-2d65-4ef4-a0d2-d795606e2673")
	retryPod := pod(2, "97675795-84e0-4aea-a36f-cc97ac70663b")
	ghostPod := pod(3, "510e014b-11a1-48b2-8237-4827961f7090")
	seed := clusterTaskProof{ID: durableID, RunID: runID, TaskID: publicID,
		Attempt: 1, ClaimAttempt: 1, RuntimeID: seedPod, Status: "running"}
	terminal := seed
	terminal.Attempt, terminal.ClaimAttempt = 2, 2
	terminal.RuntimeID, terminal.RecorderPod = retryPod, retryPod
	terminal.Status, terminal.RecorderNonce = "succeeded", "retry-complete"
	raw := func(kind, nonce, podName string) recorder.Event {
		body, err := json.Marshal(rawAttemptEffect{RunID: runID, Step: "hold", Nonce: nonce, PodName: podName, Event: kind})
		require.NoError(t, err)
		return recorder.Event{RunID: runID, Step: "hold", Kind: kind, Nonce: nonce, Raw: string(body)}
	}
	started := func(sequence uint64, attempt, claim int, podName string) eventTuple {
		payload, err := json.Marshal(taskStartedAttempt{DurableID: durableID, RunID: runID,
			TaskID: publicID, RuntimeID: podName, Attempt: attempt, ClaimAttempt: claim})
		require.NoError(t, err)
		return eventTuple{Sequence: sequence, Type: "task_started", TaskID: publicID, Payload: string(payload)}
	}
	validRaw := []recorder.Event{raw("start", "seed-start", seedPod),
		raw("start", "retry-complete", retryPod), raw("complete", "retry-complete", retryPod)}
	validTasks := []eventTuple{started(11, 1, 1, seedPod), started(12, 2, 2, retryPod)}
	require.NoError(t, reconcileRetainedAttemptEffects(seed, terminal, []string{"seed-start"}, validRaw, validTasks),
		"each raw nonce must join a persisted durable task_started attempt by pod name")
	sameAttempt := seed
	sameAttempt.Status, sameAttempt.RecorderNonce, sameAttempt.RecorderPod = "succeeded", "seed-start", seedPod
	require.NoError(t, reconcileRetainedAttemptEffects(seed, sameAttempt, []string{"seed-start"},
		[]recorder.Event{raw("start", "seed-start", seedPod), raw("start", "duplicate-start", seedPod),
			raw("complete", "seed-start", seedPod)}, validTasks[:1]),
		"duplicate raw starts from one durable attempt remain observable")
	for _, tc := range []struct {
		name   string
		change func(*clusterTaskProof, *[]string, *[]recorder.Event, *[]eventTuple)
	}{
		{"missing task_started", func(_ *clusterTaskProof, _ *[]string, _ *[]recorder.Event, e *[]eventTuple) { *e = nil }},
		{"missing pod name", func(_ *clusterTaskProof, _ *[]string, r *[]recorder.Event, _ *[]eventTuple) {
			(*r)[1].Raw = `{"run_id":"` + runID + `","step":"hold","nonce":"retry-complete","event":"start"}`
		}},
		{"wrong durable identity", func(_ *clusterTaskProof, _ *[]string, _ *[]recorder.Event, e *[]eventTuple) {
			(*e)[1].Payload = `{"id":"6000f2af-5260-4ad2-947c-788e4535b329"}`
		}},
		{"duplicate runtime event", func(_ *clusterTaskProof, _ *[]string, _ *[]recorder.Event, e *[]eventTuple) {
			*e = append(*e, (*e)[1])
		}},
		{"raw pod without persisted runtime", func(_ *clusterTaskProof, _ *[]string, r *[]recorder.Event, _ *[]eventTuple) {
			(*r)[1] = raw("start", "retry-complete", seedPod+"-foreign")
		}},
		{"completion from different pod", func(_ *clusterTaskProof, _ *[]string, r *[]recorder.Event, _ *[]eventTuple) {
			(*r)[2] = raw("complete", "retry-complete", seedPod)
		}},
		{"terminal runtime changed", func(p *clusterTaskProof, _ *[]string, _ *[]recorder.Event, _ *[]eventTuple) {
			p.RuntimeID = seedPod
		}},
		{"terminal claim changed", func(p *clusterTaskProof, _ *[]string, _ *[]recorder.Event, _ *[]eventTuple) {
			p.ClaimAttempt = 3
		}},
		{"missing intermediate attempt", func(p *clusterTaskProof, _ *[]string, _ *[]recorder.Event, _ *[]eventTuple) {
			p.Attempt = 3
		}},
		{"ghost attempt after terminal", func(_ *clusterTaskProof, _ *[]string, r *[]recorder.Event, e *[]eventTuple) {
			*e = append(*e, started(13, 3, 3, ghostPod))
			*r = append(*r, raw("start", "ghost-start", ghostPod))
		}},
		{"claim missing from pod name", func(_ *clusterTaskProof, _ *[]string, _ *[]recorder.Event, e *[]eventTuple) {
			(*e)[1] = started(12, 2, 3, retryPod)
		}},
		{"orphan completion", func(_ *clusterTaskProof, _ *[]string, r *[]recorder.Event, _ *[]eventTuple) {
			*r = append(*r, raw("complete", "orphan", retryPod))
		}},
		{"terminal completion missing", func(_ *clusterTaskProof, _ *[]string, r *[]recorder.Event, _ *[]eventTuple) {
			*r = (*r)[:2]
		}},
		{"baseline start missing", func(_ *clusterTaskProof, _ *[]string, r *[]recorder.Event, _ *[]eventTuple) {
			*r = (*r)[1:]
		}},
		{"duplicate baseline nonce", func(_ *clusterTaskProof, b *[]string, _ *[]recorder.Event, _ *[]eventTuple) {
			*b = append(*b, "seed-start")
		}},
		{"no baseline nonce", func(_ *clusterTaskProof, b *[]string, _ *[]recorder.Event, _ *[]eventTuple) {
			*b = nil
		}},
		{"prior attempt completion", func(p *clusterTaskProof, _ *[]string, r *[]recorder.Event, _ *[]eventTuple) {
			p.RecorderNonce, p.RecorderPod = "seed-start", seedPod
			*r = append(*r, raw("complete", "seed-start", seedPod))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := terminal
			baseline := []string{"seed-start"}
			rawEvents := append([]recorder.Event(nil), validRaw...)
			taskEvents := append([]eventTuple(nil), validTasks...)
			tc.change(&candidate, &baseline, &rawEvents, &taskEvents)
			require.Error(t, reconcileRetainedAttemptEffects(seed, candidate, baseline, rawEvents, taskEvents))
		})
	}
}

// mixedFakeRun scripts one held run: the lease owner and claimed worker (dqlite
// addresses of held members), the terminal status after release, and whether
// the durable attempt is re-claimed on another runtime before it terminates.
type mixedFakeRun struct {
	owner, worker string
	status        string
	reclaim       bool
}

type mixedFakeState struct {
	mixedFakeRun
	id, task, durable, nonce, pod string
	released                      bool
}

// mixedFake answers the public API, the dqlite query endpoint and the raw
// effect recorder for scripted held runs, in trigger order.
type mixedFake struct {
	jobID  string
	script []mixedFakeRun
	mu     sync.Mutex
	runs   []*mixedFakeState
}

func (f *mixedFake) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	f.serve(rec, r)
	resp := rec.Result()
	resp.Request = r
	return resp, nil
}

func (f *mixedFake) find(text string) *mixedFakeState {
	for _, run := range f.runs {
		if strings.Contains(text, run.id) {
			return run
		}
	}
	return nil
}

func (f *mixedFake) rawEvent(run *mixedFakeState, kind string) recorder.Event {
	raw, _ := json.Marshal(rawAttemptEffect{RunID: run.id, Step: "hold", Nonce: run.nonce, PodName: run.pod, Event: kind})
	return recorder.Event{RunID: run.id, Step: "hold", Kind: kind, Nonce: run.nonce, Raw: string(raw)}
}

func (f *mixedFake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(status int, v any) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/jobs/"+f.jobID+"/run":
		if len(f.runs) == len(f.script) {
			http.Error(w, "script exhausted", http.StatusInternalServerError)
			return
		}
		n := len(f.runs)
		run := &mixedFakeState{mixedFakeRun: f.script[n], id: uuid.NewString(), task: uuid.NewString(),
			durable: uuid.NewString(), nonce: fmt.Sprintf("nonce-%d", n), pod: fmt.Sprintf("task-pod-%d", n)}
		f.runs = append(f.runs, run)
		reply(http.StatusAccepted, map[string]any{"id": run.id, "job_id": f.jobID, "status": "running"})
	case r.URL.Host == "lifecycle-recorder:8090" && r.URL.Path == "/records":
		events := []recorder.Event{}
		for _, run := range f.runs {
			events = append(events, f.rawEvent(run, "start"))
			if run.released && run.status == "succeeded" {
				events = append(events, f.rawEvent(run, "complete"))
			}
		}
		reply(http.StatusOK, events)
	case r.URL.Host == "lifecycle-recorder:8090" && r.URL.Path == "/release":
		run := f.find(r.URL.RawQuery)
		if run == nil {
			http.Error(w, "unknown run", http.StatusNotFound)
			return
		}
		run.released = true
		reply(http.StatusOK, map[string]string{"status": "released"})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/database/query":
		var body struct {
			SQL string `json:"sql"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		run := f.find(body.SQL)
		switch {
		case run == nil:
			http.Error(w, "unknown run", http.StatusBadRequest)
		case strings.Contains(body.SQL, "FROM run_leases"):
			reply(http.StatusOK, map[string]any{"row_count": 1, "rows": [][]any{{run.id, run.owner, 3, "2026-09-30T00:00:00Z"}}})
		case strings.Contains(body.SQL, "FROM task_runs"):
			status, claim, runtime := "running", 1, run.pod
			var output any
			if run.released {
				status = run.status
				if run.reclaim {
					claim, runtime = 2, run.pod+"-reclaimed"
				}
				if status == "succeeded" {
					output = fmt.Sprintf(`{"recorder_nonce":%q,"recorder_pod":%q}`, run.nonce, runtime)
				}
			}
			reply(http.StatusOK, map[string]any{"row_count": 1, "rows": [][]any{
				{run.durable, run.id, run.task, run.worker, 3, 1, claim, runtime, status, output}}})
		default:
			http.Error(w, "unexpected query", http.StatusBadRequest)
		}
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/jobs/"+f.jobID+"/runs/"):
		run := f.find(r.URL.Path)
		if run == nil {
			http.Error(w, "unknown run", http.StatusNotFound)
			return
		}
		status := "running"
		if run.released {
			status = run.status
		}
		reply(http.StatusOK, map[string]any{"id": run.id, "job_id": f.jobID, "status": status,
			"tasks": []map[string]any{{"id": run.task, "task_id": run.task, "status": status, "attempt": 1}}})
	default:
		http.Error(w, "unexpected request "+r.Method+" "+r.URL.String(), http.StatusNotFound)
	}
}

// runMixedScript drives the real observation loop and attemptMixedCrossing
// against a scripted held window and returns the observation, the case record
// it decided, and the record as written to the artifacts directory.
func runMixedScript(t *testing.T, script []mixedFakeRun) (mixedObservation, caseRecord, caseRecord) {
	t.Helper()
	const (
		candidate = "10.0.0.2"
		previous0 = "10.0.0.10"
		previous1 = "10.0.0.11"
	)
	t.Setenv("CAESIUM_LIFECYCLE_ARTIFACTS", t.TempDir())
	t.Setenv("CAESIUM_LIFECYCLE_ID", "lifecycle-hermetic-mixed")
	t.Setenv("CAESIUM_LIFECYCLE_BASE_URL", "http://"+candidate+":8080")
	fake := &mixedFake{jobID: uuid.NewString(), script: script}
	prev := http.DefaultTransport
	http.DefaultTransport = fake
	t.Cleanup(func() { http.DefaultTransport = prev })

	member := func(name, ip, version string) mixedHeldMember {
		return mixedHeldMember{Name: name, IP: ip, Version: version, member: cluster.Member{Name: name, IP: ip}}
	}
	window := map[string]mixedHeldMember{
		"caesium-2": member("caesium-2", candidate, "candidate"),
		"caesium-0": member("caesium-0", previous0, "previous"),
		"caesium-1": member("caesium-1", previous1, "previous"),
	}
	fx := clusterFixture{Jobs: map[string]jobFixture{"inflight": {ID: fake.jobID}}}
	h := cluster.NewHTTP("manual-key")
	readBase := window[mixedHeldCandidateMember].member.HTTPBase()
	ctx := t.Context()
	logged := 0
	obs := observeMixedDirections(ctx, mixedDirections, 20*time.Second, time.Millisecond,
		func(direction mixedDirection, n int) (map[string]any, mixedAttempt) {
			trigger := window[direction.Triggers[n%len(direction.Triggers)]]
			return attemptMixedCrossing(ctx, t, fx, h, readBase, window, direction, trigger)
		},
		func(attempts []mixedAttempt) { logged = len(attempts) })
	require.Equal(t, len(obs.Attempts), logged, "every attempt is logged as it happens")
	require.Len(t, fake.runs, len(obs.Attempts), "every attempt triggered exactly one scripted run")

	rec := mixedCaseRecord(obs, mixedDirections)
	writeCase(t, rec)
	var written caseRecord
	raw, err := os.ReadFile(filepath.Join(artifactsDir(t), "cases", sanitize(mixedCaseName)+".json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &written))
	return obs, rec, written
}

func mixedVerdicts(obs mixedObservation) []mixedVerdict {
	out := make([]mixedVerdict, 0, len(obs.Attempts))
	for _, a := range obs.Attempts {
		out = append(out, a.Verdict)
	}
	return out
}

const (
	mixedFakeCandidate = "10.0.0.2:9001"
	mixedFakePrevious0 = "10.0.0.10:9001"
	mixedFakePrevious1 = "10.0.0.11:9001"
)

func TestMixedCrossingPassesBothDirections(t *testing.T) {
	obs, rec, written := runMixedScript(t, []mixedFakeRun{
		{owner: mixedFakeCandidate, worker: mixedFakePrevious0, status: "succeeded"},
		{owner: mixedFakePrevious0, worker: mixedFakeCandidate, status: "succeeded"},
	})
	require.Equal(t, []mixedVerdict{mixedCrossed, mixedCrossed}, mixedVerdicts(obs))
	require.Empty(t, obs.Failures)
	require.Len(t, obs.Crossings, 2)
	require.Equal(t, statusPass, rec.Status)
	require.Equal(t, statusPass, written.Status)
}

// #596 review: a proved cross-version run that fails is a demonstrated failure.
// Neither a later success in the same shape nor the opposite crossing may turn
// the case into a pass, and the failed direction is not retried.
func TestMixedCrossingFailureThenSuccessFailsCase(t *testing.T) {
	obs, rec, written := runMixedScript(t, []mixedFakeRun{
		{owner: mixedFakeCandidate, worker: mixedFakePrevious0, status: "failed"},
		{owner: mixedFakeCandidate, worker: mixedFakePrevious0, status: "succeeded"},
		{owner: mixedFakePrevious0, worker: mixedFakeCandidate, status: "succeeded"},
	})
	require.False(t, t.Failed())
	// The failed candidate-owner direction stops; its next scripted run lands
	// on the previous-owner direction as an opposite-direction success.
	require.Equal(t, []mixedVerdict{mixedFailed, mixedRetry, mixedCrossed}, mixedVerdicts(obs))
	failure := obs.Attempts[0]
	require.True(t, failure.CrossVersion)
	require.Equal(t, "candidate", failure.OwnerVersion)
	require.Equal(t, "previous", failure.WorkerVersion)
	require.Equal(t, "failed", failure.ObservedStatus)
	require.Contains(t, failure.Outcome, "proved cross-version run ended failed")
	require.Equal(t, []mixedAttempt{failure}, obs.Failures)
	require.NotContains(t, obs.Crossings, "candidate-owner-previous-worker")
	require.Contains(t, obs.Crossings, "previous-owner-candidate-worker")

	require.Equal(t, statusFail, rec.Status)
	require.Equal(t, statusFail, written.Status)
	require.Contains(t, written.Detail, failure.RunID)
	require.Contains(t, written.Detail, `observed status "failed"`)

	// AfterUpgrade re-derives the case from the crossing evidence; even with
	// both directions crossed there, it must keep the held window's failure.
	writeJSON(t, "cluster-mixed-crossing.json", map[string]any{"crossings": map[string]any{
		"candidate-owner-previous-worker": map[string]any{}, "previous-owner-candidate-worker": map[string]any{}},
		"failures": obs.Failures})
	kept, write := mixedCaseAfterUpgrade(t)
	require.False(t, write)
	require.Equal(t, statusFail, kept.Status)
	require.NoError(t, os.Remove(filepath.Join(artifactsDir(t), "cases", sanitize(mixedCaseName)+".json")))
	rederived, write := mixedCaseAfterUpgrade(t)
	require.True(t, write)
	require.Equal(t, statusFail, rederived.Status)
}

func TestMixedCrossingRetriesSameVersionFailure(t *testing.T) {
	obs, rec, written := runMixedScript(t, []mixedFakeRun{
		{owner: mixedFakePrevious0, worker: mixedFakePrevious1, status: "failed"},
		{owner: mixedFakeCandidate, worker: mixedFakePrevious1, status: "succeeded"},
		{owner: mixedFakePrevious1, worker: mixedFakeCandidate, status: "succeeded"},
	})
	require.Equal(t, []mixedVerdict{mixedRetry, mixedCrossed, mixedCrossed}, mixedVerdicts(obs))
	require.False(t, obs.Attempts[0].CrossVersion)
	require.Equal(t, "failed", obs.Attempts[0].ObservedStatus)
	require.Equal(t, "owner and worker ran the same version", obs.Attempts[0].Outcome)
	require.Empty(t, obs.Failures)
	require.Equal(t, statusPass, rec.Status)
	require.Equal(t, statusPass, written.Status)
}

func TestMixedCrossingChangedDurableAttemptFailsCase(t *testing.T) {
	obs, rec, written := runMixedScript(t, []mixedFakeRun{
		{owner: mixedFakeCandidate, worker: mixedFakePrevious0, status: "succeeded", reclaim: true},
		{owner: mixedFakeCandidate, worker: mixedFakePrevious0, status: "succeeded"},
		{owner: mixedFakePrevious0, worker: mixedFakeCandidate, status: "succeeded"},
	})
	require.Equal(t, []mixedVerdict{mixedFailed, mixedRetry, mixedCrossed}, mixedVerdicts(obs))
	require.True(t, obs.Attempts[0].CrossVersion)
	require.Equal(t, "succeeded", obs.Attempts[0].ObservedStatus)
	require.Contains(t, obs.Attempts[0].Outcome, "changed its durable attempt")
	require.Equal(t, statusFail, rec.Status)
	require.Equal(t, statusFail, written.Status)
	require.Contains(t, written.Detail, "changed its durable attempt")
}

func TestCaptureClusterRunTimeoutDiagnosticRetainsLeaseTaskPodAndRawEvidence(t *testing.T) {
	runID := uuid.NewString()
	jobID := uuid.NewString()
	taskID := uuid.NewString()
	taskRunID := uuid.NewString()
	otherRunID := uuid.NewString()

	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/database/query":
			var body struct {
				SQL string `json:"sql"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			switch {
			case strings.Contains(body.SQL, "FROM job_runs"):
				_, _ = fmt.Fprintf(w, `{"rows":[[%q,"running","","2026-12-01T00:00:00Z","2026-12-01T00:00:00Z",null]],"row_count":1}`, runID)
			case strings.Contains(body.SQL, "FROM run_leases"):
				_, _ = fmt.Fprintf(w, `{"rows":[[%q,"10.244.3.5:9001",2,"2026-12-01T00:05:00Z","2026-12-01T00:00:00Z"]],"row_count":1}`, runID)
			case strings.Contains(body.SQL, "FROM task_runs"):
				_, _ = fmt.Fprintf(w, `{"rows":[[%q,%q,"running","10.244.1.3:9001","2026-12-01T00:05:00Z",2,1,2,"ns/pod-%s","",""]],"row_count":1}`, taskRunID, taskID, runID)
			default:
				http.Error(w, "unexpected sql", http.StatusBadRequest)
			}
		case r.Method == http.MethodGet && r.URL.Path == "/v1/events":
			// Emit one completed event frame followed by a truncated trailing frame
			// so readEventBacklog returns both the completed event and an error.
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintln(w, `data: {"sequence":7,"type":"run_started"}`)
			_, _ = fmt.Fprintln(w)
			_, _ = fmt.Fprint(w, `data: {"sequence":8`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiServer.Close()

	recorderServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/records" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode([]recorder.Event{
			{RunID: runID, Step: "hold", Kind: "start", Nonce: "n-1"},
			{RunID: otherRunID, Step: "hold", Kind: "complete", Nonce: "n-other"},
		})
	}))
	defer recorderServer.Close()

	pods := []corev1.Pod{
		{ObjectMeta: metav1.ObjectMeta{Name: "caesium-0"}, Status: corev1.PodStatus{PodIP: "10.244.2.5", Phase: corev1.PodRunning}},
		{ObjectMeta: metav1.ObjectMeta{Name: taskID + "-" + runID + "-attempt2-abcd"}, Status: corev1.PodStatus{PodIP: "10.244.1.9", Phase: corev1.PodSucceeded}},
	}
	diag := captureClusterRunTimeoutDiagnosticWithPods(
		t.Context(), cluster.NewHTTP(""), apiServer.URL, &client{base: apiServer.URL}, recorderServer.URL,
		"inflight", jobID, runID, apiRun{ID: runID, JobID: jobID, Status: "running"},
		fmt.Errorf("run %s never satisfied the condition (last status \"running\", error \"\")", runID),
		func(context.Context) ([]corev1.Pod, error) { return pods, nil },
	)

	require.Equal(t, runID, diag.RunID)
	require.NotNil(t, diag.JobRunRow)
	require.NotNil(t, diag.RunLeaseRow)
	require.NotNil(t, diag.TaskRunRows)
	require.Len(t, diag.Pods, 2)
	require.Len(t, diag.RawEvents, 1, "only events for the timed-out run are retained")
	require.Equal(t, "start", diag.RawEvents[0].Kind)
	require.Len(t, diag.TaskEvents, 1, "completed SSE events must be retained even when the stream ends with an error")
	require.Equal(t, uint64(7), diag.TaskEvents[0].Sequence)
	require.Equal(t, "run_started", diag.TaskEvents[0].Type)
	require.NotEmpty(t, diag.TaskEventsErr, "stream error must be recorded alongside retained events")

	summary := diag.summary()
	require.Contains(t, summary, "lease=owner:10.244.3.5:9001 gen:2")
	require.Contains(t, summary, "task=status:running claimed_by:10.244.1.3:9001")
	require.Contains(t, summary, "raw=starts:1 completes:0")
	require.Contains(t, summary, "matching_pods=1 total_pods=2")

	// Degraded probes must still produce a valid diagnostic record without failing.
	degraded := captureClusterRunTimeoutDiagnosticWithPods(
		t.Context(), cluster.NewHTTP(""), apiServer.URL, nil, recorderServer.URL+"/missing",
		"inflight", jobID, "not-a-uuid", apiRun{Status: "running"}, nil,
		func(context.Context) ([]corev1.Pod, error) { return nil, fmt.Errorf("apiserver unreachable") },
	)
	require.Contains(t, degraded.JobRunError, "invalid run id")
	require.Contains(t, degraded.PodsError, "apiserver unreachable")
	require.NotEmpty(t, degraded.RawError)
	require.Contains(t, degraded.summary(), "pods_err=apiserver unreachable")
}
