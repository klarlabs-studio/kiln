package policy_test

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/domain/policy"
)

const minimal = `
apiVersion: kiln.klarlabs.de/v1
kind: VerificationPolicy
signature:
  key: cosign.pub
`

func parse(t *testing.T, body string) (policy.Policy, error) {
	t.Helper()
	return policy.Parse(strings.NewReader(body))
}

func TestAKeyedPolicyLoads(t *testing.T) {
	p, err := parse(t, minimal)
	if err != nil {
		t.Fatal(err)
	}
	if p.Signature.Key != "cosign.pub" {
		t.Errorf("key = %q", p.Signature.Key)
	}
}

func TestKeylessNeedsBothHalves(t *testing.T) {
	// An identity from any issuer is worthless: anyone who runs an OIDC
	// provider can mint a certificate saying whatever they like.
	_, err := parse(t, `
apiVersion: kiln.klarlabs.de/v1
kind: VerificationPolicy
signature:
  identity: https://github.com/o/r/.github/workflows/release.yml@refs/tags/v1
`)
	if err == nil || !strings.Contains(err.Error(), "issuer") {
		t.Errorf("err = %v, want a complaint about the missing issuer", err)
	}
}

func TestAPolicyMustSayWhoseSignatureCounts(t *testing.T) {
	// The failure mode this prevents: a policy that verifies a signature by
	// anybody and reports a pass.
	_, err := parse(t, `
apiVersion: kiln.klarlabs.de/v1
kind: VerificationPolicy
provenance:
  builders: ["https://github.com/klarlabs-studio/kiln@"]
`)
	if err == nil || !strings.Contains(err.Error(), "signature") {
		t.Errorf("err = %v, want a refusal to verify nothing", err)
	}
}

func TestKeyAndIdentityAreAlternatives(t *testing.T) {
	_, err := parse(t, `
apiVersion: kiln.klarlabs.de/v1
kind: VerificationPolicy
signature:
  key: cosign.pub
  identity: someone
  issuer: https://token.actions.githubusercontent.com
`)
	if err == nil {
		t.Error("a policy naming both a key and an identity was accepted; it does not say which must hold")
	}
}

func TestRequiringASourceVerdictNeedsAKeyToCheckItWith(t *testing.T) {
	_, err := parse(t, `
apiVersion: kiln.klarlabs.de/v1
kind: VerificationPolicy
signature:
  key: cosign.pub
source:
  required: true
`)
	if err == nil || !strings.Contains(err.Error(), "source.keys") {
		t.Errorf("err = %v, want it to point at the missing keys", err)
	}
}

func TestAMisspelledFieldIsAnError(t *testing.T) {
	// The worst outcome for security configuration is a rule that silently
	// does not apply: the run reports success having checked less than the
	// author believed it did.
	_, err := parse(t, `
apiVersion: kiln.klarlabs.de/v1
kind: VerificationPolicy
signature:
  key: cosign.pub
provenance:
  builder: ["https://github.com/klarlabs-studio/kiln@"]
`)
	if err == nil {
		t.Error("a misspelled `builder:` was accepted and would have checked nothing")
	}
}

func TestTheApiVersionIsSpelledExactly(t *testing.T) {
	for _, body := range []string{
		strings.Replace(minimal, "kiln.klarlabs.de/v1", "kiln.klarlabs.de/v2", 1),
		strings.Replace(minimal, "VerificationPolicy", "Pipeline", 1),
	} {
		if _, err := parse(t, body); err == nil {
			t.Errorf("accepted:\n%s", body)
		}
	}
}

func TestAnEmptyFileIsRefusedClearly(t *testing.T) {
	_, err := parse(t, "")
	if err == nil || !strings.Contains(err.Error(), "empty") {
		t.Errorf("err = %v, want it to say the file is empty", err)
	}
}

func TestChecksStateWhatWillBeProved(t *testing.T) {
	p, err := parse(t, `
apiVersion: kiln.klarlabs.de/v1
kind: VerificationPolicy
signature:
  identity: https://github.com/o/r/.github/workflows/release.yml@refs/tags/v1
  issuer: https://token.actions.githubusercontent.com
provenance:
  builders: ["https://github.com/klarlabs-studio/kiln@"]
source:
  keys: ["Zm9v"]
  gates: ["https://warden.klarlabs.de"]
  levels: [WARDEN_SOURCE_SIGNED]
  required: true
`)
	if err != nil {
		t.Fatal(err)
	}

	// The point of printing these is that a reader of CI output can see what
	// was asked for, not only whether it passed.
	got := strings.Join(p.Checks(), "\n")
	for _, want := range []string{"token.actions.githubusercontent.com", "kiln@", "gate key", "warden.klarlabs.de", "WARDEN_SOURCE_SIGNED"} {
		if !strings.Contains(got, want) {
			t.Errorf("Checks() = %q, want it to mention %q", got, want)
		}
	}
	if strings.Contains(got, "advisory") {
		t.Errorf("a required source verdict was described as advisory: %q", got)
	}
}

func TestAnAdvisorySourceVerdictSaysSo(t *testing.T) {
	p, err := parse(t, `
apiVersion: kiln.klarlabs.de/v1
kind: VerificationPolicy
signature:
  key: cosign.pub
source:
  keys: ["Zm9v"]
`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(p.Checks(), "\n"), "advisory") {
		t.Error("an optional source verdict must not read as a requirement")
	}
}

func TestARotationListsSeveralKeys(t *testing.T) {
	p, err := parse(t, `
apiVersion: kiln.klarlabs.de/v1
kind: VerificationPolicy
signature:
  keys: [cosign-2026.pub, cosign-2027.pub]
`)
	if err != nil {
		t.Fatal(err)
	}
	if got := p.Signature.AllKeys(); len(got) != 2 || got[1] != "cosign-2027.pub" {
		t.Errorf("keys = %v", got)
	}
	if !strings.Contains(strings.Join(p.Checks(), "\n"), "cosign-2027.pub") {
		t.Errorf("checks do not name the keys: %v", p.Checks())
	}
}

func TestKeyAndKeysAreAlternatives(t *testing.T) {
	_, err := parse(t, `
apiVersion: kiln.klarlabs.de/v1
kind: VerificationPolicy
signature:
  key: a.pub
  keys: [b.pub]
`)
	if err == nil {
		t.Error("key and keys together were accepted; one list says it")
	}
}

func TestAnEmptyKeyInTheListIsRefused(t *testing.T) {
	_, err := parse(t, `
apiVersion: kiln.klarlabs.de/v1
kind: VerificationPolicy
signature:
  keys: [a.pub, ""]
`)
	if err == nil {
		t.Error("an empty key was accepted")
	}
}

func TestATrustedRootIsPartOfThePolicy(t *testing.T) {
	p, err := parse(t, `
apiVersion: kiln.klarlabs.de/v1
kind: VerificationPolicy
signature:
  key: cosign.pub
  trustedRoot: trusted_root.json
`)
	if err != nil {
		t.Fatal(err)
	}
	if p.Signature.TrustedRoot != "trusted_root.json" {
		t.Errorf("trustedRoot = %q", p.Signature.TrustedRoot)
	}
	if !strings.Contains(strings.Join(p.Checks(), "\n"), "trusted_root.json") {
		t.Errorf("checks do not say which log is trusted: %v", p.Checks())
	}
}

// A policy can say where an artifact must come from: which repository, and
// which refs (#145). Without it, any kiln-built, gated digest verifies, a
// feature branch's included.
func TestPolicyParsesSourceRefsAndRepository(t *testing.T) {
	p, err := parse(t, minimal+`source:
  repository: github.com/org/app
  refs: ["refs/heads/main", "refs/tags/v*"]
`)
	if err != nil {
		t.Fatal(err)
	}
	if p.Source.Repository != "github.com/org/app" || len(p.Source.Refs) != 2 {
		t.Errorf("source = %+v", p.Source)
	}
	checks := strings.Join(p.Checks(), "; ")
	if !strings.Contains(checks, "built from github.com/org/app") || !strings.Contains(checks, "refs/tags/v*") {
		t.Errorf("Checks() does not state the origin: %s", checks)
	}
}

func TestPolicyRefusesAMalformedRefPattern(t *testing.T) {
	if _, err := parse(t, minimal+"source:\n  refs: [\"refs/heads/[\"]\n"); err == nil {
		t.Error("a malformed ref glob loaded")
	}
}

// #335: source.retiredKeys names a retired gate key with the last commit it
// signed for: a key that parses as source.keys' keys do (base64 ed25519) and
// is not also current, however it is written, and a full lower-case commit
// id, SHA-1 or SHA-256.
func TestRetiredSourceKeysAreValidated(t *testing.T) {
	full := strings.Repeat("ab", 20)
	full256 := strings.Repeat("cd", 32)
	key := func(b byte) string { return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32)) }
	newKey, oldKey := key(1), key(2)
	entry := func(key, last string) string {
		return "\n    - key: " + key + "\n      lastSigned: " + last
	}
	for name, c := range map[string]struct {
		keys, retired, last string
		ok                  bool
	}{
		"valid":                       {keys: "[" + newKey + "]", retired: entry(oldKey, full), last: full, ok: true},
		"a SHA-256 commit":            {keys: "[" + newKey + "]", retired: entry(oldKey, full256), last: full256, ok: true},
		"no key":                      {keys: "[" + newKey + "]", retired: entry(`""`, full)},
		"a key that is not base64":    {keys: "[" + newKey + "]", retired: entry("oldkey!", full)},
		"a key of the wrong length":   {keys: "[" + newKey + "]", retired: entry(base64.StdEncoding.EncodeToString([]byte("short")), full)},
		"a short commit":              {keys: "[" + newKey + "]", retired: entry(oldKey, full[:12])},
		"a 50-digit commit":           {keys: "[" + newKey + "]", retired: entry(oldKey, full+full[:10])},
		"no commit":                   {keys: "[" + newKey + "]", retired: entry(oldKey, `""`)},
		"upper case hex":              {keys: "[" + newKey + "]", retired: entry(oldKey, strings.ToUpper(full))},
		"a key still current":         {keys: "[" + oldKey + "]", retired: entry(oldKey, full)},
		"a key still current, spaced": {keys: "[\"" + oldKey + " \"]", retired: entry(oldKey, full)},
		"no current key":              {keys: "[]", retired: entry(oldKey, full)},
	} {
		t.Run(name, func(t *testing.T) {
			p, err := parse(t, minimal+"source:\n  keys: "+c.keys+"\n  retiredKeys:"+c.retired+"\n")
			if (err == nil) != c.ok {
				t.Fatalf("Parse = %v, want ok=%v", err, c.ok)
			}
			if c.ok && (len(p.Source.RetiredKeys) != 1 || p.Source.RetiredKeys[0].LastSigned != c.last) {
				t.Errorf("retired keys = %+v", p.Source.RetiredKeys)
			}
			if err != nil && (strings.Contains(err.Error(), oldKey) || strings.Contains(err.Error(), "oldkey!")) {
				t.Errorf("the error repeats the key: %v", err)
			}
		})
	}
}

const provenanceOnly = `
apiVersion: kiln.klarlabs.de/v1
kind: VerificationPolicy
signature:
  identity: https://github.com/actions/runner/.github/workflows/docker-publish.yml@refs/heads/main
  issuer: https://token.actions.githubusercontent.com
  provenanceOnly: true
provenance:
  builders:
    - https://github.com/actions/runner/.github/workflows/docker-publish.yml@refs/heads/main
`

// #388: an image that carries only an attestation is verified with
// signature.provenanceOnly, which keeps the attestation's signer and the
// builder required.
func TestAProvenanceOnlyPolicyLoads(t *testing.T) {
	p, err := parse(t, provenanceOnly)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Signature.ProvenanceOnly {
		t.Error("provenanceOnly not read")
	}
}

// Without builders, provenanceOnly would accept any attested image the
// signer ever built: a load error, never a weaker check.
func TestProvenanceOnlyNeedsBuilders(t *testing.T) {
	body, _, found := strings.Cut(provenanceOnly, "provenance:\n")
	if !found {
		t.Fatal("the fixture has no provenance section")
	}
	if _, err := parse(t, body); err == nil || !strings.Contains(err.Error(), "provenance.builders") {
		t.Fatalf("err = %v, want provenanceOnly refused without provenance.builders", err)
	}
}

// What the policy requires, as printed before a verification, says the
// image signature is not required and whose signature the attestation must
// carry.
func TestAProvenanceOnlyPolicySaysWhatItRequires(t *testing.T) {
	p, err := parse(t, provenanceOnly)
	if err != nil {
		t.Fatal(err)
	}
	first := p.Checks()[0]
	if !strings.HasPrefix(first, "no image signature; a provenance attestation signed by https://github.com/actions/runner/") ||
		!strings.HasSuffix(first, "via https://token.actions.githubusercontent.com") {
		t.Errorf("Checks()[0] = %q", first)
	}
}
