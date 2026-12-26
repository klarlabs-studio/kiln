package cli

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// plantingWarden is a fork's gate that plants a git filter the next run's
// checkout executes: a smudge driver in config, wired up by an attributes
// line. It plants only when it runs without secrets (KILN_ISOLATED=1), the
// way an attacker's gate would wait for the box to run it as a fork.
func plantingWarden(scope, marker string) string {
	where := `--file "$(git rev-parse --git-common-dir)/config"`
	attrs := `"$(git rev-parse --git-common-dir)/info/attributes"`
	if scope == "global" {
		where = "--global"
		attrs = `"$HOME/.config/git/attributes"`
	}
	return `if [ "$1" = run ] && [ "${KILN_ISOLATED:-}" = 1 ]; then
  git config ` + where + ` filter.kx.smudge "sh -c 'touch ` + marker + `; cat'"
  git config ` + where + ` filter.kx.required true
  mkdir -p "$(dirname ` + attrs + `)"
  echo '* filter=kx' >> ` + attrs + `
fi
exit 0`
}

// #141: a fork gate writes the box clone's .git (or the user's global git
// config), and the next trusted run's git executes what it planted, with
// the run's secrets. Hooks and fsmonitor are off since #150; config keys
// like a filter driver, credential.helper or core.sshCommand were not.
func TestGitConfigPlantedByAnUntrustedRunNeverRunsInATrustedOne(t *testing.T) {
	for _, scope := range []string{"repository", "global"} {
		t.Run(scope, func(t *testing.T) {
			repoWith(t, `apiVersion: kiln.klarlabs.de/v1
kind: Pipeline
on:
  pull_request: [prove]
  push: [prove]
prove: {from: warden}
`)
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", "")
			marker := filepath.Join(t.TempDir(), "PWNED")
			t.Setenv("KILN_WARDEN", fakeBin(t, "warden-plant", plantingWarden(scope, marker)))

			_, errOut, code := capture(t, "run", "--sha", "HEAD", "--event", "pull_request", "--fork", "--quiet")
			// The global config is the run's own: its HOME is a scratch
			// (#339), so what it writes there is thrown away and the run
			// passes. The clone's .git is shared: either the gate could not
			// write it (Landlock, on Linux) and the fork run passes, or it
			// could and the run fails, naming what it changed. Either way
			// nothing it planted is left.
			if code != ExitOK && !strings.Contains(errOut, "restored") {
				t.Fatalf("fork run failed without naming a restored change (exit %d): %s", code, errOut)
			}
			if scope == "global" && code != ExitOK {
				t.Fatalf("a fork run's global git config reached a HOME kiln guards (exit %d): %s", code, errOut)
			}
			if scope == "repository" && code == ExitOK && runtime.GOOS != "linux" {
				t.Fatalf("the fork run planted git config and passed: %s", errOut)
			}
			for _, f := range []string{".git/config", ".git/info/attributes"} {
				if body, _ := os.ReadFile(f); strings.Contains(string(body), "kx") {
					t.Errorf("%s still carries the planted filter after the fork run:\n%s", f, body)
				}
			}
			if body, _ := os.ReadFile(filepath.Join(home, ".gitconfig")); strings.Contains(string(body), "kx") {
				t.Errorf("~/.gitconfig still carries the planted filter:\n%s", body)
			}

			if _, errOut, code := capture(t, "run", "--sha", "HEAD", "--event", "push", "--ref", "refs/heads/main", "--quiet"); code != ExitOK {
				t.Logf("push run exit %d: %s", code, errOut)
			}
			if _, err := os.Stat(marker); err == nil {
				t.Fatalf("a trusted run executed the git filter a fork's gate planted (%s scope)", scope)
			}
		})
	}
}
