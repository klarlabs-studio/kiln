package remoteref

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// failing runs git, except a command whose arguments include step, which
// fails as a git that could not do it would.
type failing struct {
	execx.Runner
	step string
}

func (f failing) Run(ctx context.Context, c execx.Cmd) (execx.Result, error) {
	for _, a := range c.Args {
		if a == f.step {
			return execx.Result{}, &execx.ExitError{Cmd: c.String(), Code: 128, Stderr: "fatal: " + f.step + " failed"}
		}
	}
	return f.Runner.Run(ctx, c)
}

// behind is an upstream with a commit its box's clone does not hold yet.
func behind(t *testing.T) (upstream, box *gittest.Repo, later string) {
	t.Helper()
	upstream = gittest.New(t)
	upstream.Commit("first", "app.txt", "one\n")
	box = upstream.Clone(t)
	later = upstream.Commit("later", "app.txt", "two\n")
	return upstream, box, later
}

// Every step that fails fails the fetch, saying which, and leaves nothing in
// the clone: what was not indexed from its bytes never arrives.
func TestAFetchStepThatFailsFailsTheFetch(t *testing.T) {
	for _, step := range []string{"init", "fetch", "index-pack"} {
		t.Run(step, func(t *testing.T) {
			upstream, box, later := behind(t)
			was := local
			t.Cleanup(func() { local = was })
			local = failing{execx.NewSystem(), step}
			r := Remote{Name: "origin", URL: upstream.Dir, Runner: failing{execx.NewSystem(), step}}
			err := r.Fetch(t.Context(), box.Dir, "origin", "refs/heads/main")
			if err == nil || !strings.Contains(err.Error(), step) {
				t.Fatalf("Fetch = %v, want an error naming %s", err, step)
			}
			if out, err := exec.Command("git", "-C", box.Dir, "cat-file", "-t", later).CombinedOutput(); err == nil {
				t.Errorf("the tip arrived anyway (%s)", out)
			}
			packs, _ := filepath.Glob(filepath.Join(box.Dir, ".git", "objects", "pack", "pack-kiln-fetched-*"))
			if len(packs) != 0 {
				t.Errorf("a failed fetch left packs in the clone: %v", packs)
			}
		})
	}
	t.Run("a ref the remote does not have", func(t *testing.T) {
		upstream, box, _ := behind(t)
		r := Remote{Name: "origin", URL: upstream.Dir, Runner: execx.NewSystem()}
		if err := r.Fetch(t.Context(), box.Dir, "origin", "refs/heads/nosuch"); err == nil {
			t.Error("a ref the remote does not have: no error")
		}
	})
}

// A remote that cannot be asked is refused before anything runs.
func TestFetchRefusesAnUnusableRemote(t *testing.T) {
	_, box, _ := behind(t)
	for name, r := range map[string]Remote{
		"pinning failed":   {Name: "origin", Err: errors.New("no URL")},
		"no URL":           {Name: "origin", Runner: execx.NewSystem()},
		"no runner":        {Name: "origin", URL: "/srv/repo"},
		"an option as URL": {Name: "origin", URL: "--upload-pack=x", Runner: execx.NewSystem()},
	} {
		if err := r.Fetch(t.Context(), box.Dir, "origin", "refs/heads/main"); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// The clone's object directory is found from its files: a plain clone, a
// worktree (a .git file naming its directory, whose commondir names the
// clone's), a relative gitdir. Anything else is refused.
func TestTheClonesObjectsAreFoundFromItsFiles(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")
	want, err := filepath.EvalSymlinks(filepath.Join(repo.Dir, ".git", "objects"))
	if err != nil {
		t.Fatal(err)
	}
	same := func(t *testing.T, dir string) {
		t.Helper()
		got, err := cloneObjects(dir)
		if err != nil {
			t.Fatal(err)
		}
		if real, _ := filepath.EvalSymlinks(got); real != want {
			t.Errorf("cloneObjects(%s) = %s, want %s", dir, got, want)
		}
	}
	same(t, repo.Dir)

	wt := filepath.Join(t.TempDir(), "wt")
	repo.Git("worktree", "add", "-q", "--detach", wt)
	same(t, wt)

	rel := filepath.Join(t.TempDir(), "rel")
	if err := os.MkdirAll(rel, 0o700); err != nil {
		t.Fatal(err)
	}
	target, err := filepath.Rel(rel, filepath.Join(repo.Dir, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rel, ".git"), []byte("gitdir: "+target+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	same(t, rel)

	for name, setup := range map[string]func(dir string) error{
		"no .git":      func(string) error { return nil },
		"not a gitdir": func(dir string) error { return os.WriteFile(filepath.Join(dir, ".git"), []byte("hello\n"), 0o600) },
		"no objects":   func(dir string) error { return os.MkdirAll(filepath.Join(dir, ".git"), 0o700) },
		"a gitdir nowhere": func(dir string) error {
			return os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: /nonexistent/x\n"), 0o600)
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := setup(dir); err != nil {
				t.Fatal(err)
			}
			if got, err := cloneObjects(dir); err == nil {
				t.Errorf("cloneObjects = %s, want an error", got)
			}
			// And Fetch says so, before it asks the remote anything.
			r := Remote{Name: "origin", URL: "/nonexistent", Runner: execx.NewSystem()}
			if err := r.Fetch(t.Context(), dir, "origin", "refs/heads/main"); err == nil {
				t.Error("Fetch into a directory with no clone: no error")
			}
		})
	}
}

// When the scratch directory and the clone are on different file systems
// the rename fails with EXDEV, and the pack and its index are copied in.
func TestFetchCopiesAcrossFileSystems(t *testing.T) {
	upstream, box, later := behind(t)
	was := rename
	t.Cleanup(func() { rename = was })
	clone, _ := filepath.EvalSymlinks(box.Dir)
	copied := 0
	rename = func(from, to string) error {
		if real, _ := filepath.EvalSymlinks(filepath.Dir(to)); strings.HasPrefix(real, clone) && strings.Contains(to, "pack-kiln-fetched") &&
			!strings.Contains(to, ".tmp-") {
			copied++
			return &os.LinkError{Op: "rename", Old: from, New: to, Err: syscall.EXDEV}
		}
		return was(from, to)
	}
	r := Remote{Name: "origin", URL: upstream.Dir, Runner: execx.NewSystem()}
	if err := r.Fetch(t.Context(), box.Dir, "origin", "refs/heads/main"); err != nil {
		t.Fatal(err)
	}
	if copied < 2 {
		t.Errorf("%d moves fell back to a copy, want the pack and its index", copied)
	}
	if typ := box.Git("cat-file", "-t", later); typ != "commit" {
		t.Errorf("the tip did not arrive by copy: %q", typ)
	}
}

// A copy that cannot be made says so and leaves no temporary file.
func TestCopyIntoFailuresLeaveNothing(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(t.TempDir(), "src")
	if err := os.WriteFile(src, []byte("bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := copyInto(filepath.Join(dir, "missing"), filepath.Join(dir, "to")); err == nil {
		t.Error("no source: no error")
	}
	if err := copyInto(src, filepath.Join(dir, "nodir", "to")); err == nil {
		t.Error("no destination directory: no error")
	}
	// A directory where the destination should be: the final rename fails.
	blocked := filepath.Join(dir, "blocked")
	if err := os.MkdirAll(filepath.Join(blocked, "inside"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := copyInto(src, blocked); err == nil {
		t.Error("a directory in the way: no error")
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Errorf("a failed copy left %s behind", e.Name())
		}
	}
	// moveFile falls back to the copy and reports its failure.
	was := rename
	t.Cleanup(func() { rename = was })
	rename = func(from, to string) error { return syscall.EXDEV }
	if err := moveFile(filepath.Join(dir, "missing"), filepath.Join(dir, "to")); err == nil {
		t.Error("moveFile: a failed copy reported no error")
	}
}

func TestTheSmallReadersSayWhatTheyMean(t *testing.T) {
	for url, want := range map[string]string{
		"https://github.com/o/r.git": "https", "/srv/r": "file", "./r": "file",
		"git@github.com:o/r.git": "ssh", "relative/path": "file",
	} {
		if got := scheme(url); got != want {
			t.Errorf("scheme(%q) = %q, want %q", url, got, want)
		}
	}
	for _, c := range []struct {
		name     string
		patterns []string
		want     bool
	}{
		{"refs/pull/7/head", []string{"refs/pull/*/head"}, true},
		{"refs/pull/7/merge", []string{"refs/pull/*/head"}, false},
		{"refs/tags/v1", []string{"refs/tags/*"}, true},
		{"refs/heads/main", []string{"refs/tags/*", "refs/heads/main"}, true},
		{"refs/heads/x/refs/heads/main", []string{"refs/heads/main"}, false},
	} {
		if got := matches(c.name, c.patterns); got != c.want {
			t.Errorf("matches(%q, %q) = %v, want %v", c.name, c.patterns, got, c.want)
		}
	}
	for id, want := range map[string]bool{
		strings.Repeat("a", 40): true, strings.Repeat("b", 64): true,
		strings.Repeat("a", 39): false, strings.Repeat("A", 40): false, strings.Repeat("g", 40): false,
	} {
		if got := isObjectID(id); got != want {
			t.Errorf("isObjectID(%q) = %v, want %v", id, got, want)
		}
	}
	r := Remote{Name: "origin", URL: "/srv/r", Runner: execx.NewSystem()}
	for _, bad := range []string{"", "refs/heads/*"} {
		if _, _, err := r.Tip(t.Context(), "origin", bad); err == nil {
			t.Errorf("Tip(%q): no error", bad)
		}
	}
	if _, _, err := (Remote{Name: "origin"}).Tip(t.Context(), "origin", "refs/heads/main"); err == nil {
		t.Error("Tip with no pinned URL: no error")
	}
}

// recording runs git and remembers each command's first verb.
type recording struct {
	execx.Runner
	verbs *[]string
}

func (r recording) Run(ctx context.Context, c execx.Cmd) (execx.Result, error) {
	for _, a := range c.Args {
		if !strings.HasPrefix(a, "-") && !strings.Contains(a, "=") {
			*r.verbs = append(*r.verbs, a)
			break
		}
	}
	return r.Runner.Run(ctx, c)
}

// Only the fetch itself goes through the remote's runner, which may hold its
// token; init and index-pack touch nothing remote and run on kiln's own
// (review of #275).
func TestOnlyTheFetchRunsOnTheRemotesRunner(t *testing.T) {
	upstream, box, _ := behind(t)
	var verbs []string
	r := Remote{Name: "origin", URL: upstream.Dir, Runner: recording{execx.NewSystem(), &verbs}}
	if err := r.Fetch(t.Context(), box.Dir, "origin", "refs/heads/main"); err != nil {
		t.Fatal(err)
	}
	if len(verbs) != 1 || verbs[0] != "fetch" {
		t.Errorf("the remote's runner ran %q, want only the fetch", verbs)
	}
}

// The fetch leaves no maintenance or gc behind it: either would run
// detached, after the trusted run's process sweep (review of #275).
func TestFetchStartsNoMaintenance(t *testing.T) {
	upstream, box, _ := behind(t)
	trace := filepath.Join(t.TempDir(), "trace")
	r := Remote{Name: "origin", URL: upstream.Dir, Runner: tracing{execx.NewSystem(), trace}}
	if err := r.Fetch(t.Context(), box.Dir, "origin", "refs/heads/main"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(trace)
	if err != nil {
		t.Fatalf("no trace: %v", err)
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		if strings.Contains(line, "run_command") && (strings.Contains(line, " maintenance ") || strings.Contains(line, " gc ")) {
			t.Errorf("the fetch started housekeeping: %s", line)
		}
	}
}
