package http

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/stretchr/testify/require"
)

func TestBitbucketPushSignatureAndSelection(t *testing.T) {
	const sha = "0123456789012345678901234567890123456789"
	for _, tc := range []struct{ edition, event, body string }{
		{"cloud", "repo:push", `{"repository":{"full_name":"team/infra"},"push":{"changes":[{"new":null},{"new":{"type":"branch","name":"main","target":{"type":"commit","hash":"` + sha + `"}}}]}}`},
		{"data-center", "repo:refs_changed", `{"eventKey":"repo:refs_changed","repository":{"slug":"infra","project":{"key":"team"}},"changes":[{"refId":"refs/tags/main","type":"ADD"},{"type":"UPDATE","refId":"refs/heads/main","toHash":"` + sha + `"}]}`},
	} {
		t.Run(tc.edition, func(t *testing.T) {
			raw := fmt.Sprintf(`{"secret":"shared","bitbucketPush":{"edition":%q,"repository":"team/infra","branch":"main"},"defaultParams":{"sha":"unsafe"},"paramMapping":{"sha":"$.repository.slug"}}`, tc.edition)
			h, err := New(&models.Trigger{Type: models.TriggerTypeHTTP, Configuration: raw})
			require.NoError(t, err)
			req := httptest.NewRequestWithContext(t.Context(), "POST", "/", nil)
			req.Header.Set("X-Event-Key", tc.event)
			_, err = h.ExtractWebhookParams(t.Context(), req, []byte(tc.body))
			require.ErrorIs(t, err, ErrInvalidSignature)
			deliver := func(body string) (map[string]string, error) {
				mac := hmac.New(sha256.New, []byte("shared"))
				mac.Write([]byte(body))
				req.Header.Set("X-Hub-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
				return h.ExtractWebhookParams(t.Context(), req, []byte(body))
			}
			params, err := deliver(tc.body)
			require.NoError(t, err)
			require.Equal(t, map[string]string{"SHA": sha, "BRANCH": "main", "REPOSITORY": "team/infra"}, h.MergeParams(params))
			for _, body := range []string{
				strings.ReplaceAll(tc.body, "main", "dev"),
				strings.ReplaceAll(tc.body, "infra", "other"),
				strings.ReplaceAll(tc.body, sha, "main"),
				strings.ReplaceAll(tc.body, sha, strings.Repeat("0", 40)),
				strings.NewReplacer("UPDATE", "DELETE", `"branch"`, `"tag"`).Replace(tc.body),
			} {
				_, err := deliver(body)
				require.ErrorIs(t, err, ErrIgnoredPush)
			}
			req.Header.Set("X-Event-Key", "pullrequest:created")
			_, err = deliver(tc.body)
			require.ErrorIs(t, err, ErrIgnoredPush)
			_, err = parseConfig(strings.Replace(raw, "shared", "", 1))
			require.Error(t, err)
		})
	}
}
