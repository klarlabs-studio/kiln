package provenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/gitobj"
	"go.klarlabs.de/kiln/internal/infrastructure/runnerid"
)

// ErrTreeProofsUnsupported reports a warden that cannot record or verify a
// tree-scoped proof: one older than warden ADR 0010. The box proves under
// the commit key until warden is upgraded.
var ErrTreeProofsUnsupported = errors.New("warden has no tree-scoped proofs (warden ADR 0010)")

// gateBranch is the branch warden resolves a kiln gate's policy for. kiln
// gates a detached worktree (package worktree), where git names the branch
// HEAD, so that is the branch every recorded fingerprint was computed for,
// and the one verify must recompute it for. Any other name would compare a
// different policy and be refused, which is safe but useless.
const gateBranch = "HEAD"

// Tree is the proof key `tree` (ports.TreeProofs), through the warden CLI.
type Tree struct {
	Runner execx.Runner
	// Binary is the warden executable (KILN_WARDEN).
	Binary string
	// TrustedKeys are the operator-pinned signers (KILN_TRUSTED_KEYS). Tree
	// reuse without one is refused outright, by warden and here.
	TrustedKeys []string
	// RetiredKeys are the operator-pinned retired signers
	// (KILN_RETIRED_KEYS, #323), each fingerprint@last_signed, passed as
	// --retired-key when warden takes it.
	RetiredKeys []string
	// Warn says, once, that warden cannot take RetiredKeys.
	Warn    func(string)
	retired retiredPins
	// Identity derives the runner identity.
	Identity runnerid.Identity

	// help is what `warden verify -h` printed when last asked: by supported,
	// once per run (RunnerID), so the verifies of that run read their
	// warden's flags without asking again.
	mu   sync.Mutex
	help string

	// basis pins each verify to the watched branch (#269): watchedBasis of
	// the remote NewTree was given.
	basis basisFunc
}

// NewTree builds the tree-keyed verifier.
func NewTree(r execx.Runner, binary string, trustedKeys []string, id runnerid.Identity, remote WatchedRemote) *Tree {
	if binary == "" {
		binary = "warden"
	}
	t := &Tree{Runner: r, Binary: binary, TrustedKeys: trustedKeys, Identity: id}
	if remote != nil {
		t.basis = watchedBasis{Runner: r, Remote: remote}.of
	}
	return t
}

// RunnerID is the runner identity of a gate under pipeline and policy, once
// warden is known to support tree-scoped proofs.
func (t *Tree) RunnerID(ctx context.Context, pipeline config.Pipeline, policy isolation.Policy) (string, error) {
	if err := t.supported(ctx); err != nil {
		return "", err
	}
	return t.Identity.For(pipeline, policy)
}

// supported asks warden for its verify flags. A warden with tree proofs
// lists -proof-key; an older one does not, and gets no --proof-key, which it
// would reject. Asked on every run, so an upgrade or a downgrade of the box's
// warden takes effect at the next one.
func (t *Tree) supported(ctx context.Context) error {
	text, err := t.verifyHelp(ctx)
	if err != nil {
		return fmt.Errorf("%w: %s could not be asked: %w", ErrTreeProofsUnsupported, t.Binary, err)
	}
	t.mu.Lock()
	t.help = text
	t.mu.Unlock()
	if !hasFlag(text, "proof-key") {
		return fmt.Errorf("%w: %s verify has no --proof-key; upgrade warden", ErrTreeProofsUnsupported, t.Binary)
	}
	return nil
}

// canExclude says whether warden's tree-keyed verify takes --exclude
// (kiln#216): -exclude scoped to the tree key, not only defined (kiln#260).
// An older warden, or one whose -exclude serves another key alone, would
// reject the flag.
func (t *Tree) canExclude(ctx context.Context) bool { return t.takes(ctx, "exclude") }

// takes says whether warden's verify takes -name with the tree key: defined,
// and scoped to it (kiln#260): --exclude (kiln#216) or --note-object
// (kiln#239).
func (t *Tree) takes(ctx context.Context, name string) bool {
	return serves(t.usage(ctx), name, "tree")
}

// usage is warden's `verify -h`: the flags this run's RunnerID asked for,
// asked only when nothing has asked yet. "" when warden cannot be asked.
func (t *Tree) usage(ctx context.Context) string {
	t.mu.Lock()
	text := t.help
	t.mu.Unlock()
	if text == "" {
		var err error
		if text, err = t.verifyHelp(ctx); err != nil {
			return ""
		}
		t.mu.Lock()
		t.help = text
		t.mu.Unlock()
	}
	return text
}

// hasFlag says whether a Go flag usage text defines -name: a line of its
// own, indented, naming exactly that flag. A mention in another flag's
// description, or a longer flag name, does not count.
func hasFlag(usage, name string) bool {
	for line := range strings.SplitSeq(usage, "\n") {
		rest, ok := strings.CutPrefix(strings.TrimLeft(line, " \t"), "-"+name)
		if ok && line != strings.TrimLeft(line, " \t") && (rest == "" || rest[0] == ' ' || rest[0] == '\t') {
			return true
		}
	}
	return false
}

// verifyHelp is what `warden verify -h` prints.
func (t *Tree) verifyHelp(ctx context.Context) (string, error) {
	res, err := t.Runner.Run(ctx, execx.Cmd{Name: t.Binary, Args: []string{"verify", "-h"}})
	text := res.Stdout + res.Stderr
	var exit *execx.ExitError
	switch {
	case errors.As(err, &exit):
		// flag's -h exits 2 after printing the usage: an answer.
		text += exit.Combined + exit.Stderr
	case err != nil:
		return "", err
	}
	return text, nil
}

// treeVerdict is the part of `warden verify --json` the decision reads.
type treeVerdict struct {
	Validated    bool   `json:"validated"`
	Trusted      bool   `json:"trusted"`
	External     bool   `json:"external"`
	Scope        string `json:"scope"`
	ProofKey     string `json:"proof_key"`
	ProvenCommit string `json:"proven_commit"`
	// ProvenNote is the note object warden judged, named only on a verify
	// pinned with --note-object (warden#449).
	ProvenNote string `json:"proven_note"`
	// ProvenNoteHashVerified says warden read ProvenNote once and checked
	// that its bytes hash to its id (warden#455): git does not, so without
	// it another note planted under that id could be what was judged.
	ProvenNoteHashVerified bool     `json:"proven_note_hash_verified"`
	Failures               []string `json:"failures"`
	NotRechecked           []string `json:"not_rechecked"`
	// TrustedAnchor and PushBase are what warden judged reuse against and
	// measured the push from, with their source (warden#465).
	TrustedAnchor *refInput `json:"trusted_anchor"`
	PushBase      *refInput `json:"push_base"`
	TreeRefusals  []struct {
		Commit  string   `json:"commit"`
		Reasons []string `json:"reasons"`
	} `json:"tree_refusals"`
}

// Verify asks warden whether a tree-scoped proof of another commit stands
// for sha (warden ADR 0010 §6). warden checks the tree, the fingerprint
// (policy, warden version, tools, platform, runner), the pinned signer, the
// scope and the commit-scoped steps. Kiln accepts only an answer that says,
// in every field it reads, that another commit's full, local, trusted proof
// covers sha with nothing left unchecked; anything else is a reprove, which
// costs one gate run.
//
// exclude names candidates the caller ruled out (kiln#216). Each must be a
// full commit id, and warden must take --exclude; otherwise nothing is lent.
//
// note, when set, pins the note object the proof may be lent from (kiln#239):
// warden judges that object alone, read from the object store, and must name
// it back as proven_note. It must be a full object id, and warden must take
// --note-object; otherwise nothing is lent, and the gate runs in full.
func (t *Tree) Verify(ctx context.Context, repoDir, sha, runner string, exclude []string, note, remote, branch, since string) ports.ProvenanceResult {
	switch {
	case len(t.TrustedKeys) == 0:
		return reprove("no KILN_TRUSTED_KEYS pinned: a tree-scoped proof is reused only when a pinned key signed it")
	case strings.TrimSpace(runner) == "":
		return reprove("no runner identity: a tree-scoped proof is reused only under the identity it was made with")
	case strings.TrimSpace(sha) == "":
		return reprove("no commit to verify")
	}
	// Pinned to the watched branch, never the clone's refs (#269): a warden
	// that cannot be is not asked.
	if why := pinsHelp(t.usage(ctx), "tree", t.Binary, true); why != "" {
		return reprove(why)
	}
	if t.basis == nil {
		return reprove("no remote is pinned to name the trusted anchor a tree-scoped proof is judged against")
	}
	b, err := t.basis(ctx, repoDir, sha, remote, branch, true, since)
	if err != nil {
		return reprove("cannot pin the verify to the watched branch: " + run.WithoutOutput(err))
	}
	args := []string{
		"verify", "--commit", sha,
		"--proof-key", "tree", "--branch", gateBranch, "--runner", runner,
		"--key", strings.Join(t.TrustedKeys, ","),
		"--json", "--trusted-anchor", b.Anchor,
	}
	args = append(args, t.retired.args(t.RetiredKeys, t.usage(ctx), "tree", t.Binary, t.Warn)...)
	if b.PushBase != "" {
		args = append(args, "--push-base", b.PushBase)
	}
	if len(exclude) > 0 {
		for _, c := range exclude {
			if !isFullSHA(c) {
				return reprove(fmt.Sprintf("cannot exclude %q: not a full commit id", c))
			}
		}
		if !t.canExclude(ctx) {
			return reprove(t.Binary + " verify has no --exclude for the tree key, so it cannot skip a proof kiln ruled out; upgrade warden")
		}
		args = append(args, "--exclude", strings.Join(exclude, ","))
	}
	if note != "" {
		if why := pinRefusal(note, func() string { return t.usage(ctx) }, "tree", t.Binary); why != "" {
			return reprove(why)
		}
		args = append(args, "--note-object", note)
	}
	res, err := t.Runner.Run(ctx, execx.Cmd{Name: t.Binary, Args: args, Dir: repoDir})
	var notFound *execx.NotFoundError
	if errors.As(err, &notFound) {
		return reprove(fmt.Sprintf("%s not on PATH: cannot check for a tree-scoped proof", t.Binary))
	}
	var v treeVerdict
	if jerr := json.Unmarshal([]byte(strings.TrimSpace(res.Stdout)), &v); jerr != nil {
		if err != nil {
			return reprove(fmt.Sprintf("warden verify --proof-key tree failed: %s", run.WithoutOutput(err)))
		}
		return reprove("warden verify --proof-key tree gave no verdict kiln can read")
	}
	why := v.refusal(sha, note)
	if why == "" && err == nil {
		why = v.basisMismatch(b, true)
	}
	if why != "" || err != nil {
		if why == "" {
			why = fmt.Sprintf("warden verify exited with %s", run.WithoutOutput(err))
		}
		return reprove("no tree-scoped proof stands for " + shortSHA(sha) + ": " + why)
	}
	return ports.ProvenanceResult{
		Decision:     ports.DecisionSkipped,
		ProvenCommit: v.ProvenCommit,
		ProvenNote:   v.ProvenNote,
		Reason: fmt.Sprintf("the trusted proof of %s stands for %s: identical tree, same policy, tools and runner (proof key: tree)",
			shortSHA(v.ProvenCommit), shortSHA(sha)),
	}
}

// refusal says why v does not let another commit's proof stand for sha,
// lent from the pinned note when one is set, or "" when it does.
func (v treeVerdict) refusal(sha, note string) string {
	switch {
	case !v.Validated:
		return v.reasons()
	case len(v.NotRechecked) > 0:
		// warden#436 (ADR 0011): verdicts of commit-scoped steps that were
		// never re-run on this commit prove nothing about it.
		return "commit-scoped steps not re-run on this commit: " + strings.Join(v.NotRechecked, ", ")
	case v.ProofKey != "tree":
		// The commit's own note is the exact verifier's to judge, under
		// --require-signed; this path only ever lends another commit's.
		return "warden did not reach the verdict through the tree key"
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

// pinMismatch says why a verdict is not about the pinned note, or "" when
// it is, or nothing was pinned. warden names the object it judged; a
// verdict about any other object, or one naming none, is not the one the
// lent proof rests on (kiln#239).
func (v treeVerdict) pinMismatch(note string) string {
	switch {
	case note == "":
		return ""
	case v.ProvenNote == "":
		return "warden named no note object, so its verdict is not bound to " + note
	case v.ProvenNote != note:
		return "warden judged note " + v.ProvenNote + ", not the pinned " + note
	case !v.ProvenNoteHashVerified:
		return "warden did not say it hash-verified note " + note + " (proven_note_hash_verified), " +
			"so another note planted under its id could be what it judged"
	}
	return ""
}

// pinRefusal says why note cannot be pinned on a verify for key, or "" when
// it can: it must be a full object id, which warden cannot read as a
// revision or an option, and warden's usage must scope --note-object to key
// (warden#449) and say the object is hash-verified (warden#455). A warden
// without the flag would reject it; unpinned, its tree-scope checks would
// read whatever the notes ref names. One that reads the object unverified
// can judge another note planted under its id, since git does not check.
// Either way nothing is lent, and the gate runs.
func pinRefusal(note string, usage func() string, key, binary string) string {
	if !isFullSHA(note) {
		return fmt.Sprintf("cannot pin note %q: not a full object id", note)
	}
	help := usage()
	switch {
	case !serves(help, "note-object", key):
		return binary + " verify has no --note-object, so a lent proof's tree-scope checks cannot be bound to the note it rests on; upgrade warden"
	case !strings.Contains(flagUsage(help, "note-object"), "hash-verified"):
		return binary + " verify --note-object does not hash-verify the note it reads, so another note planted under its id " +
			"could be judged (warden#455); upgrade warden"
	}
	return ""
}

func (v treeVerdict) reasons() string {
	var parts []string
	for _, r := range v.TreeRefusals {
		parts = append(parts, shortSHA(r.Commit)+": "+strings.Join(r.Reasons, "; "))
	}
	if len(parts) == 0 {
		parts = v.Failures
	}
	if len(parts) == 0 {
		return "warden validated nothing"
	}
	return strings.Join(parts, " | ")
}

func isFullSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return false
		}
	}
	return true
}

func reprove(reason string) ports.ProvenanceResult {
	return ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: reason}
}

// serves says whether a Go flag usage text defines -flag for the proof key
// key: its own usage opens with "with --proof-key <keys>:", and key is one
// of those keys ("tree", "tree or equivalent", "tree, equivalent"). warden
// scopes a verify flag to the keys it serves and refuses it with any other,
// so a flag for another key is not one this key may send (kiln#260:
// warden#448's -exclude is the equivalent key's alone; warden#449's
// -note-object serves both). A key named only in the description does not
// count.
func serves(usage, flag, key string) bool {
	desc := strings.Join(strings.Fields(flagUsage(usage, flag)), " ")
	_, rest, ok := strings.Cut(desc, "with --proof-key ")
	if !ok {
		return false
	}
	scope, _, ok := strings.Cut(rest, ":")
	if !ok {
		return false
	}
	for _, k := range strings.FieldsFunc(strings.ReplaceAll(strings.ReplaceAll(scope, " or ", ","), " and ", ","), func(r rune) bool { return r == ',' }) {
		if strings.TrimSpace(k) == key {
			return true
		}
	}
	return false
}

// SameTree is kiln's own check that proven's proof may stand for sha under
// the tree key: both commit objects, read verified (gitobj, #241), name the
// same tree. warden compares trees as the clone shows them, and an
// untrusted run can substitute sha's commit with one naming proven's tree,
// so the gate would never judge sha's own files.
func (t *Tree) SameTree(ctx context.Context, repoDir, sha, proven string) string {
	store := gitobj.Store{Runner: t.Runner, Dir: repoDir}
	own, _, err := store.Commit(ctx, sha)
	if err != nil {
		return "cannot read " + shortSHA(sha) + " verified: " + run.WithoutOutput(err)
	}
	lent, _, err := store.Commit(ctx, proven)
	if err != nil {
		return "cannot read the proven commit " + shortSHA(proven) + " verified: " + run.WithoutOutput(err)
	}
	if own != lent {
		return fmt.Sprintf("trees differ: %s has %s, %s has %s", shortSHA(proven), lent, shortSHA(sha), own)
	}
	return ""
}
