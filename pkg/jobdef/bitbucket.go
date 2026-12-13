package jobdef

import (
	"errors"
	"strings"
)

// BitbucketPush scopes a signed HTTP trigger to one repository and branch.
type BitbucketPush struct {
	Edition    string `json:"edition"`
	Repository string `json:"repository"`
	Branch     string `json:"branch"`
}

// Validate checks the same constraints for imported definitions and stored HTTP triggers.
func (p BitbucketPush) Validate(secret, scheme, header, timestamp string) error {
	if strings.TrimSpace(secret) == "" || (scheme != "" && scheme != "hmac-sha256") ||
		(header != "" && !strings.EqualFold(header, "X-Hub-Signature")) || timestamp != "" {
		return errors.New("bitbucketPush requires a secret and HMAC-SHA256 over the body in X-Hub-Signature")
	}
	if p.Edition != "cloud" && p.Edition != "data-center" {
		return errors.New("bitbucketPush.edition must be cloud or data-center")
	}
	owner, name, ok := strings.Cut(p.Repository, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") || strings.ContainsAny(p.Repository, " \t\r\n") {
		return errors.New("bitbucketPush.repository must be workspace/slug or PROJECT/slug")
	}
	if p.Branch == "" || strings.HasPrefix(p.Branch, "refs/") || strings.ContainsAny(p.Branch, " \t\r\n*") {
		return errors.New("bitbucketPush.branch must be an exact short branch name")
	}
	return nil
}
