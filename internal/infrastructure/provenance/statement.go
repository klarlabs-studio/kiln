package provenance

import (
	"context"
	"crypto/sha1" //nolint:gosec // git's object ids, not a security hash of ours
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/proofstatement"
)

// Statement checks a commit's delivered statement itself (ADR 0022, step
// 2), with kiln's own reader and no warden program: the box's note for the
// commit, as that exact object, against the operator's pinned keys, the
// tree git gives the commit, and the steps a plan and the box require,
// each executed.
type Statement struct {
	Runner execx.Runner
	// TrustedKeys are KILN_TRUSTED_KEYS: whole base64 ed25519 keys, or
	// their 16-hex fingerprints. Another form (an SSH key or fingerprint)
	// can't vouch for a statement and matches nothing.
	TrustedKeys []string
	// RetiredKeys are KILN_RETIRED_KEYS, fingerprint@last_signed: a retired
	// key vouches for last_signed and its ancestors only.
	RetiredKeys []string
	// Minimum are the steps every statement must show executed on this box
	// (KILN_STATEMENT_REQUIRE). Empty, no statement counts: the box sets
	// its floor before any plan builds from statements.
	Minimum []string
	// required are Minimum joined with the plan's prove.require, by For.
	required []string
	// Now is the clock; nil is the machine's.
	Now func() time.Time
}

// StatementFor is For, as the engine asks for it.
func (s *Statement) StatementFor(require []string) ports.NoteVerifier { return s.For(require) }

// Fingerprint hashes what the box's judgments rest on: its pinned and
// retired keys and its minimum steps, each sorted. Only the hash leaves
// the box's settings, never a key.
func (s *Statement) Fingerprint() string {
	sorted := func(l []string) []string { c := slices.Clone(l); slices.Sort(c); return c }
	b, _ := json.Marshal([3][]string{sorted(s.TrustedKeys), sorted(s.RetiredKeys), sorted(s.Minimum)})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// Refuses says why this box judges no statement at all, or "".
func (s *Statement) Refuses() string {
	switch {
	case len(s.TrustedKeys) == 0:
		return "no KILN_TRUSTED_KEYS pinned"
	case len(s.Minimum) == 0:
		return "KILN_STATEMENT_REQUIRE is empty: the box names the steps every statement must show executed before it builds from any"
	}
	return ""
}

// For is the checker for a plan that requires steps of its own, on top of
// the box's minimum.
func (s *Statement) For(require []string) *Statement {
	c := *s
	c.required = slices.Clone(s.Minimum)
	for _, r := range require {
		if !slices.Contains(c.required, r) {
			c.required = append(c.required, r)
		}
	}
	return &c
}

// Verify checks the box's own note for sha.
func (s *Statement) Verify(ctx context.Context, repoDir, sha string, policy isolation.Policy) ports.ProvenanceResult {
	if !policy.Skip {
		return forbidden()
	}
	note, err := (&Notes{Runner: s.Runner}).LocalNote(ctx, repoDir, sha)
	switch {
	case err != nil:
		return unjudged("the box's note could not be read: %v", err)
	case note == "":
		return reproveStatement("no statement for %s in %s", shortSHA(sha), NotesRef)
	}
	return s.VerifyNote(ctx, repoDir, sha, note, policy)
}

// VerifyNote checks one exact note object as sha's statement.
func (s *Statement) VerifyNote(ctx context.Context, repoDir, sha, note string, policy isolation.Policy) ports.ProvenanceResult {
	switch {
	case !policy.Skip:
		return forbidden()
	// From here on, anything that is not the note's own verdict is the
	// box's: it could not judge, and says so, never refuses the commit.
	case len(s.TrustedKeys) == 0:
		return unjudged("no KILN_TRUSTED_KEYS pinned: a statement counts only when a key the operator trusts signed it")
	case len(s.Minimum) == 0:
		return unjudged("KILN_STATEMENT_REQUIRE is empty: this box counts no statement until it names the steps every one must show executed")
	case !isFullSHA(sha) || !isFullSHA(note):
		return unjudged("%q or %q is not a full object id", sha, note)
	}
	// A substituted object is the box's too: the id is the remote's, the
	// bytes are the box's object store's, and git never replaces an object
	// it holds, so no note the commit's author pushes can repair it.
	body, err := s.blob(ctx, repoDir, note)
	if err != nil {
		return unjudged("%v", err)
	}
	tree, err := s.git(ctx, repoDir, "rev-parse", "--verify", "-q", sha+"^{tree}")
	if err != nil {
		return unjudged("the box does not hold commit %s", shortSHA(sha))
	}
	q := proofstatement.Question{
		Commit: sha, Tree: tree, RequiredSteps: s.required, ExecutedOnly: true, Now: s.now(),
	}
	for _, k := range s.TrustedKeys {
		switch {
		case isWholeKey(k):
			q.Keys = append(q.Keys, k)
		case fingerprintForm.MatchString(k):
			q.KeyFingerprints = append(q.KeyFingerprints, k)
		}
	}
	unanswered := false
	for _, pin := range s.RetiredKeys {
		fp, last, ok := strings.Cut(pin, "@")
		if !ok || !fingerprintForm.MatchString(fp) {
			continue
		}
		covers, err := s.ancestor(ctx, repoDir, sha, last)
		unanswered = unanswered || err != nil
		q.RetiredKeys = append(q.RetiredKeys, proofstatement.RetiredKey{Fingerprint: fp, Covers: covers})
	}
	v := proofstatement.Check(body, q)
	if !v.Accepted {
		why := v.Reason
		if v.Detail != "" {
			why += ": " + v.Detail
		}
		refusal := fmt.Sprintf("statement %s for %s refused: %s", shortSHA(note), shortSHA(sha), why)
		switch {
		case v.Reason == proofstatement.ReasonRetiredSigner && unanswered:
			// Signed by a retired key whose history git could not tell.
			return unjudged("%s, but git could not tell whether a retired key's last signed commit covers it", refusal)
		case v.Reason == proofstatement.ReasonFuture:
			// Refused only until its run's end, less the skew allowed: asked
			// again exactly then, an absolute time, so a box whose clock is
			// corrected meets it too. Named, so a person sees why it waits.
			at := v.CountsFrom.UTC()
			return ports.ProvenanceResult{Decision: ports.DecisionNotYet, RetryAt: at,
				Reason: refusal + ", counts from " + at.Format(time.RFC3339)}
		}
		return reproveStatement("%s", refusal)
	}
	return ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: fmt.Sprintf(
		"statement %s for %s is signed by a pinned key and shows %s executed",
		shortSHA(note), shortSHA(sha), strings.Join(s.required, ", "))}
}

// fingerprintForm is a key's 16-hex fingerprint, as warden and the format name
// an ed25519 key.
var fingerprintForm = regexp.MustCompile(`^[0-9a-f]{16}$`)

func isWholeKey(k string) bool {
	raw, err := base64.StdEncoding.Strict().DecodeString(k)
	return err == nil && len(raw) == 32 && base64.StdEncoding.EncodeToString(raw) == k
}

// blob reads note's bytes and checks they are note: git doesn't check an
// object's hash when it reads it, and a loose file under note's id could
// hold another note's bytes.
func (s *Statement) blob(ctx context.Context, repoDir, note string) ([]byte, error) {
	res, err := s.Runner.Run(ctx, execx.Cmd{Name: "git", Args: []string{"cat-file", "blob", note}, Dir: repoDir})
	if err != nil {
		return nil, fmt.Errorf("note %s is not a blob the box holds", shortSHA(note))
	}
	body := []byte(res.Stdout)
	header := fmt.Sprintf("blob %d\x00", len(body))
	var got string
	switch len(note) {
	case 40:
		sum := sha1.Sum(append([]byte(header), body...)) //nolint:gosec // git's object id
		got = hex.EncodeToString(sum[:])
	default:
		sum := sha256.Sum256(append([]byte(header), body...))
		got = hex.EncodeToString(sum[:])
	}
	if got != note {
		return nil, fmt.Errorf("the bytes the box holds under %s hash to %s: the object was substituted", shortSHA(note), shortSHA(got))
	}
	return body, nil
}

// ancestor reports whether git says commit is last or one of its
// ancestors: exit 1 is no; anything else git can't answer is an error,
// never a no.
func (s *Statement) ancestor(ctx context.Context, repoDir, commit, last string) (bool, error) {
	if !isFullSHA(last) {
		return false, fmt.Errorf("%q is not a full commit id", last)
	}
	_, err := s.Runner.Run(ctx, execx.Cmd{Name: "git", Args: []string{"merge-base", "--is-ancestor", commit, last}, Dir: repoDir})
	if err == nil {
		return true, nil
	}
	if code, ok := execx.ExitCode(err); ok && code == 1 {
		return false, nil
	}
	return false, err
}

func (s *Statement) git(ctx context.Context, repoDir string, args ...string) (string, error) {
	res, err := s.Runner.Run(ctx, execx.Cmd{Name: "git", Args: args, Dir: repoDir})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(res.Stdout), nil
}

func (s *Statement) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func forbidden() ports.ProvenanceResult {
	return ports.ProvenanceResult{Decision: ports.DecisionForbidden,
		Reason: "isolation policy forbids a statement for this event: a fork's pull request is never built from one"}
}

func unjudged(format string, a ...any) ports.ProvenanceResult {
	return ports.ProvenanceResult{Decision: ports.DecisionUnjudged, Reason: fmt.Sprintf(format, a...)}
}

func reproveStatement(format string, a ...any) ports.ProvenanceResult {
	return ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: fmt.Sprintf(format, a...)}
}
