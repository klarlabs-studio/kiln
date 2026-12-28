package checks

import (
	"context"
	"errors"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/github"
	"go.klarlabs.de/kiln/internal/infrastructure/gitobj"
)

// parentGateTimeout bounds one question to the forge: no answer in time is
// no, and the gate runs in full.
const parentGateTimeout = 15 * time.Second

// ParentGate is ports.ForgeGate on GitHub: one read of the parent's check
// runs, by this box's own App, and the branch's head.
type ParentGate struct {
	Client *github.Client
	// AppID is the box's own GitHub App; 0, unknown, answers no.
	AppID   int64
	Runner  execx.Runner
	Timeout time.Duration
}

var _ ports.ForgeGate = (*ParentGate)(nil)

// GateGreen reads sha's first parent from the commit's own checked bytes
// and asks the forge for the prove checks this App posted on the parent,
// all of which must be green, and on sha, none of which may have failed.
func (p *ParentGate) GateGreen(ctx context.Context, repoDir, sha string) (bool, string) {
	if p == nil || p.Client == nil || !p.Client.Enabled() || p.AppID <= 0 {
		return false, "the box knows no GitHub App of its own to ask for the parent's gate"
	}
	ctx, cancel := context.WithTimeout(ctx, p.timeout())
	defer cancel()
	_, parents, err := gitobj.Store{Runner: p.Runner, Dir: repoDir}.Commit(ctx, sha)
	if err != nil || len(parents) == 0 {
		return false, "the commit's first parent could not be read"
	}
	runs, err := p.Client.CheckRunsOf(ctx, parents[0], ports.NameProve, p.AppID)
	switch {
	case err != nil:
		return false, "the parent's gate could not be read from the forge"
	case len(runs) == 0:
		return false, "the parent carries no prove check of this box"
	}
	// Every one of them green: a red full run of the branch stays red,
	// whatever another event posted on the same commit later.
	for _, r := range runs {
		if r.Status != "completed" || r.Conclusion != "success" {
			return false, "a prove check on the parent is not green (" + said(r.Status) + " " + said(r.Conclusion) + ")"
		}
	}
	// The commit itself: a gate of it that failed before needs running
	// again. Its own run's check, in progress, is no failure.
	own, err := p.Client.CheckRunsOf(ctx, sha, ports.NameProve, p.AppID)
	if err != nil {
		return false, "the commit's own gate could not be read from the forge"
	}
	// At most one still running, this run's own; every other one passed.
	// Limit: if this run's own check could not be posted, an earlier
	// unfinished one passes as this run's.
	running := 0
	for _, r := range own {
		if (r.Status == "queued" || r.Status == "in_progress") && r.Conclusion == "" {
			if running++; running > 1 {
				return false, "the commit has more than one prove check still running"
			}
			continue
		}
		if r.Status != "completed" || r.Conclusion != "success" {
			return false, "the commit's own prove check did not pass before (" + said(r.Status) + " " + said(r.Conclusion) + ")"
		}
	}
	return true, ""
}

// FirstParent is sha's first parent, read from the commit's own bytes,
// checked against its id.
func (p *ParentGate) FirstParent(ctx context.Context, repoDir, sha string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout())
	defer cancel()
	_, parents, err := gitobj.Store{Runner: p.Runner, Dir: repoDir}.Commit(ctx, sha)
	if err != nil {
		return "", err
	}
	if len(parents) == 0 {
		return "", errors.New("the commit has no parent")
	}
	return parents[0], nil
}

// BranchTip is branch's head on the forge.
func (p *ParentGate) BranchTip(ctx context.Context, branch string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout())
	defer cancel()
	return p.Client.BranchHead(ctx, branch)
}

func (p *ParentGate) timeout() time.Duration {
	if p.Timeout > 0 {
		return p.Timeout
	}
	return parentGateTimeout
}

// said is a word the forge gave, as kiln prints it: lower-case letters and
// underscores only, anything else is "unknown".
func said(word string) string {
	if word == "" || len(word) > 32 {
		return "unknown"
	}
	for _, c := range word {
		if (c < 'a' || c > 'z') && c != '_' {
			return "unknown"
		}
	}
	return word
}
