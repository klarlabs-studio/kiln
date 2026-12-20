package github

import (
	"context"
	"net/http"
	"net/url"
	"strings"
)

// activity is one entry of GitHub's repository activity: a change to a ref,
// as the forge recorded it.
type activity struct {
	Before       string `json:"before"`
	After        string `json:"after"`
	Ref          string `json:"ref"`
	ActivityType string `json:"activity_type"`
}

// PushBefore returns what the ref named before the push that made it name
// after, as the forge recorded that push (#279): its push, force-push or
// merge. Nothing on the box can write that record, unlike the run ledger in
// the clone. ok is false when the forge holds no such push among the ref's
// latest activity, or the push created the ref (no before). An error is the
// forge not answering; the caller then measures from history alone.
func (c *Client) PushBefore(ctx context.Context, ref, after string) (string, bool, error) {
	if err := c.need(ctx, "contents", "read", "reading a branch's push activity"); err != nil {
		return "", false, err
	}
	var entries []activity
	path := c.path("activity?per_page=100&ref=" + url.QueryEscape(ref))
	if err := c.do(ctx, http.MethodGet, path, nil, &entries); err != nil {
		return "", false, err
	}
	for _, e := range entries {
		if e.Ref != ref || e.After != after {
			continue
		}
		if !isObjectID(e.Before) || strings.Trim(e.Before, "0") == "" {
			return "", false, nil
		}
		return e.Before, true, nil
	}
	return "", false, nil
}

// isObjectID accepts a full SHA-1 or SHA-256 object id in lowercase hex.
func isObjectID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}
