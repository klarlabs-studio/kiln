package provenance

import (
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// sameTreeHelp is warden verify's usage with the flags the check needs.
const sameTreeHelp = "  -against string\n    \tname the steps the note did not run …\n" +
	"  -require-reference-steps\n    \tfail when the note did not run a step the target policy runs …\n"

// mergeHistory is main at base, a pull request head on top of it, and the
// merge of that head into main while main had not moved: the merge has the
// head's tree.
type mergeHistory struct {
	repo              *gittest.Repo
	base, head, merge string
}

func newMergeHistory(t *testing.T) mergeHistory {
	t.Helper()
	r := gittest.New(t)
	base := r.Commit("base", "app.txt", "one\n")
	r.Git("checkout", "-q", "-b", "feature")
	head := r.Commit("feature", "app.txt", "two\n")
	r.Git("checkout", "-q", "-")
	r.Git("merge", "-q", "--no-ff", "-m", "merge feature", "feature")
	return mergeHistory{repo: r, base: base, head: head, merge: r.Head()}
}

func trustedFull(commit string) string {
	return `{"commit":"` + commit + `","validated":true,"trusted":true,"external":false,"scope":"full"}`
}

func sameTree(fake *execx.Fake, keys ...string) *SameTree {
	return &SameTree{Warden: fake, Git: execx.NewSystem(), Binary: "warden", TrustedKeys: keys}
}

// ADR 0021: a merge made while main had not moved, whose head carries a
// trusted, full proof that ran every step main's policy runs, meets
// conditions 1 to 4; warden is asked about the head, against main.
func TestASameTreeMergeWithATrustedFullParentMeetsOneToFour(t *testing.T) {
	h := newMergeHistory(t)
	fake := execx.NewFake().
		On("warden verify -h", execx.Response{ExitCode: 2, Stderr: sameTreeHelp}).
		On("warden verify --commit", execx.Response{Stdout: trustedFull(h.head)})

	got := sameTree(fake, "KEY1", "KEY2").Evaluate(t.Context(), h.repo.Dir, h.merge)

	if got.StoppedBy != 0 || got.Parent != h.head {
		t.Fatalf("finding = %+v, want conditions 1 to 4 met with parent %s", got, h.head)
	}
	line := fake.Find("warden verify --commit").String()
	for _, want := range []string{"--commit " + h.head, "--key KEY1,KEY2", "--against " + h.base,
		"--require-reference-steps", "--json"} {
		if !strings.Contains(line, want) {
			t.Errorf("verify missing %q: %s", want, line)
		}
	}
}

func TestEachFailedConditionIsNamed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		history func(t *testing.T) (*gittest.Repo, string)
		verify  execx.Response
		keys    []string
		stopped int
		reason  string
	}{
		{
			name: "not a merge",
			history: func(t *testing.T) (*gittest.Repo, string) {
				r := gittest.New(t)
				r.Commit("base", "app.txt", "one\n")
				return r, r.Commit("next", "app.txt", "two\n")
			},
			stopped: 1, reason: "not a merge",
		},
		{
			name: "main moved before the merge",
			history: func(t *testing.T) (*gittest.Repo, string) {
				r := gittest.New(t)
				r.Commit("base", "app.txt", "one\n")
				r.Git("checkout", "-q", "-b", "feature")
				r.Commit("feature", "app.txt", "two\n")
				r.Git("checkout", "-q", "-")
				r.Commit("main moved", "other.txt", "x\n")
				r.Git("merge", "-q", "--no-ff", "-m", "merge", "feature")
				return r, r.Head()
			},
			stopped: 1, reason: "no parent has",
		},
		{
			name: "the first parent is not the head's base",
			history: func(t *testing.T) (*gittest.Repo, string) {
				// A merge object with the head's tree whose first parent is
				// a commit the head never saw.
				h := newMergeHistory(t)
				h.repo.Git("checkout", "-q", h.base)
				other := h.repo.Commit("elsewhere", "other.txt", "y\n")
				tree := h.repo.Git("rev-parse", h.head+"^{tree}")
				return h.repo, h.repo.Git("commit-tree", tree, "-p", other, "-p", h.head, "-m", "forged")
			},
			stopped: 2, reason: "not an ancestor",
		},
		{
			name:    "an untrusted signer",
			history: func(t *testing.T) (*gittest.Repo, string) { h := newMergeHistory(t); return h.repo, h.merge },
			verify: execx.Response{ExitCode: 1,
				Stdout: `{"validated":true,"trusted":false,"scope":"full"}`},
			stopped: 3, reason: "not signed by a pinned key",
		},
		{
			name:    "a partial scope",
			history: func(t *testing.T) (*gittest.Repo, string) { h := newMergeHistory(t); return h.repo, h.merge },
			verify: execx.Response{
				Stdout: `{"validated":true,"trusted":true,"scope":"affected"}`},
			stopped: 4, reason: "scope",
		},
		{
			name:    "a step the policy runs was not run",
			history: func(t *testing.T) (*gittest.Repo, string) { h := newMergeHistory(t); return h.repo, h.merge },
			verify: execx.Response{ExitCode: 1, Stderr: "step e2e not run",
				Stdout: `{"validated":true,"trusted":true,"scope":"full"}`},
			stopped: 4, reason: "refused",
		},
		{
			name:    "no pinned key",
			history: func(t *testing.T) (*gittest.Repo, string) { h := newMergeHistory(t); return h.repo, h.merge },
			keys:    []string{}, stopped: 3, reason: "no pinned key",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, sha := tc.history(t)
			fake := execx.NewFake().
				On("warden verify -h", execx.Response{ExitCode: 2, Stderr: sameTreeHelp}).
				On("warden verify --commit", tc.verify)
			keys := tc.keys
			if keys == nil {
				keys = []string{"KEY1"}
			}
			got := sameTree(fake, keys...).Evaluate(t.Context(), repo.Dir, sha)
			if got.StoppedBy != tc.stopped || !strings.Contains(got.Reason, tc.reason) {
				t.Errorf("finding = %+v, want stopped by %d, reason with %q", got, tc.stopped, tc.reason)
			}
			if tc.stopped < 3 && fake.Ran("warden verify --commit") {
				t.Error("warden was asked although git already ruled the merge out")
			}
		})
	}
}

// A warden without --against cannot check the steps: condition 4 is not met.
func TestAWardenWithoutAgainstCannotMeetConditionFour(t *testing.T) {
	h := newMergeHistory(t)
	fake := execx.NewFake().
		On("warden verify -h", execx.Response{ExitCode: 2, Stderr: "  -commit string\n"})

	got := sameTree(fake, "KEY1").Evaluate(t.Context(), h.repo.Dir, h.merge)
	if got.StoppedBy != 4 || !strings.Contains(got.Reason, "--against") {
		t.Errorf("finding = %+v, want stopped by 4 naming --against", got)
	}
}
