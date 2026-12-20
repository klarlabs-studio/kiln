package provenance

import (
	"context"
	"errors"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

const (
	anchorSHA   = "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1"
	pushBaseSHA = "b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2"
	emptyTree   = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
	// pinHelp is warden#465's usage for the two pins, verbatim.
	pinHelp = "  -push-base string\n    \twith --proof-key tree: the full id of the commit the push diff is measured from (#460), " +
		"in place of the remote branch refs, which warden cannot verify; it must be an ancestor of the commit. --json reports " +
		"push_base with its source: caller, the ref read, or empty tree\n" +
		"  -trusted-anchor string\n    \twith --proof-key tree or equivalent: the full id of the reviewed commit reuse is judged " +
		"against (#460), in place of <remote>/HEAD, /main or /master, which warden reads as the repository has them and cannot " +
		"verify; read hash-verified. --json reports trusted_anchor with its source: caller, or the ref read\n"
)

// fixedBasis answers every ask with b (or err), and records what it was
// asked.
type fixedBasis struct {
	b     Basis
	err   error
	asked []string
}

func (f *fixedBasis) of(_ context.Context, _, sha, remote, branch string, pushBase bool, since string) (Basis, error) {
	ask := sha + " " + remote + " " + branch
	if pushBase {
		ask += " push-base"
	}
	if since != "" {
		ask += " since " + since
	}
	f.asked = append(f.asked, ask)
	return f.b, f.err
}

// echoed is warden#465's report of the pins a verify rested on.
func echoed(anchor, anchorSource, base, baseSource string) string {
	s := ""
	if anchor != "" {
		s += `,"trusted_anchor":{"commit":"` + anchor + `","source":"` + anchorSource + `"}`
	}
	if base != "" {
		s += `,"push_base":{"commit":"` + base + `","source":"` + baseSource + `"}`
	}
	return s
}

func reusedPinned(proven, extra string) string {
	return strings.TrimSuffix(reusedBare(proven), "}") + extra + "}"
}

func lentPinned(proven, extra string) string {
	return strings.TrimSuffix(lentBare(proven), "}") + extra + "}"
}

// A tree verify is pinned to the watched branch's tip on the pinned remote
// (--trusted-anchor) and to the commit's merge base with it (--push-base),
// never the clone's refs (#269, warden#460); warden must say it judged those.
func TestATreeVerifyIsPinnedToTheWatchedTip(t *testing.T) {
	b := &fixedBasis{b: Basis{Anchor: anchorSHA, PushBase: pushBaseSHA}}
	fake := execx.NewFake().
		On("warden verify -h", execx.Response{ExitCode: 2, Stderr: treeHelp + "\n" + pinHelp}).
		On("warden verify --commit", execx.Response{Stdout: reusedPinned(headSHA, echoed(anchorSHA, "caller", pushBaseSHA, "caller"))})
	tree := treeWarden(fake, "KEY1")
	tree.basis = b.of

	// The last tip kiln saw on the ref goes to the basis, which bounds it
	// (#276).
	got := tree.Verify(t.Context(), "/repo", mergeSHA, runnerKey, nil, "", "upstream", "trunk", pushBaseSHA)
	if !got.Skip() || got.ProvenCommit != headSHA {
		t.Fatalf("verdict = %+v, want the proof lent", got)
	}
	line := fake.Find("warden verify --commit").String()
	for _, want := range []string{"--trusted-anchor " + anchorSHA, "--push-base " + pushBaseSHA} {
		if !strings.Contains(line, want) {
			t.Errorf("verify missing %q: %s", want, line)
		}
	}
	if len(b.asked) != 1 || b.asked[0] != mergeSHA+" upstream trunk push-base since "+pushBaseSHA {
		t.Errorf("basis asked %q, want the commit's against upstream/trunk with a push base, since the last tip seen", b.asked)
	}
}

// No common history with the watched branch: no --push-base, and warden
// must have measured from the empty tree, as the gate does.
func TestATreeVerifyWithNoCommonHistoryMeasuresFromTheEmptyTree(t *testing.T) {
	for name, c := range map[string]struct {
		echo string
		lend bool
	}{
		"empty tree": {echoed(anchorSHA, "caller", emptyTree, "empty tree"), true},
		"a ref":      {echoed(anchorSHA, "caller", pushBaseSHA, "ref refs/remotes/origin/HEAD"), false},
		"none":       {echoed(anchorSHA, "caller", "", ""), false},
	} {
		t.Run(name, func(t *testing.T) {
			fake := execx.NewFake().
				On("warden verify -h", execx.Response{ExitCode: 2, Stderr: treeHelp + "\n" + pinHelp}).
				On("warden verify --commit", execx.Response{Stdout: reusedPinned(headSHA, c.echo)})
			tree := treeWarden(fake, "KEY1")
			tree.basis = (&fixedBasis{b: Basis{Anchor: anchorSHA}}).of
			got := tree.Verify(t.Context(), "/repo", mergeSHA, runnerKey, nil, "", "origin", "main", "")
			if got.Skip() != c.lend {
				t.Errorf("verdict = %+v, want lent: %v", got, c.lend)
			}
			if line := fake.Find("warden verify --commit").String(); strings.Contains(line, "--push-base") {
				t.Errorf("a push base was pinned with no common history: %s", line)
			}
		})
	}
}

// Anything but warden saying it judged the pins kiln passed lends nothing:
// an answer resting on the clone's refs is the one #460 is about.
func TestATreeVerdictNotRestingOnThePinsIsRefused(t *testing.T) {
	for name, echo := range map[string]string{
		"anchor from a ref":    echoed(anchorSHA, "ref refs/remotes/origin/main", pushBaseSHA, "caller"),
		"another anchor":       echoed(pushBaseSHA, "caller", pushBaseSHA, "caller"),
		"no anchor":            echoed("", "", pushBaseSHA, "caller"),
		"push base from a ref": echoed(anchorSHA, "caller", pushBaseSHA, "ref refs/remotes/origin/HEAD"),
		"another push base":    echoed(anchorSHA, "caller", anchorSHA, "caller"),
		"no push base":         echoed(anchorSHA, "caller", "", ""),
	} {
		t.Run(name, func(t *testing.T) {
			fake := execx.NewFake().
				On("warden verify -h", execx.Response{ExitCode: 2, Stderr: treeHelp + "\n" + pinHelp}).
				On("warden verify --commit", execx.Response{Stdout: reusedPinned(headSHA, echo)})
			tree := treeWarden(fake, "KEY1")
			tree.basis = (&fixedBasis{b: Basis{Anchor: anchorSHA, PushBase: pushBaseSHA}}).of
			got := tree.Verify(t.Context(), "/repo", mergeSHA, runnerKey, nil, "", "origin", "main", "")
			if got.Skip() {
				t.Fatalf("lent on a verdict not resting on kiln's pins: %+v", got)
			}
			if !strings.Contains(got.Reason, "trusted anchor") && !strings.Contains(got.Reason, "push base") {
				t.Errorf("the refusal does not say which pin: %s", got.Reason)
			}
		})
	}
}

// A warden that cannot be pinned (before warden#465, or one that scopes a
// pin to another key) is not asked: nothing is lent, and the gate runs.
func TestAWardenThatCannotBePinnedLendsNothing(t *testing.T) {
	anchorOnly := "  -trusted-anchor string\n    \twith --proof-key tree or equivalent: the full id ...\n"
	for name, help := range map[string]string{
		"neither":                   bareTreeHelp,
		"no push base":              bareTreeHelp + "\n" + anchorOnly,
		"anchor for another key":    bareTreeHelp + "\n  -push-base string\n    \twith --proof-key tree: ...\n  -trusted-anchor string\n    \twith --proof-key equivalent: ...\n",
		"push base for another key": bareTreeHelp + "\n  -push-base string\n    \twith --proof-key equivalent: ...\n" + anchorOnly,
	} {
		t.Run(name, func(t *testing.T) {
			fake := execx.NewFake().
				On("warden verify -h", execx.Response{ExitCode: 2, Stderr: help}).
				On("warden verify --commit", execx.Response{Stdout: reusedPinned(headSHA, echoed(anchorSHA, "caller", pushBaseSHA, "caller"))})
			tree := treeWarden(fake, "KEY1")
			tree.basis = (&fixedBasis{b: Basis{Anchor: anchorSHA, PushBase: pushBaseSHA}}).of
			got := tree.Verify(t.Context(), "/repo", mergeSHA, runnerKey, nil, "", "origin", "main", "")
			if got.Skip() {
				t.Fatalf("lent by a warden that cannot be pinned: %+v", got)
			}
			if fake.Ran("warden verify --commit") {
				t.Errorf("asked a warden that cannot be pinned: %s", fake.Transcript())
			}
			if !strings.Contains(got.Reason, "warden#465") {
				t.Errorf("the refusal does not name the warden it needs: %s", got.Reason)
			}
		})
	}
}

// A basis kiln cannot establish (the remote cannot be asked, the tip
// cannot be read verified) lends nothing, saying why.
func TestATreeVerifyWithoutABasisLendsNothing(t *testing.T) {
	fake := execx.NewFake().
		On("warden verify -h", execx.Response{ExitCode: 2, Stderr: treeHelp + "\n" + pinHelp}).
		On("warden verify --commit", execx.Response{Stdout: reusedPinned(headSHA, echoed(anchorSHA, "caller", pushBaseSHA, "caller"))})
	tree := treeWarden(fake, "KEY1")
	tree.basis = (&fixedBasis{err: errors.New("cannot ask origin for refs/heads/main")}).of
	got := tree.Verify(t.Context(), "/repo", mergeSHA, runnerKey, nil, "", "origin", "main", "")
	if got.Skip() || !strings.Contains(got.Reason, "cannot ask origin") {
		t.Fatalf("verdict = %+v, want a reprove naming the basis", got)
	}
	if fake.Ran("warden verify --commit") {
		t.Errorf("asked warden without a basis: %s", fake.Transcript())
	}
}

// The equivalent key is pinned to the trusted anchor alone (warden takes no
// push base for it), and warden must say it judged that anchor.
func TestAnEquivalentVerifyIsPinnedToTheWatchedTip(t *testing.T) {
	for name, c := range map[string]struct {
		help, echo string
		lend, ran  bool
	}{
		"pinned":            {equivalentHelp + pinHelp, echoed(anchorSHA, "caller", "", ""), true, true},
		"anchor from a ref": {equivalentHelp + pinHelp, echoed(anchorSHA, "ref refs/remotes/origin/HEAD", "", ""), false, true},
		"another anchor":    {equivalentHelp + pinHelp, echoed(pushBaseSHA, "caller", "", ""), false, true},
		"no anchor":         {equivalentHelp + pinHelp, "", false, true},
		"cannot be pinned":  {bareEquivalentHelp, echoed(anchorSHA, "caller", "", ""), false, false},
		"anchor for tree":   {bareEquivalentHelp + "  -trusted-anchor string\n    \twith --proof-key tree: ...\n", echoed(anchorSHA, "caller", "", ""), false, false},
	} {
		t.Run(name, func(t *testing.T) {
			fake := execx.NewFake().
				On("warden verify -h", execx.Response{ExitCode: 2, Stderr: c.help}).
				On("warden verify --commit", execx.Response{Stdout: lentPinned(mergeResult, c.echo)})
			e := equivalentWarden(fake, "KEY1")
			b := &fixedBasis{b: Basis{Anchor: anchorSHA, PushBase: pushBaseSHA}}
			e.basis = b.of
			got := e.Verify(t.Context(), "/repo", mergeSHA, nil, "", "upstream", "trunk")
			if got.Skip() != c.lend {
				t.Fatalf("verdict = %+v, want lent: %v", got, c.lend)
			}
			if fake.Ran("warden verify --commit") != c.ran {
				t.Fatalf("warden asked: %v, want %v: %s", !c.ran, c.ran, fake.Transcript())
			}
			if !c.ran {
				return
			}
			line := fake.Find("warden verify --commit").String()
			if !strings.Contains(line, "--trusted-anchor "+anchorSHA) || strings.Contains(line, "--push-base") {
				t.Errorf("verify not pinned to the anchor alone: %s", line)
			}
			if len(b.asked) != 1 || b.asked[0] != mergeSHA+" upstream trunk" {
				t.Errorf("basis asked %q, want the commit's against upstream/trunk, no push base", b.asked)
			}
		})
	}
}

// The equivalent key without a basis lends nothing either, saying why.
func TestAnEquivalentVerifyWithoutABasisLendsNothing(t *testing.T) {
	fake := execx.NewFake().
		On("warden verify -h", execx.Response{ExitCode: 2, Stderr: equivalentHelp}).
		On("warden verify --commit", execx.Response{Stdout: lent(mergeResult)})
	e := equivalentWarden(fake, "KEY1")
	e.basis = (&fixedBasis{b: Basis{Anchor: anchorSHA}, err: errors.New("origin has no refs/heads/main")}).of
	got := e.Verify(t.Context(), "/repo", mergeSHA, nil, "", "origin", "main")
	if got.Skip() || !strings.Contains(got.Reason, "origin has no refs/heads/main") {
		t.Fatalf("verdict = %+v, want a reprove naming the basis", got)
	}
	if fake.Ran("warden verify --commit") {
		t.Errorf("asked warden without a basis: %s", fake.Transcript())
	}
}
