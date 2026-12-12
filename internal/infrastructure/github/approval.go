package github

import (
	"context"
	"fmt"
	"net/http"
)

// maintainerAssociations are the reviewers whose approval admits a fork: the
// repository's own people. GitHub refuses a pull request author's review of
// their own pull request, so a fork's author cannot approve themselves.
var maintainerAssociations = map[string]bool{
	"OWNER":        true,
	"MEMBER":       true,
	"COLLABORATOR": true,
}

type reviewPayload struct {
	State             string `json:"state"`
	CommitID          string `json:"commit_id"`
	AuthorAssociation string `json:"author_association"`
}

// ForkApproved reports whether a maintainer approved pull request number at
// exactly sha (ADR 0006). A review approves the commit it names, so a push
// after it is code nobody approved. It implements watch.ForkApprover.
func (c *Client) ForkApproved(ctx context.Context, number int, sha string) (bool, error) {
	if err := c.need(ctx, "pull_requests", "read", "reading a fork pull request's reviews"); err != nil {
		return false, err
	}
	for page := 1; page <= 10; page++ {
		var reviews []reviewPayload
		path := c.path(fmt.Sprintf("pulls/%d/reviews?per_page=100&page=%d", number, page))
		if err := c.do(ctx, http.MethodGet, path, nil, &reviews); err != nil {
			return false, err
		}
		for _, r := range reviews {
			if r.State == "APPROVED" && r.CommitID == sha && maintainerAssociations[r.AuthorAssociation] {
				return true, nil
			}
		}
		if len(reviews) < 100 {
			return false, nil
		}
	}
	return false, nil
}
