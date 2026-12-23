package prove

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// gitDirSnapshot is every file under a .git: mode and content hash.
func gitDirSnapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	if err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		entry := info.Mode().String()
		if info.Mode().IsRegular() {
			raw, err := os.ReadFile(path) //nolint:gosec // the test's own repository
			if err != nil {
				return err
			}
			sum := sha256.Sum256(raw)
			entry += hex.EncodeToString(sum[:])
		}
		out[path] = entry
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// forcePrivate makes privateTree give every confined policy a private
// repository, on any platform, for the test.
func forcePrivate(t *testing.T) {
	t.Helper()
	was := privateTree
	privateTree = func(p isolation.Policy) bool { return p.Confined() }
	t.Cleanup(func() { privateTree = was })
}

// #345: a confined run's gate gets a repository of its own. Its git makes a
// worktree there, as warden's gate does, and writes a note; the clone's
// .git is unchanged afterwards, and the confinement grants the clone's
// object store, which the private repository reads, read only.
func TestAConfinedRunsGateGetsARepositoryOfItsOwn(t *testing.T) {
	forcePrivate(t)
	origin := gittest.New(t)
	origin.Commit("base", "a.txt", "base\n")
	clone := origin.Clone(t)
	head := clone.Commit("a fork's change", "a.txt", "change\n")
	before := gitDirSnapshot(t, filepath.Join(clone.Dir, ".git"))

	var confine *execx.Confinement
	gateGit := func(dir string, args ...string) error {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
			"GIT_AUTHOR_NAME=Kiln Test", "GIT_AUTHOR_EMAIL=kiln@test.local",
			"GIT_COMMITTER_NAME=Kiln Test", "GIT_COMMITTER_EMAIL=kiln@test.local")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("the gate's git %v: %v\n%s", args, err, out)
			return err
		}
		return nil
	}
	fake := execx.NewFake()
	fake.On("warden run pre-push", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
		confine = c.Confine
		if err := gateGit(c.Dir, "worktree", "add", "--detach", filepath.Join(t.TempDir(), "warden-wt-1"), "HEAD"); err != nil {
			return execx.Result{}, err
		}
		return execx.Result{}, gateGit(c.Dir, "notes", "--ref", "warden", "add", "-f", "-m", "untrusted", "HEAD")
	}})
	fake.On("git", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
		return execx.NewSystem().Run(t.Context(), c)
	}})

	if err := NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: clone.Dir, SHA: head, Policy: untrusted,
	}); err != nil {
		t.Fatalf("Prove: %v", err)
	}

	after := gitDirSnapshot(t, filepath.Join(clone.Dir, ".git"))
	for path, entry := range after {
		if before[path] != entry {
			t.Errorf("the run changed the clone's %s", path)
		}
	}
	for path := range before {
		if _, ok := after[path]; !ok {
			t.Errorf("the run removed the clone's %s", path)
		}
	}
	objects, _ := filepath.EvalSymlinks(filepath.Join(clone.Dir, ".git", "objects"))
	if confine == nil || !slices.Contains(confine.Readable, objects) || slices.Contains(confine.Writable, objects) {
		t.Errorf("confinement %+v: want the clone's objects (%s) readable, never writable", confine, objects)
	}
}

// A trusted run keeps the worktree registered in the clone: it is not
// confined, and its gate publishes the note warden writes there.
func TestATrustedRunKeepsTheRegisteredWorktree(t *testing.T) {
	forcePrivate(t)
	repo := gittest.New(t)
	sha := repo.Commit("first", "a.txt", "x\n")

	gitFile := ""
	fake := execx.NewFake()
	fake.On("warden run pre-push", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
		raw, err := os.ReadFile(filepath.Join(c.Dir, ".git"))
		gitFile = string(raw)
		return execx.Result{}, err
	}})
	fake.On("git", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
		return execx.NewSystem().Run(t.Context(), c)
	}})

	if err := NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: repo.Dir, SHA: sha, Policy: trusted,
	}); err != nil {
		t.Fatalf("Prove: %v", err)
	}
	if gitFile == "" {
		t.Error("a trusted run's tree has no .git file: want the worktree registered in the clone")
	}
}

// Only a confined run on Linux gets one: there Landlock keeps the clone's
// .git read-only (#345). macOS keeps its path until ADR 0020 says.
func TestPrivateTreesAreForConfinedRunsOnLinux(t *testing.T) {
	if got := privateTree(trusted); got {
		t.Error("a trusted run gets a private tree")
	}
	if got, want := privateTree(untrusted), isLinux(); got != want {
		t.Errorf("a confined run: private tree %v, want %v on this platform", got, want)
	}
}

func isLinux() bool { return runtime.GOOS == "linux" }

// #350 review: the run can write its private repository's .git: its config
// (core.fsmonitor, core.hooksPath) and its hooks. Any git kiln ran there
// outside the confinement after the checkout would run the run's code with
// the box's rights. So once the checkout is done, everything Prove runs
// with a directory inside the tree is confined: setup, the gate, nox.
func TestNothingRunsUnconfinedInAPrivateTreeAfterItsCheckout(t *testing.T) {
	forcePrivate(t)
	repo := gittest.New(t)
	sha := repo.Commit("first", "a.txt", "x\n")
	fake := execx.NewFake()
	fake.On("git", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
		return execx.NewSystem().Run(t.Context(), c)
	}})

	if err := NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: repo.Dir, SHA: sha, Policy: untrusted, Setup: "true", Nox: true,
	}); err != nil {
		t.Fatalf("Prove: %v", err)
	}

	tree, checkedOut := "", false
	for _, c := range fake.Calls() {
		if c.Name == "sh" && slices.Equal(c.Args, []string{"-c", "true"}) {
			// The setup: the first of the run's own code. The checkout is
			// done, and the tree is the setup's directory.
			tree, checkedOut = c.Dir, true
		}
		if !checkedOut || !strings.HasPrefix(c.Dir, tree) {
			continue
		}
		if c.Confine == nil {
			t.Errorf("after the checkout, %s ran unconfined in the private tree", c.String())
		}
	}
	if !checkedOut {
		t.Fatal("the setup never ran: the test proves nothing")
	}
	for _, name := range []string{"sh", "warden", "nox"} {
		if !fake.Ran(name) {
			t.Errorf("%s never ran: the test proves nothing about it", name)
		}
	}
}

// A same-repository pull request: confined, and its note is expected.
var sameRepository = isolation.For(isolation.EventPullRequest, false)

// The note a gate wrote in its own repository leaves it as bytes, read by a
// confined git, and nothing else does (#350 review). A failing gate hands
// nothing over, and neither does a note larger than ports.MaxGateNote.
func TestAGatesNoteLeavesItsOwnRepositoryAsBytesReadInsideTheConfinement(t *testing.T) {
	for name, c := range map[string]struct {
		note     string // what the gate writes; "" for nothing
		gateExit int
		held     bool
		refused  string
	}{
		"a passing gate's note": {note: "signed: this run's note", held: true},
		"no note":               {},
		"a failing gate's note": {note: "signed: this run's note", gateExit: 1},
		"a note too large":      {note: strings.Repeat("x", ports.MaxGateNote+1), refused: "larger than"},
	} {
		t.Run(name, func(t *testing.T) {
			forcePrivate(t)
			repo := gittest.New(t)
			sha := repo.Commit("first", "a.txt", "x\n")
			fake := execx.NewFake()
			system := func(cmd execx.Cmd) (execx.Result, error) { return execx.NewSystem().Run(t.Context(), cmd) }
			fake.On("git", execx.Response{Fn: system})
			fake.On("warden", execx.Response{Fn: func(cmd execx.Cmd) (execx.Result, error) {
				if len(cmd.Args) < 2 || cmd.Args[1] != "pre-push" {
					return execx.Result{}, nil // the probe for --timings-json
				}
				if c.note != "" {
					note := exec.Command("git", "-c", "user.name=warden", "-c", "user.email=kiln@test.local",
						"notes", "--ref=warden", "add", "-f", "-F", "-", "HEAD")
					note.Dir, note.Stdin = cmd.Dir, strings.NewReader(c.note)
					if out, err := note.CombinedOutput(); err != nil {
						t.Fatalf("the gate's note: %v\n%s", err, out)
					}
				}
				return execx.Result{ExitCode: c.gateExit}, gateExit(c.gateExit)
			}})
			var handed ports.GateNote

			_ = NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
				RepoDir: repo.Dir, SHA: sha, Policy: sameRepository, Note: &handed,
			})

			if handed.Held != c.held {
				t.Errorf("held = %v, want %v", handed.Held, c.held)
			}
			if c.held && string(handed.Blob) != c.note+"\n" {
				t.Errorf("handed over %q, want the gate's note", handed.Blob)
			}
			if c.refused == "" && handed.Err != nil || c.refused != "" && (handed.Err == nil || !strings.Contains(handed.Err.Error(), c.refused)) {
				t.Errorf("err = %v, want one saying %q", handed.Err, c.refused)
			}
			for _, cmd := range fake.Calls() {
				if cmd.Name == "git" && slices.Contains(cmd.Args, "cat-file") && cmd.Confine == nil {
					t.Errorf("%s read the gate's repository unconfined", cmd.String())
				}
			}
		})
	}
}

// gateExit is the error a fake gate exiting code returns, as a real one would.
func gateExit(code int) error {
	if code == 0 {
		return nil
	}
	return exec.Command("sh", "-c", "exit "+strconv.Itoa(code)).Run()
}
