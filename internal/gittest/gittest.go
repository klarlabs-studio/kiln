// Package gittest builds throwaway git repositories for tests.
//
// Several packages need a real repository rather than a fake: worktree checks
// out commits, watch fetches refs, and the resolver peels annotated tags.
// Faking git well enough to test those would mean reimplementing git, so the
// tests use the real thing against a temp directory instead.
package gittest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Repo is a temporary git repository.
type Repo struct {
	// Dir is the working tree root.
	Dir string
	t   *testing.T
}

// New creates an initialised repository with a `main` branch and no commits.
// It is configured with a local identity and with signing off, so it works on
// a developer machine whose global config would otherwise interfere.
func New(t *testing.T) *Repo {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}

	dir := t.TempDir()
	r := &Repo{Dir: dir, t: t}
	r.Git("init", "-q", "-b", "main")
	r.identify()
	r.Git("config", "commit.gpgsign", "false")
	r.Git("config", "tag.gpgsign", "false")
	r.quiet()
	return r
}

// quiet turns off the git that runs in the background after a commit or a
// fetch (maintenance, and gc on an older git). Detached, it goes on writing
// into .git after the test, and the TempDir cleanup fails with "directory
// not empty". Set in the repository's own config, so it holds for git run
// by the code under test too, whatever the caller's global config says.
func (r *Repo) quiet() { Quiet(r.t, r.Dir) }

// Quiet is quiet for a repository a test made itself, a bare one that
// receives pushes included (receive.autogc).
func Quiet(t *testing.T, dir string) {
	t.Helper()
	for _, kv := range [][2]string{{"maintenance.auto", "false"}, {"gc.auto", "0"}, {"receive.autogc", "false"}} {
		cmd := exec.Command("git", "-C", dir, "config", kv[0], kv[1])
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git config %s: %v\n%s", kv[0], err, out)
		}
	}
}

// Git runs a git command in the repository and fails the test on error.
func (r *Repo) Git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = r.Dir
	// A hermetic environment: the developer's global config, credential helper
	// and hooks must not leak into a test repository.
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// Write creates or replaces a file, creating parent directories.
func (r *Repo) Write(rel, content string) {
	r.t.Helper()
	path := filepath.Join(r.Dir, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

// Commit writes a file, stages everything and commits, returning the new SHA.
func (r *Repo) Commit(message, file, content string) string {
	r.t.Helper()
	r.Write(file, content)
	r.Git("add", "-A")
	r.Git("commit", "-q", "-m", message)
	return r.Head()
}

// Head is the current commit id.
func (r *Repo) Head() string { return r.Git("rev-parse", "HEAD") }

// Tag creates an annotated tag at HEAD. Annotated rather than lightweight on
// purpose: an annotated tag has its own object id, which is the case that
// catches a resolver that forgets to peel.
func (r *Repo) Tag(name string) { r.Git("tag", "-a", name, "-m", name) }

// Clone makes a second repository with this one as `origin`, for exercising
// fetch-based discovery.
func (r *Repo) Clone(t *testing.T) *Repo {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command("git", "clone", "-q", r.Dir, dir)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git clone: %v\n%s", err, out)
	}
	c := &Repo{Dir: dir, t: t}
	c.identify()
	c.quiet()
	return c
}

// identify gives the repository the one fixed committer identity every
// test repository commits as: no person's.
func (r *Repo) identify() {
	r.t.Helper()
	r.Git("config", "user.email", "kiln@test.local")
	r.Git("config", "user.name", "Kiln Test")
}

// Substitute overwrites the loose object file of id with the loose file of
// from, as an untrusted run that can write .git/objects would (#241): git
// does not check an object's hash when it reads it, so a plain git then
// reads from's content under id. Both must be loose objects.
func (r *Repo) Substitute(id, from string) {
	r.t.Helper()
	path := func(id string) string { return filepath.Join(r.Dir, ".git", "objects", id[:2], id[2:]) }
	raw, err := os.ReadFile(path(from))
	if err != nil {
		r.t.Fatal(err)
	}
	if err := os.Chmod(path(id), 0o600); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(path(id), raw, 0o600); err != nil {
		r.t.Fatal(err)
	}
}
