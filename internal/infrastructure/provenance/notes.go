package provenance

import (
	"context"
	"fmt"
	"strings"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// NotesRef is where warden keeps its notes.
const NotesRef = "refs/notes/warden"

// scratchRef is where the remote's notes are fetched to be read. Under
// refs/notes/ because `git notes --ref` only reads from there, and removed
// after every check: refs/notes/* is warden's namespace, and a kiln ref left
// in it would turn up in every listing and hand-run `git notes merge`.
const scratchRef = "refs/notes/kiln-remote-warden"

// Notes answers whether a commit's warden note has reached a remote by
// reading the remote's notes rather than trusting anybody's account of a push.
//
// The question is asked of the remote because that is where the answer
// matters: warden's own exit code says the gate passed, and treats a failed
// note push as degraded success (#79).
type Notes struct {
	Runner execx.Runner
	// PinnedURL is the box's pinned remote (KILN_REMOTE_URL), which a
	// remote's note is adopted from (#384). Empty adopts nothing.
	PinnedURL string
}

// NewNotes builds the check.
func NewNotes(r execx.Runner) *Notes { return &Notes{Runner: r} }

// Published reports whether remote holds a warden note for sha.
//
// Read-only with respect to everything warden owns: the remote's notes are
// fetched into a scratch ref, read, and the scratch ref removed. The box's own
// refs/notes/warden is never touched, so a check cannot destroy the only copy
// of a note it has just found to be unpublished.
func (n *Notes) Published(ctx context.Context, repoDir, remote, sha string) (bool, error) {
	if strings.TrimSpace(sha) == "" {
		return false, fmt.Errorf("provenance: no commit to look for on %s", remote)
	}

	// A checkout with no such remote — `kiln run` on a local repository — has
	// nowhere to publish to. That is a different answer from "not published",
	// and the caller decides what it means.
	if _, err := n.git(ctx, repoDir, "remote", "get-url", remote); err != nil {
		if _, isExit := execx.ExitCode(err); isExit {
			return false, fmt.Errorf("provenance: %w %q in %s", ports.ErrNoRemote, remote, repoDir)
		}
		return false, fmt.Errorf("provenance: look up remote %s: %w", remote, err)
	}

	// ls-remote first: a remote nobody has published a note to has no
	// refs/notes/warden at all, and fetching a missing ref is an error that
	// would read as "could not reach the remote".
	listed, err := n.git(ctx, repoDir, "ls-remote", "--refs", remote, NotesRef)
	if err != nil {
		return false, fmt.Errorf("provenance: read %s on %s: %w", NotesRef, remote, err)
	}
	if strings.TrimSpace(listed.Stdout) == "" {
		return false, nil
	}

	if _, err := n.git(ctx, repoDir, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head",
		remote, "+"+NotesRef+":"+scratchRef); err != nil {
		return false, fmt.Errorf("provenance: fetch %s from %s: %w", NotesRef, remote, err)
	}
	defer func() {
		// Cleanup is not the answer: a scratch ref that outlives one check is
		// overwritten by the next, and logging here would bury the verdict.
		_, _ = n.git(context.WithoutCancel(ctx), repoDir, "update-ref", "-d", scratchRef)
	}()

	_, err = n.git(ctx, repoDir, "notes", "--ref="+scratchRef, "list", sha)
	if err == nil {
		return true, nil
	}
	if _, isExit := execx.ExitCode(err); isExit {
		// `git notes list <object>` exits non-zero exactly when the object
		// has no note in that ref.
		return false, nil
	}
	return false, fmt.Errorf("provenance: read the note for %s from %s: %w", shortSHA(sha), remote, err)
}

func (n *Notes) git(ctx context.Context, dir string, args ...string) (execx.Result, error) {
	return n.Runner.Run(ctx, execx.Cmd{Name: "git", Args: args, Dir: dir})
}
