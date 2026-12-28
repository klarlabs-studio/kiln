package ports

import (
	"context"
)

// Conclusion is a completed check's verdict, in GitHub's vocabulary.
type Conclusion string

// Reporter posts check runs.
//
// Every method is best-effort from the engine's point of view: a run that
// built and signed a correct artifact must not be recorded as failed because
// GitHub was unreachable while Kiln tried to say so. The engine logs reporting
// errors and carries on.
type Reporter interface {
	// Start opens an in-progress check run for a phase.
	Start(ctx context.Context, name, sha string) error
	// Complete closes it with a verdict.
	Complete(ctx context.Context, name, sha string, conclusion Conclusion, title, summary string) error
}

// NoopReporter reports nowhere.
//
// This is what a run without GITHUB_TOKEN gets. It is a deliberate, quiet
// degradation: `kiln run` on a laptop should gate a commit and print the
// result, not fail because it could not tell GitHub about it.
type NoopReporter struct{}

const (
	ConclusionSuccess Conclusion = "success"
	ConclusionFailure Conclusion = "failure"
	ConclusionNeutral Conclusion = "neutral"
	ConclusionSkipped Conclusion = "skipped"
)

const (
	NameProve   = "Kiln / Prove"
	NamePublish = "Kiln / Publish"
)

func (NoopReporter) Start(context.Context, string, string) error { return nil }

func (NoopReporter) Complete(context.Context, string, string, Conclusion, string, string) error {
	return nil
}

// ForgeGate is what the forge says about the watched branch, for a
// re-attested note to stand in (KILN_REATTESTED=accept): whether a merge's
// first parent carries this box's own green prove check, and where the
// branch stands. Any doubt is an answer of no.
type ForgeGate interface {
	// GateGreen reports whether sha's first parent carries only green
	// prove checks of this box, and sha itself no failed one; why says why
	// not.
	GateGreen(ctx context.Context, repoDir, sha string) (green bool, why string)
	// BranchTip is the commit branch points at on the forge.
	BranchTip(ctx context.Context, branch string) (string, error)
	// FirstParent is sha's first parent, read from the commit's own bytes.
	FirstParent(ctx context.Context, repoDir, sha string) (string, error)
}
