package provenance

import (
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

const (
	retiredA = "SHA256:retiredA@" + "c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3"
	retiredB = "SHA256:retiredB@" + "d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4"
	// retiredHelp is warden v0.49.0's usage line for --retired-key
	// (warden#502), verbatim.
	retiredHelp = "  -retired-key value\n    \twith --proof-key tree or equivalent: a retired signer, repeatable, pinned as " +
		"<fingerprint>@<full commit id of its last_signed> (ADR 0014 §3, #501); a proof it signed is lent only from its " +
		"last_signed or an ancestor of it, read hash-verified. Take it from the same trusted source as --key (operator " +
		"configuration, or the roster at a reviewed base): like --key, it is never read from the checkout\n"
)

// warnings records what a verifier said once.
type warnings struct{ said []string }

func (w *warnings) warn(msg string) { w.said = append(w.said, msg) }

// After a signing-key rotation the operator pins each retired key with its
// last_signed bound (KILN_RETIRED_KEYS, #323): a tree verify passes each,
// once per entry, next to the trusted keys.
func TestATreeVerifyPassesEachRetiredKey(t *testing.T) {
	fake := execx.NewFake().
		On("warden verify -h", execx.Response{ExitCode: 2, Stderr: treeHelp + "\n" + pinHelp + retiredHelp}).
		On("warden verify --commit", execx.Response{Stdout: reused(headSHA)})
	tree := treeWarden(fake, "KEY1")
	tree.RetiredKeys = []string{retiredA, retiredB}
	w := &warnings{}
	tree.Warn = w.warn

	tree.Verify(t.Context(), "/repo", mergeSHA, runnerKey, nil, "", "origin", "main", "")
	line := fake.Find("warden verify --commit").String()
	for _, want := range []string{"--key KEY1", "--retired-key " + retiredA, "--retired-key " + retiredB} {
		if !strings.Contains(line, want) {
			t.Errorf("verify missing %q: %s", want, line)
		}
	}
	if n := strings.Count(line, "--retired-key"); n != 2 {
		t.Errorf("--retired-key passed %d times, want once per entry: %s", n, line)
	}
	if len(w.said) != 0 {
		t.Errorf("warned %q with a warden that takes the flag", w.said)
	}
}

// The equivalent key passes them the same way.
func TestAnEquivalentVerifyPassesEachRetiredKey(t *testing.T) {
	fake := execx.NewFake().
		On("warden verify -h", execx.Response{ExitCode: 2, Stderr: equivalentHelp + retiredHelp}).
		On("warden verify --commit", execx.Response{Stdout: lent(headSHA)})
	e := equivalentWarden(fake, "KEY1")
	e.RetiredKeys = []string{retiredA, retiredB}

	e.Verify(t.Context(), "/repo", mergeSHA, nil, "", "origin", "main")
	line := fake.Find("warden verify --commit").String()
	for _, want := range []string{"--key KEY1", "--retired-key " + retiredA, "--retired-key " + retiredB} {
		if !strings.Contains(line, want) {
			t.Errorf("verify missing %q: %s", want, line)
		}
	}
}

// A warden without --retired-key (before v0.49.0) is not given it: the
// verify runs as today, the retired key's proofs are refused and the work
// is proven again. The box says so once, not on every verify.
func TestAWardenWithoutRetiredKeysVerifiesAsBeforeAndSaysSoOnce(t *testing.T) {
	fake := execx.NewFake().
		On("warden verify -h", execx.Response{ExitCode: 2, Stderr: treeHelp + "\n" + pinHelp}).
		On("warden verify --commit", execx.Response{Stdout: reused(headSHA)})
	tree := treeWarden(fake, "KEY1")
	tree.RetiredKeys = []string{retiredA}
	w := &warnings{}
	tree.Warn = w.warn

	for range 2 {
		tree.Verify(t.Context(), "/repo", mergeSHA, runnerKey, nil, "", "origin", "main", "")
	}
	for _, c := range fake.Calls() {
		if strings.Contains(c.String(), "--retired-key") {
			t.Errorf("an older warden was given --retired-key: %s", c)
		}
	}
	if len(w.said) != 1 || !strings.Contains(w.said[0], "KILN_RETIRED_KEYS") || !strings.Contains(w.said[0], "--retired-key") {
		t.Errorf("warned %q, want one line naming the setting and the missing flag", w.said)
	}
}

// No retired keys: no flag and nothing said, whatever warden takes.
func TestNoRetiredKeysPassNothing(t *testing.T) {
	fake := execx.NewFake().
		On("warden verify -h", execx.Response{ExitCode: 2, Stderr: treeHelp + "\n" + pinHelp}).
		On("warden verify --commit", execx.Response{Stdout: reused(headSHA)})
	tree := treeWarden(fake, "KEY1")
	w := &warnings{}
	tree.Warn = w.warn
	tree.Verify(t.Context(), "/repo", mergeSHA, runnerKey, nil, "", "origin", "main", "")
	if line := fake.Find("warden verify --commit").String(); strings.Contains(line, "--retired-key") || len(w.said) != 0 {
		t.Errorf("verify %s, warned %q: want neither", line, w.said)
	}
}
