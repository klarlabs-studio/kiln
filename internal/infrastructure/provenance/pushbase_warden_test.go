package provenance

import (
	"errors"
	"os"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/prove"
	"go.klarlabs.de/kiln/internal/infrastructure/remoteref"
)

// riskyGate adds a step for any change under risky/: the policy, and with it
// the proof's fingerprint, depends on the push diff.
const riskyGate = "hooks: { pre_push: true }\n" +
	"steps: { pre_push: [lint] }\n" +
	"commands: { lint: \"true\", audit: \"true\" }\n" +
	"rules:\n" +
	"  - match: { paths: [\"risky/**\"] }\n" +
	"    then: { steps: { pre_push: { add: [audit] } } }\n"

// A branch tip whose own change touches a high-risk path does not borrow a
// proof of the same tree made under a policy that never ran the high-risk
// step (#276). Before, the push base of the watched branch's tip was the tip
// itself: an empty diff, the lowest-risk policy, and the proof was lent.
//
// Opt-in, as TestTreeProofsWithARealWarden: KILN_TEST_WARDEN names a warden
// with warden#465 (fd37c1b or later).
func TestARiskyTipDoesNotBorrowALowRiskProofOfItsTree(t *testing.T) {
	bin := os.Getenv("KILN_TEST_WARDEN")
	if bin == "" {
		t.Skip("KILN_TEST_WARDEN is not set")
	}
	t.Setenv("WARDEN_CONFIG_DIR", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")

	// main: base, M1 (risky/r.txt v1), M2 (v2), then B (back to v1, plus
	// f.txt): B's tree is M1's plus f.txt, and B's own change touches risky/.
	origin := gittest.New(t)
	origin.Write(".warden.yaml", riskyGate)
	origin.Commit("base", "README.md", "base\n")
	m1 := origin.Commit("risky v1", "risky/r.txt", "v1\n")
	m2 := origin.Commit("risky v2", "risky/r.txt", "v2\n")
	origin.Write("risky/r.txt", "v1\n")
	b := origin.Commit("restore risky, add f", "f.txt", "f\n")
	// A: a feature branch from M1 adding f.txt alone, the same tree as B.
	origin.Git("checkout", "-q", "-b", "feature", m1)
	a := origin.Commit("add f", "f.txt", "f\n")
	// C: the same change again on another branch, for the control.
	origin.Git("checkout", "-q", "-b", "clean", m1)
	c := origin.Commit("add f, again", "f.txt", "f\n")
	origin.Git("checkout", "-q", "main")
	for _, x := range []string{b, c} {
		if origin.Git("rev-parse", x+"^{tree}") != origin.Git("rev-parse", a+"^{tree}") {
			t.Fatalf("fixture: %.7s does not have A's tree", x)
		}
	}

	box := origin.Clone(t)
	box.Git("fetch", "-q", "origin", "feature", "clean")
	sys := execx.NewSystem()
	const runner = "kiln-runner-v1:sha256:pushbase"
	err := prove.NewWarden(sys, bin, "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: box.Dir, SHA: a, Policy: isolation.For(isolation.EventPush, false), TreeRunner: runner,
	})
	if err != nil && !errors.Is(err, ports.ErrGatePassedUnpublished) {
		t.Fatalf("gate A: %v", err)
	}
	tree := NewTree(sys, bin, []string{fingerprint(t, bin)}, noIdentity,
		remoteref.Remote{Name: "origin", URL: origin.Dir, Runner: sys})
	if why := pinsHelp(tree.usage(t.Context()), "tree", bin, true); why != "" {
		t.Skipf("this warden cannot be pinned: %s", why)
	}

	// The control: C's own change is A's, so A's proof stands in for it.
	if got := tree.Verify(t.Context(), box.Dir, c, runner, nil, "", "origin", "main", m1); !got.Skip() || got.ProvenCommit != a {
		t.Fatalf("the control was not lent A's proof: %+v", got)
	}
	// B, as the watch builds it: with the last tip seen, and without one.
	for name, since := range map[string]string{"after M2": m2, "nothing seen": ""} {
		if got := tree.Verify(t.Context(), box.Dir, b, runner, nil, "", "origin", "main", since); got.Skip() {
			t.Errorf("%s: B borrowed %.7s's proof made without the risky step: %+v", name, got.ProvenCommit, got)
		}
	}
}
