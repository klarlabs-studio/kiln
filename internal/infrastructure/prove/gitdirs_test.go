package prove

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// treeKinds are the two checkouts a confined run's gate can get: a worktree
// registered in the clone, and a repository of its own (#345).
var treeKinds = map[string]func(isolation.Policy) bool{
	"a registered tree": func(isolation.Policy) bool { return false },
	"a private tree":    func(p isolation.Policy) bool { return p.Confined() },
}

// useTreeKind makes privateTree answer as kind does, for the test.
func useTreeKind(t *testing.T, kind func(isolation.Policy) bool) {
	t.Helper()
	was := privateTree
	privateTree = kind
	t.Cleanup(func() { privateTree = was })
}

// pointDotGitAt is a setup that replaces the tree's .git with a file naming
// target as the worktree's git directory, and target's commondir as ".".
func pointDotGitAt(target string) string {
	return "rm -rf .git && printf 'gitdir: %s\\n' '" + target + "' > .git"
}

// strangeGitDir is a directory that looks like a worktree's git directory
// to anything reading the .git file that names it: the stand-in for a
// directory the run must not be granted.
func strangeGitDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "commondir"), []byte(".\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// #350 review: the worktree is the run's to write, its .git with it. What
// the gate is granted of git's directories is what the checkout found
// before anything ran, whatever setup made of .git afterwards: the clone's
// common directory read and the tree's own corner of it written for a
// registered tree, nothing for a private one.
func TestAConfinedRunsGitGrantsComeFromItsCheckoutNotItsDotGit(t *testing.T) {
	for name, kind := range treeKinds {
		t.Run(name, func(t *testing.T) {
			useTreeKind(t, kind)
			repo := gittest.New(t)
			sha := repo.Commit("first", "a.txt", "x\n")
			common := strings.TrimSpace(repo.Git("rev-parse", "--path-format=absolute", "--git-common-dir"))
			elsewhere := strangeGitDir(t)

			var confine *execx.Confinement
			fake := execx.NewFake()
			system := func(c execx.Cmd) (execx.Result, error) { return execx.NewSystem().Run(t.Context(), c) }
			fake.On("git", execx.Response{Fn: system})
			fake.On("sh", execx.Response{Fn: system})
			fake.On("warden run pre-push", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
				confine = c.Confine
				return execx.Result{}, nil
			}})

			if err := NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
				RepoDir: repo.Dir, SHA: sha, Policy: untrusted, Setup: pointDotGitAt(elsewhere),
			}); err != nil {
				t.Fatalf("Prove: %v", err)
			}

			if confine == nil {
				t.Fatal("the gate ran unconfined, or not at all")
			}
			if confine.GitCommon == elsewhere || confine.GitPrivate == elsewhere {
				t.Errorf("the gate was granted %s, which only the setup's .git names: %+v", elsewhere, confine)
			}
			if kind(untrusted) {
				if confine.GitCommon != "" || confine.GitPrivate != "" {
					t.Errorf("a private tree's gate was granted git directories %q, %q", confine.GitCommon, confine.GitPrivate)
				}
				return
			}
			if confine.GitCommon != common || filepath.Dir(confine.GitPrivate) != filepath.Join(common, "worktrees") {
				t.Errorf("granted %q and %q, want the clone's %s and the tree's own corner of it",
					confine.GitCommon, confine.GitPrivate, common)
			}
		})
	}
}

// A pipe where the tree's .git was blocks nothing kiln does after the
// setup: the gate runs, and the tree is removed.
func TestAPipeAsTheTreesDotGitBlocksNothing(t *testing.T) {
	if _, err := exec.LookPath("mkfifo"); err != nil {
		t.Skip("no mkfifo")
	}
	for name, kind := range treeKinds {
		t.Run(name, func(t *testing.T) {
			useTreeKind(t, kind)
			repo := gittest.New(t)
			sha := repo.Commit("first", "a.txt", "x\n")
			fake := execx.NewFake()
			system := func(c execx.Cmd) (execx.Result, error) { return execx.NewSystem().Run(t.Context(), c) }
			fake.On("git", execx.Response{Fn: system})
			fake.On("sh", execx.Response{Fn: system})
			fake.On("warden", execx.Response{})

			done := make(chan error, 1)
			go func() {
				done <- NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
					RepoDir: repo.Dir, SHA: sha, Policy: untrusted, Setup: "rm -rf .git && mkfifo .git",
				})
			}()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("Prove: %v", err)
				}
			case <-time.After(60 * time.Second):
				// A backstop, not a timing: a read of the pipe never returns.
				t.Fatalf("Prove is blocked on the pipe:\n%s", fake.Transcript())
			}
			if !fake.Ran("warden") {
				t.Error("the gate never ran")
			}
		})
	}
}
