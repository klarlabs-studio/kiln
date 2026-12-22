package provenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/gitobj"
)

// RemoteTip asks the remote itself which commit a ref names (#220):
// remoteref.Remote, as boot pins it.
type RemoteTip interface {
	Tip(ctx context.Context, name, ref string) (string, bool, error)
}

// Equivalent is the proof key `equivalent` (ports.EquivalentProofs, kiln ADR
// 0016), through the warden CLI and kiln's own git.
type Equivalent struct {
	Runner execx.Runner
	// Binary is the warden executable (KILN_WARDEN).
	Binary string
	// TrustedKeys are the operator-pinned signers (KILN_TRUSTED_KEYS). The
	// equivalent key never reads a roster from the checkout under test.
	TrustedKeys []string
	// RetiredKeys are the operator-pinned retired signers
	// (KILN_RETIRED_KEYS, #323), each fingerprint@last_signed, passed as
	// --retired-key when warden takes it.
	RetiredKeys []string
	// Warn says, once, that warden cannot take RetiredKeys.
	Warn    func(string)
	retired retiredPins
	// Remote answers which commit the watched branch names now. Nil
	// refuses every loan: the base parent cannot be placed.
	Remote RemoteTip

	// basis pins each verify to the watched branch's tip (#269):
	// watchedBasis of Remote, when it can fetch.
	basis basisFunc
}

// NewEquivalent builds the equivalence verifier.
func NewEquivalent(r execx.Runner, binary string, trustedKeys []string, remote RemoteTip) *Equivalent {
	if binary == "" {
		binary = "warden"
	}
	e := &Equivalent{Runner: r, Binary: binary, TrustedKeys: trustedKeys, Remote: remote}
	if w, ok := remote.(WatchedRemote); ok {
		e.basis = watchedBasis{Runner: r, Remote: w}.of
	}
	return e
}

// errEquivalentUnsupported reports a warden older than warden#448, which
// would reject --proof-key equivalent.
var errEquivalentUnsupported = errors.New("warden has no merge-result proofs (warden ADR 0012)")

// supported asks warden for its verify flags, on every run, so an upgrade
// or a downgrade of the box's warden takes effect at the next one. A warden
// that knows the key names it in -proof-key's usage, and takes --exclude for
// it (kiln#260). It returns the usage text, so the caller reads its other
// flags without asking again.
func (e *Equivalent) supported(ctx context.Context) (string, error) {
	text, err := (&Tree{Runner: e.Runner, Binary: e.Binary}).verifyHelp(ctx)
	if err != nil {
		return "", fmt.Errorf("%w: %s could not be asked: %w", errEquivalentUnsupported, e.Binary, err)
	}
	if !strings.Contains(flagUsage(text, "proof-key"), "equivalent:") || !serves(text, "exclude", "equivalent") {
		return "", fmt.Errorf("%w: %s verify has no --proof-key equivalent; upgrade warden", errEquivalentUnsupported, e.Binary)
	}
	return text, nil
}

// flagUsage is the usage a Go flag usage text gives for -name: its own line
// and the description lines under it, up to the next flag. "" when the text
// defines no such flag. A value named in another flag's description is not
// one of this flag's.
func flagUsage(usage, name string) string {
	var out []string
	in := false
	for line := range strings.SplitSeq(usage, "\n") {
		trimmed := strings.TrimLeft(line, " \t")
		if strings.HasPrefix(trimmed, "-") && line != trimmed && !strings.HasPrefix(line, "\t") && !strings.HasPrefix(line, "    \t") {
			if in {
				break
			}
			in = hasFlag(line, name)
		}
		if in {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

// Verify asks warden whether a trusted proof of a commit with sha's tree and
// ordered parents covers sha (warden ADR 0012 §3). Kiln accepts only an
// answer that says, in every field it reads, that another commit's full,
// local proof, signed by a pinned key, is lent through the equivalent key;
// anything else is a reprove, which costs one gate run.
//
// note, when set, pins the note object the proof may be lent from, as for
// the tree key (kiln#239).
func (e *Equivalent) Verify(ctx context.Context, repoDir, sha string, exclude []string, note, remote, branch string) ports.ProvenanceResult {
	switch {
	case len(e.TrustedKeys) == 0:
		return reprove("no KILN_TRUSTED_KEYS pinned: a merge-result proof is lent only when a pinned key signed it")
	case !isFullSHA(sha):
		return reprove("no full commit id to verify")
	}
	for _, c := range exclude {
		if !isFullSHA(c) {
			return reprove(fmt.Sprintf("cannot exclude %q: not a full commit id", c))
		}
	}
	help, err := e.supported(ctx)
	if err != nil {
		return reprove(run.WithoutOutput(err))
	}
	// Pinned to the watched branch's tip, never the clone's refs (#269).
	if why := pinsHelp(help, "equivalent", e.Binary, false); why != "" {
		return reprove(why)
	}
	if e.basis == nil {
		return reprove("no remote is pinned to name the trusted anchor a merge-result proof is judged against")
	}
	b, err := e.basis(ctx, repoDir, sha, remote, branch, false, "")
	if err != nil {
		return reprove("cannot pin the verify to the watched branch: " + run.WithoutOutput(err))
	}
	args := []string{
		"verify", "--commit", sha,
		"--proof-key", "equivalent",
		"--key", strings.Join(e.TrustedKeys, ","),
		"--json", "--trusted-anchor", b.Anchor,
	}
	args = append(args, e.retired.args(e.RetiredKeys, help, "equivalent", e.Binary, e.Warn)...)
	if len(exclude) > 0 {
		args = append(args, "--exclude", strings.Join(exclude, ","))
	}
	if note != "" {
		if why := pinRefusal(note, func() string { return help }, "equivalent", e.Binary); why != "" {
			return reprove(why)
		}
		args = append(args, "--note-object", note)
	}
	res, err := e.Runner.Run(ctx, execx.Cmd{Name: e.Binary, Args: args, Dir: repoDir})
	var notFound *execx.NotFoundError
	if errors.As(err, &notFound) {
		return reprove(fmt.Sprintf("%s not on PATH: cannot check for a merge-result proof", e.Binary))
	}
	var v treeVerdict
	if jerr := json.Unmarshal([]byte(strings.TrimSpace(res.Stdout)), &v); jerr != nil {
		if err != nil {
			return reprove(fmt.Sprintf("warden verify --proof-key equivalent failed: %s", run.WithoutOutput(err)))
		}
		return reprove("warden verify --proof-key equivalent gave no verdict kiln can read")
	}
	why := v.equivalentRefusal(sha, note)
	if why == "" && err == nil {
		why = v.basisMismatch(b, false)
	}
	if why != "" || err != nil {
		if why == "" {
			why = fmt.Sprintf("warden verify exited with %s", run.WithoutOutput(err))
		}
		return reprove("no merge-result proof stands for " + shortSHA(sha) + ": " + why)
	}
	return ports.ProvenanceResult{
		Decision:     ports.DecisionSkipped,
		ProvenCommit: v.ProvenCommit,
		ProvenNote:   v.ProvenNote,
		Reason: fmt.Sprintf("the trusted proof of the merge result %s stands for %s: same tree, same parents (proof key: equivalent)",
			shortSHA(v.ProvenCommit), shortSHA(sha)),
	}
}

// equivalentRefusal says why v does not lend another commit's proof to sha
// through the equivalent key, from the pinned note when one is set, or ""
// when it does.
func (v treeVerdict) equivalentRefusal(sha, note string) string {
	switch {
	case !v.Validated:
		return v.reasons()
	case len(v.NotRechecked) > 0:
		return "commit-scoped steps not re-run on this commit: " + strings.Join(v.NotRechecked, ", ")
	case v.ProofKey != "equivalent":
		// The commit's own note is the exact verifier's to judge; this path
		// only ever lends another commit's.
		return "warden did not reach the verdict through the equivalent key"
	case !isFullSHA(v.ProvenCommit) || v.ProvenCommit == sha:
		return "warden named no other proven commit"
	case !v.Trusted:
		return "the proof is not signed by a pinned key"
	case v.External:
		return "the proof attests an external run"
	case v.Scope != "full":
		return "the proof does not cover the full scope"
	}
	return v.pinMismatch(note)
}

// SameMerge is kiln's own check that proven may stand for sha (kiln ADR 0016
// §4), whatever warden said: both are merges with the same tree and the same
// two parents in order, read from git with replace refs off, and the base
// parent is on branch's first-parent line as the remote itself names it
// now. A question git or the remote cannot answer is a refusal.
func (e *Equivalent) SameMerge(ctx context.Context, repoDir, sha, proven, remote, branch string) string {
	if sha == proven {
		return "a commit cannot lend its own proof through the equivalent key"
	}
	c, err := e.commit(ctx, repoDir, sha)
	if err != nil {
		return "cannot read " + shortSHA(sha) + ": " + run.WithoutOutput(err)
	}
	p, err := e.commit(ctx, repoDir, proven)
	if err != nil {
		return "cannot read the merge result " + shortSHA(proven) + ": " + run.WithoutOutput(err)
	}
	switch {
	case len(c.parents) != 2:
		return fmt.Sprintf("%s has %d parent(s): only a merge of a base into a head, parents [head, base], is covered",
			shortSHA(sha), len(c.parents))
	case !slices.Equal(c.parents, p.parents):
		return fmt.Sprintf("parents differ: %s has %v, %s has %v", shortSHA(proven), p.parents, shortSHA(sha), c.parents)
	case c.tree != p.tree:
		return fmt.Sprintf("trees differ: %s has %s, %s has %s", shortSHA(proven), p.tree, shortSHA(sha), c.tree)
	}
	return e.onWatchedBranch(ctx, repoDir, c.parents[1], remote, branch)
}

// onWatchedBranch says why base is not on the first-parent line of branch's
// tip as the remote names it now, or "" when it is. The clone's own refs are never
// asked: an untrusted run can rewrite them (#220).
func (e *Equivalent) onWatchedBranch(ctx context.Context, repoDir, base, remote, branch string) string {
	if e.Remote == nil {
		return "no remote is pinned to place the base parent " + shortSHA(base) + " on " + branch
	}
	ref := branch
	if !strings.HasPrefix(ref, "refs/") {
		ref = "refs/heads/" + branch
	}
	tip, found, err := e.Remote.Tip(ctx, remote, ref)
	switch {
	case err != nil:
		return "cannot ask " + remote + " for " + ref + ": " + run.WithoutOutput(err)
	case !found:
		return remote + " has no " + ref
	}
	// The first-parent line, not ancestry: a commit main reaches only
	// through a merge's second parent was never main's tip, and a merge of
	// it is not the update of a pull request against main (ADR 0016 §2,
	// warden ADR 0012 §3). Asked of the remote's tip, never of the clone's
	// origin/HEAD, which an untrusted run can rewrite (#220).
	// Each commit on the line is verified, and so is each hop to its first
	// parent (gitobj, #241).
	line, err := gitobj.Store{Runner: e.Runner, Dir: repoDir}.FirstParents(ctx, tip, maxFirstParent)
	if err != nil {
		return fmt.Sprintf("cannot place the base parent %s on %s/%s (%s): %v",
			shortSHA(base), remote, branch, shortSHA(tip), err)
	}
	if slices.Contains(line, base) {
		return ""
	}
	return fmt.Sprintf("the base parent %s is not on %s/%s's first-parent line within %d commits of its tip %s",
		shortSHA(base), remote, branch, maxFirstParent, shortSHA(tip))
}

// maxFirstParent bounds the walk down the watched branch's first-parent
// line. A base further back is refused: the merge result was gated against
// a main that has long moved on, and the box proves the commit itself.
const maxFirstParent = 10000

// commitShape is what SameMerge compares: a commit's tree and ordered
// parents.
type commitShape struct {
	tree    string
	parents []string
}

// commit reads sha's tree and parents from its own verified bytes
// (gitobj, #241): the clone is writable by untrusted runs, and a loose
// object or pack entry substituted under sha's id would otherwise give it
// another merge's tree and parents. Its headers are the object's (tree,
// then each parent in order); a gpgsig header is neither, so a signed
// commit (GitHub signs update-branch merges) reads like any other (#255).
func (e *Equivalent) commit(ctx context.Context, repoDir, sha string) (commitShape, error) {
	if !isFullSHA(sha) {
		return commitShape{}, errors.New("not a full commit id")
	}
	tree, parents, err := gitobj.Store{Runner: e.Runner, Dir: repoDir}.Commit(ctx, sha)
	if err != nil {
		return commitShape{}, err
	}
	return commitShape{tree: tree, parents: parents}, nil
}
