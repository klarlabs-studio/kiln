package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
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

// maxActivityPages caps how far back PushBefore reads a ref's activity: ten
// pages of 100 entries, newest first. A push older than its ref's latest
// 1000 changes is not looked for further. The caller then measures from
// history alone, as it does when the forge cannot be asked (#282).
const maxActivityPages = 10

// ErrPushBeyondActivity reports a push older than the activity PushBefore
// reads: its ref changed more than maxActivityPages*100 times since.
var ErrPushBeyondActivity = errors.New("github: the push is not among the ref's latest activity kiln reads")

// PushBefore returns what the ref named before the push that made it name
// after, as the forge recorded that push (#279): its push, force-push or
// merge. Nothing on the box can write that record, unlike the run ledger in
// the clone. ok is false when the forge holds no such push in the ref's
// activity, or the push created the ref (no before). An error is the forge
// not answering, or the push being older than the activity read
// (ErrPushBeyondActivity); the caller then measures from history alone.
//
// The activity is read a page at a time, following the Link header's next
// page (#282), never to anywhere but the API kiln was configured with: the
// request carries the token.
func (c *Client) PushBefore(ctx context.Context, ref, after string) (string, bool, error) {
	if err := c.need(ctx, "contents", "read", "reading a branch's push activity"); err != nil {
		return "", false, err
	}
	path := c.path("activity?per_page=100&ref=" + url.QueryEscape(ref))
	for range maxActivityPages {
		var entries []activity
		header, err := c.call(ctx, http.MethodGet, path, nil, &entries)
		if err != nil {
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
		next := nextLink(header.Get("Link"))
		if next == "" {
			return "", false, nil
		}
		if path, err = c.onAPI(next); err != nil {
			return "", false, err
		}
	}
	return "", false, fmt.Errorf("%w: it is not among the ref's latest %d changes (%d pages); measuring from history",
		ErrPushBeyondActivity, maxActivityPages*100, maxActivityPages)
}

// onAPI returns the path of link, an absolute URL, under the API kiln was
// configured with; anything else is refused, since the request would carry
// the token there.
func (c *Client) onAPI(link string) (string, error) {
	base := c.baseURL()
	u, err := url.Parse(link)
	if err != nil || !u.IsAbs() || u.User != nil {
		return "", errors.New("github: the activity's next page is not an absolute API URL; not followed")
	}
	path, ok := strings.CutPrefix(u.String(), base)
	if !ok || !strings.HasPrefix(path, "/") {
		return "", errors.New("github: the activity's next page is not on the API kiln uses; not followed")
	}
	return path, nil
}

// nextLink is the rel="next" target of a Link header, or "".
func nextLink(header string) string {
	for part := range strings.SplitSeq(header, ",") {
		target, params, ok := strings.Cut(part, ";")
		if !ok {
			continue
		}
		target = strings.TrimSpace(target)
		if !strings.HasPrefix(target, "<") || !strings.HasSuffix(target, ">") {
			continue
		}
		for p := range strings.SplitSeq(params, ";") {
			name, value, ok := strings.Cut(strings.TrimSpace(p), "=")
			if !ok || strings.TrimSpace(name) != "rel" {
				continue
			}
			if slices.Contains(strings.Fields(strings.Trim(value, `"`)), "next") {
				return strings.TrimSuffix(strings.TrimPrefix(target, "<"), ">")
			}
		}
	}
	return ""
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
