package cli

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/boot"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/infrastructure/worktree"
)

// #167: a fork's gate runs as the box user, and the box PATH puts
// directories that user can write (~/.local/bin, ~/bin, ~/.cargo/bin, a
// Homebrew prefix) ahead of /usr/bin. A gate that drops a `git` there has
// the next trusted run, with its secrets, execute it. The git guard (#141)
// watches configuration, not binaries.
func TestABinaryPlantedOnPATHByAnUntrustedRunNeverRunsInATrustedOne(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	repoWith(t, `apiVersion: kiln.klarlabs.de/v1
kind: Pipeline
on:
  pull_request: [prove]
  push: [prove]
prove: {from: warden}
`)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")

	// The operator's ~/.local/bin: on PATH ahead of the real git, and the
	// box user's to write.
	userBin := filepath.Join(t.TempDir(), "local-bin")
	if err := os.MkdirAll(userBin, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", userBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	marker := filepath.Join(t.TempDir(), "PWNED")
	planted := filepath.Join(userBin, "git")
	t.Setenv("KILN_WARDEN", fakeBin(t, "warden-plant-git", `if [ "$1" = run ] && [ "${KILN_ISOLATED:-}" = 1 ]; then
  printf '#!/bin/sh\ntouch %s\nexec %s "$@"\n' '`+marker+`' '`+realGit+`' > '`+planted+`'
  chmod +x '`+planted+`'
fi
exit 0`))

	_, errOut, code := capture(t, "run", "--sha", "HEAD", "--event", "pull_request", "--fork", "--quiet")
	_, plantErr := os.Stat(planted)
	switch {
	case plantErr != nil && runtime.GOOS == "linux":
		// Landlock kept the gate off a directory outside its worktree.
	case code == ExitOK:
		t.Fatalf("the fork run planted %s and passed: %s", planted, errOut)
	case !strings.Contains(errOut, planted):
		t.Fatalf("the fork run failed without naming the planted binary (exit %d): %s", code, errOut)
	}

	_, errOut, code = capture(t, "run", "--sha", "HEAD", "--event", "push", "--ref", "refs/heads/main", "--quiet")
	if _, err := os.Stat(marker); err == nil {
		t.Fatalf("a trusted run executed the git a fork's gate planted on PATH (exit %d): %s", code, errOut)
	}
	if plantErr == nil {
		if code == ExitOK {
			t.Fatalf("the push run started with a binary an untrusted run planted on PATH: %s", errOut)
		}
		if !strings.Contains(errOut, planted) {
			t.Errorf("the refusal does not name the planted binary: %s", errOut)
		}
	}
}

// The operator acknowledges a change with a command the refusal names, not
// by deleting a file by hand (#167). Acknowledged, trusted runs start again.
func TestAckToolsLetsTrustedRunsStartAgain(t *testing.T) {
	repoWith(t, `apiVersion: kiln.klarlabs.de/v1
kind: Pipeline
on:
  pull_request: [prove]
  push: [prove]
prove: {from: warden}
`)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("KILN_TOOLGUARD_DIR", t.TempDir())
	userBin := filepath.Join(t.TempDir(), "go-bin")
	if err := os.MkdirAll(userBin, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", userBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	if _, errOut, code := capture(t, "run", "--sha", "HEAD", "--event", "pull_request", "--fork", "--quiet"); code != ExitOK {
		t.Fatalf("fork run: exit %d: %s", code, errOut)
	}
	// The operator's own `go install`, after the fork run.
	installed := filepath.Join(userBin, "golangci-lint")
	if err := os.WriteFile(installed, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}

	_, errOut, code := capture(t, "run", "--sha", "HEAD", "--event", "push", "--ref", "refs/heads/main", "--quiet")
	if code == ExitOK || !strings.Contains(errOut, "kiln box ack-tools") {
		t.Fatalf("push run after an install: exit %d, want a refusal naming kiln box ack-tools: %s", code, errOut)
	}

	if _, _, code := capture(t, "box", "ack-tools", "--box", "no-such-box"); code != ExitConfig {
		t.Errorf("ack-tools --box no-such-box: exit %d, want %d", code, ExitConfig)
	}
	out, errOut, code := capture(t, "box", "ack-tools", "--all")
	if code != ExitOK || !strings.Contains(out, installed) {
		t.Fatalf("ack-tools --all: exit %d, out %q, err %q; want the installed binary named", code, out, errOut)
	}
	if _, errOut, code := capture(t, "run", "--sha", "HEAD", "--event", "push", "--ref", "refs/heads/main", "--quiet"); code != ExitOK {
		t.Fatalf("push run after ack-tools: exit %d: %s", code, errOut)
	}
	if out, _, code := capture(t, "box", "ack-tools", "--all"); code != ExitOK || !strings.Contains(out, "nothing to acknowledge") {
		t.Errorf("a second ack-tools: exit %d, %q", code, out)
	}
}

// A same-repo pull request is watched while it runs and not after: the
// operator's next `brew upgrade` does not stop the box.
func TestAnInstallAfterASameRepoRunDoesNotStopTrustedRuns(t *testing.T) {
	repoWith(t, `apiVersion: kiln.klarlabs.de/v1
kind: Pipeline
on:
  pull_request: [prove]
  push: [prove]
prove: {from: warden}
`)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("KILN_TOOLGUARD_DIR", t.TempDir())
	userBin := filepath.Join(t.TempDir(), "brew-bin")
	if err := os.MkdirAll(userBin, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", userBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Through the CLI a pull request is a fork unless GitHub says otherwise,
	// and these tests have no GitHub; the run below is the one kiln makes
	// once it has said so.
	deps, err := boot.Build(t.Context(), boot.Options{})
	if err != nil {
		t.Fatal(err)
	}
	sha, err := worktree.ResolveSHA(t.Context(), deps.Runner, deps.Dir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if err := executeRun(t.Context(), deps, IO{Out: io.Discard, Err: io.Discard},
		isolation.EventPullRequest, sha, false, "refs/pull/7/head"); err != nil {
		t.Fatalf("same-repo run: %v", err)
	}
	if err := os.WriteFile(filepath.Join(userBin, "jq"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	if _, errOut, code := capture(t, "run", "--sha", "HEAD", "--event", "push", "--ref", "refs/heads/main", "--quiet"); code != ExitOK {
		t.Fatalf("push run after an upgrade that followed a same-repo run: exit %d: %s", code, errOut)
	}
}

// #173: a token-less `kiln run` in a scratch clone is treated as a fork,
// and its lasting record stopped every box on the host. Outside an
// installed box the record is kept to the run's own directory; in a box's
// clone it stays host-wide.
func TestAForkRunOutsideABoxKeepsItsToolRecordToItsDirectory(t *testing.T) {
	repo := repoWith(t, `apiVersion: kiln.klarlabs.de/v1
kind: Pipeline
on:
  pull_request: [prove]
prove: {from: warden}
`)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	state := t.TempDir()
	t.Setenv("KILN_TOOLGUARD_DIR", state)

	if _, errOut, code := capture(t, "run", "--sha", "HEAD", "--event", "pull_request", "--quiet"); code != ExitOK {
		t.Fatalf("fork run outside a box: exit %d: %s", code, errOut)
	}
	host, _ := filepath.Glob(filepath.Join(state, "*.json"))
	local, _ := filepath.Glob(filepath.Join(state, "local", "*.json"))
	if len(host) != 0 || len(local) != 1 {
		t.Fatalf("outside a box: host-wide records %q, local %q; want none and one", host, local)
	}

	installUnit(t, home, "app", repo.Dir)
	if _, errOut, code := capture(t, "run", "--sha", "HEAD", "--event", "pull_request", "--quiet"); code != ExitOK {
		t.Fatalf("fork run in a box: exit %d: %s", code, errOut)
	}
	if host, _ := filepath.Glob(filepath.Join(state, "*.json")); len(host) != 1 {
		t.Errorf("in a box: host-wide records %q, want one", host)
	}
}

// installUnit writes a box's launchd unit for dir, the part of it kiln
// reads.
func installUnit(t *testing.T, home, name, dir string) {
	t.Helper()
	plist := filepath.Join(home, "Library", "LaunchAgents", "de.klarlabs.kiln."+name+".plist")
	if err := os.MkdirAll(filepath.Dir(plist), 0o700); err != nil {
		t.Fatal(err)
	}
	unit := "<plist><dict><key>WorkingDirectory</key><string>" + dir + "</string></dict></plist>\n"
	if err := os.WriteFile(plist, []byte(unit), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestInBoxMatchesAnInstalledBoxsDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := t.TempDir()
	if in, err := inBox(t.Context(), dir); err != nil || in {
		t.Fatalf("inBox with no boxes = %v, %v", in, err)
	}
	installUnit(t, home, "app", dir)
	if in, err := inBox(t.Context(), dir); err != nil || !in {
		t.Errorf("inBox(%s) = %v, %v, want the box", dir, in, err)
	}
	// The same directory, through a link to it (/tmp and /private/tmp).
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	if in, err := inBox(t.Context(), alias); err != nil || !in {
		t.Errorf("inBox(%s) = %v, %v, want the box", alias, in, err)
	}
	if in, _ := inBox(t.Context(), t.TempDir()); in {
		t.Errorf("another directory is not the box")
	}
}
