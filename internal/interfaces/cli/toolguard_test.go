package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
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
