package http

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"github.com/caesium-cloud/caesium/pkg/jobdef"
)

// ErrIgnoredPush means that authentication succeeded, but this delivery does
// not identify a single new tip for the configured repository and branch.
var ErrIgnoredPush = errors.New("no matching Bitbucket push")

var commitID = regexp.MustCompile("^[0-9a-f]{40}$")

func pushCommit(filter *jobdef.BitbucketPush, event string, body []byte) (string, error) {
	var payload struct {
		EventKey   string
		Repository struct {
			FullName string `json:"full_name"`
			Slug     string
			Project  struct{ Key string }
		}
		Push struct {
			Changes []struct {
				Closed bool
				New    struct {
					Type, Name string
					Target     struct{ Hash, Type string }
				}
			}
		}
		Changes []struct {
			RefID, Type, ToHash string
			Ref                 struct{ ID string }
		}
	}
	if json.Unmarshal(body, &payload) != nil {
		return "", ErrIgnoredPush
	}
	repo := payload.Repository
	var matches []string
	switch {
	case filter.Edition == "cloud" && event == "repo:push" && repo.FullName == filter.Repository:
		for _, change := range payload.Push.Changes {
			next := change.New
			if !change.Closed && next.Type == "branch" && next.Name == filter.Branch && next.Target.Type == "commit" {
				matches = append(matches, next.Target.Hash)
			}
		}
	case filter.Edition == "data-center" && event == "repo:refs_changed" && payload.EventKey == event && repo.Project.Key+"/"+repo.Slug == filter.Repository:
		for _, change := range payload.Changes {
			ref := change.RefID
			if ref == "" {
				ref = change.Ref.ID
			}
			if ref == "refs/heads/"+filter.Branch && (change.Type == "ADD" || change.Type == "UPDATE") {
				matches = append(matches, change.ToHash)
			}
		}
	}
	if len(matches) != 1 || !commitID.MatchString(matches[0]) || matches[0] == strings.Repeat("0", 40) {
		return "", ErrIgnoredPush
	}
	return matches[0], nil
}
