package engine

import (
	"os"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/prove"
	"go.klarlabs.de/kiln/internal/infrastructure/provenance"
)

// #350: a same-repository pull request runs without secrets. Where its gate
// gets a repository of its own (Linux), it is confined and cannot read the
// box's warden key, which signs nothing there: the run passes on the
// gate's verdict, and no note is published or adopted. Where its gate runs
// in a worktree of the clone (macOS), warden signs with the box's key, and
// that note reaches the remote and verifies against the pinned key, as
// before. A real warden, the box's key pinned, a setup and the gate,
// through the engine.
//
// Opt-in: KILN_TEST_WARDEN names a warden v0.49.0 or later.
func TestASameRepositoryPullRequestWithARealWarden(t *testing.T) {
	bin := os.Getenv("KILN_TEST_WARDEN")
	if bin == "" {
		t.Skip("KILN_TEST_WARDEN is not set")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	// The box's key: where the box user's warden keeps it.
	t.Setenv("WARDEN_CONFIG_DIR", t.TempDir())

	upstream := gittest.New(t)
	boxKey := wardenKey(t, bin, upstream.Dir)
	upstream.Write(".warden.yaml", "hooks: { pre_push: true }\nsteps: { pre_push: [lint] }\n"+
		"commands: { lint: \"true\" }\nrules: []\n")
	repos := noteRepos{upstream: upstream}
	repos.sha = upstream.Commit("first", "app.txt", "one\n")
	repos.box = upstream.Clone(t)

	h := withRealNotes(t, repos)
	pinned := provenance.NewWarden(execx.NewSystem(), bin, []string{boxKey})
	h.engine.NoteVerifier = pinned
	prover := prove.NewWarden(execx.NewSystem(), bin, "")
	h.engine.Prover = prover
	request := repos.request(t)
	request.Pipeline.Prove.Setup = "true"
	boxBefore, remoteBefore := notesOf(repos, "box"), notesOf(repos, "remote")

	r, err := h.engine.Execute(t.Context(), request)
	if err != nil || r.Phase != run.PhaseSucceeded {
		t.Fatalf("a passing same-repository gate: phase %s, err %v", r.Phase, err)
	}

	if prover.OwnRepository(sameRepositoryPolicy) {
		if notesOf(repos, "box") != boxBefore || notesOf(repos, "remote") != remoteBefore || r.Note != "" {
			t.Errorf("a gate in a repository of its own published or adopted a note: box %q, remote %q, run %q",
				notesOf(repos, "box"), notesOf(repos, "remote"), r.Note)
		}
		return
	}
	pushed := repos.remoteNote(t)
	if pushed == "" {
		t.Fatal("a gate in the clone's worktree published no note")
	}
	repos.box.Git("fetch", "-q", "origin", "refs/notes/warden:refs/notes/remote")
	if v := pinned.VerifyNote(t.Context(), repos.box.Dir, repos.sha, pushed, sameRepositoryPolicy); !v.Skip() {
		t.Errorf("the published note does not verify against the box's key: %s", v.Reason)
	}
}

// wardenKey is the fingerprint of the key warden signs with, asked in repo.
func wardenKey(t *testing.T, bin, repo string) string {
	t.Helper()
	res, err := execx.NewSystem().Run(t.Context(), execx.Cmd{Name: bin, Args: []string{"key", "show"}, Dir: repo})
	if err != nil {
		t.Fatalf("warden key show: %v", err)
	}
	for _, line := range strings.Split(res.Stdout, "\n") {
		if fp, ok := strings.CutPrefix(strings.TrimSpace(line), "fingerprint:"); ok {
			return strings.TrimSpace(fp)
		}
	}
	t.Fatalf("no fingerprint in %q", res.Stdout)
	return ""
}

// sameRepositoryPolicy is what a same-repository pull request runs under.
var sameRepositoryPolicy = isolation.For(isolation.EventPullRequest, false)
