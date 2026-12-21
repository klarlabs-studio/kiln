package cli

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/gitcred"
)

// withNotesProbe stands in for the dry-run push: through kiln's own runner
// (git sees kiln's github.com credential helper) the push gets through,
// through the plain runner warden uses it answers warden. It counts the
// plain probes.
func withNotesProbe(t *testing.T, warden gitcred.ProbeVerdict) *atomic.Int32 {
	t.Helper()
	var plain atomic.Int32
	prev := notesProbe
	notesProbe = func(ctx context.Context, r execx.Runner, dir, remote string) gitcred.ProbeResult {
		res, _ := r.Run(ctx, execx.Cmd{Name: "git", Dir: dir, Args: []string{"config", "--get-all", "credential.https://github.com.helper"}})
		res2 := gitcred.ProbeResult{Remote: remote, URL: "https://github.com/o/r.git", Transport: gitcred.TransportHTTPS}
		if strings.Contains(res.Stdout, gitcred.TokenEnv) {
			res2.Verdict = gitcred.ProbeOK
		} else {
			plain.Add(1)
			res2.Verdict = warden
		}
		if res2.Verdict == gitcred.ProbeFailed {
			res2.Detail = "fatal: could not read Username for 'https://github.com': terminal prompts disabled"
		}
		return res2
	}
	t.Cleanup(func() { notesProbe = prev })
	return &plain
}

func wardenRepo(t *testing.T, wardenYAML string) {
	t.Helper()
	repo := repoWith(t, "")
	repo.Git("remote", "add", "origin", "https://github.com/o/r.git")
	if wardenYAML != "" {
		repo.Write(".warden.yaml", wardenYAML)
		repo.Git("add", "-A")
		repo.Git("commit", "-q", "-m", "warden")
	}
	t.Setenv("GITHUB_TOKEN", "kiln-token-204")
}

// A repository whose warden posts its own status gets its note pushed by
// warden, with the operator's credentials, never kiln's token (#204).
// Doctor probes that push as warden makes it, and fails when it cannot get
// through unattended, though kiln's own push would.
func TestDoctorProbesWardensOwnPushWhereWardenPostsItsStatus(t *testing.T) {
	wardenRepo(t, "status:\n  enabled: true\n")
	plain := withNotesProbe(t, gitcred.ProbeFailed)

	out, _, code := capture(t, "doctor")

	line := lineOf(out, "warden pushes")
	if code == 0 || !strings.Contains(line, "FAIL") || !strings.Contains(line, "#204") ||
		!strings.Contains(line, "could not read Username") || !strings.Contains(line, "credential helper") {
		t.Errorf("code %d: doctor does not fail warden's own push:\n%s", code, out)
	}
	if plain.Load() == 0 {
		t.Error("warden's push was never probed")
	}
}

func TestDoctorClearsWardensOwnPushThatGetsThrough(t *testing.T) {
	wardenRepo(t, "status:\n  enabled: true\n")
	withNotesProbe(t, gitcred.ProbeOK)

	out, _, _ := capture(t, "doctor")

	if !reportHas(out, "ok", "warden pushes") {
		t.Errorf("doctor does not confirm warden's own push:\n%s", out)
	}
}

// Where kiln pushes the note when warden cannot, kiln's token is what
// counts, and warden's own push is not probed.
func TestDoctorProbesOnlyKilnsPushWhereWardenPostsNoStatus(t *testing.T) {
	for name, yaml := range map[string]string{"no warden config": "", "status off": "status:\n  enabled: false\n"} {
		t.Run(name, func(t *testing.T) {
			wardenRepo(t, yaml)
			plain := withNotesProbe(t, gitcred.ProbeFailed)

			out, _, _ := capture(t, "doctor")

			if plain.Load() != 0 || strings.Contains(out, "warden pushes") {
				t.Errorf("warden's own push probed (%d) where kiln pushes:\n%s", plain.Load(), out)
			}
		})
	}
}

// box install warns, before the schedule loads, when warden will push the
// box's note itself and that push has no credential that answers with
// nobody present (#204).
func TestBoxInstallWarnsWhenWardensOwnPushCannotGetThrough(t *testing.T) {
	for name, c := range map[string]struct {
		yaml   string
		warden gitcred.ProbeVerdict
		warn   bool
	}{
		"status on, refused":      {"status:\n  enabled: true\n", gitcred.ProbeFailed, true},
		"status on, gets through": {"status:\n  enabled: true\n", gitcred.ProbeOK, false},
		"status off":              {"status:\n  enabled: false\n", gitcred.ProbeFailed, false},
	} {
		t.Run(name, func(t *testing.T) {
			repo := repoWith(t, "")
			repo.Git("remote", "add", "origin", "https://github.com/o/r.git")
			repo.Write(".warden.yaml", c.yaml)
			repo.Git("add", "-A")
			repo.Git("commit", "-q", "-m", "warden")
			withNotesProbe(t, c.warden)

			out := boxCredentials(t, &agent{repo: repo.Dir, every: 5 * time.Minute})

			warned := strings.Contains(out, "warden pushes") && strings.Contains(out, "#204")
			if warned != c.warn {
				t.Errorf("warned = %v, want %v:\n%s", warned, c.warn, out)
			}
		})
	}
}
