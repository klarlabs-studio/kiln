package provenance

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

const (
	// equivalentHelp is the -proof-key line of `warden verify -h` from a
	// warden with merge-result proofs (warden ADR 0012, warden#448).
	bareEquivalentHelp = "  -exclude string\n    \twith --proof-key equivalent: comma-separated commits ...\n" +
		"  -proof-key string\n    \tcommit: accept only the commit's own note; tree: also accept a trusted proof ...; " +
		"equivalent: also accept a trusted proof of a commit with the same tree and the same parents, such as a " +
		"--merge-result proof of the merge a forge's update-branch made (needs --key) (default \"commit\")\n"
	// equivalentHelp adds warden#465's pins, which kiln needs (#269).
	equivalentHelp = bareEquivalentHelp + pinHelp
	mergeResult    = "f00d0000f00d0000f00d0000f00d0000f00d0000"
)

// equivalentWarden is the equivalent key over fake, pinned to a fixed basis.
func equivalentWarden(fake *execx.Fake, keys ...string) *Equivalent {
	e := NewEquivalent(fake, "warden", keys, nil)
	e.basis = (&fixedBasis{b: Basis{Anchor: anchorSHA}}).of
	return e
}

// lent is warden lending proven's proof, resting on equivalentWarden's pin.
func lent(proven string) string {
	return lentPinned(proven, echoed(anchorSHA, "caller", "", ""))
}

func lentBare(proven string) string {
	return `{"commit":"` + mergeSHA + `","validated":true,"trusted":true,"external":false,"scope":"full",` +
		`"validated_workspaces":[],"proof_key":"equivalent","proven_commit":"` + proven + `"}`
}

func TestAnEquivalentMergeResultIsLent(t *testing.T) {
	fake := execx.NewFake().
		On("warden verify -h", execx.Response{ExitCode: 2, Stderr: equivalentHelp}).
		On("warden verify --commit", execx.Response{Stdout: lent(mergeResult)})

	got := equivalentWarden(fake, "KEY1", "KEY2").Verify(t.Context(), "/repo", mergeSHA, nil, "", "origin", "main")

	if !got.Skip() || got.ProvenCommit != mergeResult {
		t.Fatalf("verdict = %+v, want the merge result's proof lent", got)
	}
	line := fake.Find("warden verify --commit").String()
	for _, want := range []string{"--commit " + mergeSHA, "--proof-key equivalent", "--key KEY1,KEY2", "--json"} {
		if !strings.Contains(line, want) {
			t.Errorf("verify missing %q: %s", want, line)
		}
	}
	// warden refuses these with the equivalent key (ADR 0012 §3).
	for _, never := range []string{"--branch", "--runner", "--require-signed"} {
		if strings.Contains(line, never) {
			t.Errorf("verify passed %s: %s", never, line)
		}
	}
}

func TestExcludedMergeResultsAreNamedToWarden(t *testing.T) {
	fake := execx.NewFake().
		On("warden verify -h", execx.Response{ExitCode: 2, Stderr: equivalentHelp}).
		On("warden verify --commit", execx.Response{Stdout: lent(headSHA)})

	got := equivalentWarden(fake, "KEY1").Verify(t.Context(), "/repo", mergeSHA, []string{mergeResult}, "", "origin", "main")
	if !got.Skip() {
		t.Fatalf("verdict = %+v", got)
	}
	if line := fake.Find("warden verify --commit").String(); !strings.Contains(line, "--exclude "+mergeResult) {
		t.Errorf("verify did not exclude the ruled-out candidate: %s", line)
	}
	if bad := equivalentWarden(fake, "KEY1").Verify(t.Context(), "/repo", mergeSHA, []string{"main"}, "", "origin", "main"); bad.Skip() {
		t.Errorf("a non-commit exclusion was passed on: %+v", bad)
	}
}

// A warden older than warden#448 does not know the key. kiln never sends it
// and proves the commit.
func TestAWardenTooOldForMergeResultProofsProves(t *testing.T) {
	for name, help := range map[string]string{
		"no proof key":   "Usage of verify:\n  -commit string\n",
		"tree key alone": treeHelp + "\n",
		// "equivalent:" in another flag's usage is not the proof key's (#255
		// review): only -proof-key's own usage lists its values.
		"equivalent named elsewhere": treeHelp + "\n  -exclude string\n    \twith --proof-key equivalent: comma-separated commits ...\n" +
			"  -mode string\n    \tequivalent: a mode of another flag\n",
		// kiln#260: an -exclude scoped to the tree key alone (warden#443
		// without warden#448) cannot exclude a merge result.
		"exclude for the tree key alone": strings.Replace(equivalentHelp, "with --proof-key equivalent:", "with --proof-key tree:", 1),
	} {
		t.Run(name, func(t *testing.T) {
			fake := execx.NewFake().
				On("warden verify -h", execx.Response{ExitCode: 2, Stderr: help}).
				On("warden verify --commit", execx.Response{Stdout: lent(mergeResult)})

			got := equivalentWarden(fake, "KEY1").Verify(t.Context(), "/repo", mergeSHA, nil, "", "origin", "main")

			if got.Skip() || !strings.Contains(got.Reason, "upgrade warden") {
				t.Errorf("verdict = %+v, want a reprove that says to upgrade warden", got)
			}
			if fake.Find("warden verify --commit") != nil {
				t.Errorf("an old warden was asked for the equivalent key")
			}
		})
	}
}

// Whatever warden refuses, kiln proves: every reason is passed on.
func TestEveryRefusalProvesAndIsNamed(t *testing.T) {
	refusal := func(reasons ...string) string {
		return `{"commit":"` + mergeSHA + `","validated":false,"trusted":false,"external":false,"scope":"none",` +
			`"validated_workspaces":[],"failures":["no intact, trusted note attests this commit"],` +
			`"tree_refusals":[{"commit":"` + mergeResult + `","reasons":["` + strings.Join(reasons, `","`) + `"]}]}`
	}
	cases := map[string]execx.Response{
		"dependencies drifted": {ExitCode: 1, Stdout: refusal("dependencies drifted: package-lock.json (the checks ran on installed packages the commit's lockfiles do not specify)")},
		"commit-scoped steps":  {ExitCode: 1, Stdout: refusal("commit-scoped steps: version (declared commit_scoped:, or visibly reading the commit's id, message, author or date)")},
		"parents differ":       {ExitCode: 1, Stdout: refusal("parents differ: f00d000 has [aaaaaaa bbbbbbb], the commit has [aaaaaaa ccccccc]")},
		"tampered note":        {ExitCode: 1, Stdout: refusal("the record's signature does not verify")},
		"unsigned note":        {ExitCode: 1, Stdout: refusal("not signed by a pinned key (signer )")},
		"a re-attestation":     {ExitCode: 1, Stdout: refusal("a re-attestation, not a run")},
		"base off the branch": {ExitCode: 1, Stdout: `{"commit":"` + mergeSHA + `","validated":false,"trusted":false,"external":false,` +
			`"scope":"none","validated_workspaces":[],"failures":["the base parent ccccccc is not on origin/main's first-parent line: only a merge of the reviewed branch is covered"]}`},
	}
	wantReason := map[string]string{
		"dependencies drifted": "dependencies drifted: package-lock.json",
		"commit-scoped steps":  "commit-scoped steps: version",
		"parents differ":       "parents differ",
		"tampered note":        "signature does not verify",
		"unsigned note":        "not signed by a pinned key",
		"a re-attestation":     "a re-attestation",
		"base off the branch":  "not on origin/main's first-parent line",
	}
	for name, resp := range cases {
		t.Run(name, func(t *testing.T) {
			fake := execx.NewFake().
				On("warden verify -h", execx.Response{ExitCode: 2, Stderr: equivalentHelp}).
				On("warden verify --commit", resp)

			got := equivalentWarden(fake, "KEY1").Verify(t.Context(), "/repo", mergeSHA, nil, "", "origin", "main")

			if got.Skip() {
				t.Fatalf("lent despite %s: %+v", name, got)
			}
			if want := wantReason[name]; !strings.Contains(got.Reason, want) {
				t.Errorf("the reason does not name the refusal: %s", got.Reason)
			}
		})
	}
}

// A verdict kiln cannot read as "another commit's full, local, pinned
// proof, through the equivalent key" is no loan.
func TestAnythingButAClearLoanProves(t *testing.T) {
	verdict := func(edit func(string) string) string { return edit(lent(mergeResult)) }
	cases := map[string]execx.Response{
		"the commit's own note": {Stdout: verdict(func(s string) string {
			return strings.Replace(strings.Replace(s, `"equivalent"`, `"commit"`, 1), mergeResult, mergeSHA, 1)
		})},
		"another key":       {Stdout: verdict(func(s string) string { return strings.Replace(s, `"equivalent"`, `"tree"`, 1) })},
		"itself":            {Stdout: verdict(func(s string) string { return strings.Replace(s, mergeResult, mergeSHA, 1) })},
		"an abbreviated id": {Stdout: verdict(func(s string) string { return strings.Replace(s, mergeResult, "f00d000", 1) })},
		"untrusted":         {Stdout: verdict(func(s string) string { return strings.Replace(s, `"trusted":true`, `"trusted":false`, 1) })},
		"external":          {Stdout: verdict(func(s string) string { return strings.Replace(s, `"external":false`, `"external":true`, 1) })},
		"affected scope":    {Stdout: verdict(func(s string) string { return strings.Replace(s, `"scope":"full"`, `"scope":"affected"`, 1) })},
		"not re-checked": {Stdout: verdict(func(s string) string {
			return strings.Replace(s, `"proven_commit"`, `"not_rechecked":["version"],"proven_commit"`, 1)
		})},
		"a failed exit": {ExitCode: 1, Stdout: lent(mergeResult)},
		"no json":       {Stdout: "verified"},
	}
	for name, resp := range cases {
		t.Run(name, func(t *testing.T) {
			fake := execx.NewFake().
				On("warden verify -h", execx.Response{ExitCode: 2, Stderr: equivalentHelp}).
				On("warden verify --commit", resp)
			if got := equivalentWarden(fake, "KEY1").Verify(t.Context(), "/repo", mergeSHA, nil, "", "origin", "main"); got.Skip() {
				t.Errorf("lent: %+v", got)
			}
		})
	}
}

func TestNoPinnedKeyNoLoan(t *testing.T) {
	fake := execx.NewFake().
		On("warden verify -h", execx.Response{ExitCode: 2, Stderr: equivalentHelp}).
		On("warden verify --commit", execx.Response{Stdout: lent(mergeResult)})
	if got := equivalentWarden(fake).Verify(t.Context(), "/repo", mergeSHA, nil, "", "origin", "main"); got.Skip() || fake.Find("warden verify --commit") != nil {
		t.Errorf("lent without a pinned key: %+v", got)
	}
}

// remoteTip is the remote as boot pins it, answering for one branch.
type remoteTip struct {
	sha   string
	found bool
	err   error
	asked []string
}

func (r *remoteTip) Tip(_ context.Context, name, ref string) (string, bool, error) {
	r.asked = append(r.asked, name+" "+ref)
	return r.sha, r.found, r.err
}

// merges is a box clone holding a pull request head H, the base B it is
// updated against, M (update-branch's merge on the forge) and M′ (warden's
// merge result): same tree, same parents [H, B], other metadata.
type merges struct {
	box                  *gittest.Repo
	base, head, m, mPrim string
}

func newMerges(t *testing.T) merges {
	t.Helper()
	box := gittest.New(t)
	box.Commit("first", "README.md", "one\n")
	box.Git("checkout", "-q", "-b", "feature")
	head := box.Commit("the change", "feature.txt", "change\n")
	box.Git("checkout", "-q", "main")
	base := box.Commit("main moved", "main.txt", "moved\n")
	tree := box.Git("merge-tree", "--write-tree", head, base)
	m := box.Git("commit-tree", tree, "-p", head, "-p", base, "-m", "Merge branch 'main' into feature")
	mPrim := box.Git("-c", "user.name=warden", "commit-tree", tree, "-p", head, "-p", base, "-m", "Merge branch 'main' into feature (warden)")
	if m == mPrim {
		t.Fatal("fixture: M and M′ are the same commit")
	}
	return merges{box: box, base: base, head: head, m: m, mPrim: mPrim}
}

func (f merges) check(t *testing.T, tip RemoteTip, sha, proven string) string {
	t.Helper()
	e := NewEquivalent(execx.NewSystem(), "warden", []string{"KEY1"}, tip)
	return e.SameMerge(t.Context(), f.box.Dir, sha, proven, "origin", "main")
}

func TestKilnAcceptsTheSameMergeOfTheWatchedBranch(t *testing.T) {
	f := newMerges(t)
	tip := &remoteTip{sha: f.base, found: true}
	if why := f.check(t, tip, f.m, f.mPrim); why != "" {
		t.Fatalf("the same merge was refused: %s", why)
	}
	if len(tip.asked) != 1 || tip.asked[0] != "origin refs/heads/main" {
		t.Errorf("asked the remote %q, want origin refs/heads/main", tip.asked)
	}
	// main has moved on since: the base is still on it.
	f.box.Git("checkout", "-q", "main")
	later := f.box.Commit("later", "later.txt", "x\n")
	if why := f.check(t, &remoteTip{sha: later, found: true}, f.m, f.mPrim); why != "" {
		t.Errorf("a base main has since moved past was refused: %s", why)
	}
}

func TestKilnRefusesAnotherMerge(t *testing.T) {
	f := newMerges(t)
	onMain := &remoteTip{sha: f.base, found: true}
	tree := f.box.Git("rev-parse", f.m+"^{tree}")

	t.Run("swapped parents", func(t *testing.T) {
		swapped := f.box.Git("commit-tree", tree, "-p", f.base, "-p", f.head, "-m", "swapped")
		if why := f.check(t, onMain, f.m, swapped); !strings.Contains(why, "parents") {
			t.Errorf("swapped parents: %q", why)
		}
	})
	t.Run("another tree", func(t *testing.T) {
		other := f.box.Git("commit-tree", f.box.Git("rev-parse", f.head+"^{tree}"), "-p", f.head, "-p", f.base, "-m", "other tree")
		if why := f.check(t, onMain, f.m, other); !strings.Contains(why, "tree") {
			t.Errorf("another tree: %q", why)
		}
	})
	t.Run("one parent", func(t *testing.T) {
		squash := f.box.Git("commit-tree", tree, "-p", f.base, "-m", "squash")
		squash2 := f.box.Git("commit-tree", tree, "-p", f.base, "-m", "squash again")
		if why := f.check(t, onMain, squash, squash2); !strings.Contains(why, "parent") {
			t.Errorf("a one-parent commit: %q", why)
		}
	})
	t.Run("itself", func(t *testing.T) {
		if why := f.check(t, onMain, f.m, f.m); why == "" {
			t.Error("a commit lent its own proof through the equivalent key")
		}
	})
	t.Run("a base the watched branch never had", func(t *testing.T) {
		f.box.Git("checkout", "-q", "-b", "posing-as-main", f.head+"~0")
		crafted := f.box.Commit("crafted base", "x.txt", "x\n")
		ct := f.box.Git("merge-tree", "--write-tree", f.head, crafted)
		c1 := f.box.Git("commit-tree", ct, "-p", f.head, "-p", crafted, "-m", "M")
		c2 := f.box.Git("commit-tree", ct, "-p", f.head, "-p", crafted, "-m", "M′")
		if why := f.check(t, onMain, c1, c2); !strings.Contains(why, "first-parent") {
			t.Errorf("a crafted base: %q", why)
		}
	})
	t.Run("the remote cannot be asked", func(t *testing.T) {
		if why := f.check(t, &remoteTip{err: errors.New("unreachable")}, f.m, f.mPrim); why == "" {
			t.Error("lent without the remote's answer")
		}
		if why := f.check(t, &remoteTip{}, f.m, f.mPrim); why == "" {
			t.Error("lent although the remote has no such branch")
		}
		if why := f.check(t, nil, f.m, f.mPrim); why == "" {
			t.Error("lent with no remote pinned")
		}
	})
	t.Run("the remote's tip is not in the clone", func(t *testing.T) {
		const unknown = "0123456789abcdef0123456789abcdef01234567"
		if why := f.check(t, &remoteTip{sha: unknown, found: true}, f.m, f.mPrim); why == "" {
			t.Error("lent against a tip the clone cannot place the base on")
		}
	})
	t.Run("a commit the clone does not hold", func(t *testing.T) {
		const unknown = "0123456789abcdef0123456789abcdef01234567"
		if why := f.check(t, onMain, f.m, unknown); why == "" {
			t.Error("lent from a commit the clone does not hold")
		}
	})
}

// A replace ref in the clone (an untrusted run can write one) cannot make
// another merge read as the proven one (#241, warden ADR 0012 §3).
func TestAReplaceRefCannotForgeTheSameMerge(t *testing.T) {
	f := newMerges(t)
	f.box.Git("checkout", "-q", "-b", "posing-as-main", f.head)
	crafted := f.box.Commit("crafted base", "x.txt", "x\n")
	ct := f.box.Git("merge-tree", "--write-tree", f.head, crafted)
	forgeMerge := f.box.Git("commit-tree", ct, "-p", f.head, "-p", crafted, "-m", "a merge of a crafted base")
	// Make the forged merge read, through replace objects, as a commit with
	// M′'s tree and parents.
	lookalike := f.box.Git("commit-tree", f.box.Git("rev-parse", f.mPrim+"^{tree}"), "-p", f.head, "-p", f.base, "-m", "lookalike")
	f.box.Git("replace", forgeMerge, lookalike)
	if got := f.box.Git("show", "-s", "--format=%P", forgeMerge); got != f.head+" "+f.base {
		t.Fatalf("fixture: git without kiln's hardening does not see the replacement (parents %q)", got)
	}

	if why := f.check(t, &remoteTip{sha: f.base, found: true}, forgeMerge, f.mPrim); why == "" {
		t.Fatal("a replace ref made another merge pass as the merge result")
	}
}

// #241: the same forgery with no replace ref at all. The forged merge's
// loose object is overwritten with the lookalike's bytes, which git reads
// under the forged id without hashing them. kiln's own check reads verified
// objects only, and refuses.
func TestASubstitutedObjectCannotForgeTheSameMerge(t *testing.T) {
	f := newMerges(t)
	f.box.Git("checkout", "-q", "-b", "posing-as-main", f.head)
	crafted := f.box.Commit("crafted base", "x.txt", "x\n")
	ct := f.box.Git("merge-tree", "--write-tree", f.head, crafted)
	forgeMerge := f.box.Git("commit-tree", ct, "-p", f.head, "-p", crafted, "-m", "a merge of a crafted base")
	lookalike := f.box.Git("commit-tree", f.box.Git("rev-parse", f.mPrim+"^{tree}"), "-p", f.head, "-p", f.base, "-m", "lookalike")
	f.box.Substitute(forgeMerge, lookalike)
	if got := f.box.Git("show", "-s", "--format=%P", forgeMerge); got != f.head+" "+f.base {
		t.Fatalf("the plant did not take (parents %q)", got)
	}

	if why := f.check(t, &remoteTip{sha: f.base, found: true}, forgeMerge, f.mPrim); why == "" {
		t.Fatal("a substituted object made another merge pass as the merge result")
	}
}

// #241: the base's place on main's first-parent line is read from verified
// commits too. A commit on main's line substituted with one whose first
// parent is a crafted base must not put that base on the line.
func TestASubstitutedFirstParentLineCannotPlaceABase(t *testing.T) {
	f := newMerges(t)
	// main: first → base → next. The crafted base hangs off first.
	next := f.box.Commit("main again", "next.txt", "next\n")
	f.box.Git("checkout", "-q", "-b", "crafted", f.box.Git("rev-parse", f.base+"^"))
	crafted := f.box.Commit("crafted base", "x.txt", "x\n")
	ct := f.box.Git("merge-tree", "--write-tree", f.head, crafted)
	m := f.box.Git("commit-tree", ct, "-p", f.head, "-p", crafted, "-m", "M")
	mPrim := f.box.Git("-c", "user.name=warden", "commit-tree", ct, "-p", f.head, "-p", crafted, "-m", "M (warden)")
	// next, as git reads it, now has crafted as its first parent.
	evilNext := f.box.Git("commit-tree", f.box.Git("rev-parse", next+"^{tree}"), "-p", crafted, "-m", "main again")
	f.box.Substitute(next, evilNext)
	if got := f.box.Git("rev-list", "--first-parent", next); !strings.Contains(got, crafted) {
		t.Fatalf("the plant did not take: %s", got)
	}

	if why := f.check(t, &remoteTip{sha: next, found: true}, m, mPrim); why == "" {
		t.Fatal("a substituted commit put a crafted base on main's first-parent line")
	}
}

// A base main reaches only through a merge's second parent is not on main's
// first-parent line: it was never main's tip, so a merge of it is not "the
// update of this pull request against main" (ADR 0016 §2, warden ADR 0012
// §3; #255 review).
func TestKilnRefusesABaseOffMainsFirstParentLine(t *testing.T) {
	f := newMerges(t)
	// A side branch, merged into main with --no-ff: its commit is an
	// ancestor of main's tip only through the merge's second parent.
	f.box.Git("checkout", "-q", "-b", "side", f.base)
	side := f.box.Commit("on a side branch", "side.txt", "side\n")
	f.box.Git("checkout", "-q", "main")
	f.box.Commit("main again", "again.txt", "again\n")
	f.box.Git("merge", "-q", "--no-ff", "-m", "merge side", "side")
	tip := f.box.Head()
	if f.box.Git("rev-parse", tip+"^2") != side {
		t.Fatal("fixture: the side commit is not the merge's second parent")
	}
	tree := f.box.Git("merge-tree", "--write-tree", f.head, side)
	c := f.box.Git("commit-tree", tree, "-p", f.head, "-p", side, "-m", "M")
	p := f.box.Git("commit-tree", tree, "-p", f.head, "-p", side, "-m", "M′")

	if why := f.check(t, &remoteTip{sha: tip, found: true}, c, p); !strings.Contains(why, "first-parent") {
		t.Errorf("a base main reaches only through a second parent: %q, want a first-parent refusal", why)
	}
	// The base itself on the first-parent line still stands.
	if why := f.check(t, &remoteTip{sha: tip, found: true}, f.m, f.mPrim); why != "" {
		t.Errorf("a base on main's first-parent line was refused: %s", why)
	}
}

// GitHub signs the merges update-branch makes. A box whose git shows
// signatures in its log output must still read their tree and parents
// (#255 review).
func TestASignedMergeIsReadWhereGitShowsSignatures(t *testing.T) {
	f := newMerges(t)
	keyDir := t.TempDir()
	key := keyDir + "/forge"
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "forge", "-f", key).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v %s", err, out)
	}
	tree := f.box.Git("rev-parse", f.m+"^{tree}")
	signed := f.box.Git("-c", "gpg.format=ssh", "-c", "user.signingkey="+key,
		"commit-tree", "-S", tree, "-p", f.head, "-p", f.base, "-m", "Merge branch 'main' into feature (signed by the forge)")
	if !strings.Contains(f.box.Git("cat-file", "commit", signed), "gpgsig") {
		t.Fatal("fixture: the forge's merge is not signed")
	}
	global := keyDir + "/gitconfig"
	if err := os.WriteFile(global, []byte("[log]\n\tshowSignature = true\n[gpg]\n\tformat = ssh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)

	if why := f.check(t, &remoteTip{sha: f.base, found: true}, signed, f.mPrim); why != "" {
		t.Errorf("a signed update-branch merge was refused: %s", why)
	}
}
