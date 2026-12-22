package provenance

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/prove"
	"go.klarlabs.de/kiln/internal/infrastructure/remoteref"
	"go.klarlabs.de/kiln/internal/infrastructure/runnerid"
)

// treeGate is a gate warden can reuse across an identical tree: one step
// whose command is a direct executable that reads only the tree.
const treeGate = "hooks: { pre_push: true }\nsteps: { pre_push: [lint] }\ncommands: { lint: \"true\" }\nrules: []\n"

// TestTreeProofsWithARealWarden runs kiln's prover and tree verifier against
// a real warden with tree-scoped proofs (warden ADR 0010), on the case #191 exists
// for: a proven pull request head, then an up-to-date merge with its tree.
//
// Opt-in: KILN_TEST_WARDEN names the warden binary. Unset, it skips, so the
// suite does not depend on which warden a machine has installed.
func TestTreeProofsWithARealWarden(t *testing.T) {
	bin := os.Getenv("KILN_TEST_WARDEN")
	if bin == "" {
		t.Skip("KILN_TEST_WARDEN is not set")
	}
	// warden's key and git's configuration are the test's own.
	t.Setenv("WARDEN_CONFIG_DIR", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")

	origin := gittest.New(t)
	origin.Write(".warden.yaml", treeGate)
	origin.Commit("base", "README.md", "base\n")
	box := origin.Clone(t)
	sys := execx.NewSystem()
	prover := prove.NewWarden(sys, bin, "nox")
	const runner = "kiln-runner-v1:sha256:integration"

	gate := func(sha string, policy isolation.Policy) {
		t.Helper()
		err := prover.Prove(t.Context(), ports.ProveRequest{RepoDir: box.Dir, SHA: sha, Policy: policy, TreeRunner: runner})
		if err != nil && !errors.Is(err, ports.ErrGatePassedUnpublished) {
			t.Fatalf("gate %s: %v", sha[:7], err)
		}
	}
	merge := func(branch string) string {
		t.Helper()
		box.Git("checkout", "-q", "main")
		box.Git("merge", "-q", "--no-ff", "-m", "merge "+branch, branch)
		return box.Head()
	}

	// The pull request head, proved as a trusted head.
	box.Git("checkout", "-q", "-b", "feature")
	head := box.Commit("the change", "feature.txt", "change\n")
	gate(head, isolation.For(isolation.EventPush, false))
	key := fingerprint(t, bin)
	merged := merge("feature")
	if box.Git("rev-parse", merged+"^{tree}") != box.Git("rev-parse", head+"^{tree}") {
		t.Fatal("fixture: the merge does not have the head's tree")
	}

	// The watched branch on the pinned remote: origin's main (#269).
	watchedRemote := remoteref.Remote{Name: "origin", URL: origin.Dir, Runner: sys}
	// What warden itself printed for each verify kiln ran: kiln keeps
	// command output out of its reasons (#307), so the cause of a refusal
	// is read here, from warden, not from kiln's verdict.
	rec := &verifyRecorder{Runner: sys}
	tree := NewTree(rec, bin, []string{key}, noIdentity, watchedRemote)
	if err := tree.supported(t.Context()); err != nil {
		t.Fatalf("this warden has no tree proofs: %v", err)
	}
	// A warden that cannot be pinned to the watched branch (before
	// warden#465) lends nothing (#269).
	if why := pinsHelp(tree.usage(t.Context()), "tree", bin, true); why != "" {
		if got := tree.Verify(t.Context(), box.Dir, merged, runner, nil, "", "origin", "main", ""); got.Skip() || !strings.Contains(got.Reason, "warden#465") {
			t.Fatalf("a warden that cannot be pinned: %+v; want nothing lent, naming warden#465", got)
		}
		t.Logf("%s cannot be pinned: nothing lent, as it should; the rest needs warden#465", bin)
		return
	}
	got := tree.Verify(t.Context(), box.Dir, merged, runner, nil, "", "origin", "main", "")
	if !got.Skip() || got.ProvenCommit != head {
		t.Fatalf("the merge of a proven head was not covered: %+v", got)
	}
	// warden#460: the clone's refs moved by an untrusted run (origin/main
	// back to the base) change nothing: the verify is pinned to origin's
	// own tip and the merge base with it, and warden says it judged those.
	realMain := box.Git("rev-parse", "refs/remotes/origin/main")
	box.Git("update-ref", "refs/remotes/origin/main", box.Git("rev-parse", merged+"^1"))
	if moved := tree.Verify(t.Context(), box.Dir, merged, runner, nil, "", "origin", "main", ""); !moved.Skip() || moved.ProvenCommit != head {
		t.Errorf("with the clone's origin/main moved: %+v; want the same loan, pinned to the remote's tip", moved)
	}
	box.Git("update-ref", "refs/remotes/origin/main", realMain)
	help, err := tree.verifyHelp(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	assertPinned(t, box.Git("notes", "--ref", "warden", "list", head), head, help, "tree",
		func(note string) ports.ProvenanceResult {
			return tree.Verify(t.Context(), box.Dir, merged, runner, nil, note, "origin", "main", "")
		})
	// The caller ruled the head's proof out (kiln#216): nothing else has the
	// tree yet, so nothing stands.
	if excluded := tree.Verify(t.Context(), box.Dir, merged, runner, []string{head}, "", "origin", "main", ""); excluded.Skip() {
		t.Errorf("an excluded proof was lent: %+v", excluded)
	}
	// A second commit with the tree, proven too: with either excluded, the
	// other stands. Only a warden whose -exclude serves the tree key
	// (warden#443) can be asked; with any other, kiln does not send the
	// flag and says so itself, and the search ends at the first candidate
	// (kiln#260).
	//
	// Which branch runs is warden's answer, not kiln's reading of its help:
	// warden is asked directly whether it takes --exclude with the tree key
	// (kiln#256). A kiln that misread a warden that can as one that cannot
	// would otherwise pass here, its tree search silently gone.
	takes := wardenTakesTreeExclude(t, bin, box.Dir, merged, head, runner, key)
	if got := tree.canExclude(t.Context()); got != takes {
		t.Fatalf("kiln reads %s as taking --exclude with the tree key: %v; warden itself: %v", bin, got, takes)
	}
	if takes {
		box.Git("checkout", "-q", "feature")
		box.Git("commit", "-q", "--allow-empty", "--no-verify", "-m", "same tree again")
		again := box.Head()
		gate(again, isolation.For(isolation.EventPush, false))
		box.Git("checkout", "-q", "main")
		for ex, want := range map[string]string{head: again, again: head} {
			if got := tree.Verify(t.Context(), box.Dir, merged, runner, []string{ex}, "", "origin", "main", ""); !got.Skip() || got.ProvenCommit != want {
				t.Errorf("excluding %s: %+v; want the proof of %s", ex[:7], got, want[:7])
			}
		}
		if both := tree.Verify(t.Context(), box.Dir, merged, runner, []string{head, again}, "", "origin", "main", ""); both.Skip() {
			t.Errorf("both candidates excluded, still lent: %+v", both)
		}
	} else {
		t.Logf("%s verify has no --exclude for the tree key: checking that kiln does not send it", bin)
		if ex := tree.Verify(t.Context(), box.Dir, merged, runner, []string{head}, "", "origin", "main", ""); ex.Skip() ||
			!strings.Contains(ex.Reason, "no --exclude for the tree key") {
			t.Errorf("excluding with a warden that cannot: %+v; want kiln's own refusal, the flag never sent", ex)
		}
	}
	if other := tree.Verify(t.Context(), box.Dir, merged, runner+"-changed", nil, "", "origin", "main", ""); other.Skip() {
		t.Errorf("a changed runner identity still reused the proof: %+v", other)
	}
	if unpinned := NewTree(sys, bin, []string{"0000000000000000"}, noIdentity, watchedRemote).Verify(t.Context(), box.Dir, merged, runner, nil, "", "origin", "main", ""); unpinned.Skip() {
		t.Errorf("a proof signed by an unpinned key was reused: %+v", unpinned)
	}

	// A fork's head, gated as one (and asked for a tree scope anyway): its
	// merge must not be covered.
	box.Git("checkout", "-q", "-b", "fork", "main")
	forkHead := box.Commit("a fork's change", "fork.txt", "fork\n")
	gate(forkHead, isolation.For(isolation.EventPullRequest, true))
	if fork := tree.Verify(t.Context(), box.Dir, merge("fork"), runner, nil, "", "origin", "main", ""); fork.Skip() {
		t.Errorf("a fork's proof stood for its merge: %+v", fork)
	}

	// kiln#239, warden#455: the pinned note's loose object swapped for
	// another trusted note's, one of a commit with the same tree. git does
	// not hash-check what it reads, so only warden checking the bytes against
	// the pinned id keeps the loan off note B.
	if !strings.Contains(flagUsage(help, "note-object"), "hash-verified") {
		return
	}
	box.Git("checkout", "-q", "feature")
	box.Git("commit", "-q", "--allow-empty", "--no-verify", "-m", "same tree, another note")
	other := box.Head()
	gate(other, isolation.For(isolation.EventPush, false))
	box.Git("checkout", "-q", "main")
	pinned, planted := box.Git("notes", "--ref", "warden", "list", head), box.Git("notes", "--ref", "warden", "list", other)
	box.Substitute(pinned, planted)
	if box.Git("cat-file", "blob", pinned) != box.Git("cat-file", "blob", planted) {
		t.Fatal("fixture: git does not read the planted note under the pinned id")
	}
	swapped := tree.Verify(t.Context(), box.Dir, merged, runner, nil, pinned, "origin", "main", "")
	if swapped.Skip() {
		t.Errorf("lent from another note planted under the pinned id %s: %+v", pinned[:7], swapped)
	}
	said := rec.last
	if !strings.Contains(said.args, "--note-object "+pinned) {
		t.Fatalf("the last verify kiln ran was not the pinned one: %s", said.args)
	}
	if !strings.Contains(said.output, "hash") {
		t.Errorf("refused, but warden did not name the planted bytes: %s\n%s", said.args, said.output)
	}
	if strings.Contains(swapped.Reason, said.output) {
		t.Errorf("warden's output reached kiln's reason (#307): %s", swapped.Reason)
	}
}

// verifyRecorder runs commands as Runner does and keeps what warden printed
// for the last `warden verify --commit` it ran.
type verifyRecorder struct {
	execx.Runner
	last struct{ args, output string }
}

func (r *verifyRecorder) Run(ctx context.Context, c execx.Cmd) (execx.Result, error) {
	res, err := r.Runner.Run(ctx, c)
	if len(c.Args) > 1 && c.Args[0] == "verify" && c.Args[1] == "--commit" {
		r.last.args = strings.Join(c.Args, " ")
		r.last.output = res.Stdout + res.Stderr
		if err != nil {
			r.last.output += err.Error()
		}
	}
	return res, err
}

// assertPinned checks a verify pinned to the proven commit's note object
// (kiln#239) against a real warden. One that takes --note-object lends the
// proof from that object and names it back, and lends nothing from another
// object (the proven commit itself). One that does not lends nothing at all.
//
// A warden whose help defines -note-object must be read as taking it for
// key: otherwise this would check only the path that lends nothing.
func assertPinned(t *testing.T, note, proven, help, key string, verify func(note string) ports.ProvenanceResult) {
	t.Helper()
	takesPin := serves(help, "note-object", key)
	if hasFlag(help, "note-object") && !takesPin {
		t.Errorf("warden defines -note-object, and kiln does not read it as serving the %s key:\n%s", key, flagUsage(help, "note-object"))
	}
	hashVerifies := strings.Contains(flagUsage(help, "note-object"), "hash-verified")
	got := verify(note)
	switch {
	case !takesPin:
		if got.Skip() || !strings.Contains(got.Reason, "--note-object") {
			t.Errorf("a warden without --note-object: %+v; want nothing lent, naming the flag", got)
		}
		return
	case !hashVerifies:
		// warden#449 before #455: it pins, but reads the object unverified.
		if got.Skip() || !strings.Contains(got.Reason, "hash-verify") {
			t.Errorf("a warden that does not hash-verify the pin: %+v; want nothing lent, saying so", got)
		}
		return
	}
	if !got.Skip() || got.ProvenCommit != proven || got.ProvenNote != note {
		t.Errorf("pinned to %s: %+v; want the proof of %s, from that note", note[:7], got, proven[:7])
	}
	if other := verify(proven); other.Skip() {
		t.Errorf("pinned to an object that is no note: %+v", other)
	}
}

// fingerprint is the signing key warden minted for the test.
func fingerprint(t *testing.T, bin string) string {
	t.Helper()
	res, err := execx.NewSystem().Run(t.Context(), execx.Cmd{Name: bin, Args: []string{"key", "show"}})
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

// noIdentity is for calls that never derive one.
var noIdentity = runnerid.Identity{}

// wardenTakesTreeExclude asks warden itself, not its help, whether a
// tree-keyed verify takes --exclude: a warden that does not refuses the
// flag as a usage error (exit 2), naming it; one that does answers with a
// verdict. Anything else fails the test.
func wardenTakesTreeExclude(t *testing.T, bin, dir, commit, exclude, runner, key string) bool {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), bin, "verify", "--commit", commit, "--proof-key", "tree",
		"--branch", gateBranch, "--runner", runner, "--key", key, "--json", "--exclude", exclude)
	cmd.Dir = dir
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 2 && strings.Contains(stderr.String(), "exclude") {
		t.Logf("%s refuses --exclude with the tree key: %s", bin, strings.TrimSpace(stderr.String()))
		return false
	}
	var verdict map[string]any
	if jerr := json.Unmarshal([]byte(stdout.String()), &verdict); jerr != nil {
		t.Fatalf("%s verify --exclude: neither a usage refusal nor a verdict: %v\n%s\n%s", bin, err, stdout.String(), stderr.String())
	}
	return true
}
