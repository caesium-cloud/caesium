package forge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
)

// projectRepo accepts a single personal-project marker in Data Center clone
// paths. SSH URLs carry no provider, so apiServes also enforces the provider.
func projectRepo(host, repoPath string) (Repo, error) {
	project, personal := strings.CutPrefix(strings.Trim(repoPath, "/"), "~")
	if personal && strings.HasPrefix(project, "/") {
		return Repo{}, errors.New("forge: empty personal project")
	}
	repo, err := newRepo(host, project)
	if err == nil && personal {
		repo.Owner = "~" + repo.Owner
	}
	return repo, err
}

// dataCenterRepo preserves the installation context in HTTP clone URLs.
// Distinct Data Center installations can serve the same project and slug
// on one host. Both the grant and the reviewed baseline must distinguish them.
func dataCenterRepo(host string, parts []string) (Repo, error) {
	n := len(parts)
	for _, part := range parts[:n-3] {
		if !repoSegment.MatchString(part) || strings.Contains(part, "..") {
			return Repo{}, errors.New("forge: invalid Data Center context")
		}
	}
	repo, err := projectRepo(host, strings.Join(parts[n-2:], "/"))
	if err != nil {
		return Repo{}, err
	}
	repo.ClonePrefix = "/" + strings.Join(parts[:n-2], "/")
	return repo, nil
}

// Bitbucket Cloud v2 and Data Center v1 share the patch workflow, but use
// different resource names, revision selectors, and pagination contracts.
type bitbucket struct {
	*apiClient
	cloud bool
}

func (b *bitbucket) resource(cloud, dc string) string {
	owner, name := url.PathEscape(b.repo.Owner), url.PathEscape(b.repo.Name)
	if b.cloud {
		return "/repositories/" + owner + "/" + name + "/" + cloud
	}
	return "/projects/" + owner + "/repos/" + name + "/" + dc
}

func (b *bitbucket) invalid(op string) error {
	return b.failure(op, categoryDecode, errors.New("unexpected Bitbucket response"), nil)
}

func (b *bitbucket) read(ctx context.Context, op, resource string, q url.Values) ([]byte, error) {
	res, err := b.call(ctx, http.MethodGet, resource, q, nil)
	if err != nil {
		return nil, err
	}
	if res.status == http.StatusNotFound {
		return nil, b.status(op, res, ErrNotFound)
	}
	if !res.ok() {
		return nil, b.status(op, res, nil)
	}
	return res.body, nil
}

func (b *bitbucket) BranchHead(ctx context.Context, branch string) (string, error) {
	const op = "read branch"
	if err := ValidateBranch(branch); err != nil {
		return "", b.failure(op, categoryInvalidRequest, err, nil)
	}
	if b.cloud {
		data, err := b.read(ctx, op, b.resource("refs/branches/"+url.PathEscape(branch), ""), nil)
		if err != nil {
			return "", err
		}
		var ref struct {
			Name   string
			Target struct{ Hash string }
		}
		if json.Unmarshal(data, &ref) != nil || ref.Name != branch || !ValidCommit(ref.Target.Hash) {
			return "", b.invalid(op)
		}
		return ref.Target.Hash, nil
	}
	// filterText is a substring filter. Never select the first result blindly.
	q := url.Values{"filterText": {branch}, "limit": {"100"}}
	for range maxPullPages {
		data, err := b.read(ctx, op, b.resource("", "branches"), q)
		if err != nil {
			return "", err
		}
		var page struct {
			Values []struct{ ID, LatestCommit string }
			dcPage
		}
		if json.Unmarshal(data, &page) != nil || page.Values == nil {
			return "", b.invalid(op)
		}
		for _, ref := range page.Values {
			if ref.ID == "refs/heads/"+branch {
				if !ValidCommit(ref.LatestCommit) {
					return "", b.invalid(op)
				}
				return ref.LatestCommit, nil
			}
		}
		if page.IsLastPage {
			return "", b.failure(op, "not found", ErrNotFound, ErrNotFound)
		}
		if !page.advance(q) {
			return "", b.invalid(op)
		}
	}
	return "", b.failure(op, "too many branches", errors.New("branch lookup exceeded page bound"), nil)
}

type dcPage struct {
	IsLastPage    bool
	NextPageStart int
}

func (p dcPage) advance(q url.Values) bool {
	current, _ := strconv.Atoi(q.Get("start"))
	if p.NextPageStart <= current {
		return false
	}
	q.Set("start", strconv.Itoa(p.NextPageStart))
	return true
}

func (b *bitbucket) GetFile(ctx context.Context, filePath, ref string) (*File, error) {
	const op = "read file"
	if err := ValidatePath(filePath); err != nil {
		return nil, b.failure(op, categoryInvalidRequest, err, nil)
	}
	if !ValidCommit(ref) {
		head, err := b.BranchHead(ctx, ref)
		if err != nil {
			return nil, err
		}
		ref = head
	}
	escaped := escapeSegments(filePath)
	var q url.Values
	if !b.cloud {
		q = url.Values{"at": {ref}}
	}
	data, err := b.read(ctx, op, b.resource("src/"+ref+"/"+escaped, "raw/"+escaped), q)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	return &File{SHA: hex.EncodeToString(sum[:]), Content: data}, nil
}

func (b *bitbucket) CreateBranch(ctx context.Context, branch, sha string) (bool, error) {
	const op = "create branch"
	if ValidateBranch(branch) != nil || !ValidCommit(sha) {
		return false, b.failure(op, categoryInvalidRequest, errors.New("invalid branch or commit"), nil)
	}
	payload := map[string]any{"name": branch}
	if b.cloud {
		payload["target"] = map[string]string{"hash": sha}
	} else {
		payload["startPoint"] = sha
	}
	res, err := b.call(ctx, http.MethodPost, b.resource("refs/branches", "branches"), nil, payload)
	if err != nil {
		return false, err
	}
	if res.ok() {
		return true, nil
	}
	if res.status == http.StatusConflict || res.status == http.StatusBadRequest {
		// Cloud can return 400 for a duplicate. Resume only a real, exact branch.
		if _, err := b.BranchHead(ctx, branch); err == nil {
			return false, nil
		}
	}
	return false, b.status(op, res, nil)
}

func (b *bitbucket) PutFile(ctx context.Context, file PutFile) error {
	const op = "write file"
	if err := ValidatePath(file.Path); err != nil {
		return b.failure(op, categoryInvalidRequest, err, nil)
	}
	// Neither API supplies a common blob id. Compare against an immutable
	// snapshot, then give the same commit to the provider's edit API.
	parent, err := b.BranchHead(ctx, file.Branch)
	if err != nil {
		return err
	}
	before, err := b.GetFile(ctx, file.Path, parent)
	if err != nil {
		return err
	}
	if before.SHA != file.SHA {
		return b.failure(op, "stale file", ErrConflict, ErrConflict)
	}
	method, field, revision := http.MethodPut, "content", "sourceCommitId"
	if b.cloud {
		method, field, revision = http.MethodPost, "/"+file.Path, "parents"
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for k, v := range map[string]string{"branch": file.Branch, "message": file.Message, revision: parent} {
		if err := form.WriteField(k, v); err != nil {
			return b.failure(op, categoryInvalidRequest, err, nil)
		}
	}
	part, err := form.CreateFormFile(field, path.Base(file.Path))
	if err != nil {
		return b.failure(op, categoryInvalidRequest, err, nil)
	}
	if _, err = part.Write(file.Content); err != nil {
		return b.failure(op, categoryInvalidRequest, err, nil)
	}
	if err = form.Close(); err != nil {
		return b.failure(op, categoryInvalidRequest, err, nil)
	}
	res, err := b.request(ctx, method, b.resource("src", "browse/"+escapeSegments(file.Path)), nil, &body, form.FormDataContentType())
	if err != nil {
		return err
	}
	if res.status == http.StatusConflict {
		return b.status(op, res, ErrConflict)
	}
	if !res.ok() {
		return b.status(op, res, nil)
	}
	return nil
}

type cloudRef struct {
	Branch     struct{ Name string }
	Commit     struct{ Hash string }
	Repository struct {
		FullName string `json:"full_name"`
	}
}

type dcRef struct {
	ID, LatestCommit string
	Repository       struct {
		Slug    string
		Project struct{ Key string }
	}
}

type bitbucketPull struct {
	ID                  int
	State               string
	Source, Destination cloudRef
	FromRef, ToRef      dcRef
}

func (b *bitbucket) record(p *bitbucketPull, branch string) (*PullRequest, error) {
	const op = "read pull request"
	out := &PullRequest{Number: p.ID, State: "closed", Merged: p.State == "MERGED"}
	if b.cloud {
		if p.Source.Branch.Name != branch || !strings.EqualFold(p.Source.Repository.FullName, b.repo.String()) || !strings.EqualFold(p.Destination.Repository.FullName, b.repo.String()) {
			return nil, nil
		}
		out.Base, out.HeadSHA, out.URL = p.Destination.Branch.Name, p.Source.Commit.Hash, fmt.Sprintf("https://bitbucket.org/%s/pull-requests/%d", b.repo.String(), p.ID)
	} else {
		same := func(ref dcRef) bool {
			return strings.EqualFold(ref.Repository.Project.Key, b.repo.Owner) && strings.EqualFold(ref.Repository.Slug, b.repo.Name)
		}
		if p.FromRef.ID != "refs/heads/"+branch || !same(p.FromRef) || !same(p.ToRef) {
			return nil, nil
		}
		if !strings.HasPrefix(p.ToRef.ID, "refs/heads/") {
			return nil, b.invalid(op)
		}
		out.Base, out.HeadSHA, out.URL = strings.TrimPrefix(p.ToRef.ID, "refs/heads/"), p.FromRef.LatestCommit, fmt.Sprintf("%s%s/%d/overview", strings.TrimSuffix(strings.TrimSuffix(b.base.String(), "/rest/api/1.0"), "/rest/api/latest"), b.resource("", "pull-requests"), p.ID)
	}
	switch p.State {
	case "OPEN":
		out.State = "open"
	case "MERGED", "DECLINED", "SUPERSEDED":
	default:
		return nil, b.invalid(op)
	}
	if out.Number <= 0 || out.URL == "" || out.Base == "" {
		return nil, b.invalid(op)
	}
	return out, nil
}

func (b *bitbucket) FindPullRequest(ctx context.Context, branch, base string) (*PullRequest, error) {
	const op = "list pull requests"
	if err := ValidateBranch(branch); err != nil {
		return nil, b.failure(op, categoryInvalidRequest, err, nil)
	}
	q := url.Values{"at": {"refs/heads/" + branch}, "direction": {"OUTGOING"}, "state": {"ALL"}, "limit": {"100"}}
	if b.cloud {
		q = url.Values{"q": {"source.branch.name = " + strconv.Quote(branch)}, "state": {"OPEN", "MERGED", "DECLINED", "SUPERSEDED"}, "pagelen": {"50"}}
	}
	var found []*PullRequest
	for n := 1; n <= maxPullPages; n++ {
		data, err := b.read(ctx, op, b.resource("pullrequests", "pull-requests"), q)
		if err != nil {
			return nil, err
		}
		var page struct {
			Values []bitbucketPull
			Next   string
			dcPage
		}
		if json.Unmarshal(data, &page) != nil || page.Values == nil {
			return nil, b.invalid(op)
		}
		for i := range page.Values {
			pr, err := b.record(&page.Values[i], branch)
			if err != nil {
				return nil, err
			}
			if pr == nil {
				continue
			}
			if pr.Open() && pr.Base == base {
				return pr, nil
			}
			found = append(found, pr)
		}
		if b.cloud {
			if page.Next == "" {
				return preferredPull(found, base), nil
			}
			// Never send a token to an absolute pagination URL from a response.
			q.Set("page", strconv.Itoa(n+1))
		} else {
			if page.IsLastPage {
				return preferredPull(found, base), nil
			}
			if !page.advance(q) {
				return nil, b.invalid(op)
			}
		}
	}
	return nil, b.failure(op, categoryTooMany, ErrTooManyPullRequests, ErrTooManyPullRequests)
}

func preferredPull(pulls []*PullRequest, base string) *PullRequest {
	for _, match := range []func(*PullRequest) bool{
		func(p *PullRequest) bool { return p.Merged && p.Base == base },
		func(p *PullRequest) bool { return p.Merged },
		func(p *PullRequest) bool { return p.Open() },
		func(p *PullRequest) bool { return p.Base == base },
		func(*PullRequest) bool { return true },
	} {
		if pr := firstOf(pulls, match); pr != nil {
			return pr
		}
	}
	return nil
}

func (b *bitbucket) OpenPullRequest(ctx context.Context, pr NewPullRequest) (*PullRequest, error) {
	const op = "open pull request"
	payload := map[string]any{"title": pr.Title, "description": pr.Body}
	if b.cloud {
		payload["source"] = map[string]any{"branch": map[string]string{"name": pr.Head}}
		payload["destination"] = map[string]any{"branch": map[string]string{"name": pr.Base}}
	} else {
		ref := func(name string) map[string]any {
			return map[string]any{"id": "refs/heads/" + name, "repository": map[string]any{"slug": b.repo.Name, "project": map[string]string{"key": b.repo.Owner}}}
		}
		payload["fromRef"] = ref(pr.Head)
		payload["toRef"] = ref(pr.Base)
	}
	res, err := b.call(ctx, http.MethodPost, b.resource("pullrequests", "pull-requests"), nil, payload)
	if err != nil {
		return nil, err
	}
	if res.status == http.StatusConflict || (b.cloud && res.status == http.StatusBadRequest) {
		// The caller confirms a conflict by listing and verifying the actual PR.
		return nil, b.status(op, res, ErrConflict)
	}
	if !res.ok() {
		return nil, b.status(op, res, nil)
	}
	var opened bitbucketPull
	if json.Unmarshal(res.body, &opened) != nil {
		return nil, b.invalid(op)
	}
	record, err := b.record(&opened, pr.Head)
	if err != nil || record == nil || record.Base != pr.Base {
		return nil, b.invalid(op)
	}
	return record, nil
}
