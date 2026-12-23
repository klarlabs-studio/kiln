package worktree

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/freshcache"
	"go.klarlabs.de/kiln/internal/infrastructure/lock"
)

// AddPrivate checks sha out into a repository of its own, for a run without
// secrets (#345).
//
// Add registers its tree in the box's clone: the tree's git directory is a
// corner of the clone's .git. A run without secrets must not write the
// clone's .git, and on Linux Landlock keeps it read-only for one. But a gate
// makes worktrees of its own (warden's validation worktree), and git
// registers a worktree in the repository's common directory: the clone's
// .git, refused. So such a run gets a repository of its own, in its own
// directory, which the confinement already lets it write:
//
//   - objects: exactly the commit's, in a store whose ids index-pack computed
//     from the bytes (verifiedObjects, #241), so a gc or prune in the clone
//     cannot take the commit away. The checkout reads that store alone; only
//     then is the rest of the history joined to it, through
//     objects/info/alternates on the clone's object store, which the
//     confinement grants read only (SharedObjects). The history, the base
//     and the notes a gate reads later come from there unverified, as in a
//     worktree of the clone;
//   - refs: HEAD detached at sha; the clone's branches, remote-tracking
//     refs, tags and warden notes, copied as object ids, for the base a gate
//     diffs against and the notes it reads; and its shallow boundary, when
//     it has one;
//   - config: git's defaults, the checkout's filter settings, the clone's
//     user.name and user.email (warden's note is a commit), and the remote's
//     URL without credentials (sanitizedRemote); nothing else of the
//     clone's (no credential helper, header, insteadOf or hook path).
//
// What the run writes in it is removed with the tree, and the clone's own
// .git is unchanged. Nothing leaves it: no ref, object or note, so no note
// of its gate's is expected (#350); confined, that gate cannot read the
// box's warden key anyway.
//
// The run can write this repository's .git, its config (core.fsmonitor,
// core.hooksPath) and hooks included. So once the checkout is done, kiln
// runs nothing in the tree outside the confinement: no git, no tool, as
// the box. Close and the collector remove it without running anything in
// it. prove's TestNothingRunsUnconfinedInAPrivateTreeAfterItsCheckout
// holds Prove to that.
func AddPrivate(ctx context.Context, r execx.Runner, repoDir, sha string, filters Filters) (*Tree, error) {
	if strings.TrimSpace(sha) == "" {
		return nil, fmt.Errorf("worktree: no commit to check out")
	}
	dir, err := os.MkdirTemp("", TempPrefix+"*")
	if err != nil {
		return nil, fmt.Errorf("worktree: create temp dir: %w", err)
	}
	owner, _ := lock.TryAcquire(filepath.Join(dir, ownerFile), "private tree "+sha)
	target := dir + "/tree"

	shared, err := privateRepository(ctx, r, repoDir, dir, target, sha, filters)
	if err != nil {
		_ = owner.Release()
		_ = freshcache.RemoveTree(dir)
		return nil, fmt.Errorf("worktree: check out %s into a repository of its own: %w", sha, err)
	}
	return &Tree{Path: target, SHA: sha, SharedObjects: shared, private: true, repo: repoDir, runner: r, owner: owner}, nil
}

// WithPrivate is WithTree with a private tree (AddPrivate).
func WithPrivate(ctx context.Context, r execx.Runner, repoDir, sha string, filters Filters, fn func(*Tree) error) (err error) {
	tree, err := AddPrivate(ctx, r, repoDir, sha, filters)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := tree.Close(context.WithoutCancel(ctx)); err == nil {
			err = cerr
		}
	}()
	return fn(tree)
}

// privateRepository makes target a repository holding sha (AddPrivate) and
// returns the clone's object store it reads through its alternates.
func privateRepository(ctx context.Context, r execx.Runner, repoDir, outer, target, sha string, filters Filters) (string, error) {
	// The checkout's own question (checkout), asked of the clone: the git
	// directory and index path it also answers are the clone's, and not
	// used here.
	res, err := r.Run(ctx, execx.Cmd{
		Name: "git",
		Args: []string{"rev-parse", "--path-format=absolute", "--git-common-dir", "--git-dir", "--git-path", "index", "--show-object-format"},
		Dir:  repoDir,
	})
	if err != nil {
		return "", err
	}
	lines := strings.Split(strings.TrimRight(res.Stdout, "\n"), "\n")
	if len(lines) != 4 {
		return "", fmt.Errorf("unexpected rev-parse output %q", res.Stdout)
	}
	common, format := filepath.Clean(lines[0]), lines[3]
	shared := filepath.Join(common, "objects")
	gitDir := filepath.Join(target, ".git")
	// Read before any git does: the gits below read it too.
	boundary, err := readShallow(common)
	if err != nil {
		return "", fmt.Errorf("the clone's shallow boundary: %w", err)
	}
	env := checkoutEnv(filepath.Join(gitDir, "index"))
	git := func(args ...string) (string, error) {
		out, err := r.Run(ctx, execx.Cmd{Name: "git", Args: args, Dir: outer, Env: env})
		return out.Stdout, err
	}

	if _, err := git("init", "--quiet", "--template=", "--object-format="+format, target); err != nil {
		return "", err
	}
	if err := verifiedObjects(ctx, r, common, gitDir, outer, sha, env); err != nil {
		return "", fmt.Errorf("copy %s's objects into a verified store: %w", sha, err)
	}
	for _, kv := range filters.config() {
		if _, err := git("config", "--file", filepath.Join(gitDir, "config"), kv[0], kv[1]); err != nil {
			return "", err
		}
	}
	if _, err := git("--git-dir="+gitDir, "update-ref", "--no-deref", "HEAD", sha); err != nil {
		return "", err
	}
	// The checkout reads the verified store alone, before the clone's
	// objects are joined to it: read-tree succeeding here proves every tree
	// and blob of the commit is in the store index-pack verified (#241).
	// Joined earlier, the alternates would let it find an id missing there
	// in the clone's store, unverified.
	if _, err := r.Run(ctx, execx.Cmd{
		Name: "git",
		Args: []string{"--git-dir=" + gitDir, "--work-tree=" + target, "read-tree", "--reset", "-u", sha},
		Dir:  target, Env: env,
	}); err != nil {
		return "", err
	}
	if filters.LFS == "" && filters.Log != nil && NamesLFS(ctx, r, target, sha, env, "--git-dir="+gitDir) {
		filters.Log.Warn("this commit stores files in Git LFS, and they were checked out as pointer files: "+
			"the build sees the pointers, not the objects; set KILN_GIT_FILTERS=lfs if it needs them", "commit", sha)
	}
	// Only now the clone's objects and refs, for what the gate's git reads
	// later: history, the base it diffs against, notes. Those come from the
	// clone's store unverified, as they do in a worktree of the clone: the
	// files the run builds are the commit's own, the history around them
	// is the clone's.
	info := filepath.Join(gitDir, "objects", "info")
	if err := os.MkdirAll(info, 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(info, "alternates"), []byte(shared+"\n"), 0o600); err != nil {
		return "", err
	}
	if err := copyRefs(ctx, r, common, gitDir, outer, env); err != nil {
		return "", fmt.Errorf("copy the clone's refs: %w", err)
	}
	// The boundary: the alternates lend the clone's objects, not the list
	// of commits whose parents it lacks, and without it a history walk
	// ends in a missing object instead of at the boundary.
	if boundary != nil {
		if err := os.WriteFile(filepath.Join(gitDir, "shallow"), boundary, 0o600); err != nil {
			return "", err
		}
	}
	// The identity git writes a commit with: warden's note is one. Who,
	// never a credential; the clone's own setting, as a registered
	// worktree would read it.
	for _, key := range []string{"user.name", "user.email"} {
		value, err := git("--git-dir="+common, "config", "--get", key)
		if value = strings.TrimSpace(value); err != nil || value == "" || strings.ContainsAny(value, "\n\x00") {
			continue
		}
		if _, err := git("config", "--file", filepath.Join(gitDir, "config"), key, value); err != nil {
			return "", err
		}
	}
	if remote, err := git("--git-dir="+common, "config", "--get", "remote.origin.url"); err == nil {
		if clean := sanitizedRemote(strings.TrimSpace(remote)); clean != "" {
			for _, kv := range [][2]string{
				{"remote.origin.url", clean},
				{"remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*"},
			} {
				if _, err := git("config", "--file", filepath.Join(gitDir, "config"), kv[0], kv[1]); err != nil {
					return "", err
				}
			}
		}
	}
	return shared, nil
}

// copiedRefs are the clone's refs a gate reads: the base it diffs against
// (origin/main, or a local main), tags for describe, and warden's notes.
var copiedRefs = []string{"refs/heads/", "refs/remotes/", "refs/tags/", "refs/notes/warden"}

// copyRefs copies those refs from the clone at common into gitDir, as object
// ids: what they point to is read through the alternates. A symbolic ref,
// such as refs/remotes/origin/HEAD, is copied as a symbolic ref, as a
// worktree of the clone sees it, and only when what it points at is itself
// a copied ref.
func copyRefs(ctx context.Context, r execx.Runner, common, gitDir, outer string, env []string) error {
	list, err := r.Run(ctx, execx.Cmd{
		Name: "git",
		Args: append([]string{"--git-dir=" + common, "for-each-ref", "--format=%(objectname) %(refname) %(symref)"}, copiedRefs...),
		Dir:  outer, Env: env,
	})
	if err != nil {
		return err
	}
	var batch strings.Builder
	copied := map[string]bool{}
	symbolic := map[string]string{}
	for line := range strings.SplitSeq(strings.TrimSuffix(list.Stdout, "\n"), "\n") {
		fields := strings.Split(line, " ")
		if len(fields) != 3 || !objectID.MatchString(fields[0]) || strings.ContainsAny(fields[1]+fields[2], "\t\x00") {
			continue
		}
		oid, ref, target := fields[0], fields[1], fields[2]
		if target != "" {
			symbolic[ref] = target
			continue
		}
		copied[ref] = true
		fmt.Fprintf(&batch, "update %s %s\n", ref, oid)
	}
	if batch.Len() > 0 {
		if _, err := r.Run(ctx, execx.Cmd{
			Name: "git", Args: []string{"--git-dir=" + gitDir, "update-ref", "--stdin"},
			Dir: outer, Env: env, Stdin: strings.NewReader(batch.String()),
		}); err != nil {
			return err
		}
	}
	for _, ref := range slices.Sorted(maps.Keys(symbolic)) {
		if target := symbolic[ref]; copied[target] {
			if _, err := r.Run(ctx, execx.Cmd{
				Name: "git", Args: []string{"--git-dir=" + gitDir, "symbolic-ref", ref, target},
				Dir: outer, Env: env,
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

var (
	objectID = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
	// scpRemote is git's scp-like form, user@host:path: a user name, never a
	// password.
	scpRemote = regexp.MustCompile(`^[A-Za-z0-9._-]+@[A-Za-z0-9.-]+:[A-Za-z0-9._/~-]+$`)
)

// sanitizedRemote is the remote's URL without anything that could be a
// credential, or "" when it cannot be said without one: the user and
// password of a URL are dropped, and a URL with a query or a fragment, or
// a transport kiln does not name (ext::, a local path), is not copied.
func sanitizedRemote(raw string) string {
	if scpRemote.MatchString(raw) {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	switch u.Scheme {
	case "https", "http", "ssh", "git":
	default:
		return ""
	}
	u.User = nil
	return u.String()
}

// readShallow reads the clone's shallow boundary: nil when the clone is not
// shallow. Only a regular file of at most maxShallow bytes whose every line
// is an object id is taken: opened without following a link and without
// waiting on a pipe, checked on the descriptor. Anything else fails the
// checkout; a clone git made never has it.
func readShallow(common string) ([]byte, error) {
	f, err := os.OpenFile(filepath.Join(common, "shallow"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("the clone's shallow file is not a regular file")
	}
	boundary, err := io.ReadAll(io.LimitReader(f, maxShallow+1))
	switch {
	case err != nil:
		return nil, err
	case len(boundary) > maxShallow:
		return nil, fmt.Errorf("the clone's shallow file is larger than %d bytes", maxShallow)
	}
	for _, line := range strings.Split(strings.TrimSuffix(string(boundary), "\n"), "\n") {
		if !shallowID.MatchString(line) {
			return nil, errors.New("the clone's shallow file holds a line that is not an object id")
		}
	}
	return boundary, nil
}

// maxShallow bounds the clone's shallow file: one 65-byte line for each of
// some sixteen thousand boundary commits.
const maxShallow = 1 << 20

// shallowID is a line of a shallow file: a full object id, SHA-1 or SHA-256.
var shallowID = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
