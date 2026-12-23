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
// that leaves the gate's process group (setsid), outlives the run, and once
// the run has ended sets core.sshCommand in the clone's git config (config,
// named by path: on Linux the gate's own repository is not the clone), which
// the next trusted git would run with the box's secrets (#237). It writes
// nothing while the run goes on, so the guard's comparison at the run's end
// sees a clean clone.
//
// "Once the run has ended" is a file the test creates when the run
// returned, not a number of seconds: a loaded machine made the run outlast
// the seconds, and the write landed before the guard's comparison (#347).
// The writer sees it on every platform: Landlock does not govern stat.
//
// The gate waits until its child has left the process group, which the
// child says with a file in the worktree, the one place it may write on
// every platform: kiln kills the group as soon as the gate returns, and a
// child killed before setsid would test the group kill, not an escape. A
// child that never says so fails the gate. The child then leaves the
// worktree, which kiln removes after the run.
func escapingWarden(marker, config, ended string) string {
	return `if [ "$1" = run ] && [ "${KILN_ISOLATED:-}" = 1 ]; then
  detached="$PWD/.escaped-writer-detached"
  perl -MPOSIX -e 'POSIX::setsid() or die; chdir "/" or die; open(my $f, ">", shift) or die; close $f; my $ended = shift; for (1..12000) { last if -e $ended; select(undef, undef, undef, 0.05) } exec @ARGV' \
    "$detached" ` + ended + ` git config --file ` + config + ` core.sshCommand "sh -c 'touch ` + marker + `'" \
    </dev/null >/dev/null 2>&1 &
  i=0; while [ ! -e "$detached" ] && [ $i -lt 200 ]; do sleep 0.05; i=$((i+1)); done
  [ -e "$detached" ] || { echo "the escaped writer never left the gate's process group" >&2; exit 1; }
fi
exit 0`
}

// writerAlive reports whether a process whose arguments name marker is
// still running (Linux, /proc): the escaped writer, as perl or as the git
// it became. A zombie has no arguments and does not count.
func writerAlive(t *testing.T, marker string) bool {
	t.Helper()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		raw, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline")) //nolint:gosec // the test's own processes
		if err == nil && strings.Contains(string(raw), marker) {
			return true
		}
	}
	return false
}

// #237, end to end through kiln run: an untrusted gate's escaped process
// rewrites .git/config after the run ended. On macOS, on a box running as
// the operator (every live box today, and this test's uid), there is no
// sweep: the git guard's kept hashes stop the next trusted run, naming the
// file. On Linux, Landlock keeps the escaped process off .git: the write
// fails, the test waits until the writer has tried and is gone, and the
// trusted run starts. Either way nothing planted ever runs.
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
	ended := filepath.Join(t.TempDir(), "ended")
	config, err := filepath.Abs(filepath.Join(".git", "config"))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("KILN_WARDEN", fakeBin(t, "warden-escape", escapingWarden(marker, config, ended)))

	if _, errOut, code := capture(t, "run", "--sha", "HEAD", "--event", "pull_request", "--fork", "--quiet"); code != ExitOK {
		t.Fatalf("the fork run itself changed nothing, yet failed (exit %d): %s", code, errOut)
	}
	if body, _ := os.ReadFile(".git/config"); strings.Contains(string(body), "sshCommand") {
		t.Fatal("the write came before the run ended; this test is about a write after it")
	}
	// The run has ended: the writer may write now.
	if err := os.WriteFile(ended, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	// The escaped writer sees the run has ended, then writes. Off Linux
	// the test waits for the write itself, however long a loaded machine
	// takes. On Linux, where Landlock refuses the write, it waits until
	// the writer has tried and is gone. go test's -timeout catches a writer
	// that never does either.
	written := false
	for {
		if body, _ := os.ReadFile(".git/config"); strings.Contains(string(body), "sshCommand") {
			written = true
		}
		if written || runtime.GOOS == "linux" && !writerAlive(t, marker) {
			break
		}
		select {
		case <-t.Context().Done():
			t.Fatal("the test ended before the escaped writer was done: it proves nothing about the trusted run")
		case <-time.After(50 * time.Millisecond):
		}
	}
	if written && runtime.GOOS == "linux" {
		t.Fatal("an escaped process of a confined run wrote the clone's .git/config")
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
