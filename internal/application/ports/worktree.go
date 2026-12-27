package ports

import (
	"context"
	"time"
)

// Worktrees hands out a disposable checkout of a commit.
//
// Everything kiln runs against a commit — the gate, a build, a task — runs in
// one of these rather than in the operator's live checkout, so a job cannot
// leave the repository on a different commit than it found it. The port exists
// so the application can say "give me this commit, somewhere safe" without
// naming git.
type Worktrees interface {
	// With creates a worktree for sha, calls fn with its path, and removes it
	// afterwards whether or not fn succeeded.
	With(ctx context.Context, repoDir, sha string, fn func(Checkout) error) error
	// Reap removes worktrees left behind by a process that died before it
	// could clean up, and reports how many it took. A box runs for months; a
	// worktree leaked on every crash is a disk that fills up quietly.
	Reap(ctx context.Context, repoDir string, olderThan time.Duration) (int, error)
}

// ChangedPaths answers what a commit changed since an earlier one (#400).
type ChangedPaths interface {
	// Since returns the paths that differ between base and head, when base
	// is an ancestor of head. What it can't tell — base no ancestor, a
	// shallow history, a missing object — is an error.
	Since(ctx context.Context, dir, base, head string) ([]string, error)
}

// Checkout is a commit checked out for a run.
type Checkout struct {
	// Dir is the worktree.
	Dir string
	// Git is where its git directories are, as the checkout found them.
	Git GitDirs
}

// GitDirs are the git directories of a worktree registered in a clone:
// Common, the clone's, and Private, the worktree's own corner of it. A
// confined command reads Common and writes Private. They are learnt when
// the tree is checked out, before anything runs in it, and never read back
// from the worktree's .git file, which a run may rewrite. Zero for a tree
// with a repository of its own.
type GitDirs struct {
	Common  string
	Private string
}
