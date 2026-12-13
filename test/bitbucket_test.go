//go:build integration

package test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"time"

	"github.com/caesium-cloud/caesium/internal/models"
)

func (s *IntegrationTestSuite) TestBitbucketPushWebhook() {
	const sha = "0123456789abcdef0123456789abcdef01234567"
	for _, tc := range []struct{ edition, event, body string }{
		{"cloud", "repo:push", `{"repository":{"full_name":"team/infra"},"push":{"changes":[{"new":null},{"new":{"type":"branch","name":"main","target":{"type":"commit","hash":"` + sha + `"}}}]}}`},
		{"data-center", "repo:refs_changed", `{"eventKey":"repo:refs_changed","repository":{"slug":"infra","project":{"key":"team"}},"changes":[{"refId":"refs/heads/main","type":"UPDATE","toHash":"` + sha + `"}]}`},
	} {
		alias := "test_bitbucket_" + strings.ReplaceAll(tc.edition, "-", "_")
		job := s.createJobWithTriggerConfig(alias, nil, models.TriggerTypeHTTP, map[string]any{
			"secret":        "shared-test-secret",
			"bitbucketPush": map[string]string{"edition": tc.edition, "repository": "team/infra", "branch": "main"},
		})
		deliver := func(body, key string, want int) {
			req, err := http.NewRequestWithContext(s.T().Context(), http.MethodPost, s.caesiumURL+"/v1/hooks/jobs/"+alias, strings.NewReader(body))
			s.Require().NoError(err)
			mac := hmac.New(sha256.New, []byte(key))
			mac.Write([]byte(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Event-Key", tc.event)
			req.Header.Set("X-Hub-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
			res, err := http.DefaultClient.Do(req)
			s.Require().NoError(err)
			defer res.Body.Close()
			s.Require().Equal(want, res.StatusCode)
		}
		deliver(tc.body, "wrong", http.StatusUnauthorized)
		deliver(strings.ReplaceAll(tc.body, "main", "other"), "shared-test-secret", http.StatusNoContent)
		deliver(tc.body, "shared-test-secret", http.StatusAccepted)
		s.Require().Eventually(func() bool {
			runs := s.fetchRuns(job.ID.String())
			return len(runs) == 1 && runs[0].Params["SHA"] == sha && runs[0].Params["BRANCH"] == "main" && runs[0].Params["REPOSITORY"] == "team/infra"
		}, 30*time.Second, 500*time.Millisecond)
	}
}
