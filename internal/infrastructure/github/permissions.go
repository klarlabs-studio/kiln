package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

// ErrPermissionMissing reports an operation the GitHub App installation does
// not grant the permission for (#170). The token itself is fine: it carries
// what the installation grants, and only this operation is refused.
var ErrPermissionMissing = errors.New("github: the App installation does not grant a permission this needs")

// PermissionError names the permission, the level an operation needs and the
// level the installation grants.
type PermissionError struct {
	AppID        string
	Installation string
	Operation    string
	Permission   string
	Want         string
	Granted      string
}

func (e *PermissionError) Error() string {
	granted := e.Granted
	if granted == "" {
		granted = "none"
	}
	return fmt.Sprintf("github app %s, installation %s grants %s: %s; %s needs %s: %s. "+
		"Grant it in the App's settings (Permissions and events), then accept the new permissions "+
		"on the installation; kiln doctor lists every permission the installation withholds",
		e.AppID, e.Installation, e.Permission, granted, e.Operation, e.Permission, e.Want)
}

// Is makes a PermissionError match ErrPermissionMissing.
func (e *PermissionError) Is(target error) bool { return target == ErrPermissionMissing }

// Permission is one of kiln's permissions the installation grants below what
// kiln uses.
type Permission struct {
	Permission string
	Want       string
	Granted    string
}

// grantTTL is how long a read grant is trusted. An operator who grants a
// missing permission sees it used within the hour, without a restart.
const grantTTL = time.Hour

// levelRank orders GitHub's permission levels; an absent one ranks lowest.
func levelRank(level string) int {
	switch level {
	case "read":
		return 1
	case "write":
		return 2
	case "admin":
		return 3
	}
	return 0
}

// scopeFor is what a token asks for: each of kiln's permissions, capped at
// what the installation grants. GitHub refuses (422) a request for more than
// the installation grants, so asking for kiln's whole set lost a box every
// token when one permission was granted lower (#170). Never more than kiln
// uses, whatever the installation grants (#146).
func scopeFor(granted map[string]string) map[string]string {
	scope := map[string]string{}
	for perm, want := range kilnPermissions() {
		have := granted[perm]
		switch {
		case levelRank(have) == 0:
		case levelRank(have) < levelRank(want):
			scope[perm] = have
		default:
			scope[perm] = want
		}
	}
	return scope
}

// Granted returns the permissions the installation grants, read with the
// App's JWT and cached for grantTTL.
func (a *AppTokens) Granted(ctx context.Context) (map[string]string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.granted(ctx)
}

// granted is Granted under a.mu.
func (a *AppTokens) granted(ctx context.Context) (map[string]string, error) {
	if a.grants != nil && a.clock().Before(a.grantsAt.Add(grantTTL)) {
		return a.grants, nil
	}
	installation, err := a.installation(ctx)
	if err != nil {
		return nil, err
	}
	status, body, err := a.call(ctx, http.MethodGet, "/app/installations/"+installation)
	if err != nil {
		return nil, fmt.Errorf("github app: read the permissions of installation %s: %w", installation, err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("github app %s: reading installation %s returned %d: %s",
			a.AppID, installation, status, strings.TrimSpace(string(body)))
	}
	var out struct {
		Permissions map[string]string `json:"permissions"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("github app: unreadable installation %s: %w", installation, err)
	}
	if out.Permissions == nil {
		out.Permissions = map[string]string{}
	}
	a.grants, a.grantsAt = out.Permissions, a.clock()
	return a.grants, nil
}

// identity is the App and installation, for messages. Called after a
// successful Granted, so the installation is known.
func (a *AppTokens) identity() (appID, installation string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.AppID, a.InstallationID
}

// grants is a token source that knows what it was granted: a GitHub App.
// A personal token is not one; GitHub decides what it may do per request.
type grants interface {
	Granted(ctx context.Context) (map[string]string, error)
	identity() (appID, installation string)
}

// need refuses an operation the installation does not grant the permission
// for, before asking GitHub, with a message that says what to grant. It
// stays out of the way when the grant can't be read: the mint that follows
// fails with its own, more precise, error.
func (c *Client) need(ctx context.Context, perm, level, operation string) error {
	g, ok := c.Tokens.(grants)
	if !ok {
		return nil
	}
	granted, err := g.Granted(ctx)
	if err != nil {
		return nil //nolint:nilerr // the request reports the mint failure itself
	}
	if levelRank(granted[perm]) >= levelRank(level) {
		return nil
	}
	appID, installation := g.identity()
	return &PermissionError{
		AppID: appID, Installation: installation, Operation: operation,
		Permission: perm, Want: level, Granted: granted[perm],
	}
}

// MissingPermissions lists kiln's permissions the App installation grants
// below what kiln uses, sorted. A personal token reports none: it has no
// grant to read.
func (c *Client) MissingPermissions(ctx context.Context) ([]Permission, error) {
	g, ok := c.Tokens.(grants)
	if !ok {
		return nil, nil
	}
	granted, err := g.Granted(ctx)
	if err != nil {
		return nil, err
	}
	var out []Permission
	for perm, want := range kilnPermissions() {
		if levelRank(granted[perm]) < levelRank(want) {
			out = append(out, Permission{Permission: perm, Want: want, Granted: granted[perm]})
		}
	}
	slices.SortFunc(out, func(a, b Permission) int { return strings.Compare(a.Permission, b.Permission) })
	return out, nil
}
