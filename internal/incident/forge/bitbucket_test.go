package forge

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/caesium-cloud/caesium/pkg/env"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBitbucketRepositoryBinding(t *testing.T) {
	for _, tc := range []struct {
		clone, root, kind string
		ok                bool
	}{
		{"git@bitbucket.org:acme/jobs.git", "https://api.bitbucket.org/2.0", env.GitForgeBitbucketCloud, true},
		{"https://bitbucket.org.example.com/acme/jobs.git", "https://api.bitbucket.org/2.0", env.GitForgeBitbucketCloud, false},
		{"https://bitbucket.org/acme/jobs.git", "https://other.example.com/2.0", env.GitForgeBitbucketCloud, false},
		{"https://bb.example.com:8443/bitbucket/scm/acme/jobs.git", "https://bb.example.com:8443/bitbucket/rest/api/1.0", env.GitForgeBitbucketDC, true},
		{"ssh://git@bb.example.com:7999/acme/jobs.git", "https://bb.example.com/rest/api/latest", env.GitForgeBitbucketDC, true},
		{"https://bb.example.com/scm/acme/jobs.git", "https://bb.example.com/other/rest/api/latest", env.GitForgeBitbucketDC, false},
		{"https://bb.example.com/scm/acme/jobs.git", "https://bb.example.com/api/v3", env.GitForgeGitHub, false},
	} {
		repo, err := ParseRepoURL(tc.clone)
		require.NoError(t, err)
		require.Equal(t, "acme/jobs", repo.String())
		_, err = New(Config{Kind: tc.kind, APIBaseURL: tc.root, Token: testToken, Repo: repo})
		require.Equal(t, tc.ok, err == nil, tc.clone)
	}
}

func TestBitbucketPatchWorkflow(t *testing.T) {
	const branch = "caesium/patch-abc"
	const filePath = "jobs/a b.yaml"
	const sha = "abcdeabcdeabcdeabcdeabcdeabcdeabcdeabcde"
	for _, kind := range []string{env.GitForgeBitbucketCloud, env.GitForgeBitbucketDC} {
		t.Run(kind, func(t *testing.T) {
			cloud := kind == env.GitForgeBitbucketCloud
			prefix := "/bb/rest/api/1.0/projects/acme/repos/jobs/"
			auth := "Bearer " + testToken
			if cloud {
				prefix = "/2.0/repositories/acme/jobs/"
				auth = "Basic " + base64.StdEncoding.EncodeToString([]byte("user@example.com:"+testToken))
			}
			var mu sync.Mutex
			tip := sha
			const next = "0123456789012345678901234567890123456789"
			files := map[string]string{sha: "original\n"}
			ref := func(name string) any {
				commit := sha
				if name == branch {
					commit = tip
				}
				if cloud {
					return map[string]any{"repository": map[string]string{"full_name": "acme/jobs"}, "branch": map[string]string{"name": name}, "commit": map[string]string{"hash": commit}}
				}
				return map[string]any{"repository": map[string]any{"slug": "jobs", "project": map[string]string{"key": "ACME"}}, "id": "refs/heads/" + name, "latestCommit": commit}
			}
			pull := func() map[string]any {
				pull := map[string]any{"id": 12, "state": "OPEN"}
				if cloud {
					pull["source"], pull["destination"] = ref(branch), ref("main")
				} else {
					pull["fromRef"], pull["toRef"] = ref(branch), ref("main")
				}
				return pull
			}
			srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				assert.Equal(t, auth, r.Header.Get("Authorization"))
				assert.Empty(t, r.Header.Get("X-GitHub-Api-Version"))
				resource := strings.TrimPrefix(r.URL.Path, prefix)
				q := r.URL.Query()
				switch r.Method + " " + resource {
				case "GET refs/branches/" + branch:
					fmt.Fprintf(w, `{"name":%q,"target":{"hash":%q}}`, branch, tip)
				case "GET branches":
					assert.Equal(t, branch, q.Get("filterText"))
					fmt.Fprintf(w, `{"isLastPage":true,"values":[{"id":"refs/heads/other"},{"id":"refs/heads/%s","latestCommit":%q}]}`, branch, tip)
				case "POST refs/branches", "POST branches":
					var payload map[string]any
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
					assert.Equal(t, branch, payload["name"])
					if cloud {
						assert.Equal(t, map[string]any{"hash": sha}, payload["target"])
					} else {
						assert.Equal(t, sha, payload["startPoint"])
					}
					w.WriteHeader(http.StatusCreated)
				case "GET src/" + sha + "/" + filePath, "GET src/" + next + "/" + filePath, "GET raw/" + filePath:
					at := q.Get("at")
					if cloud {
						at, _, _ = strings.Cut(strings.TrimPrefix(resource, "src/"), "/")
					}
					data, ok := files[at]
					if !ok {
						http.NotFound(w, r)
						return
					}
					io.WriteString(w, data)
				case "POST src", "PUT browse/" + filePath:
					field, revision := "content", "sourceCommitId"
					if cloud {
						field, revision = "/"+filePath, "parents"
					}
					assert.NoError(t, r.ParseMultipartForm(4096))
					assert.Equal(t, sha, r.FormValue(revision))
					assert.Equal(t, branch, r.FormValue("branch"))
					assert.Equal(t, "patch", r.FormValue("message"))
					f, _, err := r.FormFile(field)
					if !assert.NoError(t, err) {
						return
					}
					defer f.Close()
					data, err := io.ReadAll(f)
					assert.NoError(t, err)
					assert.Equal(t, "updated\n", string(data))
					files[next] = string(data)
					tip = next
				case "GET pullrequests", "GET pull-requests":
					if cloud {
						assert.Contains(t, q.Get("q"), branch)
						assert.Contains(t, q["state"], "DECLINED")
						if q.Get("page") == "" {
							io.WriteString(w, `{"values":[],"next":"https://other.example.com/evil"}`)
							return
						}
						assert.Equal(t, "2", q.Get("page"))
					} else {
						assert.Equal(t, "refs/heads/"+branch, q.Get("at"))
						assert.Equal(t, "OUTGOING", q.Get("direction"))
						if q.Get("start") == "" {
							io.WriteString(w, `{"values":[],"nextPageStart":43,"isLastPage":false}`)
							return
						}
						assert.Equal(t, "43", q.Get("start"))
					}
					json.NewEncoder(w).Encode(map[string]any{"values": []any{pull()}, "isLastPage": true})
				case "POST pullrequests", "POST pull-requests":
					var payload map[string]any
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
					assert.Equal(t, "review", payload["description"])
					if cloud {
						assert.Contains(t, payload, "source")
						assert.Contains(t, payload, "destination")
					} else {
						assert.Contains(t, payload, "fromRef")
						assert.Contains(t, payload, "toRef")
					}
					json.NewEncoder(w).Encode(pull())
				default:
					t.Errorf("unexpected API call %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusNotFound)
				}
			})
			cfg := Config{Kind: kind, APIBaseURL: srv.URL + "/bb/rest/api/1.0", Token: testToken}
			clone := srv.URL + "/bb/scm/acme/jobs.git"
			if cloud {
				clone = "git@bitbucket.org:acme/jobs.git"
				cfg.APIBaseURL = "https://api.bitbucket.org/2.0"
				cfg.Username = "user@example.com"
			}
			repo, err := ParseRepoURL(clone)
			require.NoError(t, err)
			cfg.Repo = repo
			c, err := New(cfg)
			require.NoError(t, err)
			if cloud {
				// Production Cloud endpoints are pinned. Only redirect this test client's
				// base to the fixture after the actual binding check has passed.
				c.(*bitbucket).base, err = url.Parse(srv.URL + "/2.0")
				require.NoError(t, err)
			}
			ctx := t.Context()
			before, err := c.GetFile(ctx, filePath, sha)
			require.NoError(t, err)
			created, err := c.CreateBranch(ctx, branch, sha)
			require.NoError(t, err)
			require.True(t, created)
			put := PutFile{Path: filePath, Branch: branch, Message: "patch", Content: []byte("updated\n"), SHA: "stale"}
			require.ErrorIs(t, c.PutFile(ctx, put), ErrConflict)
			put.SHA = before.SHA
			require.NoError(t, c.PutFile(ctx, put))
			opened, err := c.OpenPullRequest(ctx, NewPullRequest{Title: "Patch", Body: "review", Head: branch, Base: "main"})
			require.NoError(t, err)
			require.True(t, opened.Open())
			require.Equal(t, next, opened.HeadSHA)
			onHead, err := c.GetFile(ctx, filePath, opened.HeadSHA)
			require.NoError(t, err)
			require.Equal(t, put.Content, onHead.Content)
			require.NotEqual(t, before.SHA, onHead.SHA)
			require.Contains(t, opened.URL, "pull-requests/12")
			found, err := c.FindPullRequest(ctx, branch, "main")
			require.NoError(t, err)
			require.Equal(t, opened, found)
		})
	}
}

func TestDataCenterPersonalRepo(t *testing.T) {
	for _, clone := range []string{"https://bb.example.org/scm/~alice/jobs.git", "ssh://git@bb.example.org:7999/~alice/jobs.git", "git@bb.example.org:~alice/jobs.git"} {
		repo, err := ParseRepoURL(clone)
		require.NoError(t, err)
		require.Equal(t, "~alice/jobs", repo.String())
		_, err = New(Config{Kind: env.GitForgeBitbucketDC, Repo: repo, Token: testToken, APIBaseURL: "https://bb.example.org/rest/api/1.0"})
		require.NoError(t, err)
		_, err = New(Config{Kind: env.GitForgeGitHub, Repo: repo, Token: testToken, APIBaseURL: "https://bb.example.org/api/v3"})
		require.Error(t, err)
	}
	for _, raw := range []string{"https://github.com/~alice/jobs", "https://bb.example.org/scm/~/jobs", "git@bb.example.org:~~alice/jobs", "git@bb.example.org:~a..b/jobs", "git@bb.example.org:alice/~jobs", "git@bb.example.org:~/alice/jobs"} {
		_, err := ParseRepoURL(raw)
		require.Error(t, err, raw)
	}
}
