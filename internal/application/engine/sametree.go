package engine

import (
	"context"
	"errors"
	"strings"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// sameTreeUnrecorded are ADR 0021's conditions a commit-scoped proof carries
// no record for: 5, the policy fingerprint for the watched branch, and 6, the
// platform and tools. The dry count names them on every run it counts.
var sameTreeUnrecorded = []int{5, 6}

// sameTreeDeadline bounds the whole count: warden and the remote are asked
// before the gate starts, and a count that waits on either must not hold
// the gate up. Running out is recorded as the condition being checked,
// never as an error of the run. A variable for tests.
var sameTreeDeadline = 60 * time.Second

// countSameTree is ADR 0021's dry count: for a trusted push to the watched
// branch that is about to run its gate, whether its same-tree parent's proof
// would have stood in for it, recorded on the run and said in the log. It
// never changes what the run does: the gate runs either way.
func (e *Engine) countSameTree(ctx context.Context, req Request, policy isolation.Policy, r *run.Run, log ports.Logger) {
	if e.SameTree == nil || !e.sameTreeCounts(req, policy) {
		return
	}
	bounded, cancel := context.WithTimeout(ctx, sameTreeDeadline)
	defer cancel()
	found := e.SameTree.Evaluate(bounded, req.Dir, req.SHA)
	if found.StoppedBy == 0 && bounded.Err() == nil {
		found = e.sameTreeOnRemote(bounded, req, found)
	}
	if errors.Is(bounded.Err(), context.DeadlineExceeded) {
		found = ranOut(found)
	}
	count := &run.SameTreeCount{Parent: found.Parent, StoppedBy: found.StoppedBy, Reason: found.Reason}
	if found.StoppedBy == 0 {
		count.Would, count.Unrecorded = true, sameTreeUnrecorded
		log.Info("same-tree reuse, counted dry: the parent's proof would stand in for this gate once its "+
			"policy, platform and tools are recorded; the gate runs", "parent", run.ShortSHA(found.Parent))
	} else {
		log.Info("same-tree reuse, counted dry: not reusable", "condition", found.StoppedBy, "why", found.Reason)
	}
	r.SameTree = count
}

// sameTreeCounts is ADR 0021's condition 7: a trusted push to the watched
// branch, not a retry the operator asked to gate.
func (e *Engine) sameTreeCounts(req Request, policy isolation.Policy) bool {
	_, branch := watched(req.Pipeline)
	if !strings.HasPrefix(branch, "refs/") {
		branch = "refs/heads/" + branch
	}
	return req.Event == isolation.EventPush && !req.Fork && policy.Skip && req.Retry == nil && req.Ref == branch
}

// sameTreeOnRemote is the rest of condition 3: the parent's note is the one
// the remote holds, so anyone can check the proof the reuse would rest on.
func (e *Engine) sameTreeOnRemote(ctx context.Context, req Request, found ports.SameTreeFinding) ports.SameTreeFinding {
	stop := func(why string) ports.SameTreeFinding {
		return ports.SameTreeFinding{Parent: found.Parent, StoppedBy: 3, Reason: why}
	}
	if e.Republisher == nil {
		return stop("the remote's note cannot be read here")
	}
	local, err := e.Republisher.LocalNote(ctx, req.Dir, found.Parent)
	if err != nil || local == "" {
		return stop("the box holds no note for " + run.ShortSHA(found.Parent))
	}
	theirs, err := e.Republisher.RemoteNote(ctx, req.Dir, remoteOf(req), found.Parent)
	switch {
	case err != nil:
		return stop("the remote could not be asked for the note on " + run.ShortSHA(found.Parent) + ": " + run.WithoutOutput(err))
	case theirs != local:
		return stop("the note on " + run.ShortSHA(found.Parent) + " is not the one the remote holds")
	}
	return found
}

// ranOut is a count that hit sameTreeDeadline: stopped at the condition it
// was checking, 3 (the proof and its remote copy) when it had passed 1 to
// 4 and was asking the remote.
func ranOut(found ports.SameTreeFinding) ports.SameTreeFinding {
	if found.StoppedBy == 0 {
		found.StoppedBy = 3
	}
	found.Reason = "the count ran out of its " + sameTreeDeadline.String() + " before an answer came: " + found.Reason
	return found
}
