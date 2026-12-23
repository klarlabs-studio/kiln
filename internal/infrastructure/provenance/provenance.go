// Package provenance decides whether Kiln may trust an existing Warden note
// instead of re-running the gate.
//
// The chain Kiln maintains has two links. Warden signs a note on the commit
// saying the configured checks ran and passed; Kiln records a digest saying
// this image was built from that commit. This package is the hinge between
// them: it is the only place that can shorten a run by trusting the first link.
//
// It fails closed in every direction. No pinned keys means no skip. An
// unsigned note means no skip. A policy that forbids skipping means no skip,
// whatever the note says. Missing `warden` means no skip — and then prove
// fails too, because a gate that cannot run has not passed.
package provenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/run"

	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/gitcred"
	"go.klarlabs.de/kiln/internal/infrastructure/sshkey"
)

// Skip reports whether the prove phase may be satisfied by the note.
// Warden verifies through the `warden verify` CLI.
//
// Shelling out rather than importing Warden is a deliberate boundary: Warden
// owns the note format, the hash chain and the signature scheme, and Kiln
// deliberately knows none of it. If Warden's verification rules change, Kiln
// inherits the change by running the newer binary.
type Warden struct {
	// Runner executes the verify command.
	Runner execx.Runner
	// Binary is the warden executable name (KILN_WARDEN).
	Binary string
	// TrustedKeys are operator-pinned signer keys. Empty disables skipping
	// entirely — see Verify.
	TrustedKeys []string
	// RemoteURL is the operator's pinned remote (#220), which a source
	// summary names the commit's repository by. Empty names none.
	RemoteURL string
	// Canonical puts a remote URL in the form RemoteURL is in, so a clone's
	// remote can be compared with it (boot.CanonicalRemoteURL). Nil
	// compares them as they are.
	Canonical func(url string) string
	// Signer and SSHKey are the signer warden signs a source summary with:
	// "" or "local" for warden's own key, "ssh" with SSHKey for an SSH key
	// (KILN_WARDEN_SIGNER, KILN_WARDEN_SSH_KEY). warden reads its signer from
	// the .warden.yaml where it runs, and a summary is attested in a scratch
	// with none (#242), so kiln names it from its own configuration, never a
	// checkout's.
	Signer, SSHKey string
	// Log is told what a summary leaves out. Nil says nothing.
	Log ports.Logger
	// RetiredKeys are the operator's retired signers (KILN_RETIRED_KEYS),
	// each fingerprint@last_signed: passed as --retired-key on the commit
	// key's verify and on attest when this warden takes them there
	// (warden#510, #330).
	RetiredKeys []string

	// help is warden's usage of a subcommand, by subcommand, kept once
	// warden answered; warned the uses already said to lack the flag.
	mu     sync.Mutex
	help   map[string]string
	warned map[string]bool
}

// NewWarden builds a verifier.
func NewWarden(r execx.Runner, binary string, trustedKeys []string) *Warden {
	if binary == "" {
		binary = "warden"
	}
	return &Warden{Runner: r, Binary: binary, TrustedKeys: trustedKeys}
}

// Verify resolves the skip decision.
//
// The ordering of the guards matters. Policy is consulted first, so a fork
// pull request never causes a subprocess to run at all — there is no verdict
// a note could produce that would change the answer, and not running is one
// less thing for a hostile head to influence.
//
// The trusted-key guard comes second. `warden verify` without --key will
// happily validate a note signed by any key, including one the pull request
// author generated five minutes ago. Requiring an operator-pinned key is what
// makes the skip meaningful, so an operator who has pinned nothing gets no
// skip rather than a weak one.
func (w *Warden) Verify(ctx context.Context, repoDir, sha string, policy isolation.Policy) ports.ProvenanceResult {
	if !policy.Skip {
		return ports.ProvenanceResult{Decision: ports.DecisionForbidden, Reason: "isolation policy forbids a provenance skip for this event"}
	}
	if len(w.TrustedKeys) == 0 {
		return ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: "no KILN_TRUSTED_KEYS pinned: kiln only skips for a note signed by a key the operator trusts"}
	}
	if strings.TrimSpace(sha) == "" {
		return ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: "no commit to verify"}
	}
	return w.verifyIn(ctx, repoDir, sha)
}

// VerifyNote is Verify for one exact note object: note, the object id of a
// note for sha, wherever the box got it from — its own refs/notes/warden or a
// remote's (#199, #206, #210).
//
// warden verify reads only the repository's refs/notes/warden, and that ref
// can change under it: another gate, or code the gate ran, can write it. So
// the note is verified in a scratch repository that borrows the box's
// objects (read-only, through git alternates) and whose refs/notes/warden
// holds that note and nothing else. What warden verifies is then exactly
// that object, and the box's own refs are never written.
func (w *Warden) VerifyNote(ctx context.Context, repoDir, sha, note string, policy isolation.Policy) ports.ProvenanceResult {
	if !policy.Skip {
		return ports.ProvenanceResult{Decision: ports.DecisionForbidden, Reason: "isolation policy forbids trusting a note for this event"}
	}
	if len(w.TrustedKeys) == 0 {
		return ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: "no KILN_TRUSTED_KEYS pinned: kiln only trusts a note signed by a key the operator trusts"}
	}
	if strings.TrimSpace(sha) == "" || strings.TrimSpace(note) == "" {
		return ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: "no commit or note to verify"}
	}
	// A full object id, never a prefix or an expression git resolves.
	if !isFullSHA(note) {
		return ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: fmt.Sprintf("%q is not a full note object id", note)}
	}
	scratch, err := w.noteScratch(ctx, repoDir, sha, note)
	if scratch != "" {
		defer func() { _ = os.RemoveAll(scratch) }()
	}
	if err != nil {
		return ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: "could not stage note " + note + " to verify: " + run.WithoutOutput(err)}
	}
	verdict := w.verifyIn(ctx, scratch, sha)
	if verdict.Skip() {
		verdict.Reason = fmt.Sprintf("warden note %s on %s is signed by a trusted key", shortSHA(note), shortSHA(sha))
	}
	return verdict
}

// noteScratch builds the repository VerifyNote runs warden in. The caller
// removes the returned directory, which is set even when err is.
func (w *Warden) noteScratch(ctx context.Context, repoDir, sha, note string) (string, error) {
	git := func(dir string, args ...string) (execx.Result, error) {
		return w.Runner.Run(ctx, execx.Cmd{Name: "git", Args: args, Dir: dir})
	}
	common, err := git(repoDir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", fmt.Errorf("find the box's objects: %w", err)
	}
	dir, err := os.MkdirTemp("", "kiln-verify-note-")
	if err != nil {
		return "", err
	}
	if _, err := git(dir, "init", "-q"); err != nil {
		return dir, fmt.Errorf("init: %w", err)
	}
	if err := w.writeConfig(dir); err != nil {
		return dir, fmt.Errorf("name warden's configuration: %w", err)
	}
	alternates := filepath.Join(dir, ".git", "objects", "info", "alternates")
	if err := os.WriteFile(alternates, []byte(filepath.Join(common.Output(), "objects")+"\n"), 0o600); err != nil {
		return dir, err
	}
	if kind, err := git(dir, "cat-file", "-t", note); err != nil || kind.Output() != "blob" {
		return dir, fmt.Errorf("%s is not a note object this box holds", note)
	}
	// Detached: a branch of the scratch's own pointing at the commit would
	// be named as one of its source refs by warden attest (#242).
	if _, err := git(dir, "update-ref", "--no-deref", "HEAD", sha); err != nil {
		return dir, fmt.Errorf("the box does not hold commit %s: %w", shortSHA(sha), err)
	}
	if _, err := git(dir, "-c", "user.name=kiln", "-c", "user.email=kiln@localhost",
		"notes", "--ref="+NotesRef, "add", "-C", note, sha); err != nil {
		return dir, fmt.Errorf("stage the note: %w", err)
	}
	// git does not check an object's hash when it reads it: a loose file
	// written under note's id can hold another note's bytes (review of
	// #240). notes add -C hashes what it copied, so the staged note is
	// note itself only if its id is note.
	staged, err := git(dir, "notes", "--ref="+NotesRef, "list", sha)
	if err != nil {
		return dir, fmt.Errorf("read the staged note: %w", err)
	}
	if got := staged.Output(); got != note {
		return dir, fmt.Errorf("the bytes the box holds under %s hash to %s: the object was substituted", note, got)
	}
	return dir, nil
}

// verifyIn runs warden verify for sha in dir.
func (w *Warden) verifyIn(ctx context.Context, repoDir, sha string) ports.ProvenanceResult {
	res, err := w.Runner.Run(ctx, execx.Cmd{
		Name: w.Binary,
		Args: append([]string{
			"verify",
			"--commit", sha,
			// --require-signed is implied by --key, but stating it makes the
			// intent legible in a process listing and survives a future
			// warden that decouples them.
			"--require-signed",
			"--key", strings.Join(w.TrustedKeys, ","),
			"--quiet",
		}, w.retiredArgs(ctx, "verify", "the commit key's provenance skip", verifyTakesRetiredForCommit)...),
		Dir: repoDir,
		// The verifier reads notes; it never runs repo-authored commands, so
		// it does not need a scrubbed environment. It does need the operator's,
		// to find the key material warden was configured with.
	})
	if err == nil {
		return ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: fmt.Sprintf("warden note on %s is signed by a trusted key", shortSHA(sha))}
	}

	var notFound *execx.NotFoundError
	if errors.As(err, &notFound) {
		// Not a skip and not, by itself, a failure: prove is about to run and
		// will fail on the same missing binary with a better message.
		return ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: fmt.Sprintf("%s not on PATH: cannot check provenance", w.Binary)}
	}
	if code, ok := execx.ExitCode(err); ok {
		// Warden's words go to the box's log, not the reason: the reason is
		// the prove check's summary when the gate then passes (#307).
		if detail := strings.TrimSpace(res.Stderr); detail != "" && w.Log != nil {
			w.Log.Warn("warden verify refused the note", "exit", code, "said", gitcred.RedactURLsIn(detail))
		}
		return ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: fmt.Sprintf("warden verify exited %d: %s", code, verdictHint(code))}
	}
	return ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: fmt.Sprintf("warden verify could not run: %s", run.WithoutOutput(err))}
}

// verdictHint turns warden's --quiet exit code into something an operator can
// act on. --quiet prints nothing by design, so without this the Check summary
// would read "exited 1" and leave the reader to guess.
func verdictHint(code int) string {
	switch code {
	case 1:
		return "no trusted, signed note covers this commit — re-proving"
	default:
		return "provenance not established — re-proving"
	}
}

// VSAPredicateType is the SLSA Verification Summary Attestation warden emits.
// It is a standard type, so a consumer that has never heard of warden can
// still read the verdict, the policy it was measured against, and when.
const VSAPredicateType = "https://slsa.dev/verification_summary/v1"

// SourceAttestation returns Warden's own verification summary for a commit.
//
// This exists because kiln paraphrasing warden is weaker than carrying what
// warden said. Kiln can report "the gate passed" in its build provenance, but
// that is kiln's word for somebody else's verdict: a reader has to trust kiln
// about warden rather than warden about warden. Warden's VSA names the
// verifier, the policy file, the levels reached and the time — in a standard
// shape a generic SLSA consumer already understands.
//
// It summarises note, the exact note object the run stood on, never whatever
// the box's refs/notes/warden names by the time of the publish: a gate, or a
// process it left behind, can point that ref at another signed note for the
// commit in between (#242). So warden attests in the scratch repository
// VerifyNote stages that one object in (re-hashed: its id must be note), after
// that object verifies there as signed by a pinned key, when keys are pinned.
// The scratch names the run's ref, which kiln checked against the remote, and
// the pinned remote URL as its origin; its .warden.yaml is kiln's, naming only
// the box's signer; nothing of the box's own refs or configuration. The note
// is read back afterwards and returned with the summary, so the caller can
// compare it with the one it stood on. That comparison catches a faulty
// adapter, not an attacker: the note read back is the one this adapter
// staged, and what makes it the run's note is the staging and its re-hash.
//
// With an SSH signer named, the signature warden made must be by that key:
// warden signs with its own key, silently, when it cannot use the one it is
// named (review of #246, N1). A summary by another key is an error wrapping
// ports.ErrSummarySigner, which fails the publish rather than shipping a
// summary every consumer pinning the SSH key rejects. So is a warden attest
// that fails, or prints nothing, on such a box (an encrypted key with no
// agent, say): the box's key made no summary, and an artifact shipped
// without one would hide that.
//
// The caller treats every other error as "nothing to attach": the artifact
// is still publishable and its build provenance still stands, it simply
// travels without the source half attached.
func (w *Warden) SourceAttestation(ctx context.Context, repoDir, sha, ref, note string) (ports.SourceSummary, error) {
	if strings.TrimSpace(sha) == "" || !isFullSHA(note) {
		return ports.SourceSummary{}, fmt.Errorf("provenance: %q is not a full note object id for %s", note, shortSHA(sha))
	}
	scratch, err := w.noteScratch(ctx, repoDir, sha, note)
	if scratch != "" {
		defer func() { _ = os.RemoveAll(scratch) }()
	}
	if err != nil {
		return ports.SourceSummary{}, fmt.Errorf("provenance: stage note %s: %w", note, err)
	}
	git := func(args ...string) error {
		_, err := w.Runner.Run(ctx, execx.Cmd{Name: "git", Args: args, Dir: scratch})
		return err
	}
	if strings.HasPrefix(ref, "refs/") && git("check-ref-format", ref) == nil {
		if err := git("update-ref", ref, sha); err != nil {
			return ports.SourceSummary{}, fmt.Errorf("provenance: name %s in the scratch: %w", ref, err)
		}
	} else if ref != "" && w.Log != nil {
		w.Log.Warn("the source summary names no source ref: the run's ref is not a full ref name", "ref", ref)
	}
	keyID, err := w.sshKeyID()
	if err != nil {
		return ports.SourceSummary{}, err
	}
	if w.RemoteURL != "" {
		if err := git("config", "remote.origin.url", w.RemoteURL); err != nil {
			return ports.SourceSummary{}, fmt.Errorf("provenance: name the remote in the scratch: %w", err)
		}
	}
	// With keys pinned, kiln verifies the note before it is summarised, and
	// warden is handed them as its roster: the scratch's .warden.yaml is
	// kiln's and names none. A box with none still carries a summary, of
	// an exact but unverified note: warden reports it passed and gated
	// (signed, if it is), never trusted. The binding to the exact note
	// stands either way.
	args := []string{"attest", "--commit", sha, "--predicate", "vsa", "--sign"}
	if len(w.TrustedKeys) > 0 {
		if v := w.verifyIn(ctx, scratch, sha); !v.Skip() {
			return ports.SourceSummary{}, fmt.Errorf("provenance: note %s does not verify: %s", shortSHA(note), v.Reason)
		}
		args = append(args, "--key", strings.Join(w.TrustedKeys, ","))
		args = append(args, w.retiredArgs(ctx, "attest", "the source summary", attestTakesRetired)...)
	}
	// --sign is what makes this worth carrying. Without it warden emits a bare
	// statement that kiln would have to sign on warden's behalf, and a
	// consumer reading that signature learns only that kiln says warden said
	// something. Signed here, the claim reaches the artifact verifiable
	// against warden's own public key.
	res, err := w.Runner.Run(ctx, execx.Cmd{
		Name: w.Binary,
		Args: args,
		Dir:  scratch,
	})
	if err != nil {
		// What attest printed is in err already, where the publish check
		// leaves it out (#307); repeated after it, nothing could.
		return ports.SourceSummary{}, w.attestFailed(keyID, fmt.Errorf("provenance: warden attest: %w", err))
	}
	body := strings.TrimSpace(res.Stdout)
	if body == "" || !strings.HasPrefix(body, "{") {
		return ports.SourceSummary{}, w.attestFailed(keyID,
			fmt.Errorf("provenance: warden produced no attestation for %s", shortSHA(sha)))
	}
	if keyID != "" {
		if got := signedBy(body); got != keyID {
			return ports.SourceSummary{}, fmt.Errorf("%w: warden signed with %q, not the SSH key %s (%s)",
				ports.ErrSummarySigner, got, w.SSHKey, keyID)
		}
	}
	read, err := w.Runner.Run(ctx, execx.Cmd{Name: "git", Args: []string{"notes", "--ref=" + NotesRef, "list", sha}, Dir: scratch})
	if err != nil {
		return ports.SourceSummary{}, fmt.Errorf("provenance: read back the attested note: %w", err)
	}
	return ports.SourceSummary{VSA: []byte(body), Note: read.Output()}, nil
}

// attestFailed is err, marked ports.ErrSummarySigner when the box names an
// SSH signer (keyID): no summary by that key was made.
func (w *Warden) attestFailed(keyID string, err error) error {
	if keyID == "" {
		return err
	}
	return fmt.Errorf("%w: the SSH key %s signed nothing: %w", ports.ErrSummarySigner, w.SSHKey, err)
}

// sshKeyID is the fingerprint warden names the box's SSH signer by, as the
// keyid of what it signs, or "" when the box names warden's own key.
func (w *Warden) sshKeyID() (string, error) {
	if !strings.EqualFold(w.Signer, "ssh") {
		return "", nil
	}
	fp, err := sshkey.Fingerprint(w.SSHKey)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ports.ErrSummarySigner, err)
	}
	return fp, nil
}

// signedBy is the keyid of the first signature on a DSSE envelope.
func signedBy(envelope string) string {
	var e struct {
		Signatures []struct {
			KeyID string `json:"keyid"`
		} `json:"signatures"`
	}
	if json.Unmarshal([]byte(envelope), &e) != nil || len(e.Signatures) == 0 {
		return ""
	}
	return e.Signatures[0].KeyID
}

// writeConfig gives warden, in dir, the only .warden.yaml it reads there:
// kiln's, naming the box's signer (an SSH key, or warden's own) and no
// trusted keys, since the roster is handed over as --key. It is written
// whatever the signer, so nothing else placed in the scratch before it, a
// file or a link (#237), can name warden a signer or a roster (review of
// #246, N2).
func (w *Warden) writeConfig(dir string) error {
	cfg := "signing:\n  signer: local\ntrusted_keys: []\n"
	if strings.EqualFold(w.Signer, "ssh") {
		cfg = "signing:\n  signer: ssh\n  ssh_key: " + strconv.Quote(w.SSHKey) + "\ntrusted_keys: []\n"
	}
	path := filepath.Join(dir, ".warden.yaml")
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// O_EXCL: a link put there since the remove is refused, never followed.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // kiln's own scratch
	if err != nil {
		return err
	}
	if _, err := f.WriteString(cfg); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func shortSHA(sha string) string {
	if len(sha) <= 7 {
		return sha
	}
	return sha[:7]
}

// retiredArgs are the --retired-key arguments for warden's sub, used for
// use, when this warden takes them there (#330); none otherwise, and the box
// says so once for that use. Nothing is asked of warden without retired keys.
func (w *Warden) retiredArgs(ctx context.Context, sub, use string, takes func(help string) bool) []string {
	if len(w.RetiredKeys) == 0 {
		return nil
	}
	if !takes(w.helpFor(ctx, sub)) {
		w.mu.Lock()
		first := !w.warned[use]
		if w.warned == nil {
			w.warned = map[string]bool{}
		}
		w.warned[use] = true
		w.mu.Unlock()
		if first && w.Log != nil {
			w.Log.Warn("KILN_RETIRED_KEYS is set, but "+w.Binary+" "+sub+" does not take --retired-key for "+use+
				" (warden#510): a note a retired key signed is refused there, and the work is proven again", "use", use)
		}
		return nil
	}
	out := make([]string, 0, 2*len(w.RetiredKeys))
	for _, pin := range w.RetiredKeys {
		out = append(out, "--retired-key", pin)
	}
	return out
}

// helpFor is `warden <sub> -h` (sub may name a nested command, such as
// "status publish"), kept once warden answered with a usage that
// names its -key flag; anything else is asked again next time.
func (w *Warden) helpFor(ctx context.Context, sub string) string {
	w.mu.Lock()
	if h, ok := w.help[sub]; ok {
		w.mu.Unlock()
		return h
	}
	w.mu.Unlock()
	res, _ := w.Runner.Run(ctx, execx.Cmd{Name: w.Binary, Args: append(strings.Fields(sub), "-h"), Dir: os.TempDir()})
	text := res.Stdout + res.Stderr
	if hasFlag(text, "key") {
		w.mu.Lock()
		if w.help == nil {
			w.help = map[string]string{}
		}
		w.help[sub] = text
		w.mu.Unlock()
	}
	return text
}

// verifyTakesRetiredForCommit says whether warden's verify takes
// --retired-key for the commit key (warden#510). Its usage keeps the opening
// "with --proof-key tree or equivalent:", which serves reads as the keys the
// flag serves, so the commit-key use is read from the text after it: warden
// says "It applies to the commit key too".
func verifyTakesRetiredForCommit(help string) bool {
	desc := strings.Join(strings.Fields(flagUsage(help, "retired-key")), " ")
	return hasFlag(help, "retired-key") && strings.Contains(desc, "applies to the commit key too")
}

// attestTakesRetired says whether warden's attest takes --retired-key: its
// usage has no proof-key opening, so the flag is the use.
func attestTakesRetired(help string) bool { return hasFlag(help, "retired-key") }

// TakesRetiredForCommitKey says whether the warden binary's verify takes
// --retired-key for the commit key (warden#510): for kiln doctor.
func TakesRetiredForCommitKey(ctx context.Context, r execx.Runner, binary string) bool {
	if binary == "" {
		binary = "warden"
	}
	res, _ := r.Run(ctx, execx.Cmd{Name: binary, Args: []string{"verify", "-h"}, Dir: os.TempDir()})
	return verifyTakesRetiredForCommit(res.Stdout + res.Stderr)
}
