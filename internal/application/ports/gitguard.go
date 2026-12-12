package ports

import (
	"context"
	"errors"
)

// ErrGitTampered reports git configuration that changed while code kiln did
// not vouch for was running (#141).
var ErrGitTampered = errors.New("the git configuration a trusted run reads was changed by an untrusted run")

// GitGuard keeps an untrusted run from leaving git configuration behind that
// a later trusted run executes: a filter driver, a credential helper, an
// ssh command, an include (#141). Hooks and fsmonitor are already off for
// every process kiln starts (#150); these keys cannot all be overridden.
type GitGuard interface {
	// Watch records the git configuration before an untrusted run.
	Watch(ctx context.Context, repoDir string) (GitWatch, error)
	// Clean returns ErrGitTampered when an untrusted run did not finish
	// and the configuration it was watching has changed since. A trusted
	// run calls it first and refuses to start on an error.
	Clean(ctx context.Context, repoDir string) error
}

// GitWatch is one untrusted run's watch.
type GitWatch interface {
	// Finish restores every watched file that changed and returns their
	// paths. A nil slice means nothing changed.
	Finish() ([]string, error)
}
