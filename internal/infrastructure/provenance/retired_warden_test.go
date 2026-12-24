package provenance

import (
	"errors"
	"os"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/attest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/prove"
	"go.klarlabs.de/kiln/internal/infrastructure/runnerid"
)

// TestRetiredKeysWithARealWarden pins what kiln relies on in a real warden
// with --retired-key (v0.49.0, warden#502): its verify help offers the flag
// for both proof keys in the form kiln's check reads, and a verify carrying
// it, as kiln builds it, is not refused as a usage error. That a retired
// key's proof is then lent within its bound is warden's to test (#502).
//
// Opt-in: KILN_TEST_WARDEN names a warden v0.49.0 or later. Unset, it skips.
func TestRetiredKeysWithARealWarden(t *testing.T) {
	bin := os.Getenv("KILN_TEST_WARDEN")
	if bin == "" {
		t.Skip("KILN_TEST_WARDEN is not set")
	}
	t.Setenv("WARDEN_CONFIG_DIR", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	sys := execx.NewSystem()

	repo := gittest.New(t)
	repo.Write(".warden.yaml", treeGate)
	head := repo.Commit("base", "README.md", "base\n")

	tree := NewTree(sys, bin, []string{"SHA256:trusted"}, runnerid.Identity{}, nil)
	help := tree.usage(t.Context())
	for _, key := range []string{"tree", "equivalent"} {
		if !serves(help, "retired-key", key) {
			t.Fatalf("kiln does not read %s's help as offering --retired-key for the %s key:\n%s", bin, key, help)
		}
	}

	retired := "SHA256:retired@" + head
	tree.RetiredKeys = []string{retired}
	tree.basis = (&fixedBasis{b: Basis{Anchor: head}}).of
	tree.Warn = func(msg string) { t.Errorf("warned with a warden that takes the flag: %s", msg) }
	got := tree.Verify(t.Context(), repo.Dir, head, "kiln-runner-v1:sha256:x", nil, "", "origin", "main", "")
	for _, refusal := range []string{"flag provided but not defined", "retired-key", "usage"} {
		if strings.Contains(got.Reason, refusal) {
			t.Errorf("warden refused the verify kiln built (%q): %s", refusal, got.Reason)
		}
	}
}

// TestCommitKeyRetiredKeysWithARealWarden pins what kiln relies on in a real
// warden with warden#510: its verify help offers --retired-key for the commit
// key in the words kiln reads, its attest help offers the flag, and the
// commit key's verify as kiln builds it is not refused as a usage error
// (#330). Opt-in, KILN_TEST_WARDEN; a warden without #510 skips, saying so.
func TestCommitKeyRetiredKeysWithARealWarden(t *testing.T) {
	bin := os.Getenv("KILN_TEST_WARDEN")
	if bin == "" {
		t.Skip("KILN_TEST_WARDEN is not set")
	}
	t.Setenv("WARDEN_CONFIG_DIR", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	rec := &verifyRecorder{Runner: execx.NewSystem()}
	if !TakesRetiredForCommitKey(t.Context(), rec, bin) {
		t.Skipf("%s verify does not take --retired-key for the commit key: it predates warden#510", bin)
	}
	w := NewWarden(rec, bin, []string{"SHA256:trusted"})
	if !attestTakesRetired(w.helpFor(t.Context(), "attest")) {
		t.Errorf("kiln does not read %s attest's help as offering --retired-key", bin)
	}

	repo := gittest.New(t)
	repo.Write(".warden.yaml", treeGate)
	head := repo.Commit("base", "README.md", "base\n")
	w.RetiredKeys = []string{"SHA256:retired@" + head}
	w.Log = newWarnLog()
	if got := w.Verify(t.Context(), repo.Dir, head, trusting); got.Skip() {
		t.Errorf("a commit with no note was skipped: %+v", got)
	}
	said := rec.last
	if !strings.Contains(said.args, "--retired-key SHA256:retired@"+head) {
		t.Fatalf("the verify kiln ran carried no retired key: %s", said.args)
	}
	for _, refusal := range []string{"flag provided but not defined", "unknown flag", "usage:"} {
		if strings.Contains(said.output, refusal) {
			t.Errorf("warden refused the verify kiln built (%q):\n%s", refusal, said.output)
		}
	}
}

// TestARetiredKeysBoundWithARealWarden is the outcome table of the #334
// review, against a real warden with warden#510: commits a before b gated
// with a key that is then retired, another key trusted, and the retired
// key pinned with last_signed at a, at b, at a later c, or not pinned. The
// three places kiln asks agree, for each commit: Verify (the commit key's
// skip), VerifyNote (the exact note, in kiln's scratch) and
// SourceAttestation (the summary, accepted only as a trusted one: warden
// signs a summary without the retired key too, but not as trusted).
// Accepted at or before the bound, refused after it and without the pin.
//
// Opt-in: KILN_TEST_WARDEN names a warden with warden#510 (after v0.49.0);
// an older one skips, saying so.
func TestARetiredKeysBoundWithARealWarden(t *testing.T) {
	bin := os.Getenv("KILN_TEST_WARDEN")
	if bin == "" {
		t.Skip("KILN_TEST_WARDEN is not set")
	}
	t.Setenv("WARDEN_CONFIG_DIR", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	sys := execx.NewSystem()
	if !TakesRetiredForCommitKey(t.Context(), sys, bin) {
		t.Skipf("%s verify does not take --retired-key for the commit key: it predates warden#510", bin)
	}

	origin := gittest.New(t)
	origin.Write(".warden.yaml", treeGate)
	origin.Commit("base", "README.md", "base\n")
	box := origin.Clone(t)
	prover := prove.NewWarden(sys, bin, "nox")
	gate := func(sha string) string {
		t.Helper()
		err := prover.Prove(t.Context(), ports.ProveRequest{RepoDir: box.Dir, SHA: sha, Policy: trusting})
		if err != nil && !errors.Is(err, ports.ErrGatePassedUnpublished) {
			t.Fatalf("gate %s: %v", sha[:7], err)
		}
		note, _, _ := strings.Cut(box.Git("notes", "--ref", "warden", "list", sha), "\n")
		if !isFullSHA(strings.TrimSpace(note)) {
			t.Fatalf("gate %s wrote no note: %q", sha[:7], note)
		}
		return strings.TrimSpace(note)
	}
	a := box.Commit("a", "a.txt", "a\n")
	noteA := gate(a)
	b := box.Commit("b", "b.txt", "b\n")
	noteB := gate(b)
	retired := fingerprint(t, bin)
	c := box.Commit("c", "c.txt", "c\n") // later, never gated

	// The key is retired: another one is trusted, and signs the summary.
	t.Setenv("WARDEN_CONFIG_DIR", t.TempDir())
	current := fingerprint(t, bin)
	if current == retired {
		t.Fatal("fixture: the second config directory has the same key")
	}

	commits := []struct {
		name, sha, note string
	}{{"a", a, noteA}, {"b", b, noteB}}
	for _, bound := range []struct {
		name, sha string
		accepts   map[string]bool
	}{
		{"last_signed a", a, map[string]bool{"a": true, "b": false}},
		{"last_signed b", b, map[string]bool{"a": true, "b": true}},
		{"last_signed c, later", c, map[string]bool{"a": true, "b": true}},
		{"not pinned", "", map[string]bool{"a": false, "b": false}},
	} {
		t.Run(bound.name, func(t *testing.T) {
			w := NewWarden(sys, bin, []string{current})
			if bound.sha != "" {
				w.RetiredKeys = []string{retired + "@" + bound.sha}
			}
			for _, commit := range commits {
				want := bound.accepts[commit.name]
				verify := w.Verify(t.Context(), box.Dir, commit.sha, trusting)
				note := w.VerifyNote(t.Context(), box.Dir, commit.sha, commit.note, trusting)
				summary, summaryErr := w.SourceAttestation(t.Context(), box.Dir, commit.sha, "refs/heads/main", commit.note)
				trusted := summaryErr == nil && trustedSummary(t, summary.VSA)
				if verify.Skip() != want || note.Skip() != want || trusted != want {
					t.Errorf("commit %s: Verify %v (%s), VerifyNote %v (%s), SourceAttestation trusted %v (%v); want all %v",
						commit.name, verify.Skip(), verify.Reason, note.Skip(), note.Reason, trusted, summaryErr, want)
				}
			}
		})
	}
}

// trustedSummary says whether warden's signed summary passed with the
// trusted level: a note the trusted or a bound retired key signed.
func trustedSummary(t *testing.T, vsa []byte) bool {
	t.Helper()
	_, stmt, err := attest.ParseEnvelope(vsa)
	if err != nil {
		t.Errorf("the summary does not parse: %v", err)
		return false
	}
	if stmt.Predicate.VerificationResult != "PASSED" {
		return false
	}
	for _, level := range stmt.Predicate.VerifiedLevels {
		if level == "WARDEN_SOURCE_TRUSTED" {
			return true
		}
	}
	return false
}
