package worktree

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// cloneEmail is the identity gittest gives a repository, built from parts
// so no address appears in the source.
var cloneEmail = strings.Join([]string{"kiln", "test.local"}, "@")

// gitIn runs git in dir with no global or system configuration, as a gate's
// own git would see the tree, and returns its trimmed output.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=Kiln Test", "GIT_AUTHOR_EMAIL="+cloneEmail,
		"GIT_COMMITTER_NAME=Kiln Test", "GIT_COMMITTER_EMAIL="+cloneEmail)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s: %v\n%s", strings.Join(args, " "), dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// snapshot is every entry under dir: its type, mode, link target and
// content hash. Two equal snapshots are the same tree, byte for byte.
func snapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		info, err := d.Info()
		if err != nil {
			return err
		}
		entry := info.Mode().String()
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			target, _ := os.Readlink(path)
			entry += " -> " + target
		case info.Mode().IsRegular():
			raw, err := os.ReadFile(path) //nolint:gosec // the test's own repository
			if err != nil {
				return err
			}
			sum := sha256.Sum256(raw)
			entry += " " + hex.EncodeToString(sum[:])
		}
		out[rel] = entry
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func diffSnapshots(before, after map[string]string) []string {
	var changed []string
	for k, v := range after {
		if before[k] != v {
			changed = append(changed, k)
		}
	}
	for k := range before {
		if _, ok := after[k]; !ok {
			changed = append(changed, k+" (removed)")
		}
	}
	return changed
}

// box is a box's clone: origin with a base and a pull request head on top,
// a warden note on the base, and origin/main fetched.
func box(t *testing.T) (clone *gittest.Repo, base, head string) {
	t.Helper()
	origin := gittest.New(t)
	base = origin.Commit("base", "app.txt", "base\n")
	clone = origin.Clone(t)
	clone.Git("notes", "--ref", "warden", "add", "-m", "a note", base)
	clone.Git("checkout", "-q", "-b", "pr")
	head = clone.Commit("the change", "app.txt", "change\n")
	clone.Git("checkout", "-q", "main")
	return clone, base, head
}

// #345: a run without secrets gets a repository of its own, not a worktree
// registered in the box's clone. What the run's git writes (a worktree of
// its own, as warden's gate makes, refs, notes, config) lands in that
// repository, and the clone's .git is the same, byte for byte, afterwards:
// Landlock keeps it read-only for such a run, and no trusted run may read
// anything the run wrote.
func TestAPrivateTreeLeavesTheSharedGitUnchanged(t *testing.T) {
	clone, _, head := box(t)
	before := snapshot(t, filepath.Join(clone.Dir, ".git"))

	tree, err := AddPrivate(t.Context(), execx.NewSystem(), clone.Dir, head, Filters{})
	if err != nil {
		t.Fatalf("AddPrivate: %v", err)
	}
	// What a gate's git does in its tree: warden's validation worktree,
	// a note, a ref, configuration.
	gitIn(t, tree.Path, "worktree", "add", "--detach", filepath.Join(t.TempDir(), "warden-wt-1"), "HEAD")
	gitIn(t, tree.Path, "notes", "--ref", "warden", "add", "-f", "-m", "the run's note", "HEAD")
	gitIn(t, tree.Path, "update-ref", "refs/heads/planted", "HEAD")
	gitIn(t, tree.Path, "config", "core.hooksPath", "/tmp")
	if err := tree.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if changed := diffSnapshots(before, snapshot(t, filepath.Join(clone.Dir, ".git"))); len(changed) > 0 {
		t.Errorf("the run changed the clone's .git: %v", changed)
	}
	if list := clone.Git("worktree", "list", "--porcelain"); strings.Count(list, "worktree ") != 1 {
		t.Errorf("the clone lists worktrees other than its own:\n%s", list)
	}
}

// The private repository holds what a gate reads: the commit checked out
// at a detached HEAD, its history and the base ref through the clone's
// objects, and the box's warden notes.
func TestAPrivateTreeHasWhatAGateReads(t *testing.T) {
	clone, base, head := box(t)

	tree, err := AddPrivate(t.Context(), execx.NewSystem(), clone.Dir, head, Filters{})
	if err != nil {
		t.Fatalf("AddPrivate: %v", err)
	}
	defer func() { _ = tree.Close(context.Background()) }()

	if got := gitIn(t, tree.Path, "rev-parse", "HEAD"); got != head {
		t.Errorf("HEAD = %s, want %s", got, head)
	}
	if out, err := exec.Command("git", "-C", tree.Path, "symbolic-ref", "-q", "HEAD").CombinedOutput(); err == nil {
		t.Errorf("HEAD is on a branch (%s), want it detached", strings.TrimSpace(string(out)))
	}
	if got := gitIn(t, tree.Path, "rev-parse", "refs/remotes/origin/main"); got != base {
		t.Errorf("origin/main = %s, want the box's %s", got, base)
	}
	// A gate that names the base by the clone's local branch, as it could
	// in a worktree of the clone.
	if local := gitIn(t, clone.Dir, "rev-parse", "refs/heads/main"); gitIn(t, tree.Path, "rev-parse", "main") != local {
		t.Errorf("main is not the clone's local main %s", local)
	}
	if got := gitIn(t, tree.Path, "merge-base", "HEAD", "origin/main"); got != base {
		t.Errorf("merge base = %s, want %s", got, base)
	}
	if got := gitIn(t, tree.Path, "notes", "--ref", "warden", "show", base); got != "a note" {
		t.Errorf("the base's warden note = %q", got)
	}
	if got := gitIn(t, tree.Path, "status", "--porcelain"); got != "" {
		t.Errorf("the tree is not clean:\n%s", got)
	}
	raw, err := os.ReadFile(filepath.Join(tree.Path, "app.txt"))
	if err != nil || string(raw) != "change\n" {
		t.Errorf("app.txt = %q, %v", raw, err)
	}
	// warden's note is a commit: the clone's identity is the run's.
	if got := gitIn(t, tree.Path, "config", "--get", "user.email"); got != cloneEmail {
		t.Errorf("user.email = %q, want the clone's", got)
	}
	if got := tree.SharedObjects; got != filepath.Join(resolve(clone.Dir), ".git", "objects") {
		t.Errorf("SharedObjects = %q", got)
	}
}

// Nothing of the clone's configuration is copied but its remote's URL,
// and that only without credentials in it: no token in a URL, no
// credential helper, no extra header.
func TestAPrivateTreeCarriesNoCredentials(t *testing.T) {
	// A made-up token, put into URLs from parts, as a box's could be.
	const secret = "ghs_secret"
	withUser := func(user *url.Userinfo, path string) string {
		return (&url.URL{Scheme: "https", User: user, Host: "github.com", Path: path}).String()
	}
	for name, c := range map[string]struct {
		url, want string
	}{
		"a token in the URL":                  {withUser(url.UserPassword("x-access-token", secret), "/o/r.git"), "https://github.com/o/r.git"},
		"a user in the URL":                   {"https://someone@github.com/o/r.git", "https://github.com/o/r.git"},
		"a plain https URL":                   {"https://github.com/o/r.git", "https://github.com/o/r.git"},
		"ssh, scp form":                       {"git@github.com:o/r.git", "git@github.com:o/r.git"},
		"a query":                             {"https://github.com/o/r.git?token=ghs_secret", ""},
		"not a URL kiln can say":              {"ext::sh -c evil", ""},
		"a transport kiln names no remote by": {"file://server/srv/repo.git", ""},
	} {
		t.Run(name, func(t *testing.T) {
			clone, _, head := box(t)
			clone.Git("remote", "set-url", "origin", c.url)
			clone.Git("config", "credential.helper", "store")
			clone.Git("config", "http.extraHeader", "Authorization: bearer ghs_secret")
			clone.Git("config", "url."+withUser(url.UserPassword("x", secret), "/")+".insteadOf", "https://github.com/")

			tree, err := AddPrivate(t.Context(), execx.NewSystem(), clone.Dir, head, Filters{})
			if err != nil {
				t.Fatalf("AddPrivate: %v", err)
			}
			defer func() { _ = tree.Close(context.Background()) }()

			raw, err := os.ReadFile(filepath.Join(tree.Path, ".git", "config"))
			if err != nil {
				t.Fatal(err)
			}
			config := string(raw)
			for _, leak := range []string{secret, "credential", "extraheader", "insteadof", "someone"} {
				if strings.Contains(strings.ToLower(config), strings.ToLower(leak)) {
					t.Errorf("the private repository's config carries %q:\n%s", leak, config)
				}
			}
			got := ""
			if strings.Contains(config, "[remote \"origin\"]") {
				got = gitIn(t, tree.Path, "config", "--get", "remote.origin.url")
			}
			if got != c.want {
				t.Errorf("remote.origin.url = %q, want %q", got, c.want)
			}
		})
	}
}

// A gc and prune in the clone while the run goes on cannot take the
// commit away: its objects are in the private repository's own verified
// store, not only behind the alternates.
func TestAPrivateTreeKeepsItsCommitThroughAPruneInTheClone(t *testing.T) {
	clone, _, head := box(t)
	tree, err := AddPrivate(t.Context(), execx.NewSystem(), clone.Dir, head, Filters{})
	if err != nil {
		t.Fatalf("AddPrivate: %v", err)
	}
	defer func() { _ = tree.Close(context.Background()) }()

	clone.Git("branch", "-D", "pr")
	clone.Git("reflog", "expire", "--expire=now", "--all")
	clone.Git("gc", "-q", "--prune=now")
	if _, err := exec.Command("git", "-C", clone.Dir, "cat-file", "-e", head).CombinedOutput(); err == nil {
		t.Fatal("fixture: the clone still holds the head after the prune")
	}

	gitIn(t, tree.Path, "cat-file", "-e", head+"^{tree}")
	if got := gitIn(t, tree.Path, "status", "--porcelain"); got != "" {
		t.Errorf("after the clone's prune the tree is not clean:\n%s", got)
	}
}

// Close removes the whole private repository, read-only directories
// included, and never follows a link out of it.
func TestClosingAPrivateTreeRemovesItWithoutFollowingLinks(t *testing.T) {
	clone, _, head := box(t)
	tree, err := AddPrivate(t.Context(), execx.NewSystem(), clone.Dir, head, Filters{})
	if err != nil {
		t.Fatalf("AddPrivate: %v", err)
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "keep.txt"), []byte("keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(tree.Path, "link")); err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(tree.Path, "modcache", "m@v1")
	if err := os.MkdirAll(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "go.mod"), []byte("module m\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	outer := filepath.Dir(tree.Path)

	if err := tree.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Lstat(outer); !os.IsNotExist(err) {
		t.Errorf("the private repository is still there: %v", err)
	}
	if raw, err := os.ReadFile(filepath.Join(outside, "keep.txt")); err != nil || string(raw) != "keep\n" {
		t.Errorf("a link's target was touched: %q, %v", raw, err)
	}
}

// A killed run leaves its private tree behind with no git entry anywhere;
// the collector removes it by age, read-only directories included, and
// never follows a link out of it.
func TestReapCollectsAKilledRunsPrivateTree(t *testing.T) {
	ownTemp(t)
	clone, _, head := box(t)
	tree, err := AddPrivate(t.Context(), execx.NewSystem(), clone.Dir, head, Filters{})
	if err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "keep.txt"), []byte("keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(tree.Path, "link")); err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(tree.Path, "modcache", "m@v1")
	if err := os.MkdirAll(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "go.mod"), []byte("module m\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	// A SIGKILL: no Close, and the kernel drops the lock.
	if err := tree.owner.Release(); err != nil {
		t.Fatal(err)
	}
	outer := filepath.Dir(tree.Path)
	old := time.Now().Add(-72 * time.Hour)
	if err := os.Chtimes(outer, old, old); err != nil {
		t.Fatal(err)
	}

	if _, err := Reap(t.Context(), execx.NewSystem(), clone.Dir, ReapAfter); err != nil {
		t.Fatalf("Reap: %v", err)
	}
	if _, err := os.Lstat(outer); !os.IsNotExist(err) {
		t.Errorf("a killed run's private tree survived: %v", err)
	}
	if raw, err := os.ReadFile(filepath.Join(outside, "keep.txt")); err != nil || string(raw) != "keep\n" {
		t.Errorf("a link's target was touched: %q, %v", raw, err)
	}
}

// A shallow clone's private tree stops a history walk at the clone's
// boundary, as a worktree of the clone does, rather than at a parent the
// clone never had.
func TestAPrivateTreeOfAShallowCloneWalksHistoryToItsBoundary(t *testing.T) {
	upstream := gittest.New(t)
	upstream.Commit("first", "app.txt", "one\n")
	upstream.Commit("second", "app.txt", "two\n")
	head := upstream.Commit("third", "app.txt", "three\n")
	dir := filepath.Join(t.TempDir(), "shallow")
	if out, err := exec.Command("git", "clone", "-q", "--depth", "2", "file://"+upstream.Dir, dir).CombinedOutput(); err != nil {
		t.Fatalf("shallow clone: %v\n%s", err, out)
	}

	tree, err := AddPrivate(t.Context(), execx.NewSystem(), dir, head, Filters{})
	if err != nil {
		t.Fatalf("AddPrivate: %v", err)
	}
	defer func() { _ = tree.Close(context.Background()) }()

	if got := gitIn(t, tree.Path, "rev-parse", "--is-shallow-repository"); got != "true" {
		t.Errorf("the private tree of a shallow clone says shallow = %s", got)
	}
	want := gitIn(t, dir, "rev-list", "HEAD")
	if got := gitIn(t, tree.Path, "rev-list", "HEAD"); got != want {
		t.Errorf("history in the private tree:\n%s\nwant the clone's:\n%s", got, want)
	}
}

// The clone's shallow file is copied only when it is a regular file of a
// bounded size whose every line is an object id (#350 review). Anything
// else fails the checkout, and a pipe there does not block it.
func TestAPrivateTreeTakesOnlyARealShallowBoundary(t *testing.T) {
	// The commit itself as the boundary: a shallow file git accepts, so
	// what refuses each one below is kiln's check, not git. The link points
	// at such a file.
	for name, c := range map[string]struct {
		plant func(path, sha string) error
		why   string
	}{
		"a link": {func(path, sha string) error {
			target := filepath.Join(t.TempDir(), "boundary")
			if err := os.WriteFile(target, []byte(sha+"\n"), 0o600); err != nil {
				return err
			}
			return os.Symlink(target, path)
		}, "too many levels of symbolic links"},
		"a pipe":      {func(path, _ string) error { return syscall.Mkfifo(path, 0o600) }, "not a regular file"},
		"a directory": {func(path, _ string) error { return os.Mkdir(path, 0o700) }, "not a regular file"},
		"too large": {func(path, sha string) error {
			return os.WriteFile(path, []byte(strings.Repeat(sha+"\n", maxShallow/(len(sha)+1)+1)), 0o600)
		}, "larger than"},
		"an id and more": {func(path, sha string) error { return os.WriteFile(path, []byte(sha+" more\n"), 0o600) }, "not an object id"},
		"not ids":        {func(path, sha string) error { return os.WriteFile(path, []byte(sha+"\nnot an id\n"), 0o600) }, "not an object id"},
	} {
		t.Run(name, func(t *testing.T) {
			repo := gittest.New(t)
			sha := repo.Commit("first", "app.txt", "one\n")
			if err := c.plant(filepath.Join(repo.Dir, ".git", "shallow"), sha); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			var tree *Tree
			go func() {
				var err error
				tree, err = AddPrivate(context.WithoutCancel(t.Context()), execx.NewSystem(), repo.Dir, sha, Filters{})
				done <- err
			}()
			select {
			case err := <-done:
				if err != nil && !strings.Contains(err.Error(), c.why) {
					t.Errorf("err = %v, want one saying %q", err, c.why)
				}
				if err == nil {
					defer func() { _ = tree.Close(context.Background()) }()
					raw, _ := os.ReadFile(filepath.Join(tree.Path, ".git", "shallow")) //nolint:gosec // the test's tree
					t.Errorf("a private tree was made from %s; its shallow file holds %q", name, raw)
				}
			case <-time.After(60 * time.Second):
				// A backstop, not a timing: a read of the pipe never returns.
				t.Fatal("the checkout is blocked on the clone's shallow file")
			}
		})
	}
}

// A clone's refs/remotes/origin/HEAD is a symbolic ref (#350 review): a
// step that asks `git symbolic-ref refs/remotes/origin/HEAD` for the
// default branch gets it in a worktree of the clone, and must in the
// private tree too. Symbolic refs are copied as symbolic refs, and only
// when what they point at is itself a copied ref.
func TestAPrivateTreeKeepsTheClonesSymbolicRefs(t *testing.T) {
	clone, _, head := box(t)
	if got := clone.Git("symbolic-ref", "refs/remotes/origin/HEAD"); got != "refs/remotes/origin/main" {
		t.Fatalf("setup: the clone's origin/HEAD is %q", got)
	}
	// Pointing outside what is copied: neither as a symbolic ref nor as an id.
	clone.Git("update-ref", "refs/kiln-test/elsewhere", head)
	clone.Git("symbolic-ref", "refs/remotes/origin/outside", "refs/kiln-test/elsewhere")
	clone.Git("symbolic-ref", "refs/remotes/origin/dangling", "refs/heads/no-such-branch")

	tree, err := AddPrivate(t.Context(), execx.NewSystem(), clone.Dir, head, Filters{})
	if err != nil {
		t.Fatalf("AddPrivate: %v", err)
	}
	defer func() { _ = tree.Close(context.Background()) }()

	out, err := exec.Command("git", "-C", tree.Path, "symbolic-ref", "refs/remotes/origin/HEAD").CombinedOutput()
	if got := strings.TrimSuffix(string(out), "\n"); err != nil || got != "refs/remotes/origin/main" {
		t.Errorf("origin/HEAD in the private tree: %q, %v; want a symbolic ref to refs/remotes/origin/main", got, err)
	}
	for _, ref := range []string{"refs/remotes/origin/outside", "refs/remotes/origin/dangling"} {
		for _, ask := range [][]string{{"rev-parse", "--verify", "-q", ref}, {"symbolic-ref", "-q", ref}} {
			if out, err := exec.Command("git", append([]string{"-C", tree.Path}, ask...)...).CombinedOutput(); err == nil {
				t.Errorf("%s was copied (%s: %s), though it points outside the copied refs", ref, ask[0], strings.TrimSpace(string(out)))
			}
		}
	}
}
