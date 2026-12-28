package ports

import (
	"context"
	"errors"
	"time"

	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/isolation"
)

// Decision is the verdict for one commit.
type Decision string

// ProvenanceResult carries the verdict and a human-readable reason. The reason is
// surfaced in the Check summary and the log, because "this run skipped the
// gate" is a claim an auditor is entitled to see justified.
const (
	// DecisionSkipped means a trusted, signed note covers this commit; the prove phase
	// can be satisfied without re-running the checks.
	DecisionSkipped Decision = "skipped"
	// DecisionReprove means the note is absent, unsigned, untrusted or unreadable.
	// The gate runs again. This is the safe default and the common case.
	DecisionReprove Decision = "reprove"
	// DecisionForbidden means the isolation policy does not permit skipping at all —
	// a fork pull request. The note is not even consulted: it was authored on
	// the same untrusted head, so reading it proves nothing.
	DecisionForbidden Decision = "forbidden"
	// DecisionUnjudged means the box could not judge the note: a read that
	// failed, an object the box does not hold or holds wrongly. The box's
	// fault, never the commit's.
	DecisionUnjudged Decision = "unjudged"
	// DecisionNotYet means the note is refused only for now: it says its
	// run ends in the future. Asked again by RetryAt.
	DecisionNotYet Decision = "not-yet"
)

type ProvenanceResult struct {
	Decision Decision
	Reason   string
	// ProvenCommit is the commit whose proof stands in for the gate, when it
	// is not the commit asked about: a tree-keyed proof of a commit with the
	// same tree (#191). Empty for a commit's own note.
	ProvenCommit string
	// ProvenNote is the note object warden judged, when the caller pinned
	// one (kiln#239, warden verify --note-object): the object the lent proof
	// rests on. Empty otherwise.
	ProvenNote string
	// RetryAt is when a DecisionNotYet is asked again.
	RetryAt time.Time
	// Reattested says the verified note is a re-attestation (warden's
	// reattested_from in its signed payload), or one kiln could not read
	// and so counts as one. ReattestedFrom is the commit it carries the
	// proof of, when it could be read.
	Reattested     bool
	ReattestedFrom string
}

// NoteBase is the branch a note is verified against: the watched branch as
// the box's clone tracks it, refs/remotes/<Remote>/<Branch>.
type NoteBase struct {
	Remote, Branch string
	// Tip is the branch's commit as the forge gave it, "" for none: then
	// the clone's tracking ref is the base. A tip the box does not hold
	// refuses the note.
	Tip string
}

// BasedNoteVerifier is a NoteVerifier that can verify a note with the
// watched branch in place, which a re-attested note needs.
type BasedNoteVerifier interface {
	VerifyNoteOn(ctx context.Context, repoDir, sha, note string, policy isolation.Policy, base NoteBase) ProvenanceResult
	// NoteReattested tells whether note's own bytes say it is a
	// re-attestation, trusting nothing: whether there is anything to
	// record. A note that can't be read counts as one.
	NoteReattested(ctx context.Context, repoDir, note string) bool
}

// SourceSummary is warden's signed verification summary (VSA) of one note
// object, and the id of the note it was made from (#242).
type SourceSummary struct {
	VSA  []byte
	Note string
}

// ProvenanceVerifier answers whether a commit carries trustworthy provenance.
type ProvenanceVerifier interface {
	Verify(ctx context.Context, repoDir, sha string, policy isolation.Policy) ProvenanceResult
}

// AlwaysProvenance is a verifier that never skips. The engine uses it when the operator
// has opted out, and tests use it to pin behaviour.
type AlwaysProvenance struct{ Reason string }

func (r ProvenanceResult) Skip() bool { return r.Decision == DecisionSkipped }

func (a AlwaysProvenance) Verify(context.Context, string, string, isolation.Policy) ProvenanceResult {
	reason := a.Reason
	if reason == "" {
		reason = "provenance skip disabled"
	}
	return ProvenanceResult{Decision: DecisionReprove, Reason: reason}
}

// TreeProofs is the proof key `tree`: a box's opt-in (KILN_PROOF_KEY=tree)
// to let a trusted proof of one commit stand for another commit with the
// same tree, under the same resolved policy, tools and runner (#191, warden
// ADR 0010). The usual case is the push to main after an up-to-date merge,
// whose tree is the pull request head's that the box has just proved.
//
// The engine asks it only for a run whose head is trusted. A fork's run never
// records a tree-scoped proof, never has one reused for it, and is never
// signed with the box's pinned key.
type TreeProofs interface {
	// RunnerID is this box's runner identity for a gate under pipeline and
	// policy: a hash of the box's configuration, its toolchain and the
	// environment the gate runs with, which
	// warden binds into the proof and compares on reuse. An error says why
	// tree proofs cannot be used for this run, a warden without them say, and
	// the run is proved under the commit key instead.
	RunnerID(ctx context.Context, pipeline config.Pipeline, policy isolation.Policy) (string, error)
	// Verify asks whether a trusted, tree-scoped proof covers sha under
	// runner. Skipped only when warden accepts one, and then ProvenCommit
	// names the commit that was proven. Anything else is a reprove.
	//
	// exclude names commits whose proofs the caller has ruled out (#216); the
	// next tree-identical candidate is tried instead. A warden that cannot
	// exclude answers a non-empty exclude with a reprove, never by ignoring it.
	//
	// note, when set, pins the one note object warden may lend the proof
	// from (#239): warden judges that object, not whatever refs/notes/warden
	// names while it runs, and a skip names it as ProvenNote. A warden that
	// cannot pin answers a pinned verify with a reprove, never by ignoring it.
	//
	// remote and branch are the watched branch on the pinned remote: its tip,
	// as the remote names it now, is the trusted anchor warden judges reuse
	// against, and the tree key's push base is measured from it (#269,
	// warden#460), never the clone's refs. A warden that cannot be pinned
	// to them answers with a reprove.
	//
	// since is the before of the push that brought sha to its ref, as the
	// forge recorded it (#279, PushHistory), or "" (#276). The push base is
	// measured from it when sha's verified first-parent line passes through
	// it; either way the measured diff holds at least sha's own change.
	Verify(ctx context.Context, repoDir, sha, runner string, exclude []string, note, remote, branch, since string) ProvenanceResult
	// SameTree is kiln's own check, apart from warden's: sha and proven have
	// the same tree, read from their verified commit objects (#241). warden
	// reads the clone, where an untrusted run can substitute sha's commit
	// with one naming proven's tree. "" when they match, otherwise why not;
	// a commit that cannot be read verified is a refusal.
	SameTree(ctx context.Context, repoDir, sha, proven string) string
}

// EquivalentProofs is the proof key `equivalent`: a box's opt-in
// (KILN_PROOF_KEY=equivalent) to let a trusted proof of a merge result stand
// for the commit a forge's update-branch made from the same head and base
// (#208, kiln ADR 0016, warden ADR 0012). The two differ only in their own
// metadata: same tree, same ordered parents [head, base].
//
// The engine asks it only for a run whose head is trusted, and only when the
// commit's own note did not stand. A fork's run never borrows a proof.
type EquivalentProofs interface {
	// Verify asks warden whether a trusted proof of a commit with sha's
	// tree and ordered parents covers sha, verified under the box's pinned
	// keys alone. Skipped only when warden lends another commit's proof
	// through the equivalent key, and then ProvenCommit names it. Anything
	// else, a warden too old to know the key included, is a reprove whose
	// reason says why.
	//
	// exclude names candidates the caller has ruled out (#216), and note
	// pins the note object warden may lend from (#239), as for TreeProofs.
	//
	// remote and branch are the watched branch on the pinned remote, whose
	// tip is the trusted anchor (#269), as for TreeProofs.
	Verify(ctx context.Context, repoDir, sha string, exclude []string, note, remote, branch string) ProvenanceResult
	// SameMerge is kiln's own check, apart from warden's: sha and proven
	// have the same tree and the same two parents in order, read from git
	// with replace refs off, and the base parent is on the first-parent
	// line of branch as the remote itself names it now (#220). "" when all hold, otherwise
	// why not. A question git or the remote cannot answer is a refusal.
	SameMerge(ctx context.Context, repoDir, sha, proven, remote, branch string) string
}

// NoteVerifier verifies one exact note object for a commit: signed by a
// trusted key, for exactly that commit, covering the full scope — what
// ProvenanceVerifier asks of the box's note, asked of a note named by its
// object id. Whatever else the box's refs/notes/warden holds, or comes to
// hold while warden runs, cannot change the answer (#199, #206, #210).
type NoteVerifier interface {
	VerifyNote(ctx context.Context, repoDir, sha, note string, policy isolation.Policy) ProvenanceResult
}

// StatementChecks gives the checker of a delivered statement for a plan
// that builds from one (ADR 0022): the box's minimum steps and the plan's
// require, each to be shown executed.
type StatementChecks interface {
	StatementFor(require []string) NoteVerifier
	// Fingerprint hashes what the box's judgments rest on: its pinned and
	// retired keys and its minimum steps, sorted. No key appears in it.
	Fingerprint() string
	// Refuses says why this box judges no statement at all, or "": no
	// pinned key, or no minimum steps (KILN_STATEMENT_REQUIRE). The box's
	// fault, never the commit's.
	Refuses() string
}

// NotePublication answers whether a commit's warden note has reached the
// remote everybody else verifies against.
//
// A passing gate produces two things kiln cannot see from warden's exit code:
// the note on the remote, and — only when warden itself published that note —
// the gate's commit status. warden treats a failed note push as degraded
// success and exits 0, so kiln has to look for the note itself. Without this a
// passing gate whose note stayed on the box was recorded as built, and the
// pull request waited forever on a status nobody was going to post (#79).
type NotePublication interface {
	// Published reports whether remote holds a warden note for sha. An error
	// means the remote could not be asked, which is not an answer either way.
	Published(ctx context.Context, repoDir, remote, sha string) (bool, error)
}

// WardenStatusConfig reads whether a commit's warden configuration posts
// warden's own commit status, and under which context (#343).
type WardenStatusConfig interface {
	// WardenStatusContext is the context warden posts its status under for
	// sha (status.context, default warden/gate), and on is whether the
	// commit's own config sets status.enabled: true. A config that only
	// extends another is not on: kiln cannot settle it, and counts nothing
	// it guessed. An error means the config could not be read.
	WardenStatusContext(ctx context.Context, repoDir, sha string) (statusContext string, on bool, err error)
}

// CommitStatuses reads a commit's statuses from the forge (#343).
type CommitStatuses interface {
	// CommitStatus is the latest state posted under statusContext for sha;
	// found is false when there is none. An error means the forge could not
	// be asked, or answered only in part: not an answer either way.
	CommitStatus(ctx context.Context, sha, statusContext string) (state string, found bool, err error)
}

// NoteRepublisher publishes a warden note the box already holds, for a gate
// that passed and whose note did not reach the remote (#193, #188).
//
// None of it decides whether the note deserves publishing: the engine asks
// the ProvenanceVerifier that first, and only for the exact commit.
type NoteRepublisher interface {
	// LocalNote is the object id of the box's note for sha, "" when the box
	// holds none: what a gate's run records, so that a later republish
	// pushes that note and no other, and what binds a trusted skip to the
	// note warden verified (#199, #206). A full commit id the box does not
	// hold has no note either, so reads as "". An error means git could not
	// answer: sha is not an object name, or the repository is unreadable.
	LocalNote(ctx context.Context, repoDir, sha string) (string, error)
	// PushNote publishes note, the box's note for sha, on remote, on top of
	// the notes the remote already holds for other commits, never forced.
	// The box no longer holding exactly note for sha is an error; so is a
	// remote holding another note for sha. A remote already holding note is
	// success.
	PushNote(ctx context.Context, repoDir, remote, sha, note string) error
	// RemoteNoteMatches reports whether remote holds note for sha.
	// Present-but-different is false.
	RemoteNoteMatches(ctx context.Context, repoDir, remote, sha, note string) (bool, error)
	// RemoteNote is the object id of remote's note for sha, "" for none.
	// The note's object is left in the box's object store, so it can be
	// verified by id.
	RemoteNote(ctx context.Context, repoDir, remote, sha string) (string, error)
	// WardenPostsStatus reports whether the commit's warden configuration
	// publishes warden's own commit status, which only a warden run that
	// pushed the note itself posts. Unknown is reported as true.
	WardenPostsStatus(ctx context.Context, repoDir, sha string) (bool, error)
}

// NoteAdopter brings the remote's note for a commit into the box before a
// trusted decision reads it (#384).
type NoteAdopter interface {
	// AdoptRemoteNote returns the note the box holds for sha after bringing
	// in the pinned remote's, when the box held none: "" when neither has
	// one. A note the box already holds is returned as it is, never
	// overwritten.
	AdoptRemoteNote(ctx context.Context, repoDir, sha string) (string, error)
}

// ErrProvenanceUnpublished reports a gate that passed but whose note is not on
// the remote, or could not be confirmed there.
//
// Neither the commit's fault nor proof of anything: the change passed, but
// nobody except this box can verify that it did, and the gate's status was
// never posted. The run fails so the ledger keeps retrying it. The retry
// publishes the note the box holds when it is an exact, trusted, full-scope
// proof under the same inputs (#188); otherwise it re-runs the gate, which is
// also the only way when warden posts its own status, since warden posts it
// only from a run in which it published the note.
var ErrProvenanceUnpublished = errors.New("gate passed, but its provenance note is not on the remote")

// ErrSummarySigner reports that warden's source summary is not signed by the
// SSH key the box names (KILN_WARDEN_SIGNER=ssh), or that the key cannot be
// used. Warden falls back to its own key when it cannot use the SSH one, and
// every consumer pinning the SSH key rejects that summary, so the publish
// fails rather than shipping it (review of #246, N1).
var ErrSummarySigner = errors.New("the source summary is not signed by the box's SSH key")

// ErrNoRemote reports that the repository has no such remote at all: a local
// checkout run by hand, with nowhere to publish to and nobody else to verify
// against. Not a publication failure — there was never anywhere for the note
// to go — so the engine says so and lets the run stand.
var ErrNoRemote = errors.New("no such remote")

// PushHistory is the forge's own record of pushes (#279): what a ref named
// before the push that made it name after. Nothing on the box can write it,
// unlike the run ledger in the clone.
type PushHistory interface {
	// PushBefore returns the push's before; ok is false when the forge holds
	// no such push or the push created the ref, and an error is the forge
	// not answering.
	PushBefore(ctx context.Context, ref, after string) (before string, ok bool, err error)
}

// SameTreeProofs is ADR 0021's check, counted dry before it skips anything:
// whether a merge commit's same-tree parent carries a proof that would stand
// in for the gate. It reads; it never lends a proof.
type SameTreeProofs interface {
	// Evaluate checks ADR 0021's conditions 1 to 4 for sha, in order, and
	// stops at the first that fails: 1, a parent with sha's tree; 2, sha's
	// first parent is an ancestor of that parent; 3, the parent's note
	// verifies under the box's pinned keys; 4, it is full scope and ran
	// every step the policy at the first parent runs.
	Evaluate(ctx context.Context, repoDir, sha string) SameTreeFinding
}

// SameTreeFinding is what SameTreeProofs.Evaluate found.
type SameTreeFinding struct {
	// Parent is the parent with sha's tree; empty when there is none.
	Parent string
	// StoppedBy is the first condition that failed, 0 when 1 to 4 held.
	StoppedBy int
	// Reason says why StoppedBy failed.
	Reason string
}
