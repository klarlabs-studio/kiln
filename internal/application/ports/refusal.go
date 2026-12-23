package ports

import (
	"context"
	"errors"
)

// Refusal is why a box refuses to build, in words fit for the forge: fixed
// text, never the guard's own message, which names local paths (#351).
type Refusal struct {
	// Kind names the guard that refused: tools, git or containers.
	Kind string `json:"kind"`
	// Reason says what the guard found, in general terms.
	Reason string `json:"reason"`
	// Clear says what an operator does on the build machine to end it.
	Clear string `json:"clear"`
}

// The refusals a box reports. Each is fixed text: a guard's message names
// files on the build machine, which the forge must not show.
var (
	RefusalTools = Refusal{
		Kind:   "tools",
		Reason: "a binary a trusted run would execute changed after an untrusted run started",
		Clear:  "an operator reviews the change on the build machine, then runs `kiln box ack-tools`",
	}
	RefusalGit = Refusal{
		Kind:   "git",
		Reason: "git configuration a trusted run reads changed while an untrusted run was going on",
		Clear:  "an operator reviews the box's git configuration on the build machine (`kiln box log` names it)",
	}
	RefusalContainers = Refusal{
		Kind:   "containers",
		Reason: "a container on the box's docker engine can reach what a trusted run reads",
		Clear:  "an operator stops that container on the build machine (`kiln box log` names it)",
	}
)

// RefusalOfKind is the refusal of kind, for words a record names only by
// kind: what is printed is always this fixed text, never a record's.
func RefusalOfKind(kind string) (Refusal, bool) {
	for _, r := range []Refusal{RefusalTools, RefusalGit, RefusalContainers} {
		if r.Kind == kind {
			return r, true
		}
	}
	return Refusal{}, false
}

// RefusedCommit is a commit a refusing box tells.
type RefusedCommit struct {
	SHA string
	// WardenStatus says the commit's own run would publish warden's
	// status: a pending one is replaced only then. A fork's run, and on
	// Linux a confined one in a repository of its own, publishes none.
	WardenStatus bool
}

// RefusalOf is the refusal err stands for, if it is one: a guard keeping
// trusted runs from starting until an operator has looked. ok is false for
// every other error.
func RefusalOf(err error) (Refusal, bool) {
	switch {
	case errors.Is(err, ErrToolTampered):
		return RefusalTools, true
	case errors.Is(err, ErrGitTampered):
		return RefusalGit, true
	case errors.Is(err, ErrContainerRunning):
		return RefusalContainers, true
	default:
		return Refusal{}, false
	}
}

// Refusals is where a box that refuses to build says so (#351): on the
// commits it would have built, through the forge's API only, since the
// tools on the machine may be what changed, and in a record its operator's
// commands read.
type Refusals interface {
	// Refused tells the forge that the box refuses to build c: kiln's
	// prove check fails with the refusal's reason, and, where c's own run
	// would publish warden's status and the repository's warden
	// configuration (on the box's watched branch, never c's own) turns one
	// on, the status waits as pending if none is posted on c yet. Never
	// over a status that exists. What was told about the same refusal is
	// not told again; the check and the status are told, and remembered,
	// apart.
	Refused(ctx context.Context, c RefusedCommit, r Refusal) error
	// MayRun records that the box's guards passed: a refusal on record
	// has ended. What the forge shows is replaced by the next run's own
	// check and status.
	MayRun() error
}
