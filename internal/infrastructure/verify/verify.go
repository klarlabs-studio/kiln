// Package verify checks a published artifact's whole provenance chain.
//
// Kiln's value is a claim: "this artifact was built from that commit, and that
// commit passed its gate." Producing the claim is only half the job — until
// something can check it, an operator holding an image reference has to take
// the build box's word for it.
//
// This walks the chain in the order a sceptic would:
//
//	signature   somebody vouched for these exact bytes
//	provenance  an attestation says where they came from
//	builder     that attestation was made by kiln, not by anyone
//	source      the commit it names carries a trustworthy warden note
//
// Each link is reported separately, and a break in one does not hide the
// others. "The signature is fine but the source gate is missing" is a far more
// useful answer than "invalid".
package verify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"go.klarlabs.de/kiln/internal/infrastructure/attest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// Status is one link's outcome.
type Status string

const (
	// Pass means the link was checked and held.
	Pass Status = "ok"
	// Fail means the link was checked and broke. Any Fail makes the whole
	// verification fail.
	Fail Status = "FAIL"
	// Unknown means the link could not be checked — no key pinned, no local
	// clone to read a note from. Not a pass: a verifier that reports "fine"
	// when it looked at nothing is worse than useless.
	Unknown Status = "unknown"
	// NotRequired means the policy does not ask for the link
	// (signature.provenanceOnly, #388). It neither breaks the chain nor
	// leaves it incomplete: the policy decided, not a missing input.
	NotRequired Status = "skip"
)

// Link is one step in the chain.
type Link struct {
	Name   string
	Status Status
	Detail string
}

// Report is the whole walk.
type Report struct {
	// Reference is the artifact that was checked.
	Reference string
	Links     []Link
	// Statement is the parsed provenance, when one was found.
	Statement *attest.Statement
	// SourceRequired records that the policy demanded a source verdict, so
	// OK() can treat an unestablished one as a break rather than a caveat.
	SourceRequired bool
}

// essentialLinks are the ones that must be positively established, not merely
// un-broken. They are the artifact's own claims: who signed it, what the
// provenance says, and whether kiln wrote that provenance. All three are
// checkable from the artifact alone.
var essentialLinks = []string{"signature", "provenance", "builder"}

// OK reports whether the artifact's own chain held.
//
// A Fail anywhere breaks it. An Unknown breaks it too — but only for the
// essential links, because "I could not check the signature" must never read
// the same as "the signature is good". A source gate left Unknown is a caveat
// rather than a break: the artifact really is signed and really does carry
// kiln provenance, and what went unchecked is the commit's gate, which needs a
// local clone the verifier may legitimately not have.
func (r Report) OK() bool {
	for _, l := range r.Links {
		if l.Status == Fail {
			return false
		}
		if l.Status == Unknown && slices.Contains(r.essential(), l.Name) {
			return false
		}
	}
	return true
}

// essential is the link set this report had to establish. A policy with
// source.required promotes the source gate into it, which is the difference
// between "we would like the commit to have been gated" and "we do not deploy
// commits that were not".
func (r Report) essential() []string {
	if r.SourceRequired {
		return append(slices.Clone(essentialLinks), "source gate")
	}
	return essentialLinks
}

// Complete reports whether the chain was fully established — no link left
// Unknown. A caller enforcing provenance should require this, not just OK.
func (r Report) Complete() bool {
	for _, l := range r.Links {
		if l.Status != Pass && l.Status != NotRequired {
			return false
		}
	}
	return true
}

// String renders the report the way the CLI prints it.
func (r Report) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n\n", r.Reference)
	for _, l := range r.Links {
		fmt.Fprintf(&b, "  %-8s %-12s %s\n", l.Status, l.Name, l.Detail)
	}
	return b.String()
}

// Options configure a walk.
type Options struct {
	// Reference is the artifact: an image ref, ideally by digest.
	Reference string
	// ProvenanceOnly does not ask for an image signature: the policy's
	// signature.provenanceOnly (#388). The attestation's signer and the
	// builder are checked as always.
	ProvenanceOnly bool
	// Bundle, when set, is a directory `cosign save --dir` wrote: the image
	// with its signatures and attestations. Everything is verified from it,
	// against TrustedRoot, with no registry and no transparency-log lookup.
	// It must hold Reference's digest.
	Bundle string
	// RepoDir is a local clone, used to check the warden note on the commit
	// the provenance names. Without it the source link stays Unknown.
	RepoDir string
	// CosignKey is a public key for keyed verification. Empty selects keyless,
	// which additionally needs Identity and Issuer.
	CosignKey string
	// CosignKeys lists several public keys, any one of which may have signed:
	// an artifact key mid-rotation. Takes precedence over CosignKey.
	CosignKeys []string
	// TrustedRoot is a Sigstore trusted root for a private transparency log.
	// Empty trusts the public Sigstore instance.
	TrustedRoot string
	// Identity and Issuer pin who is allowed to have signed, for keyless
	// verification. cosign refuses keyless verification without them, and so
	// it should: a signature by *anyone* proves nothing.
	Identity string
	Issuer   string
	// TrustedKeys are the warden signers whose note counts as a gate.
	TrustedKeys []string
	// WardenBin is the gate binary.
	WardenBin string

	// AllowedBuilders are the SLSA builder IDs this verification accepts. A
	// trailing @ matches any version.
	//
	// Empty means "kiln only", which is the right default for `kiln verify`
	// with no policy and the wrong one for a consumer checking somebody else's
	// artifact — hence the field. Verifying a GitHub Actions build with the
	// same command and the same report is what makes this tool adoptable by
	// people who will never run kiln.
	AllowedBuilders []string
	// SourceRepository and SourceRefs constrain where the artifact was built
	// from, read from the signed provenance (#145). Empty is no constraint.
	SourceRepository string
	SourceRefs       []string

	// SourceKeys are the gate's own public keys, base64 ed25519.
	//
	// With these the source verdict is checked against the signature the gate
	// made, read off the artifact itself — no clone, no warden binary, no
	// trust in the builder that carried it. Without them the walk falls back
	// to reading the note out of a local clone, which is strictly weaker and
	// needs a machine that has one.
	SourceKeys []string
	// RetiredSourceKeys are gate keys no longer current (#335): a summary
	// one signed counts only for its LastSigned commit or an ancestor,
	// which the clone at RepoDir says.
	RetiredSourceKeys []RetiredKey
	// AllowedGates are verifier IDs whose summary is acceptable. Empty accepts
	// any, and says so rather than implying a check happened.
	AllowedGates []string
	// RequiredLevels the summary must claim, e.g. WARDEN_SOURCE_SIGNED.
	RequiredLevels []string
	// SourceRequired turns an unestablished source verdict from a caveat into
	// a failure.
	SourceRequired bool
}

// Verifier walks the chain.
type Verifier struct {
	Runner execx.Runner
	Cosign string
}

// New builds a verifier.
func New(r execx.Runner) *Verifier { return &Verifier{Runner: r, Cosign: "cosign"} }

// WithCosign is the verifier with another cosign binary.
func (v *Verifier) WithCosign(bin string) *Verifier {
	if bin != "" {
		v.Cosign = bin
	}
	return v
}

// ErrIncomplete reports a chain with a broken link.
var ErrIncomplete = errors.New("provenance chain incomplete")

// Verify walks every link and returns the report. The error is non-nil when a
// link failed; the report is populated either way, because a caller needs to
// see which link broke.
func (v *Verifier) Verify(ctx context.Context, opts Options) (Report, error) {
	report := Report{Reference: opts.Reference, SourceRequired: opts.SourceRequired}

	if err := checkReferenceShape(opts.Reference); err != nil {
		report.Links = append(report.Links, Link{"reference", Fail, err.Error()})
		return report, ErrIncomplete
	}

	if opts.Bundle != "" {
		link := checkBundle(opts)
		report.Links = append(report.Links, link)
		if link.Status != Pass {
			return report, ErrIncomplete
		}
	}

	if _, err := v.Runner.LookPath(v.Cosign); err != nil {
		report.Links = append(report.Links, Link{
			"signature", Unknown, "cosign is not installed, so nothing could be checked",
		})
		return report, fmt.Errorf("%w: cosign is required to verify anything", ErrIncomplete)
	}

	if opts.ProvenanceOnly {
		report.Links = append(report.Links, Link{"signature", NotRequired,
			"not required by the policy (signature.provenanceOnly): the provenance attestation's signer is checked instead"})
	} else {
		report.Links = append(report.Links, v.checkSignature(ctx, opts))
	}

	stmt, link := v.checkProvenance(ctx, opts)
	report.Links = append(report.Links, link)
	if stmt != nil {
		report.Statement = stmt
		report.Links = append(report.Links, checkBuilder(*stmt, opts.AllowedBuilders))
		if link, ok := checkOrigin(*stmt, opts); ok {
			report.Links = append(report.Links, link)
		}
		report.Links = append(report.Links, v.checkSource(ctx, opts, *stmt))
	}

	if !report.OK() {
		return report, ErrIncomplete
	}
	return report, nil
}

// checkReferenceShape rejects what this walk cannot check.
//
// A binary release is verified against downloaded files rather than a
// registry, so pointing this at a release tag would produce a cosign error
// about a missing image — technically true and completely unhelpful. Saying
// what to run instead costs three lines and saves an afternoon.
func checkReferenceShape(ref string) error {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return errors.New("no artifact reference given")
	}
	if strings.Contains(ref, "@sha256:") || strings.Contains(ref, "/") {
		return nil
	}
	return fmt.Errorf(
		"%q looks like a release tag, not an image. A binary release is verified against its "+
			"downloaded files:\n"+
			"           cosign verify-blob-attestation --key <key> \\\n"+
			"             --type %s \\\n"+
			"             --bundle %s checksums.txt",
		ref, attest.CosignType, "provenance.intoto.jsonl")
}

// checkSignature asks cosign whether anyone vouched for these bytes.
func (v *Verifier) checkSignature(ctx context.Context, opts Options) Link {
	_, trust, err := v.cosignEach(ctx, opts, func(args []string) []string {
		return append(args, opts.target())
	}, "verify")
	if err != nil {
		return Link{"signature", statusOf(err), err.Error()}
	}
	return Link{"signature", Pass, "cosign accepted " + trust}
}

// checkProvenance fetches the attestation and parses the predicate out of it.
func (v *Verifier) checkProvenance(ctx context.Context, opts Options) (*attest.Statement, Link) {
	res, _, err := v.cosignEach(ctx, opts, func(args []string) []string {
		return append(args, "--type", attest.CosignType, opts.target())
	}, "verify-attestation")
	if err != nil {
		return nil, Link{"provenance", statusOf(err), err.Error()}
	}

	stmt, err := statementFromAttestations(res.Stdout)
	if err != nil {
		return nil, Link{"provenance", Fail, err.Error()}
	}
	return &stmt, Link{
		"provenance", Pass,
		fmt.Sprintf("built from %s on %s", short(stmt.SourceCommit()),
			orNoRef(stmt.Predicate.BuildDefinition.ExternalParameters.SourceRef())),
	}
}

// Proof verifies an image's signature and its provenance attestation with
// one public key, and returns the attested statement (#374). It is the
// signature and provenance links of Verify, without a source gate or a
// builder policy, which the caller judges on its own.
func (v *Verifier) Proof(ctx context.Context, reference, key, trustedRoot string) (attest.Statement, error) {
	opts := Options{Reference: reference, CosignKey: key, TrustedRoot: trustedRoot}
	if l := v.checkSignature(ctx, opts); l.Status != Pass {
		return attest.Statement{}, fmt.Errorf("signature: %s", l.Detail)
	}
	stmt, l := v.checkProvenance(ctx, opts)
	if l.Status != Pass || stmt == nil {
		return attest.Statement{}, fmt.Errorf("provenance: %s", l.Detail)
	}
	return *stmt, nil
}

// unconfigured marks a verification that could not be attempted for want of
// an identity to check against. It reports Unknown, not Fail.
type unconfigured struct{ msg string }

func (u unconfigured) Error() string { return u.msg }

func statusOf(err error) Status {
	if errors.As(err, new(unconfigured)) {
		return Unknown
	}
	return Fail
}

// cosignEach runs one cosign verification against every acceptable signer in
// turn and returns the first that holds, with a description of whose it was.
//
// One key, or a keyless identity, is one attempt. Several keys are an artifact
// key mid-rotation: the old and the new are both legitimate for the overlap,
// so either may hold, and the report names the one that did — the fact an
// operator needs before retiring the other.
func (v *Verifier) cosignEach(
	ctx context.Context, opts Options, finish func([]string) []string, sub string,
) (execx.Result, string, error) {
	keys := opts.keys()
	if len(keys) == 0 {
		args, err := verifyArgs(sub, opts, "")
		if err != nil {
			return execx.Result{}, "", unconfigured{err.Error()}
		}
		res, err := v.Runner.Run(ctx, execx.Cmd{Name: v.Cosign, Args: finish(args), Dir: opts.RepoDir})
		if err != nil {
			return res, "", errors.New(explain(condense(err), opts))
		}
		return res, describeTrust(opts), nil
	}

	var last error
	for _, key := range keys {
		args, err := verifyArgs(sub, opts, key)
		if err != nil {
			return execx.Result{}, "", err
		}
		res, err := v.Runner.Run(ctx, execx.Cmd{Name: v.Cosign, Args: finish(args), Dir: opts.RepoDir})
		if err == nil {
			if len(keys) == 1 {
				return res, "the pinned key", nil
			}
			return res, "the pinned key " + key, nil
		}
		last = err
	}
	detail := explain(condense(last), opts)
	if len(keys) > 1 {
		detail = fmt.Sprintf("none of the pinned keys (%s) verified it: %s", strings.Join(keys, ", "), detail)
	}
	return execx.Result{}, "", errors.New(detail)
}

// keys is the keyed roster: the rotation list, else the single key.
func (o Options) keys() []string {
	if len(o.CosignKeys) > 0 {
		return o.CosignKeys
	}
	if o.CosignKey != "" {
		return []string{o.CosignKey}
	}
	return nil
}

// explain adds the fix to a refusal whose cause is the trust root, not the
// artifact.
//
// cosign refuses a signature whose transparency-log entry is in a log this
// machine does not trust with "not enough verified log entries … 0 < 1". That
// is what an artifact signed into a private log looks like to a verifier
// holding only the public root, and on its own it reads like a forgery.
func explain(detail string, opts Options) string {
	if !strings.Contains(detail, "not enough verified log entries") {
		return detail
	}
	if opts.TrustedRoot != "" {
		return detail + " — its log entry is not in the log " + opts.TrustedRoot + " describes"
	}
	return detail + " — its log entry is not in a log this machine trusts; if it was signed into " +
		"a private transparency log, pass that log's --trusted-root (signature.trustedRoot in a policy)"
}

// checkBuilder confirms kiln made the claim.
//
// This link is not ceremony. cosign verified that a *trusted key* signed an
// attestation; it did not check what the attestation says. Anyone with that
// key can attest anything, so a reader about to trust kiln-specific fields —
// the source gate in particular — must first confirm kiln wrote them.
func checkBuilder(stmt attest.Statement, allowed []string) Link {
	id := stmt.Predicate.RunDetails.Builder.ID

	if len(allowed) == 0 {
		// No policy: this is `kiln verify` on what is presumed to be kiln's
		// own output, and the kiln-specific fields below are only meaningful
		// if kiln wrote them.
		if !stmt.BuiltByKiln() {
			return Link{"builder", Fail, fmt.Sprintf(
				"attested by %q, which is not kiln — its sourceGate claim means nothing here. "+
					"Name it in provenance.builders to accept it", id)}
		}
		return Link{"builder", Pass, id}
	}

	if id == "" {
		return Link{"builder", Fail, "the provenance names no builder, so nothing says who made this claim"}
	}
	if !builderAllowed(id, allowed) {
		return Link{"builder", Fail, fmt.Sprintf(
			"built by %s, which the policy does not allow", id)}
	}
	return Link{"builder", Pass, id}
}

// builderAllowed matches a builder ID against the policy's roster.
//
// A trailing @ is a version wildcard: "…/kiln@" accepts "…/kiln@v0.1.0". It is
// a prefix match and nothing cleverer on purpose — a regex here would be a
// place for a policy author to write something that accidentally matches a
// builder they have never heard of.
func builderAllowed(id string, allowed []string) bool {
	for _, want := range allowed {
		switch {
		case strings.HasSuffix(want, "@"):
			if strings.HasPrefix(id, want) {
				return true
			}
		case id == want:
			return true
		}
	}
	return false
}

// checkSource walks back to Warden's note on the commit the provenance names.
//
// This is the link that makes the chain a chain. Everything above proves the
// artifact came from a commit; only this says the commit was ever gated.
func (v *Verifier) checkSource(ctx context.Context, opts Options, stmt attest.Statement) Link {
	commit := stmt.SourceCommit()
	if commit == "" {
		return Link{"source gate", Fail, "the provenance names no commit"}
	}

	// The gate's own signed summary, if the policy says whose signature counts.
	// This is the strongest form of the check and the only one that works from
	// anywhere: the verdict travels on the artifact, signed by the gate, so
	// neither a clone nor the gate's binary has to exist on this machine.
	if len(opts.SourceKeys) > 0 {
		return v.checkCarriedSummary(ctx, opts, commit)
	}

	gate := stmt.Predicate.BuildDefinition.InternalParameters.SourceGate
	if opts.RepoDir == "" && !stmt.BuiltByKiln() {
		// Somebody else's build carries no kiln gate claim to report, and the
		// usual route for such an artifact is a policy, so say what in one
		// would settle it rather than describe a claim that is not there.
		return Link{"source gate", Unknown, fmt.Sprintf(
			"not checked: %s carries no source verdict kiln can read; name the gate's keys in "+
				"source.keys to require one, or pass --dir <clone> to read a warden note on %s",
			orNone(stmt.Predicate.RunDetails.Builder.ID), short(commit))}
	}
	if opts.RepoDir == "" {
		// The predicate's own claim is worth reporting, but it is kiln
		// vouching for itself. Only the note settles it.
		return Link{"source gate", Unknown, fmt.Sprintf(
			"provenance claims %s (reproved=%v); pass --dir <clone> to check the note itself",
			gate.Tool, gate.Reproved)}
	}

	bin := opts.WardenBin
	if bin == "" {
		bin = "warden"
	}
	if _, err := v.Runner.LookPath(bin); err != nil {
		return Link{"source gate", Unknown, bin + " is not installed, so the note could not be read"}
	}

	args := []string{"verify", "--commit", commit, "--quiet"}
	if len(opts.TrustedKeys) > 0 {
		args = append(args, "--require-signed", "--key", strings.Join(opts.TrustedKeys, ","))
	}
	if _, err := v.Runner.Run(ctx, execx.Cmd{Name: bin, Args: args, Dir: opts.RepoDir}); err != nil {
		return Link{"source gate", Fail, fmt.Sprintf("no trustworthy warden note on %s", short(commit))}
	}

	detail := fmt.Sprintf("warden note on %s", short(commit))
	if len(opts.TrustedKeys) == 0 {
		// Without pinned keys the note was only checked for existence and
		// integrity, not for who signed it. Saying "ok" without that caveat
		// would overstate what was established.
		detail += " (unpinned: signer not checked — pass --key)"
	}
	if !gate.Reproved {
		detail += "; checks were inherited, not re-run"
	}
	return Link{"source gate", Pass, detail}
}

// checkCarriedSummary verifies the source verdict the artifact carries.
//
// cosign downloads it; cosign does not judge it. `verify-attestation` would
// check the signature of whoever *attached* the envelope — the build platform
// — and that is precisely the signature that does not matter. The claim is the
// gate's, so it stands or falls on the gate's key.
//
// Every configured key is tried rather than the one the envelope names. A DSSE
// keyid is attacker-controlled metadata: fine for selecting a key from a
// roster, worthless as an authorisation.
func (v *Verifier) checkCarriedSummary(ctx context.Context, opts Options, builtFrom string) Link {
	res, err := v.carriedAttestations(ctx, opts)
	if err != nil {
		return Link{"source gate", Fail, "no source summary on this artifact: " + condense(err)}
	}

	var lastDetail string
	for line := range strings.SplitSeq(strings.TrimSpace(res.Stdout), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		envelope, summary, err := attest.ParseEnvelope([]byte(line))
		if err != nil {
			// Some other attestation on the same artifact — the build
			// provenance, an SBOM. Not a failure; just not this.
			continue
		}
		keyID, ok := envelope.VerifiedBy(opts.SourceKeys)
		retiredNote := ""
		if !ok {
			var detail string
			keyID, retiredNote, detail, ok = v.retiredSigner(ctx, opts, envelope, builtFrom)
			if !ok {
				lastDetail = detail
				continue
			}
		}
		if detail, ok := acceptSummary(summary, keyID, builtFrom, opts); ok {
			if retiredNote != "" {
				detail += "; " + retiredNote
			}
			return Link{"source gate", Pass, detail}
		} else {
			lastDetail = detail
		}
	}

	if lastDetail == "" {
		lastDetail = "this artifact carries no source summary"
	}
	return Link{"source gate", Fail, lastDetail}
}

// acceptSummary applies the policy to an authenticated summary.
func acceptSummary(s attest.VSAStatement, keyID, builtFrom string, opts Options) (string, bool) {
	verifier := s.Predicate.Verifier.ID
	if len(opts.AllowedGates) > 0 && !slices.Contains(opts.AllowedGates, verifier) {
		return fmt.Sprintf("gated by %s, which the policy does not allow", orNone(verifier)), false
	}
	if !s.Passed() {
		return fmt.Sprintf("the source gate reported %q", orNone(s.Predicate.VerificationResult)), false
	}
	for _, want := range opts.RequiredLevels {
		if !hasLevel(s.Predicate.VerifiedLevels, want) {
			return fmt.Sprintf("the source gate did not reach %s (got %v)",
				want, s.Predicate.VerifiedLevels), false
		}
	}

	// The join. Two verified claims about two different commits are not a
	// chain: without this, a summary for a well-gated commit could ride on an
	// artifact built from an ungated one, and both signatures would check out.
	commit := s.SourceCommit()
	if commit == "" {
		return "the source summary names no commit", false
	}
	if commit != builtFrom {
		return fmt.Sprintf("the source summary is for %s but the artifact was built from %s",
			short(commit), short(builtFrom)), false
	}

	detail := fmt.Sprintf("%s at %s, signed by %s", orNone(verifier), short(commit), orNone(keyID))
	if len(opts.AllowedGates) == 0 {
		detail += " (no allowed-gate policy set)"
	}
	return detail, true
}

func hasLevel(levels []string, want string) bool {
	for _, l := range levels {
		if strings.EqualFold(l, want) {
			return true
		}
	}
	return false
}

// verifyArgs builds the identity flags shared by both cosign verifications:
// the key to check against, or the keyless identity, and the trust root for a
// private transparency log.
func verifyArgs(sub string, opts Options, key string) ([]string, error) {
	args := []string{sub}
	if opts.Bundle != "" {
		args = append(args, "--local-image")
	}
	if opts.TrustedRoot != "" {
		args = append(args, "--trusted-root", opts.TrustedRoot)
	}
	switch {
	case key != "":
		return append(args, "--key", key), nil
	case opts.Identity != "" && opts.Issuer != "":
		return append(args,
			"--certificate-identity", opts.Identity,
			"--certificate-oidc-issuer", opts.Issuer), nil
	default:
		// cosign refuses keyless verification without an identity, and so it
		// should: "signed by somebody" is not a security property.
		return nil, errors.New(
			"no --key, and keyless needs --identity with --issuer — a signature by anyone proves nothing")
	}
}

func describeTrust(opts Options) string {
	if len(opts.keys()) > 0 {
		return "the pinned key"
	}
	return opts.Identity + " via " + opts.Issuer
}

// statementFromAttestations reads cosign's output and picks the usable
// provenance.
//
// cosign emits one JSON object per line, each a DSSE envelope whose payload is
// the base64 statement. A digest routinely carries several — an SBOM, a
// rebuild's second provenance, one left by an older tool version — and taking
// the first SLSA-typed one is not enough: a stale or malformed entry would
// mask the good one sitting behind it. cosign has already established every
// envelope was signed by a trusted key, so preferring one that actually names
// a builder and a commit costs nothing and is what a reader wants.
func statementFromAttestations(out string) (attest.Statement, error) {
	var lastErr error
	var fallback *attest.Statement
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var env struct {
			Payload string `json:"payload"`
		}
		if err := json.Unmarshal([]byte(line), &env); err != nil {
			lastErr = err
			continue
		}
		payload, err := decodePayload(env.Payload)
		if err != nil {
			lastErr = err
			continue
		}
		stmt, err := attest.Parse(payload)
		if err != nil {
			lastErr = err
			continue
		}
		if stmt.BuiltByKiln() && stmt.SourceCommit() != "" {
			return stmt, nil
		}
		if fallback == nil {
			// Keep it: if nothing better turns up, reporting what is actually
			// there beats reporting nothing at all.
			kept := stmt
			fallback = &kept
		}
	}
	if fallback != nil {
		return *fallback, nil
	}
	if lastErr != nil {
		return attest.Statement{}, fmt.Errorf("no readable slsa provenance in the attestation: %w", lastErr)
	}
	return attest.Statement{}, errors.New("cosign returned no attestation")
}

func short(sha string) string {
	if len(sha) <= 7 {
		return sha
	}
	return sha[:7]
}

// orNone names a field the attestation left empty. Generic on purpose: it
// used to say "an unrecorded ref" for every field, so a missing builder id
// was refused as "built by an unrecorded ref".
func orNone(s string) string {
	if s == "" {
		return "(not recorded)"
	}
	return s
}

// orNoRef is orNone for a ref, where the sentence reads "built from X on …".
func orNoRef(s string) string {
	if s == "" {
		return "an unrecorded ref"
	}
	return s
}

// condense trims a cosign failure to its last meaningful line. cosign is
// verbose on failure and the actionable part is at the end.
func condense(err error) string {
	msg := err.Error()
	i := strings.LastIndex(msg, ": ")
	if i <= 0 || i >= len(msg)-2 {
		return msg
	}
	tail := msg[i+2:]

	// Keep the segment before it when the tail cannot stand alone.
	//
	// Real example, from cosign refusing a signature with no transparency-log
	// entry: "…: not enough verified log entries from transparency log: 0 < 1".
	// The last segment is "0 < 1", so the operator was shown
	//
	//     FAIL     signature    0 < 1
	//
	// which names neither what failed nor what to do about it. A verification
	// tool that cannot explain a refusal teaches people to route around it,
	// and that costs more trust than the refusal buys.
	//
	// The rule is deliberately narrow: a tail carrying no letters at all is
	// a bare comparison, count or code, and means nothing without its clause.
	// Anything that reads as a sentence is left exactly as it was.
	if !hasLetter(tail) {
		if j := strings.LastIndex(msg[:i], ": "); j > 0 {
			return msg[j+2:]
		}
		return msg
	}
	return tail
}

// hasLetter reports whether s contains any letter, i.e. whether it says
// something rather than merely showing a number.
func hasLetter(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) {
			return true
		}
	}
	return false
}

// target is what cosign verifies: the saved image when there is a bundle,
// the registry reference otherwise.
func (o Options) target() string {
	if o.Bundle != "" {
		return o.Bundle
	}
	return o.Reference
}

// carriedAttestations fetches the envelopes the artifact carries, for the
// source summary. Online, `cosign download attestation` from the registry.
// From a bundle, the same envelopes read out of the saved image: warden's
// summary is attached as is, signed by warden and not by the artifact key,
// so cosign cannot verify it and kiln judges it by the gate's key either way.
func (v *Verifier) carriedAttestations(ctx context.Context, opts Options) (execx.Result, error) {
	if opts.Bundle == "" {
		return v.Runner.Run(ctx, execx.Cmd{
			Name: v.Cosign,
			Args: []string{"download", "attestation", opts.Reference},
			Dir:  opts.RepoDir,
		})
	}
	envelopes, err := layoutEnvelopes(opts.Bundle)
	return execx.Result{Stdout: envelopes}, err
}

// RetiredKey is a retired gate key, base64 ed25519, and the last commit it
// signed a summary for.
type RetiredKey struct {
	Key        string
	LastSigned string
}

// retiredSigner looks for a retired gate key that signed the envelope
// (#335). Its summary counts only for the key's last signed commit or an
// ancestor of it, which the clone's commit graph says; without a clone the
// summary is refused and the detail says to pass one. note describes the
// key for an accepted summary; detail is why it was refused.
func (v *Verifier) retiredSigner(ctx context.Context, opts Options, envelope attest.Envelope, builtFrom string) (keyID, note, detail string, ok bool) {
	detail = "the source summary is not signed by any pinned gate key"
	for _, r := range opts.RetiredSourceKeys {
		id, signed := envelope.VerifiedBy([]string{r.Key})
		if !signed {
			continue
		}
		last := short(r.LastSigned)
		if opts.RepoDir == "" {
			return "", "", fmt.Sprintf("the source summary is signed by a retired gate key, trusted only up to %s; "+
				"checking that %s is %s or an ancestor of it needs the commit graph: pass --dir <clone>",
				last, short(builtFrom), last), false
		}
		_, err := v.Runner.Run(ctx, execx.Cmd{Name: "git",
			Args: []string{"merge-base", "--is-ancestor", builtFrom, r.LastSigned}, Dir: opts.RepoDir})
		var exit *execx.ExitError
		switch {
		case err == nil:
			return id, fmt.Sprintf("signed by a retired gate key, trusted up to %s; this commit is %s or an ancestor of it", last, last), "", true
		case errors.As(err, &exit) && exit.Code == 1:
			return "", "", fmt.Sprintf("the source summary is signed by a retired gate key, trusted only up to %s, "+
				"and %s is not %s or an ancestor of it", last, short(builtFrom), last), false
		default:
			return "", "", fmt.Sprintf("the source summary is signed by a retired gate key, trusted only up to %s, "+
				"and the clone at --dir could not say whether %s is an ancestor of it (does it hold both commits?)",
				last, short(builtFrom)), false
		}
	}
	return "", "", detail, false
}
