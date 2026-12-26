// Package policy loads a verification policy — what must be true about an
// artifact before a consumer accepts it.
//
// This is the half of kiln that does not require adopting kiln. Producing
// provenance means changing how you build; checking it does not, and an
// operator who runs `kiln verify --policy` in a GitHub Actions job against an
// image somebody else built has adopted nothing. The policy file is what makes
// that check reviewable: the rules live in the repository, in a diff, rather
// than in whatever flags somebody typed into a pipeline step.
//
// Every field fails closed. An empty policy verifies nothing and says so
// rather than passing; a rule that cannot be understood is a load error rather
// than a rule quietly not applied.
package policy

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// The accepted API version and kind, spelled exactly.
const (
	APIVersion = "kiln.klarlabs.de/v1"
	Kind       = "VerificationPolicy"
)

// Policy is a verification policy as it appears in the file.
type Policy struct {
	APIVersion string     `yaml:"apiVersion"`
	Kind       string     `yaml:"kind"`
	Signature  Signature  `yaml:"signature"`
	Provenance Provenance `yaml:"provenance"`
	Source     Source     `yaml:"source"`
}

// Signature says who is allowed to have signed the artifact itself.
type Signature struct {
	// Key is a cosign public key path, for keyed verification.
	Key string `yaml:"key,omitempty"`
	// Keys lists several public keys, any one of which may have signed. It is
	// how an artifact key is rotated: old and new are both listed for the
	// overlap, and the old one is removed once nothing signed by it is still
	// deployed. An alternative to Key, not an addition.
	Keys []string `yaml:"keys,omitempty"`
	// TrustedRoot is a Sigstore trusted root (JSON), for artifacts signed into
	// a transparency log other than the public one — a box that runs its own
	// Rekor. Empty trusts the public Sigstore instance.
	TrustedRoot string `yaml:"trustedRoot,omitempty"`
	// Identity and Issuer pin the certificate for keyless verification. Both
	// are required together: cosign refuses keyless without an identity, and
	// so does this — "signed by somebody" is not a security property.
	Identity string `yaml:"identity,omitempty"`
	Issuer   string `yaml:"issuer,omitempty"`
	// ProvenanceOnly accepts an artifact that carries a signed provenance
	// attestation but no signature of its own, as GitHub Actions'
	// attest-build-provenance publishes (#388). The image signature is then
	// reported as not required by the policy. The attestation's signer is
	// still checked against Key or Identity and Issuer, and the builder
	// against provenance.builders, which it requires. Without it a missing
	// signature is a failure.
	ProvenanceOnly bool `yaml:"provenanceOnly,omitempty"`
}

// AllKeys is the keyed roster, whichever of Key and Keys the file used.
func (s Signature) AllKeys() []string {
	if s.Key != "" {
		return []string{s.Key}
	}
	return s.Keys
}

// Provenance says who is allowed to have built the artifact.
type Provenance struct {
	// Builders are acceptable SLSA builder IDs. A trailing @ matches any
	// version, which is how kiln publishes its own ID.
	//
	// This is what lets the policy accept artifacts kiln did not build: a
	// GitHub Actions workflow identity is as valid a builder here as kiln's
	// own, and a consumer verifying both kinds should not need two tools.
	Builders []string `yaml:"builders,omitempty"`
}

// Source says whose verdict about the *commit* counts.
//
// Separate from Provenance because it is a separate authority. The build
// platform says what it built; the source gate says whether the commit was
// allowed to be built. A policy that only pins the builder is trusting the
// builder's account of the gate.
type Source struct {
	// Keys are the gate's own public keys, base64 ed25519 — the form
	// `warden key show` prints. The carried summary is verified against these
	// directly, so checking the source verdict needs neither a clone of the
	// repository nor the gate's binary on the verifier's machine.
	Keys []string `yaml:"keys,omitempty"`
	// RetiredKeys are gate keys no longer current (#335). A summary one of
	// them signed counts only for its last signed commit or an ancestor of
	// it, which needs the commit graph: verify then asks a clone (--dir).
	RetiredKeys []RetiredKey `yaml:"retiredKeys,omitempty"`
	// Gates are the verifier IDs whose summary is acceptable.
	Gates []string `yaml:"gates,omitempty"`
	// Levels the summary must claim, e.g. WARDEN_SOURCE_SIGNED.
	Levels []string `yaml:"levels,omitempty"`
	// Required makes a missing or uncheckable source verdict a failure rather
	// than a caveat. Off by default: an artifact from a build platform with no
	// source gate at all is a normal thing to verify, and reporting it as
	// broken would train people to ignore the tool.
	Required bool `yaml:"required,omitempty"`
	// Repository is where the artifact must have been built from, as the
	// signed provenance names it (github.com/org/app; scheme, .git and case
	// are ignored). Empty is no constraint.
	Repository string `yaml:"repository,omitempty"`
	// Refs are the refs it may have been built from, as globs
	// (refs/heads/main, refs/tags/v*); any one matching is enough. Empty is
	// no constraint, and then a feature branch's artifact verifies too.
	Refs []string `yaml:"refs,omitempty"`
}

// Parse reads and validates a policy.
func Parse(r io.Reader) (Policy, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return Policy{}, fmt.Errorf("policy: read: %w", err)
	}

	var p Policy
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	// Unknown fields are an error. A policy is security configuration, and a
	// misspelled `builders:` that silently applied nothing is the worst
	// possible outcome — it reports success having checked less than the
	// author believed.
	dec.KnownFields(true)
	if err := dec.Decode(&p); err != nil {
		if errors.Is(err, io.EOF) {
			return Policy{}, errors.New("policy: the file is empty")
		}
		return Policy{}, fmt.Errorf("policy: parse: %w", err)
	}

	if err := p.validate(); err != nil {
		return Policy{}, err
	}
	return p, nil
}

func (p Policy) validate() error {
	for _, ref := range p.Source.Refs {
		if _, err := path.Match(ref, ""); err != nil {
			return fmt.Errorf("source.refs: %q is not a valid pattern: %w", ref, err)
		}
	}
	if p.APIVersion != APIVersion {
		return fmt.Errorf("policy: apiVersion %q, want %q", p.APIVersion, APIVersion)
	}
	if p.Kind != Kind {
		return fmt.Errorf("policy: kind %q, want %q", p.Kind, Kind)
	}

	if strings.TrimSpace(p.Signature.Key) != "" && len(p.Signature.Keys) > 0 {
		return errors.New("policy: signature.key and signature.keys are alternatives — " +
			"list every acceptable key under keys")
	}
	for _, k := range p.Signature.Keys {
		if strings.TrimSpace(k) == "" {
			return errors.New("policy: signature.keys has an empty entry")
		}
	}
	hasKey := strings.TrimSpace(p.Signature.Key) != "" || len(p.Signature.Keys) > 0
	hasIdentity := strings.TrimSpace(p.Signature.Identity) != ""
	hasIssuer := strings.TrimSpace(p.Signature.Issuer) != ""

	switch {
	case hasKey && (hasIdentity || hasIssuer):
		return errors.New("policy: signature.key and signature.identity are alternatives, not a pair — " +
			"a policy naming both does not say which one has to hold")
	case hasKey:
	case hasIdentity && hasIssuer:
	case hasIdentity || hasIssuer:
		return errors.New("policy: keyless verification needs signature.identity and signature.issuer together — " +
			"an identity from any issuer can be minted by anyone who runs an OIDC provider")
	default:
		return errors.New("policy: signature needs a key, or an identity and issuer — " +
			"there is no way to check a signature without saying whose it must be")
	}

	if p.Signature.ProvenanceOnly && len(p.Provenance.Builders) == 0 {
		return errors.New("policy: signature.provenanceOnly needs provenance.builders — " +
			"without the image's signature, the builder is what says which workflow made it")
	}
	if p.Source.Required && len(p.Source.Keys) == 0 {
		return errors.New("policy: source.required needs source.keys — " +
			"requiring a verdict nobody can check would fail every artifact")
	}
	for _, k := range p.Source.Keys {
		if strings.TrimSpace(k) == "" {
			return errors.New("policy: source.keys has an empty entry")
		}
	}
	if len(p.Source.RetiredKeys) > 0 && len(p.Source.Keys) == 0 {
		return errors.New("policy: source.retiredKeys needs source.keys, the gate's current key")
	}
	for i, r := range p.Source.RetiredKeys {
		raw, ok := edKey(r.Key)
		switch {
		case strings.TrimSpace(r.Key) == "":
			return errors.New("policy: source.retiredKeys has an entry without a key")
		case !ok:
			return fmt.Errorf("policy: source.retiredKeys entry %d: the key is not a base64 ed25519 public key (32 bytes), "+
				"the form source.keys takes", i+1)
		case !fullCommit.MatchString(r.LastSigned):
			return fmt.Errorf("policy: source.retiredKeys: lastSigned %q is not a full commit id "+
				"(40 or 64 lower-case hex digits)", r.LastSigned)
		case slices.ContainsFunc(p.Source.Keys, func(k string) bool { cur, ok := edKey(k); return ok && bytes.Equal(cur, raw) }):
			return errors.New("policy: a key in source.retiredKeys is also in source.keys, where it is trusted without a bound")
		}
	}
	for _, b := range p.Provenance.Builders {
		if strings.TrimSpace(b) == "" {
			return errors.New("policy: provenance.builders has an empty entry")
		}
	}
	return nil
}

// Checks lists, in the policy's own words, what it will establish. It is
// printed before a verification so an operator reading CI output can see what
// the run was actually asked to prove — not just whether it passed.
func (p Policy) Checks() []string {
	var out []string
	var signer string
	switch keys := p.Signature.AllKeys(); {
	case len(keys) == 1:
		signer = "signature by the pinned key " + keys[0]
	case len(keys) > 1:
		signer = "signature by any of the pinned keys " + strings.Join(keys, ", ")
	default:
		signer = fmt.Sprintf("signature by %s via %s", p.Signature.Identity, p.Signature.Issuer)
	}
	if p.Signature.ProvenanceOnly {
		signer = "no image signature; a provenance attestation " + strings.Replace(signer, "signature by", "signed by", 1)
	}
	out = append(out, signer)
	if p.Signature.TrustedRoot != "" {
		out = append(out, "transparency log entries checked against "+p.Signature.TrustedRoot)
	}
	if len(p.Provenance.Builders) > 0 {
		out = append(out, "built by "+strings.Join(p.Provenance.Builders, " or "))
	}
	if len(p.Source.Keys) > 0 {
		requirement := "source verdict signed by a pinned gate key"
		if !p.Source.Required {
			requirement += " (advisory)"
		}
		out = append(out, requirement)
	}
	if len(p.Source.Gates) > 0 {
		out = append(out, "gated by "+strings.Join(p.Source.Gates, " or "))
	}
	if len(p.Source.Levels) > 0 {
		out = append(out, "reaching "+strings.Join(p.Source.Levels, ", "))
	}
	if p.Source.Repository != "" {
		out = append(out, "built from "+p.Source.Repository)
	}
	if len(p.Source.Refs) > 0 {
		out = append(out, "built from ref "+strings.Join(p.Source.Refs, " or "))
	} else {
		out = append(out, "built from any ref (no source.refs)")
	}
	return out
}

// RetiredKey is a retired gate key, in the form source.keys takes, and the
// last commit, a full commit id, it signed a summary for.
type RetiredKey struct {
	Key        string `yaml:"key"`
	LastSigned string `yaml:"lastSigned"`
}

// fullCommit is a full commit id, SHA-1 or SHA-256, as warden records
// lastSigned.
var fullCommit = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// edKey decodes a gate key as the verifier does: base64, 32 bytes of ed25519
// public key, surrounding space ignored.
func edKey(s string) ([]byte, bool) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
	return raw, err == nil && len(raw) == ed25519.PublicKeySize
}
