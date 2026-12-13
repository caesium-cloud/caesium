package jobdef

import (
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// ApprovalGate holds a ready task before cache lookup or container creation.
type ApprovalGate struct {
	Type      string   `yaml:"type" json:"type"`
	Approvers []string `yaml:"approvers" json:"approvers"`
	Timeout   string   `yaml:"timeout" json:"timeout"`
	OnTimeout string   `yaml:"on_timeout,omitempty" json:"on_timeout,omitempty"`
}

func (g ApprovalGate) Validate() error {
	if g.Type != "approval" {
		return fmt.Errorf("type must be approval")
	}
	if d, err := time.ParseDuration(g.Timeout); err != nil || d <= 0 {
		return fmt.Errorf("timeout must be a positive duration")
	}
	if g.OnTimeout != "" && g.OnTimeout != "fail" && g.OnTimeout != "skip" {
		return fmt.Errorf("on_timeout must be fail or skip")
	}
	if len(g.Approvers) == 0 {
		return fmt.Errorf("approvers must not be empty")
	}
	for _, a := range g.Approvers {
		if a == "" || strings.TrimSpace(a) != a {
			return fmt.Errorf("invalid approver %q", a)
		}
		if strings.HasPrefix(a, "@") && len(a) > 1 {
			continue
		}
		if kind, v, found := strings.Cut(a, ":"); found {
			id, err := uuid.Parse(v)
			if (kind == "key" || kind == "user") && err == nil && id != uuid.Nil && id.String() == v {
				continue
			}
		} else if local, domain, ok := strings.Cut(a, "@"); ok && local != "" && domain != "" && !strings.Contains(domain, "@") {
			continue
		}
		return fmt.Errorf("invalid approver %q: expected @group, email, user:uuid or key:uuid", a)
	}
	return nil
}
