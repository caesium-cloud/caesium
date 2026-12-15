//go:build integration

package test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
)

type pendingTaskApproval struct {
	GateID    string    `json:"gate_id"`
	JobID     string    `json:"job_id"`
	RunID     string    `json:"run_id"`
	TaskID    string    `json:"task_id"`
	TaskName  string    `json:"task_name"`
	Namespace string    `json:"namespace"`
	CanDecide bool      `json:"can_decide"`
	ExpiresAt time.Time `json:"expires_at"`
}

func (s *IntegrationTestSuite) applyApprovalJob(f *nsRoutesFixture, keyID, timeout, onTimeout, callbackURL string) string {
	s.T().Helper()
	alias := fmt.Sprintf("approval-%d", time.Now().UnixNano())
	callbacks := ""
	if callbackURL != "" {
		callbacks = fmt.Sprintf(`callbacks:
  - type: notification
    configuration:
      url: %q`, callbackURL)
	}
	dir := s.writeJobManifest(fmt.Sprintf(`
apiVersion: v1
kind: Job
metadata:
  alias: %s
  namespace: marketing
trigger:
  type: cron
  configuration:
    expression: "0 0 31 2 *"
%s
steps:
  - name: deploy
    image: busybox:1.38.0
    gate:
      type: approval
      approvers: ["key:%s"]
      timeout: %s
      on_timeout: %s
    command: ["sh", "-c", "echo '##caesium::output {\"deployed\": \"yes\"}'"]
`, alias, callbacks, keyID, timeout, onTimeout))
	defer os.RemoveAll(dir)
	s.runCLI("job", "apply", "--path", dir, "--server", s.caesiumURL)
	job := s.requireJobByAlias(alias)
	f.jobs = append(f.jobs, job.ID)
	return job.ID
}

func (s *IntegrationTestSuite) pendingGateForRun(token, runID string) pendingTaskApproval {
	s.T().Helper()
	deadline := time.Now().Add(time.Minute)
	for time.Now().Before(deadline) {
		var gates []pendingTaskApproval
		body := s.requireNSStatus(http.StatusOK, http.MethodGet, "/v1/task-approvals", token, "")
		s.Require().NoError(json.Unmarshal([]byte(body), &gates))
		for _, gate := range gates {
			if gate.RunID == runID {
				return gate
			}
		}
		time.Sleep(300 * time.Millisecond)
	}
	s.T().Fatalf("no pending gate for run %s", runID)
	return pendingTaskApproval{}
}

// Drive the real CLI, admission, authenticated feed, decisions and engine.
// An operator in the right namespace still needs to be a named approver.
func (s *IntegrationTestSuite) TestAuthTaskApprovalDecisions() {
	s.requireAuthLane()
	f := &nsRoutesFixture{catalogDB: s.openIntegrationCatalogDB()}
	defer s.closeNamespacedRoutesFixture(f)
	actor := s.namespacedKey(f, "operator", `["marketing"]`)
	peer := s.namespacedKey(f, "operator", `["marketing"]`)
	foreign := s.namespacedKey(f, "operator", `["finance"]`)
	jobID := s.applyApprovalJob(f, actor.Meta.ID, "5m", "fail", "")
	for _, action := range []string{"approve", "reject", "cancel"} {
		runID := s.triggerRun(jobID)
		gate := s.pendingGateForRun(actor.Plaintext, runID)
		s.Require().Equal(jobID, gate.JobID)
		s.Require().True(gate.CanDecide)
		s.Require().Equal("marketing", gate.Namespace)
		s.Require().Equal("deploy", gate.TaskName)
		s.Require().NotEmpty(gate.GateID)
		s.Require().False(gate.ExpiresAt.IsZero())
		run := s.fetchRun(jobID, runID)
		s.Require().Len(run.Tasks, 1)
		s.Require().Equal("awaiting_approval", run.Tasks[0].Status)
		s.Require().Equal(run.Tasks[0].TaskID, gate.TaskID)
		s.Require().Empty(run.Tasks[0].RuntimeID)
		s.Require().False(s.pendingGateForRun(peer.Plaintext, runID).CanDecide)
		feed := s.requireNSStatus(http.StatusOK, http.MethodGet, "/v1/task-approvals", foreign.Plaintext, "")
		s.requireBodyFree(feed, "foreign approvals", runID, gate.GateID)
		path := fmt.Sprintf("/v1/jobs/%s/runs/%s/tasks/%s/", jobID, runID, gate.TaskID)
		payload := fmt.Sprintf(`{"gate_id":%q}`, gate.GateID)
		s.requireNSStatus(http.StatusForbidden, http.MethodPost, path+"approve", peer.Plaintext, payload)
		s.requireNSStatus(http.StatusConflict, http.MethodPost, path+"approve", actor.Plaintext, fmt.Sprintf(`{"gate_id":%q}`, uuid.NewString()))
		if action == "cancel" {
			s.assertCancelStatus(jobID, runID, http.StatusOK, "")
			s.awaitRunCancelled(jobID, runID, runTimeout)
		} else {
			s.requireNSStatus(http.StatusNoContent, http.MethodPost, path+action, actor.Plaintext, payload)
			result := s.awaitRun(jobID, runID, runTimeout)
			s.Require().Len(result.Tasks, 1)
			if action == "approve" {
				s.Require().Equal("succeeded", result.Status, result.Error)
				s.Equal("yes", result.Tasks[0].Output["deployed"])
			} else {
				s.Equal("failed", result.Status)
				s.Empty(result.Tasks[0].RuntimeID)
			}
		}
		s.requireNSStatus(http.StatusConflict, http.MethodPost, path+"approve", actor.Plaintext, payload)
		feed = s.requireNSStatus(http.StatusOK, http.MethodGet, "/v1/task-approvals", actor.Plaintext, "")
		s.NotContains(feed, gate.GateID)
	}
}

func (s *IntegrationTestSuite) TestAuthTaskApprovalTimeout() {
	s.requireAuthLane()
	f := &nsRoutesFixture{catalogDB: s.openIntegrationCatalogDB()}
	defer s.closeNamespacedRoutesFixture(f)
	actor := s.namespacedKey(f, "operator", `["marketing"]`)
	for _, policy := range []string{"fail", "skip"} {
		jobID := s.applyApprovalJob(f, actor.Meta.ID, "2s", policy, "")
		result := s.awaitRun(jobID, s.triggerRun(jobID), runTimeout)
		s.Require().Len(result.Tasks, 1)
		task := result.Tasks[0]
		s.Empty(task.RuntimeID)
		s.Empty(task.Output)
		s.Equal(map[string]string{"fail": "failed", "skip": "skipped"}[policy], task.Status)
		s.True(strings.Contains(strings.ToLower(task.Error), "approval"), task.Error)
	}
}

// The authenticated test runner shares the server's network namespace.
// A gate notification must not consume the run's final callback.
func (s *IntegrationTestSuite) TestAuthTaskApprovalNotifications() {
	s.requireAuthLane()
	f := &nsRoutesFixture{catalogDB: s.openIntegrationCatalogDB()}
	defer s.closeNamespacedRoutesFixture(f)
	actor := s.namespacedKey(f, "operator", `["marketing"]`)
	messages := make(chan map[string]any, 4)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg map[string]any
		if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		select {
		case messages <- msg:
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusTooManyRequests)
		}
	}))
	defer receiver.Close()
	jobID := s.applyApprovalJob(f, actor.Meta.ID, "5m", "fail", receiver.URL)
	runID := s.triggerRun(jobID)
	gate := s.pendingGateForRun(actor.Plaintext, runID)
	receive := func(status string) map[string]any {
		s.T().Helper()
		select {
		case msg := <-messages:
			s.Require().Equal(runID, msg["run_id"])
			s.Require().Equal(status, msg["status"])
			return msg
		case <-time.After(30 * time.Second):
			s.T().Fatalf("no %s callback for run %s", status, runID)
			return nil
		}
	}
	notice := receive("awaiting_approval")
	s.Equal(gate.GateID, notice["gate_id"])
	s.Equal(gate.TaskID, notice["approval_task_id"])
	path := fmt.Sprintf("/v1/jobs/%s/runs/%s/tasks/%s/approve", jobID, runID, gate.TaskID)
	s.requireNSStatus(http.StatusNoContent, http.MethodPost, path, actor.Plaintext, fmt.Sprintf(`{"gate_id":%q}`, gate.GateID))
	s.Require().Equal("succeeded", s.awaitRun(jobID, runID, runTimeout).Status)
	s.NotContains(receive("succeeded"), "gate_id")
}
