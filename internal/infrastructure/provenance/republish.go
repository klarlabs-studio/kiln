package provenance

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/gitobj"
)

// republishRef is where a republish builds the notes commit it pushes: the
// remote's notes plus this box's note for one commit. Removed after every
// push, for the same reason as scratchRef. The box's own refs/notes/warden,
// warden's, is never written.
const republishRef = "refs/notes/kiln-republish"

// ErrNoteConflict reports a remote that holds a different note for the
// commit. Warden refuses to pick one, and so does kiln: it is shown, never
// forced over.
var ErrNoteConflict = errors.New("the remote holds a different note for this commit")

// PushNote publishes the box's note for sha on remote (#188).
//
// Not a push of the box's notes ref: that ref is shared by every commit, and
// by the time a box retries, others have pushed notes for other commits that
// the box's ref lacks, so a plain push is refused. Instead the remote's notes
// are fetched, this one note is added on top, and the result is pushed as a
// fast-forward. Never forced: a push that races another is refused, and
// retried later.
func (n *Notes) PushNote(ctx context.Context, repoDir, remote, sha, note string) error {
	local, err := n.LocalNote(ctx, repoDir, sha)
	if err != nil {
		return err
	}
	if note == "" || local != note {
		return fmt.Errorf("provenance: the box's note for %s is not the recorded one (%s): "+
			"another gate has written it since", shortSHA(sha), note)
	}
	theirs, hasRef, err := n.fetchRemoteNotes(ctx, repoDir, remote, republishRef)
	if err != nil {
		return err
	}
	defer n.drop(ctx, repoDir, republishRef)

	if hasRef {
		switch {
		case theirs[sha] == local:
			return nil // already there: the attempt after a crash
		case theirs[sha] != "":
			return fmt.Errorf("provenance: %w %s on %s", ErrNoteConflict, shortSHA(sha), remote)
		}
	}

	// The notes commit is kiln's: warden signed the note's content, which is
	// copied byte for byte (-C), not the commit that carries it.
	if _, err := n.git(ctx, repoDir, "-c", "user.name=kiln", "-c", "user.email=kiln@localhost",
		"notes", "--ref="+republishRef, "add", "-C", local, sha); err != nil {
		return fmt.Errorf("provenance: stage the note for %s: %w", shortSHA(sha), err)
	}
	if _, err := n.git(ctx, repoDir, "push", "--quiet", "--no-verify", remote,
		republishRef+":"+NotesRef); err != nil {
		return fmt.Errorf("provenance: push the note for %s to %s: %w", shortSHA(sha), remote, err)
	}
	return nil
}

// RemoteNoteMatches reports whether remote holds note for sha: the same
// object, so the same signed content.
func (n *Notes) RemoteNoteMatches(ctx context.Context, repoDir, remote, sha, note string) (bool, error) {
	if note == "" {
		return false, nil
	}
	theirs, _, err := n.fetchRemoteNotes(ctx, repoDir, remote, scratchRef)
	if err != nil {
		return false, err
	}
	defer n.drop(ctx, repoDir, scratchRef)
	return theirs[sha] == note, nil
}

// RemoteNote is the object id of remote's note for sha, "" for none.
func (n *Notes) RemoteNote(ctx context.Context, repoDir, remote, sha string) (string, error) {
	theirs, _, err := n.fetchRemoteNotes(ctx, repoDir, remote, scratchRef)
	if err != nil {
		return "", err
	}
	defer n.drop(ctx, repoDir, scratchRef)
	return theirs[sha], nil
}

// LocalNote is the object id of the box's note for sha, "" when the box
// holds none, including when it does not hold the commit at all.
func (n *Notes) LocalNote(ctx context.Context, repoDir, sha string) (string, error) {
	res, err := n.git(ctx, repoDir, "notes", "--ref="+NotesRef, "list", sha)
	if err != nil {
		// `git notes list <object>` exits 1 when the object has no note,
		// which is also its answer for a full commit id the box does not
		// hold. Anything else (128: not an object name) is not an answer.
		if code, isExit := execx.ExitCode(err); isExit && code == 1 {
			return "", nil
		}
		return "", fmt.Errorf("provenance: read the box's note for %s: %w", shortSHA(sha), err)
	}
	return res.Output(), nil
}

// fetchRemoteNotes copies remote's notes into ref and lists them as commit
// to note object. hasRef is false when the remote has no notes at all.
func (n *Notes) fetchRemoteNotes(ctx context.Context, repoDir, remote, ref string) (map[string]string, bool, error) {
	listed, err := n.git(ctx, repoDir, "ls-remote", "--refs", remote, NotesRef)
	if err != nil {
		return nil, false, fmt.Errorf("provenance: read %s on %s: %w", NotesRef, remote, err)
	}
	if strings.TrimSpace(listed.Stdout) == "" {
		n.drop(ctx, repoDir, ref)
		return map[string]string{}, false, nil
	}
	if _, err := n.git(ctx, repoDir, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head",
		remote, "+"+NotesRef+":"+ref); err != nil {
		return nil, false, fmt.Errorf("provenance: fetch %s from %s: %w", NotesRef, remote, err)
	}
	res, err := n.git(ctx, repoDir, "notes", "--ref="+ref, "list")
	if err != nil {
		return nil, true, fmt.Errorf("provenance: list %s from %s: %w", NotesRef, remote, err)
	}
	out := map[string]string{}
	for line := range strings.SplitSeq(res.Output(), "\n") {
		if note, commit, ok := strings.Cut(strings.TrimSpace(line), " "); ok {
			out[commit] = note
		}
	}
	return out, true, nil
}

func (n *Notes) drop(ctx context.Context, repoDir, ref string) {
	_, _ = n.git(context.WithoutCancel(ctx), repoDir, "update-ref", "-d", ref)
}

// WardenPostsStatus reports whether the commit's warden configuration
// publishes warden's own commit status (`status: enabled: true`).
//
// It matters because warden posts that status only from a run in which it
// pushed the note itself: a republished note would leave a repository that
// requires it waiting forever. Anything kiln cannot settle — a config that
// extends another, or one it cannot parse — is reported as true, which sends
// the commit back to the gate.
//
// The file is read with every object checked against its id (gitobj,
// #241): a substituted object is an error, which gates too.
func (n *Notes) WardenPostsStatus(ctx context.Context, repoDir, sha string) (bool, error) {
	body, found, err := n.wardenConfig(ctx, repoDir, sha)
	switch {
	case err != nil:
		return true, err
	case !found:
		return false, nil
	}
	var cfg wardenStatusConfig
	if err := yaml.Unmarshal(body, &cfg); err != nil {
		return true, nil //nolint:nilerr // unreadable: assume it posts, and gate
	}
	if cfg.Status.Enabled != nil {
		return *cfg.Status.Enabled, nil
	}
	return cfg.Extends != "", nil
}

// wardenStatusConfig is the part of a warden config about its own commit
// status.
type wardenStatusConfig struct {
	Extends string `yaml:"extends"`
	Status  struct {
		Enabled *bool  `yaml:"enabled"`
		Context string `yaml:"context"`
	} `yaml:"status"`
}

// defaultStatusContext is the context warden posts under when the config
// names none (warden's domain.DefaultStatusContext).
const defaultStatusContext = "warden/gate"

// wardenConfig is the commit's own warden config file, read with every
// object checked against its id (gitobj, #241); found is false when the
// commit has none.
func (n *Notes) wardenConfig(ctx context.Context, repoDir, sha string) ([]byte, bool, error) {
	return wardenConfigAt(ctx, gitobj.Store{Runner: n.Runner, Dir: repoDir}, sha)
}

// wardenConfigAt is commit's warden config file in store, read verified;
// found is false when the commit has none.
func wardenConfigAt(ctx context.Context, store gitobj.Store, sha string) ([]byte, bool, error) {
	for _, name := range []string{".warden.yaml", ".warden.yml"} {
		body, found, err := store.File(ctx, sha, name)
		if err != nil {
			return nil, false, err
		}
		if found {
			return body, true, nil
		}
	}
	return nil, false, nil
}

// WardenStatusContext is the context warden posts its status under for
// sha, and whether the commit's own config turns the status on (#343).
//
// Only an explicit status.enabled: true is on. A config that only extends
// another may or may not post, and the count must not mix in a guess, so
// it is off here; WardenPostsStatus, which decides a republish, treats the
// same doubt as on, because there a wrong no would strand a pull request.
// An unparsable or substituted config is an error.
func (n *Notes) WardenStatusContext(ctx context.Context, repoDir, sha string) (string, bool, error) {
	body, found, err := n.wardenConfig(ctx, repoDir, sha)
	if err != nil || !found {
		return defaultStatusContext, false, err
	}
	return statusSetting(body, "the commit's")
}

// statusSetting is the context and the explicit status.enabled of a warden
// config's body; whose names the config in an error.
func statusSetting(body []byte, whose string) (string, bool, error) {
	var cfg wardenStatusConfig
	if err := yaml.Unmarshal(body, &cfg); err != nil {
		return "", false, fmt.Errorf("read %s warden config: %w", whose, err)
	}
	statusContext := cfg.Status.Context
	if statusContext == "" {
		statusContext = defaultStatusContext
	}
	return statusContext, cfg.Status.Enabled != nil && *cfg.Status.Enabled, nil
}

// AdoptRemoteNote brings the pinned remote's note for sha into the box's
// notes, when the box holds none (#384). A commit gated elsewhere and pushed
// with its note is otherwise unknown to the box until warden verify fetches
// it, after kiln has read which note a skip stands on.
//
// The remote's notes are fetched from PinnedURL, never the clone's remote,
// into a scratch ref. The box's notes ref then takes the remote's history,
// as warden's own fetch of it does: moved to the fetched commit when it is
// missing or an ancestor of it, compare-and-swap with its old value. A
// commit of the box's own there would make every later plain fetch of the
// ref non-fast-forward, which warden ignores, and the box would get no
// remote note through warden again. Only notes that have really diverged
// get that exact note object added, copied byte for byte (-C), never
// overwriting a note the box holds. A symbolic notes ref is refused: git
// would write through it. It returns the note the box holds afterwards,
// "" for none.
func (n *Notes) AdoptRemoteNote(ctx context.Context, repoDir, sha string) (string, error) {
	if target, err := n.git(ctx, repoDir, "symbolic-ref", "-q", NotesRef); err == nil {
		return "", fmt.Errorf("provenance: the box's %s is a symbolic ref to %s, which kiln does not write through",
			NotesRef, strings.TrimSpace(target.Stdout))
	}
	local, err := n.LocalNote(ctx, repoDir, sha)
	if err != nil || local != "" {
		return local, err
	}
	if n.PinnedURL == "" {
		return "", errors.New("provenance: no remote URL is pinned to read the commit's note from")
	}
	defer n.drop(ctx, repoDir, scratchRef)
	theirs, _, err := n.fetchRemoteNotes(ctx, repoDir, n.PinnedURL, scratchRef)
	if err != nil {
		return "", err
	}
	note := theirs[sha]
	if note == "" {
		return "", nil
	}
	if err := n.takeRemoteNotes(ctx, repoDir, sha, note); err != nil {
		return "", err
	}
	return n.LocalNote(ctx, repoDir, sha)
}

// takeRemoteNotes gives the box the remote's notes commit, fetched into
// scratchRef, or, when the box's notes have diverged from it, adds note for
// sha on top of the box's own.
func (n *Notes) takeRemoteNotes(ctx context.Context, repoDir, sha, note string) error {
	fetched, err := n.git(ctx, repoDir, "rev-parse", "--verify", "-q", scratchRef+"^{commit}")
	if err != nil {
		return fmt.Errorf("provenance: read the remote's notes commit: %w", err)
	}
	theirs := strings.TrimSpace(fetched.Stdout)
	old := ""
	if res, err := n.git(ctx, repoDir, "rev-parse", "--verify", "-q", NotesRef); err == nil {
		old = strings.TrimSpace(res.Stdout)
	}
	behind := old == ""
	if !behind {
		_, err := n.git(ctx, repoDir, "merge-base", "--is-ancestor", old, theirs)
		behind = err == nil
	}
	if behind {
		expect := old
		if expect == "" {
			expect = strings.Repeat("0", len(theirs)) // the ref must not exist yet
		}
		if _, err := n.git(ctx, repoDir, "update-ref", "--no-deref", NotesRef, theirs, expect); err != nil {
			return fmt.Errorf("provenance: move %s to the remote's notes: %w", NotesRef, err)
		}
		return nil
	}
	// The notes commit is kiln's; warden signed the note's content, which
	// is copied byte for byte.
	if _, err := n.git(ctx, repoDir, "-c", "user.name=kiln", "-c", "user.email=kiln@localhost",
		"notes", "--ref="+NotesRef, "add", "-C", note, sha); err != nil {
		return fmt.Errorf("provenance: add the remote's note for %s to the box: %w", shortSHA(sha), err)
	}
	return nil
}
