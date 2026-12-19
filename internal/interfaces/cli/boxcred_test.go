package cli

import (
	"bytes"
	"os"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/infrastructure/gitguard"
)

func boxCredentials(t *testing.T, a *agent) string {
	t.Helper()
	var out bytes.Buffer
	if err := a.setUpPush(t.Context(), IO{Out: &out, Err: &out}); err != nil {
		t.Fatalf("setUpPush: %v\n%s", err, out.String())
	}
	return out.String()
}

// A fresh install yields a box whose notes push needs no TTY and no agent
// (#193): its github.com SSH remote moves to HTTPS, which kiln's own git
// reaches with kiln's token.
func TestBoxInstallGivesTheBoxAnUnattendedPush(t *testing.T) {
	repo := repoWith(t, "")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	repo.Git("remote", "add", "origin", "git@github.com:o/r.git")

	out := boxCredentials(t, &agent{repo: repo.Dir, every: 5 * time.Minute})

	if url := repo.Git("remote", "get-url", "origin"); url != "https://github.com/o/r.git" {
		t.Errorf("remote = %s", url)
	}
	for _, want := range []string{"git@github.com:o/r.git", "https://github.com/o/r.git", "kiln doctor"} {
		if !strings.Contains(out, want) {
			t.Errorf("install output is missing %q:\n%s", want, out)
		}
	}
	if url := repo.Git("remote", "get-url", "--push", "origin"); url != "https://github.com/o/r.git" {
		t.Errorf("push url = %s", url)
	}
}

// The remote's move is kiln's own write: the git guard's baseline moves with
// it, so the box's next trusted run starts (#237 re-review).
func TestBoxInstallMovesTheGitGuardsBaseline(t *testing.T) {
	repo := repoWith(t, "")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	repo.Git("remote", "add", "origin", "git@github.com:o/r.git")
	guard := &gitguard.Guard{StateDir: t.TempDir()}
	w, err := guard.Watch(t.Context(), repo.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Finish(); err != nil {
		t.Fatal(err)
	}

	boxCredentials(t, &agent{repo: repo.Dir, every: 5 * time.Minute, guard: guard})

	if url := repo.Git("remote", "get-url", "origin"); url != "https://github.com/o/r.git" {
		t.Fatalf("remote = %s", url)
	}
	if err := guard.Clean(t.Context(), repo.Dir); err != nil {
		t.Errorf("the next trusted run refuses after the install's own write: %v", err)
	}
}

// The remote a box watches is the pipeline's, not always origin.
func TestBoxInstallUsesThePipelinesRemote(t *testing.T) {
	repo := repoWith(t, `apiVersion: kiln.klarlabs.de/v1
kind: Pipeline
on:
  push: [prove]
watch:
  remote: upstream
`)
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	repo.Git("remote", "add", "origin", "git@github.com:me/r.git")
	repo.Git("remote", "add", "upstream", "git@github.com:o/r.git")

	boxCredentials(t, &agent{repo: repo.Dir, every: 5 * time.Minute})

	if url := repo.Git("remote", "get-url", "upstream"); url != "https://github.com/o/r.git" {
		t.Errorf("upstream = %s", url)
	}
	if url := repo.Git("remote", "get-url", "origin"); url != "git@github.com:me/r.git" {
		t.Errorf("origin = %s, it is not the box's remote", url)
	}
}

func TestBoxInstallKeepsSSHWhenAsked(t *testing.T) {
	repo := repoWith(t, "")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	repo.Git("remote", "add", "origin", "git@github.com:o/r.git")

	out := boxCredentials(t, &agent{repo: repo.Dir, every: 5 * time.Minute, keepSSH: true})

	if url := repo.Git("remote", "get-url", "origin"); url != "git@github.com:o/r.git" {
		t.Errorf("remote = %s", url)
	}
	if !strings.Contains(out, "passphrase") {
		t.Errorf("install should say what a kept SSH remote needs:\n%s", out)
	}
}

// git rewriting the new URL back to SSH fails the install rather than
// reporting a push path that is not there.
func TestBoxInstallFailsWhenGitRewritesTheURLBackToSSH(t *testing.T) {
	repo := repoWith(t, "")
	global := t.TempDir() + "/gitconfig"
	if err := os.WriteFile(global, []byte("[url \"git@github.com:\"]\n\tinsteadOf = https://github.com/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	repo.Git("remote", "add", "origin", "git@github.com:o/r.git")

	var out bytes.Buffer
	err := (&agent{repo: repo.Dir, every: 5 * time.Minute}).setUpPush(t.Context(), IO{Out: &out, Err: &out})
	if err == nil || !strings.Contains(err.Error(), "insteadOf") {
		t.Errorf("setUpPush = %v", err)
	}
}

// A checkout with no remote still gets a box; its notes stay local.
func TestBoxInstallWithoutARemote(t *testing.T) {
	repo := repoWith(t, "")
	out := boxCredentials(t, &agent{repo: repo.Dir, every: 5 * time.Minute})
	if !strings.Contains(out, "no remote") {
		t.Errorf("output:\n%s", out)
	}
}
