package cli

import (
	"bytes"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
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
// (#193): its github.com SSH remote moves to HTTPS, and git takes the
// password from kiln's token.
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
	fill := exec.Command("git", "credential", "fill")
	fill.Dir = repo.Dir
	fill.Env = append(os.Environ(), "KILN_GIT_TOKEN=tok", "GIT_TERMINAL_PROMPT=0")
	fill.Stdin = strings.NewReader("protocol=https\nhost=github.com\n\n")
	if got, _ := fill.Output(); !strings.Contains(string(got), "password=tok\n") {
		t.Errorf("credential fill = %q", got)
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

// A checkout with no remote still gets a box; its notes stay local.
func TestBoxInstallWithoutARemote(t *testing.T) {
	repo := repoWith(t, "")
	out := boxCredentials(t, &agent{repo: repo.Dir, every: 5 * time.Minute})
	if !strings.Contains(out, "no remote") {
		t.Errorf("output:\n%s", out)
	}
}
