package provenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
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
	// Remote answers which commit the watched branch names now. Nil
	// refuses every loan: the base parent cannot be placed.
	Remote RemoteTip
}

// NewEquivalent builds the equivalence verifier.
func NewEquivalent(r execx.Runner, binary string, trustedKeys []string, remote RemoteTip) *Equivalent {
	if binary == "" {
		binary = "warden"
	}
	return &Equivalent{Runner: r, Binary: binary, TrustedKeys: trustedKeys, Remote: remote}
}

// errEquivalentUnsupported reports a warden older than warden#448, which
// would reject --proof-key equivalent.
var errEquivalentUnsupported = errors.New("warden has no merge-result proofs (warden ADR 0012)")

// supported asks warden for its verify flags, on every run, so an upgrade
// or a downgrade of the box's warden takes effect at the next one. A warden
// that knows the key names it in -proof-key's usage, and takes --exclude.
func (e *Equivalent) supported(ctx context.Context) error {
	text, err := (&Tree{Runner: e.Runner, Binary: e.Binary}).verifyHelp(ctx)
	if err != nil {
		return fmt.Errorf("%w: %s could not be asked: %w", errEquivalentUnsupported, e.Binary, err)
	}
	if !hasFlag(text, "proof-key") || !strings.Contains(text, "equivalent:") || !hasFlag(text, "exclude") {
		return fmt.Errorf("%w: %s verify has no --proof-key equivalent; upgrade warden", errEquivalentUnsupported, e.Binary)
	}
	return nil
}

// Verify asks warden whether a trusted proof of a commit with sha's tree and
// ordered parents covers sha (warden ADR 0012 §3). Kiln accepts only an
// answer that says, in every field it reads, that another commit's full,
// local proof, signed by a pinned key, is lent through the equivalent key;
// anything else is a reprove, which costs one gate run.
func (e *Equivalent) Verify(ctx context.Context, repoDir, sha string, exclude []string) ports.ProvenanceResult {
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
	if err := e.supported(ctx); err != nil {
		return reprove(err.Error())
	}
	args := []string{
		"verify", "--commit", sha,
		"--proof-key", "equivalent",
		"--key", strings.Join(e.TrustedKeys, ","),
		"--json",
	}
	if len(exclude) > 0 {
		args = append(args, "--exclude", strings.Join(exclude, ","))
	}
	res, err := e.Runner.Run(ctx, execx.Cmd{Name: e.Binary, Args: args, Dir: repoDir})
	var notFound *execx.NotFoundError
	if errors.As(err, &notFound) {
		return reprove(fmt.Sprintf("%s not on PATH: cannot check for a merge-result proof", e.Binary))
	}
	var v treeVerdict
	if jerr := json.Unmarshal([]byte(strings.TrimSpace(res.Stdout)), &v); jerr != nil {
		if err != nil {
			return reprove(fmt.Sprintf("warden verify --proof-key equivalent failed: %v", err))
		}
		return reprove("warden verify --proof-key equivalent gave no verdict kiln can read")
	}
	if why := v.equivalentRefusal(sha); why != "" || err != nil {
		if why == "" {
			why = fmt.Sprintf("warden verify exited with %v", err)
		}
		return reprove("no merge-result proof stands for " + shortSHA(sha) + ": " + why)
	}
	return ports.ProvenanceResult{
		Decision:     ports.DecisionSkipped,
		ProvenCommit: v.ProvenCommit,
		Reason: fmt.Sprintf("the trusted proof of the merge result %s stands for %s: same tree, same parents (proof key: equivalent)",
			shortSHA(v.ProvenCommit), shortSHA(sha)),
	}
}

// equivalentRefusal says why v does not lend another commit's proof to sha
// through the equivalent key, or "" when it does.
func (v treeVerdict) equivalentRefusal(sha string) string {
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
	return ""
}

// SameMerge is kiln's own check that proven may stand for sha (kiln ADR 0016
// §4), whatever warden said: both are merges with the same tree and the same
// two parents in order, read from git with replace refs off, and the base
// parent is an ancestor of branch as the remote itself names it now. A
// question git or the remote cannot answer is a refusal.
func (e *Equivalent) SameMerge(ctx context.Context, repoDir, sha, proven, remote, branch string) string {
	if sha == proven {
		return "a commit cannot lend its own proof through the equivalent key"
	}
	c, err := e.commit(ctx, repoDir, sha)
	if err != nil {
		return "cannot read " + shortSHA(sha) + ": " + err.Error()
	}
	p, err := e.commit(ctx, repoDir, proven)
	if err != nil {
		return "cannot read the merge result " + shortSHA(proven) + ": " + err.Error()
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

// onWatchedBranch says why base is not an ancestor of branch's tip as the
// remote names it now, or "" when it is. The clone's own refs are never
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
		return "cannot ask " + remote + " for " + ref + ": " + err.Error()
	case !found:
		return remote + " has no " + ref
	}
	res, err := e.Runner.Run(ctx, execx.Cmd{Name: "git", Args: []string{
		"--no-replace-objects", "merge-base", "--is-ancestor", base, tip,
	}, Dir: repoDir})
	var exit *execx.ExitError
	switch {
	case err == nil:
		return ""
	case errors.As(err, &exit) && exit.Code == 1:
		return fmt.Sprintf("the base parent %s is not an ancestor of %s/%s (%s)", shortSHA(base), remote, branch, shortSHA(tip))
	default:
		return fmt.Sprintf("cannot place the base parent %s on %s/%s (%s): %v %s",
			shortSHA(base), remote, branch, shortSHA(tip), err, strings.TrimSpace(res.Stderr))
	}
}

// commitShape is what SameMerge compares: a commit's tree and ordered
// parents.
type commitShape struct {
	tree    string
	parents []string
}

func (e *Equivalent) commit(ctx context.Context, repoDir, sha string) (commitShape, error) {
	if !isFullSHA(sha) {
		return commitShape{}, errors.New("not a full commit id")
	}
	res, err := e.Runner.Run(ctx, execx.Cmd{Name: "git", Args: []string{
		"--no-replace-objects", "show", "-s", "--format=%T%n%P", sha + "^{commit}", "--",
	}, Dir: repoDir})
	if err != nil {
		return commitShape{}, err
	}
	lines := strings.Split(strings.TrimSpace(res.Stdout), "\n")
	if len(lines) == 0 || !isFullSHA(lines[0]) {
		return commitShape{}, errors.New("git gave no tree")
	}
	shape := commitShape{tree: lines[0]}
	if len(lines) > 1 {
		shape.parents = strings.Fields(lines[1])
	}
	return shape, nil
}
