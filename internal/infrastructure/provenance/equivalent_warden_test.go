package provenance

import (
	"errors"
	"os"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/remoteref"
)

// TestMergeResultProofsWithARealWarden runs kiln's equivalence verifier
// against a real warden with merge-result proofs (warden ADR 0012), on the
// case #208 exists for: an operator gates a pull request's merge result with
// --merge-result, then the forge's update-branch makes M with the same tree
// and parents, and the box verifies M.
//
// Opt-in: KILN_TEST_WARDEN names the warden binary, which must have
// warden#448. Unset, it skips. A warden without merge-result proofs is
// reported as too old, which is the fallback this test also pins.
func TestMergeResultProofsWithARealWarden(t *testing.T) {
	bin := os.Getenv("KILN_TEST_WARDEN")
	if bin == "" {
		t.Skip("KILN_TEST_WARDEN is not set")
	}
	t.Setenv("WARDEN_CONFIG_DIR", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	sys := execx.NewSystem()

	// The remote: main, with a gate warden can run.
	origin := gittest.New(t)
	origin.Write(".warden.yaml", treeGate)
	origin.Commit("base", "README.md", "base\n")

	// The operator's checkout: a pull request head H, pushed.
	dev := origin.Clone(t)
	dev.Git("checkout", "-q", "-b", "feature")
	head := dev.Commit("the change", "feature.txt", "change\n")
	dev.Git("push", "-q", "--no-verify", "origin", "feature")

	// main moves; the operator gates the merge result against it.
	base := origin.Commit("main moved", "main.txt", "moved\n")
	res, err := sys.Run(t.Context(), execx.Cmd{Name: bin, Args: []string{"run", "pre-push", "--merge-result", "origin/main"}, Dir: dev.Dir})
	var exit *execx.ExitError
	if err != nil && (!errors.As(err, &exit) || exit.Code != wardenUnpublishedExit) {
		t.Fatalf("warden run --merge-result: %v\n%s%s", err, res.Stdout, res.Stderr)
	}
	mPrime := strings.TrimPrefix(origin.Git("for-each-ref", "--format=%(refname)", "refs/warden/merge/"), "refs/warden/merge/")
	if !isFullSHA(mPrime) {
		t.Fatalf("no merge result published on the remote: %q", mPrime)
	}

	// The box: a clone with the remote's notes, and the forge's M.
	box := origin.Clone(t)
	box.Git("fetch", "-q", "origin", "refs/notes/*:refs/notes/*", "refs/heads/feature:refs/remotes/origin/feature")
	tree := box.Git("merge-tree", "--write-tree", head, base)
	m := box.Git("commit-tree", tree, "-p", head, "-p", base, "-m", "Merge branch 'main' into feature (the forge's update-branch)")
	if m == mPrime {
		t.Fatal("fixture: the forge's M is warden's M′")
	}

	remote := remoteref.Remote{Name: "origin", URL: origin.Dir, Runner: sys}
	key := fingerprint(t, bin)
	eq := NewEquivalent(sys, bin, []string{key}, remote)
	pinHelpText, err := eq.supported(t.Context())
	if err != nil {
		t.Fatalf("this warden has no merge-result proofs: %v", err)
	}
	// A warden that cannot be pinned to the watched branch (before
	// warden#465) lends nothing (#269).
	if why := pinsHelp(pinHelpText, "equivalent", bin, false); why != "" {
		if got := eq.Verify(t.Context(), box.Dir, m, nil, "", "origin", "main"); got.Skip() || !strings.Contains(got.Reason, "warden#465") {
			t.Fatalf("a warden that cannot be pinned: %+v; want nothing lent, naming warden#465", got)
		}
		t.Logf("%s cannot be pinned: nothing lent, as it should; the rest needs warden#465", bin)
		return
	}

	got := eq.Verify(t.Context(), box.Dir, m, nil, "", "origin", "main")
	if !got.Skip() || got.ProvenCommit != mPrime {
		t.Fatalf("the update-branch commit was not covered by the merge result: %+v", got)
	}
	help, _ := eq.supported(t.Context())
	assertPinned(t, box.Git("notes", "--ref", "warden", "list", mPrime), mPrime, help, "equivalent",
		func(note string) ports.ProvenanceResult {
			return eq.Verify(t.Context(), box.Dir, m, nil, note, "origin", "main")
		})
	if why := eq.SameMerge(t.Context(), box.Dir, m, mPrime, "origin", "main"); why != "" {
		t.Errorf("kiln's own check refused the same merge: %s", why)
	}

	// Refusals, each a gate run.
	if excluded := eq.Verify(t.Context(), box.Dir, m, []string{mPrime}, "", "origin", "main"); excluded.Skip() {
		t.Errorf("an excluded merge result was lent: %+v", excluded)
	}
	if unpinned := NewEquivalent(sys, bin, []string{"0000000000000000"}, remote).Verify(t.Context(), box.Dir, m, nil, "", "origin", "main"); unpinned.Skip() {
		t.Errorf("a merge result signed by an unpinned key was lent: %+v", unpinned)
	}
	swapped := box.Git("commit-tree", tree, "-p", base, "-p", head, "-m", "swapped parents")
	if s := eq.Verify(t.Context(), box.Dir, swapped, nil, "", "origin", "main"); s.Skip() {
		t.Errorf("a merge with swapped parents was covered: %+v", s)
	}
	// A merge of another base: the same head merged into a branch posing as
	// main. Neither warden nor kiln lends M′'s proof to it.
	box.Git("checkout", "-q", "-b", "posing", head)
	crafted := box.Commit("crafted base", "x.txt", "x\n")
	other := box.Git("commit-tree", box.Git("merge-tree", "--write-tree", head, crafted), "-p", head, "-p", crafted, "-m", "M")
	if o := eq.Verify(t.Context(), box.Dir, other, nil, "", "origin", "main"); o.Skip() {
		t.Errorf("a merge of another base was covered: %+v", o)
	}
}

// wardenUnpublishedExit is warden's "passed, not fully published" (4): a
// test remote that refuses part of the push is still a gated merge result.
const wardenUnpublishedExit = 4

// TestARealWardenWithoutMergeResultsIsTooOld pins the fallback against a
// real warden released before warden#448: kiln never sends it the key, and
// the run is proved. Opt-in: KILN_TEST_OLD_WARDEN names that binary.
func TestARealWardenWithoutMergeResultsIsTooOld(t *testing.T) {
	bin := os.Getenv("KILN_TEST_OLD_WARDEN")
	if bin == "" {
		t.Skip("KILN_TEST_OLD_WARDEN is not set")
	}
	box := gittest.New(t)
	sha := box.Commit("first", "README.md", "one\n")
	got := NewEquivalent(execx.NewSystem(), bin, []string{"0000000000000000"}, nil).Verify(t.Context(), box.Dir, sha, nil, "", "origin", "main")
	if got.Skip() || !strings.Contains(got.Reason, "upgrade warden") {
		t.Fatalf("verdict = %+v, want a reprove saying to upgrade warden", got)
	}
}
