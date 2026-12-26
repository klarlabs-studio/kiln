//go:build linux

package execx

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
)

// requireLandlock skips without Landlock, except in the CI job that exists
// to prove it (KILN_TEST_LANDLOCK=1): a skipped proof there reads as
// coverage and is none.
func requireLandlock(t *testing.T) {
	t.Helper()
	if LandlockAvailable() {
		return
	}
	if os.Getenv("KILN_TEST_LANDLOCK") == "1" {
		t.Fatal("KILN_TEST_LANDLOCK=1, but this kernel has no Landlock")
	}
	t.Skip("Landlock is not available on this kernel")
}

// probe runs script confined to root and returns each line it printed.
func probe(t *testing.T, root string, writable []string, script string, args ...string) map[string]string {
	t.Helper()
	return probeIn(t, Confinement{Root: root, Writable: writable}, script, args...)
}

// probeIn is probe with the whole confinement given.
func probeIn(t *testing.T, c Confinement, script string, args ...string) map[string]string {
	t.Helper()
	t.Setenv(confineModeEnv, "required")
	res, err := NewSystem().Run(t.Context(), Cmd{
		Name: "sh", Args: append([]string{"-c", script, "probe"}, args...),
		Dir: c.Root, Confine: &c,
	})
	if err != nil {
		t.Fatalf("confined run: %v\n%s%s", err, res.Stdout, res.Stderr)
	}
	out := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(res.Stdout), "\n") {
		k, v, _ := strings.Cut(line, "=")
		out[k] = v
	}
	return out
}

// try prints name=yes when the command succeeds and name=no otherwise.
const try = `try() { n=$1; shift; if "$@" >/dev/null 2>&1; then echo "$n=yes"; else echo "$n=no"; fi; }
`

func TestAConfinedCommandCannotReadTheOperatorsFiles(t *testing.T) {
	requireLandlock(t)
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "in.txt"), []byte("ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Stands in for ~/.aws/credentials, an App key file, kiln's token file.
	secret := filepath.Join(t.TempDir(), "credentials")
	if err := os.WriteFile(secret, []byte("aws_secret_access_key=x\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	got := probe(t, root, nil, try+`
echo "confined=$KILN_CONFINED"
try inside cat in.txt
try write sh -c 'echo x > out.txt'
try devnull sh -c 'echo x > /dev/null'
try home sh -c 'echo x > "$HOME/f" && cat "$HOME/f"'
try tmp sh -c 'f=$(mktemp) && echo x > "$f"'
try secret cat "$1"
try write_outside sh -c 'echo x > "$(dirname "$1")/planted"' _ "$1"
try toolchain sh -c 'ls /usr/bin'
`, secret)

	want := map[string]string{
		"confined": ConfinedLandlock, "inside": "yes", "write": "yes", "devnull": "yes",
		"home": "yes", "tmp": "yes", "secret": "no", "write_outside": "no", "toolchain": "yes",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q (all: %v)", k, got[k], v, got)
		}
	}
}

// The operator's environment is not in the confined command's, and it must
// not be one /proc read away either: Landlock denies ptrace-class access to
// a process outside the domain, kiln included.
func TestAConfinedCommandCannotReadKilnsEnvironment(t *testing.T) {
	requireLandlock(t)
	got := probe(t, t.TempDir(), nil, try+`
try own cat /proc/self/environ
try parent cat /proc/$PPID/environ
try kiln cat /proc/"$1"/environ
`, strconv.Itoa(os.Getpid()))
	if got["own"] != "yes" || got["parent"] != "no" || got["kiln"] != "no" {
		t.Errorf("/proc access = %v; want own=yes, parent=no, kiln=no", got)
	}
}

func TestAConfinedCommandWritesTheUntrustedCacheButNotTheTrustedOne(t *testing.T) {
	requireLandlock(t)
	base := t.TempDir()
	trusted := filepath.Join(base, "go-build")
	untrusted := filepath.Join(base, "go-build-untrusted")
	if err := os.MkdirAll(trusted, 0o700); err != nil {
		t.Fatal(err)
	}
	got := probe(t, t.TempDir(), []string{untrusted}, try+`
try untrusted sh -c 'echo x > "$1/entry"' _ "$1"
try trusted sh -c 'echo x > "$2/entry"' _ "$2"
`, untrusted, trusted)
	if got["untrusted"] != "yes" || got["trusted"] != "no" {
		t.Errorf("cache writes = %v; want untrusted=yes, trusted=no (#142)", got)
	}
}

// A fork's gate in a linked worktree can use git, but cannot plant a hook or
// config in the clone the next trusted run uses (#141).
func TestAConfinedCommandReadsButCannotPlantInTheBoxClone(t *testing.T) {
	requireLandlock(t)
	clone := t.TempDir()
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git(clone, "init", "-q")
	gittest.Quiet(t, clone)
	if err := os.WriteFile(filepath.Join(clone, "a.txt"), []byte("a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(clone, "add", "a.txt")
	git(clone, "commit", "-qm", "a")
	wt := filepath.Join(t.TempDir(), "wt")
	git(clone, "worktree", "add", "-q", "--detach", wt, "HEAD")
	// The directories kiln's checkout learns, before anything runs there.
	dirs, err := exec.Command("git", "-C", wt, "rev-parse", "--path-format=absolute", "--git-common-dir", "--git-dir").Output()
	if err != nil {
		t.Fatal(err)
	}
	common, private, _ := strings.Cut(strings.TrimSpace(string(dirs)), "\n")

	got := probeIn(t, Confinement{Root: wt, GitCommon: common, GitPrivate: private}, try+`
try revparse git rev-parse HEAD
try status git status --porcelain
try hook sh -c 'echo "#!/bin/sh" > "$1/.git/hooks/pre-push"' _ "$1"
try config sh -c 'echo "[core]" >> "$1/.git/config"' _ "$1"
`, clone)
	if got["revparse"] != "yes" || got["status"] != "yes" {
		t.Errorf("git in the worktree failed: %v", got)
	}
	if got["hook"] != "no" || got["config"] != "no" {
		t.Errorf("a confined command wrote the box clone's .git: %v", got)
	}
}

// A confinement that broke the toolchain would be switched off by the first
// operator it bit. A Go gate builds with its GOROOT read-only, its cache in
// the untrusted directory and its module cache in the scratch.
func TestAConfinedGoBuildWorks(t *testing.T) {
	requireLandlock(t)
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go on PATH")
	}
	root := t.TempDir()
	for name, body := range map[string]string{
		"go.mod":  "module example.com/m\n\ngo 1.21\n",
		"main.go": "package main\n\nfunc main() { println(\"built\") }\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cache := filepath.Join(t.TempDir(), "go-build-untrusted")
	t.Setenv("GOCACHE", cache)
	t.Setenv("GOTOOLCHAIN", "local")
	got := probe(t, root, []string{cache}, try+`
try build go build -o app .
try run ./app
`)
	if got["build"] != "yes" || got["run"] != "yes" {
		t.Errorf("go under confinement = %v", got)
	}
}
