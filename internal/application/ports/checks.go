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

// HeldCheck is a Reporter that keeps one check across the runs of a
// commit that waits (ADR 0022): a wait is no failure, which a neutral or
// failed conclusion would misstate. held is the check's id as an earlier
// run's WaitOn returned it and the run recorded it, "" for none.
type HeldCheck interface {
	// WaitOn keeps the held check in progress, saying what it waits for,
	// or opens one when none is held. It returns the check's id, "" where
	// the forge gives none (a commit status).
	WaitOn(ctx context.Context, name, sha, held, title, summary string) (string, error)
	// ConcludeOn concludes the held check, or a new one when none is held.
	ConcludeOn(ctx context.Context, name, sha, held string, conclusion Conclusion, title, summary string) error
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
