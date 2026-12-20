package provenance

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/runnerid"
)

const (
	mergeSHA  = "c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00"
	headSHA   = "beef0000beef0000beef0000beef0000beef0000"
	runnerKey = "kiln-runner-v1:sha256:feed"
	// bareTreeHelp is the line of `warden verify -h` a warden with tree
	// proofs prints; treeHelp adds warden#465's pins, which kiln needs to
	// lend anything (#269).
	bareTreeHelp = "  -proof-key string\n    \tcommit: accept only the commit's own note; tree: also accept ..."
	treeHelp     = bareTreeHelp + "\n" + pinHelp
)

// treeWarden is the tree key over fake, pinned to a fixed basis.
func treeWarden(fake *execx.Fake, keys ...string) *Tree {
	t := NewTree(fake, "warden", keys, runnerid.Identity{}, nil)
	t.basis = (&fixedBasis{b: Basis{Anchor: anchorSHA, PushBase: pushBaseSHA}}).of
	return t
}

// reused is warden lending proven's proof, resting on treeWarden's pins.
func reused(proven string) string {
	return reusedPinned(proven, echoed(anchorSHA, "caller", pushBaseSHA, "caller"))
}

func reusedBare(proven string) string {
	return `{"commit":"` + mergeSHA + `","validated":true,"trusted":true,"external":false,"scope":"full",` +
		`"validated_workspaces":[],"proof_key":"tree","proven_commit":"` + proven + `"}`
}

func refused(reasons ...string) execx.Response {
	return execx.Response{ExitCode: 1, Stdout: `{"commit":"` + mergeSHA + `","validated":false,"trusted":false,` +
		`"external":false,"scope":"none","validated_workspaces":[],"failures":["no intact, trusted note attests this commit"],` +
		`"tree_refusals":[{"commit":"` + headSHA + `","reasons":["` + strings.Join(reasons, `","`) + `"]}]}`}
}

func TestAnExactTreeAndRunnerMatchIsReused(t *testing.T) {
	fake := execx.NewFake().
		On("warden verify -h", execx.Response{ExitCode: 2, Stderr: treeHelp}).
		On("warden verify --commit", execx.Response{Stdout: reused(headSHA)})

	got := treeWarden(fake, "KEY1").Verify(t.Context(), "/repo", mergeSHA, runnerKey, nil, "", "origin", "main", "")

	if !got.Skip() || got.ProvenCommit != headSHA {
		t.Fatalf("verdict = %+v, want skipped, proven by %s", got, headSHA)
	}
	if !strings.Contains(got.Reason, headSHA[:7]) {
		t.Errorf("the reason does not name the proven commit: %s", got.Reason)
	}
	line := fake.Find("warden verify --commit").String()
	for _, want := range []string{
		"--commit " + mergeSHA, "--proof-key tree", "--branch HEAD", "--runner " + runnerKey, "--key KEY1", "--json",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("verify missing %q: %s", want, line)
		}
	}
}

func TestEveryRefusalFallsBackToTheGate(t *testing.T) {
	for name, resp := range map[string]execx.Response{
		"runner changed":         refused("fingerprint differs: runner"),
		"policy changed":         refused("fingerprint differs: policy_digest"),
		"toolchain changed":      refused("fingerprint differs: tools"),
		"commit-scoped step":     refused("step credentials is commit-scoped"),
		"fork proof, unpinned":   refused("signer is not pinned"),
		"no proof of the tree":   {ExitCode: 1, Stdout: `{"validated":false,"failures":["no intact, trusted note attests this commit"]}`},
		"unreadable answer":      {Stdout: "validated c0ffee — proven by beef"},
		"warden broke":           {ExitCode: 2, Stderr: "warden: --proof-key tree needs --runner"},
		"no proven commit named": {Stdout: strings.Replace(reused(headSHA), headSHA, "", 1)},
		"an external run":        {Stdout: strings.Replace(reused(headSHA), `"external":false`, `"external":true`, 1)},
		"an affected scope":      {Stdout: strings.Replace(reused(headSHA), `"scope":"full"`, `"scope":"affected"`, 1)},
		"untrusted":              {Stdout: strings.Replace(reused(headSHA), `"trusted":true`, `"trusted":false`, 1)},
		// warden#436 / ADR 0011: a relocated proof whose commit-scoped steps
		// were not re-run on this commit is not proven, whatever else the
		// answer says.
		"commit-scoped steps not rechecked": {Stdout: strings.Replace(reused(headSHA), `"proven_commit"`,
			`"not_rechecked":["credentials"],"proven_commit"`, 1)},
		"the commit's own note": {Stdout: strings.Replace(reused(mergeSHA), `"proof_key":"tree"`, `"proof_key":"commit"`, 1)},
	} {
		t.Run(name, func(t *testing.T) {
			fake := execx.NewFake().
				On("warden verify -h", execx.Response{ExitCode: 2, Stderr: treeHelp}).
				On("warden verify --commit", resp)
			got := treeWarden(fake, "KEY1").Verify(t.Context(), "/repo", mergeSHA, runnerKey, nil, "", "origin", "main", "")
			if got.Skip() || got.Decision != ports.DecisionReprove {
				t.Fatalf("verdict = %+v, want reprove", got)
			}
			if got.Reason == "" {
				t.Error("a refusal with no reason")
			}
			if !fake.Ran("warden verify --commit") {
				t.Errorf("refused before asking warden: %s", got.Reason)
			}
		})
	}
}

func TestARefusalSaysWhy(t *testing.T) {
	fake := execx.NewFake().
		On("warden verify -h", execx.Response{ExitCode: 2, Stderr: treeHelp}).
		On("warden verify --commit", refused("fingerprint differs: runner"))
	got := treeWarden(fake, "KEY1").Verify(t.Context(), "/repo", mergeSHA, runnerKey, nil, "", "origin", "main", "")
	if !strings.Contains(got.Reason, "runner") || !strings.Contains(got.Reason, headSHA[:7]) {
		t.Errorf("reason %q does not say which proof was refused and why", got.Reason)
	}
}

func TestNoPinnedKeyNoTreeReuse(t *testing.T) {
	fake := execx.NewFake()
	got := treeWarden(fake).Verify(t.Context(), "/repo", mergeSHA, runnerKey, nil, "", "origin", "main", "")
	if got.Skip() {
		t.Fatal("reused a proof with no pinned signer")
	}
	if fake.Ran("warden") {
		t.Errorf("asked warden anyway: %s", fake.Transcript())
	}
}

func TestNoRunnerNoTreeReuse(t *testing.T) {
	fake := execx.NewFake().On("warden verify", execx.Response{Stdout: reused(headSHA)})
	if got := treeWarden(fake, "KEY1").Verify(t.Context(), "/repo", mergeSHA, " ", nil, "", "origin", "main", ""); got.Skip() {
		t.Fatal("reused a proof under an empty runner identity")
	}
}

func TestAWardenWithoutTreeProofsMeansTheCommitKey(t *testing.T) {
	// warden prints its flags on -h and exits 2; an older one has no
	// -proof-key among them.
	fake := execx.NewFake().On("warden verify -h", execx.Response{ExitCode: 2, Stderr: "Usage of verify:\n  -commit string\n"})
	_, err := treeWarden(fake, "KEY1").RunnerID(t.Context(), config.Default(), trusting)
	if !errors.Is(err, ErrTreeProofsUnsupported) {
		t.Fatalf("err = %v, want ErrTreeProofsUnsupported", err)
	}
}

func TestAMissingWardenMeansTheCommitKey(t *testing.T) {
	fake := execx.NewFake().Absent("warden")
	if _, err := treeWarden(fake, "KEY1").RunnerID(t.Context(), config.Default(), trusting); err == nil {
		t.Fatal("no warden, still a runner identity")
	}
}

func TestAWardenWithTreeProofsGetsTheBoxIdentity(t *testing.T) {
	fake := execx.NewFake().On("warden verify -h", execx.Response{ExitCode: 2, Stderr: treeHelp})
	bin := filepath.Join(t.TempDir(), "warden")
	if err := os.WriteFile(bin, []byte("warden\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	tree := NewTree(fake, "warden", []string{"KEY1"}, runnerid.Identity{
		KilnVersion: "test", Platform: "darwin/arm64", Warden: "warden",
		Environ:  func(isolation.Policy) []string { return []string{"PATH=/usr/bin"} },
		LookPath: func(string) (string, error) { return bin, nil },
	}, nil)
	id, err := tree.RunnerID(t.Context(), config.Default(), trusting)
	if err != nil || !strings.HasPrefix(id, runnerid.Prefix) {
		t.Fatalf("RunnerID = %q, %v; want a %s digest", id, err, runnerid.Prefix)
	}
}

// excludeHelp is the line of `warden verify -h` a warden with --exclude
// prints (kiln#216).
const excludeHelp = treeHelp + "\n  -exclude string\n    \twith --proof-key tree: comma-separated commits whose proofs not to lend ..."

func TestAnExcludedCandidateIsPassedToWarden(t *testing.T) {
	fake := execx.NewFake().
		On("warden verify -h", execx.Response{ExitCode: 2, Stderr: excludeHelp}).
		On("warden verify --commit", execx.Response{Stdout: reused(headSHA)})
	const other = "f1f1f1f1f1f1f1f1f1f1f1f1f1f1f1f1f1f1f1f1"
	got := treeWarden(fake, "KEY1").Verify(t.Context(), "/repo", mergeSHA, runnerKey, []string{other, "5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e"}, "", "origin", "main", "")
	if !got.Skip() || got.ProvenCommit != headSHA {
		t.Fatalf("verdict = %+v", got)
	}
	if line := fake.Find("warden verify --commit").String(); !strings.Contains(line, "--exclude "+other+",5e5e5e5e") {
		t.Errorf("verify does not exclude the candidates: %s", line)
	}
}

// A warden before kiln#216 would reject --exclude, or with a flag of another
// meaning, misread it: kiln does not ask it, and the search ends.
func TestAWardenWithoutExcludeIsNotAskedToExclude(t *testing.T) {
	fake := execx.NewFake().
		On("warden verify -h", execx.Response{ExitCode: 2, Stderr: treeHelp}).
		On("warden verify --commit", execx.Response{Stdout: reused(headSHA)})
	got := treeWarden(fake, "KEY1").Verify(t.Context(), "/repo", mergeSHA, runnerKey, []string{headSHA}, "", "origin", "main", "")
	if got.Skip() {
		t.Fatalf("lent a proof while unable to exclude: %+v", got)
	}
	if fake.Ran("warden verify --commit") {
		t.Errorf("asked warden to verify anyway: %s", fake.Transcript())
	}
	if !strings.Contains(got.Reason, "--exclude") {
		t.Errorf("reason %q does not say warden lacks --exclude", got.Reason)
	}
}

// A candidate id is never passed on unchecked: one that is not a full commit
// id could be read by warden as something else.
func TestAMalformedExclusionIsRefused(t *testing.T) {
	fake := execx.NewFake().On("warden verify -h", execx.Response{ExitCode: 2, Stderr: excludeHelp})
	for _, bad := range []string{"", "HEAD", "--all", headSHA[:12]} {
		if got := treeWarden(fake, "KEY1").Verify(t.Context(), "/repo", mergeSHA, runnerKey, []string{bad}, "", "origin", "main", ""); got.Skip() {
			t.Errorf("exclusion %q: lent %+v", bad, got)
		}
	}
	if fake.Ran("warden verify --commit") {
		t.Errorf("asked warden with a malformed exclusion: %s", fake.Transcript())
	}
}

// The flags are read once per run: RunnerID asks, and every excluding verify
// of that run uses the answer.
func TestTheFlagsAreAskedOncePerRun(t *testing.T) {
	fake := execx.NewFake().
		On("warden verify -h", execx.Response{ExitCode: 2, Stderr: excludeHelp}).
		On("warden verify --commit", execx.Response{Stdout: reused(headSHA)})
	tree := treeWarden(fake, "KEY1")
	if err := tree.supported(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, ex := range [][]string{{mergeSHA}, {mergeSHA, headSHA}} {
		if got := tree.Verify(t.Context(), "/repo", mergeSHA, runnerKey, ex, "", "origin", "main", ""); !got.Skip() {
			t.Fatalf("verdict = %+v", got)
		}
	}
	if n := fake.Count("warden verify -h"); n != 1 {
		t.Errorf("asked for the flags %d times, want once per run", n)
	}
}

func TestOnlyAFlagLineDefinesAFlag(t *testing.T) {
	for _, c := range []struct {
		usage string
		want  bool
	}{
		{"Usage of verify:\n  -exclude string\n    \tcommits not to lend", true},
		{"  -exclude\n    \ta boolean flag", true},
		{"  -excluded-paths string\n    \tpaths", false},
		{"  -key string\n    \tsee -exclude for candidates", false},
		{"warden: unknown flag -exclude", false},
		{"", false},
	} {
		if got := hasFlag(c.usage, "exclude"); got != c.want {
			t.Errorf("hasFlag(%q) = %v, want %v", c.usage, got, c.want)
		}
	}
}

// wardenMainHelp is `warden verify -h` from warden after warden#448 and
// before a tree-key --exclude (warden#443): -exclude is the equivalent
// key's alone, and warden refuses it with --proof-key tree (kiln#260).
const wardenMainHelp = treeHelp + "\n  -exclude string\n    \twith --proof-key equivalent: comma-separated commits whose proofs not to lend, ruled out by the caller; the next candidate is tried\n" +
	"  -json\n    \temit the verdict as JSON\n"

// kiln#260: an -exclude flag that warden scopes to another proof key is not
// one the tree key may send. kiln does not ask, and the search ends at the
// first candidate, as with a warden that has no -exclude at all.
func TestAnExcludeForAnotherKeyIsNotSentWithTheTreeKey(t *testing.T) {
	fake := execx.NewFake().
		On("warden verify -h", execx.Response{ExitCode: 2, Stderr: wardenMainHelp}).
		On("warden verify --commit", execx.Response{ExitCode: 2, Stderr: "warden: --exclude applies only with --proof-key equivalent"})

	got := treeWarden(fake, "KEY1").Verify(t.Context(), "/repo", mergeSHA, runnerKey, []string{headSHA}, "", "origin", "main", "")

	if got.Skip() || !strings.Contains(got.Reason, "--exclude") {
		t.Errorf("verdict = %+v, want a reprove that says warden cannot exclude for the tree key", got)
	}
	if fake.Ran("warden verify --commit") {
		t.Errorf("sent --exclude with the tree key to a warden that scopes it to another key: %s", fake.Transcript())
	}
}

// Every way a warden can scope -exclude to the tree key, alone or with
// another, is read as support; any other scope is not.
func TestExcludeSupportIsReadPerProofKey(t *testing.T) {
	for _, c := range []struct {
		usage            string
		tree, equivalent bool
	}{
		{"  -exclude string\n    \twith --proof-key tree: commits not to lend", true, false},
		{"  -exclude string\n    \twith --proof-key equivalent: commits not to lend", false, true},
		{"  -exclude string\n    \twith --proof-key tree or equivalent: commits not to lend", true, true},
		// warden's own words, verbatim: warden#443 (199eda8) scopes it to both
		// keys, warden#448 (96d1276, before #443) to the equivalent key alone
		// (kiln#256).
		{"  -exclude string\n    \twith --proof-key tree or equivalent: comma-separated commits whose proofs not to lend, " +
			"ruled out by the caller (kiln#216); the next candidate is tried. Each is resolved like --commit, read " +
			"hash-verified, and must name a commit, or the verify fails. With --note-object the only candidate is the " +
			"commit the pinned note attests: excluding it lends nothing, it never falls through to another note", true, true},
		{"  -exclude string\n    \twith --proof-key equivalent: comma-separated commits whose proofs not to lend, " +
			"ruled out by the caller; the next candidate is tried", false, true},
		{"  -exclude string\n    \twith --proof-key equivalent or tree: commits not to lend", true, true},
		{"  -exclude string\n    \twith --proof-key tree, equivalent: commits not to lend", true, true},
		// A key named only in the description, not the scope, is not one.
		{"  -exclude string\n    \twith --proof-key equivalent: commits a tree proof would not lend", false, true},
		{"  -exclude string\n    \tcommits not to lend", false, false},
		{"  -exclude string\n    \twith --proof-key treeish: commits not to lend", false, false},
		{"  -key string\n    \twith --proof-key tree: see -exclude", false, false},
		{"", false, false},
	} {
		if got := serves(c.usage, "exclude", "tree"); got != c.tree {
			t.Errorf("tree: serves(%q, exclude) = %v, want %v", c.usage, got, c.tree)
		}
		if got := serves(c.usage, "exclude", "equivalent"); got != c.equivalent {
			t.Errorf("equivalent: serves(%q, exclude) = %v, want %v", c.usage, got, c.equivalent)
		}
	}
}

// #241: kiln's own tree check reads verified commit objects. A commit whose
// object was substituted with one naming the proven commit's tree is
// refused, where warden, reading the clone, sees the trees equal.
func TestSameTreeReadsVerifiedCommits(t *testing.T) {
	repo := gittest.New(t)
	proven := repo.Commit("proven", "app.txt", "proven\n")
	same := repo.Git("commit-tree", repo.Git("rev-parse", proven+"^{tree}"), "-p", proven, "-m", "same tree")
	other := repo.Commit("other", "app.txt", "other\n")
	tree := treeWarden(execx.NewFake(), "KEY1")
	tree.Runner = execx.NewSystem()

	if why := tree.SameTree(t.Context(), repo.Dir, same, proven); why != "" {
		t.Errorf("the same tree refused: %s", why)
	}
	if why := tree.SameTree(t.Context(), repo.Dir, other, proven); why == "" {
		t.Error("another tree accepted")
	}
	lookalike := repo.Git("commit-tree", repo.Git("rev-parse", proven+"^{tree}"), "-p", proven, "-m", "lookalike of other")
	repo.Substitute(other, lookalike)
	if got := repo.Git("log", "-1", "--format=%T", other); got != repo.Git("rev-parse", proven+"^{tree}") {
		t.Fatalf("the plant did not take: %s", got)
	}
	if why := tree.SameTree(t.Context(), repo.Dir, other, proven); why == "" {
		t.Error("a substituted commit passed as the proven commit's tree")
	}
}
