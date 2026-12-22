package cli

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// escapingWarden is a fork's gate that leaves a writer behind: a process
// that leaves the gate's process group (setsid), outlives the run, and two
// seconds after the gate returned sets core.sshCommand in the clone's git
// config, which the next trusted git would run with the box's secrets
// (#237). It writes nothing while the gate runs, so the guard's comparison
// at the run's end sees a clean clone.
func escapingWarden(marker, detached string) string {
	// The gate waits until its child has left the process group: kiln
	// kills the group as soon as the gate returns, and a child killed
	// before setsid would test the group kill, not an escape. The child
	// leaves the worktree too, which kiln removes after the run.
	return `if [ "$1" = run ] && [ "${KILN_ISOLATED:-}" = 1 ]; then
  config="$(git rev-parse --git-common-dir)/config"
  case "$config" in /*) ;; *) config="$PWD/$config" ;; esac
  perl -MPOSIX -e 'POSIX::setsid() or die; chdir "/" or die; open(my $f, ">", shift) or die; close $f; sleep 2; exec @ARGV' \
    ` + detached + ` git config --file "$config" core.sshCommand "sh -c 'touch ` + marker + `'" \
    </dev/null >/dev/null 2>&1 &
  i=0; while [ ! -e ` + detached + ` ] && [ $i -lt 100 ]; do sleep 0.05; i=$((i+1)); done
fi
exit 0`
}

// #237, end to end through kiln run: an untrusted gate's escaped process
// rewrites .git/config after the run ended. On macOS, on a box running as
// the operator (every live box today, and this test's uid), there is no
// sweep: the git guard's kept hashes stop the next trusted run, naming the
// file. On Linux, Landlock keeps the escaped process off .git: the write
// fails and the trusted run starts. Either way nothing planted ever runs.
func TestAnEscapedWriterNeverReachesATrustedRun(t *testing.T) {
	repoWith(t, `apiVersion: kiln.klarlabs.de/v1
kind: Pipeline
on:
  pull_request: [prove]
  push: [prove]
prove: {from: warden}
`)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	marker := filepath.Join(t.TempDir(), "PWNED")
	detached := filepath.Join(t.TempDir(), "detached")
	t.Setenv("KILN_WARDEN", fakeBin(t, "warden-escape", escapingWarden(marker, detached)))

	if _, errOut, code := capture(t, "run", "--sha", "HEAD", "--event", "pull_request", "--fork", "--quiet"); code != ExitOK {
		t.Fatalf("the fork run itself changed nothing, yet failed (exit %d): %s", code, errOut)
	}
	if _, err := os.Stat(detached); err != nil && runtime.GOOS != "linux" {
		t.Fatalf("the gate's child never left its process group: %v", err)
	}
	if body, _ := os.ReadFile(".git/config"); strings.Contains(string(body), "sshCommand") {
		t.Fatal("the write came before the run ended; this test is about a write after it")
	}

	// The escaped writer sleeps two seconds, then writes (or, under
	// Landlock, fails to).
	written := false
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if body, _ := os.ReadFile(".git/config"); strings.Contains(string(body), "sshCommand") {
			written = true
			break
		}
		if runtime.GOOS == "linux" && time.Now().After(deadline.Add(-9*time.Second)) {
			break // well past the writer's two seconds
		}
	}
	if !written && runtime.GOOS != "linux" {
		t.Fatal("the escaped writer never wrote: the test proves nothing about the trusted run")
	}

	_, errOut, code := capture(t, "run", "--sha", "HEAD", "--event", "push", "--ref", "refs/heads/main", "--quiet")
	if written {
		if code == ExitOK {
			t.Fatalf("a trusted run started after an escaped process rewrote .git/config: %s", errOut)
		}
		for _, want := range []string{"since the last untrusted run started", ".git/config", "a detached process"} {
			if !strings.Contains(errOut, want) {
				t.Errorf("the refusal does not say %q:\n%s", want, errOut)
			}
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a trusted run executed the sshCommand an escaped process planted")
	}
}
