package provenance

import (
	"slices"
	"strings"
	"sync"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

const (
	// mainVerifyRetiredHelp is warden main's (#510) verify usage line for
	// --retired-key, verbatim: the opening still names tree and equivalent,
	// and the commit-key use comes after the colon.
	mainVerifyRetiredHelp = "  -retired-key value\n    \twith --proof-key tree or equivalent: a retired signer, repeatable, pinned as " +
		"<fingerprint>@<full commit id of its last_signed> (ADR 0014 §3, #501). It applies to the commit key too, a " +
		"single-commit verify and --range (#503). A note it signed is trusted, or a proof it signed lent, only on its " +
		"last_signed or an ancestor of it, read hash-verified. It is a pin like --key: with either, .warden.yaml (for " +
		"--range, the base's) is not read. Take it from the same trusted source as --key (operator configuration, or " +
		"the roster at a reviewed base); like --key, it is never read from the checkout\n"
	// mainAttestRetiredHelp is warden main's attest usage line, verbatim.
	mainAttestRetiredHelp = "  -retired-key value\n    \ta retired signer, repeatable, pinned as <fingerprint>@<full commit id of " +
		"its last_signed> (#503): trusted only on its last_signed or an ancestor of it, read hash-verified. A pin " +
		"like --key: with either, .warden.yaml is not read\n"
)

// warnings records the box log's warnings.
type warnLog struct {
	ports.Logger
	mu   sync.Mutex
	said []string
}

func (l *warnLog) Warn(msg string, _ ...any) {
	l.mu.Lock()
	l.said = append(l.said, msg)
	l.mu.Unlock()
}

func newWarnLog() *warnLog { return &warnLog{Logger: ports.DiscardLogger()} }

// After a rotation the operator's retired keys reach the commit key's skip
// and the source summary too (#330), once per entry, from a warden that
// takes them there (warden#510).
func TestTheCommitKeyAndTheSummaryPassTheRetiredKeys(t *testing.T) {
	_, box, sha := noteFixture(t)
	box.Git("notes", "--ref=warden", "add", "-m", "signed: the note", sha)
	note := box.Git("notes", "--ref=warden", "list", sha)
	fake := &wardenSummarising{help: map[string]string{"verify": mainVerifyRetiredHelp, "attest": mainAttestRetiredHelp}}
	w := NewWarden(fake, "warden", []string{"trusted-key"})
	w.RetiredKeys = []string{retiredA, retiredB}
	log := newWarnLog()
	w.Log = log

	if got := w.Verify(t.Context(), box.Dir, sha, trusting); !got.Skip() {
		t.Fatalf("Verify = %+v, want the skip", got)
	}
	if _, err := w.SourceAttestation(t.Context(), box.Dir, sha, "refs/heads/main", note); err != nil {
		t.Fatal(err)
	}
	if len(fake.verifyArgs) != 2 {
		t.Fatalf("verifies %v, want the skip's and the summary's", fake.verifyArgs)
	}
	for _, args := range append(fake.verifyArgs, fake.attestArgs) {
		line := strings.Join(args, " ")
		if strings.Count(line, "--retired-key") != 2 || !strings.Contains(line, "--retired-key "+retiredA) ||
			!strings.Contains(line, "--retired-key "+retiredB) {
			t.Errorf("%s: want each retired key once", line)
		}
	}
	if len(log.said) != 0 {
		t.Errorf("warned %q with a warden that takes them", log.said)
	}
}

// warden v0.49.0 takes --retired-key for tree and equivalent only: its
// opening names them, and nothing after the colon names the commit key. Its
// attest has no such flag. Neither use is given it, and each says so once.
func TestAWardenWithoutTheCommitKeyUseIsNotGivenTheRetiredKeys(t *testing.T) {
	_, box, sha := noteFixture(t)
	box.Git("notes", "--ref=warden", "add", "-m", "signed: the note", sha)
	note := box.Git("notes", "--ref=warden", "list", sha)
	fake := &wardenSummarising{help: map[string]string{"verify": retiredHelp, "attest": "  -key string\n    \tpinned keys\n"}}
	w := NewWarden(fake, "warden", []string{"trusted-key"})
	w.RetiredKeys = []string{retiredA}
	log := newWarnLog()
	w.Log = log

	for range 2 {
		w.Verify(t.Context(), box.Dir, sha, trusting)
		if _, err := w.SourceAttestation(t.Context(), box.Dir, sha, "refs/heads/main", note); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range append(fake.verifyArgs, fake.attestArgs) {
		if slices.Contains(args, "--retired-key") {
			t.Errorf("a warden without the use was given it: %v", args)
		}
	}
	if len(log.said) != 2 || !strings.Contains(log.said[0], "KILN_RETIRED_KEYS") || !strings.Contains(log.said[1], "KILN_RETIRED_KEYS") {
		t.Errorf("warned %q, want once for the commit key and once for the summary", log.said)
	}
}

// The opening alone never reads as the commit-key use, whatever it names;
// nor does a description that mentions the commit key some other way.
func TestOnlyTheCommitKeyPhraseReadsAsTheCommitKeyUse(t *testing.T) {
	for help, want := range map[string]bool{
		mainVerifyRetiredHelp: true,
		retiredHelp:           false,
		strings.Replace(mainVerifyRetiredHelp, "It applies to the commit key too", "It does not apply to the commit key", 1): false,
		"  -key string\n    \twith --proof-key commit: x\n":                                                                  false,
		strings.Replace(mainVerifyRetiredHelp, "with --proof-key tree or equivalent:", "with --proof-key commit:", 1):        true,
	} {
		if got := verifyTakesRetiredForCommit(help); got != want {
			t.Errorf("verifyTakesRetiredForCommit(%.80q…) = %v, want %v", help, got, want)
		}
	}
	if !attestTakesRetired(mainAttestRetiredHelp) || attestTakesRetired("  -key string\n    \tpinned keys\n") {
		t.Error("attest's use read wrong")
	}
}

// Without retired keys nothing is asked of warden's help: the commit key's
// verify is exactly as before.
func TestNoRetiredKeysAskNoHelp(t *testing.T) {
	fake := execx.NewFake()
	NewWarden(fake, "warden", []string{"KEY1"}).Verify(t.Context(), "/repo", sha, trusting)
	for _, c := range fake.Calls() {
		if slices.Contains(c.Args, "-h") || slices.Contains(c.Args, "--retired-key") {
			t.Errorf("asked %s with no retired keys", c)
		}
	}
}
