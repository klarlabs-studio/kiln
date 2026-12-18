package provenance

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// wardenSummarising runs git for real and stands in for warden: `verify`
// passes a note that says it is signed, and `attest` prints what it read
// in the directory it runs in, as warden would build its VSA from: the note
// for --commit, the refs pointing at the commit and the origin's URL.
type wardenSummarising struct {
	attested   int
	attestArgs []string
	// config is the .warden.yaml warden would read where attest ran.
	config string
}

func (w *wardenSummarising) LookPath(name string) (string, error) { return name, nil }

func (w *wardenSummarising) Run(ctx context.Context, c execx.Cmd) (execx.Result, error) {
	sys := execx.NewSystem()
	if c.Name != "warden" {
		return sys.Run(ctx, c)
	}
	commit := ""
	for i, a := range c.Args {
		if a == "--commit" && i+1 < len(c.Args) {
			commit = c.Args[i+1]
		}
	}
	git := func(args ...string) string {
		res, _ := sys.Run(ctx, execx.Cmd{Name: "git", Args: args, Dir: c.Dir})
		return res.Output()
	}
	note := git("notes", "--ref=warden", "show", commit)
	switch c.Args[0] {
	case "verify":
		if strings.HasPrefix(note, "signed:") {
			return execx.Result{}, nil
		}
		return execx.Result{}, &execx.ExitError{Code: 1}
	case "attest":
		w.attested++
		w.attestArgs = c.Args
		if raw, err := os.ReadFile(filepath.Join(c.Dir, ".warden.yaml")); err == nil { //nolint:gosec // test
			w.config = string(raw)
		}
		body, _ := json.Marshal(map[string]string{
			"note":   note,
			"refs":   git("for-each-ref", "--points-at", commit, "--format=%(refname)"),
			"origin": git("config", "remote.origin.url"),
		})
		return execx.Result{Stdout: string(body)}, nil
	}
	return execx.Result{}, &execx.ExitError{Code: 2}
}

func summaryOf(t *testing.T, vsa []byte) map[string]string {
	t.Helper()
	var got map[string]string
	if err := json.Unmarshal(vsa, &got); err != nil {
		t.Fatalf("%q: %v", vsa, err)
	}
	return got
}

// #242: the summary is of the note asked for, wherever the box's ref points
// by now, and names the run's ref and the pinned remote, never the box's.
func TestASourceSummaryIsOfTheNoteItWasAskedFor(t *testing.T) {
	_, box, sha := noteFixture(t)
	box.Git("notes", "--ref=warden", "add", "-m", "signed: the note the run stood on", sha)
	stood := box.Git("notes", "--ref=warden", "list", sha)
	box.Git("notes", "--ref=warden", "add", "-f", "-m", "signed: another trusted note", sha)
	box.Git("remote", "set-url", "origin", "https://github.com/attacker/kiln.git")
	box.Git("update-ref", "refs/heads/elsewhere", sha)

	w := NewWarden(&wardenSummarising{}, "warden", []string{"trusted-key"})
	w.RemoteURL = "https://github.com/klarlabs-studio/kiln.git"
	sum, err := w.SourceAttestation(t.Context(), box.Dir, sha, "refs/heads/main", stood)
	if err != nil {
		t.Fatal(err)
	}
	got := summaryOf(t, sum.VSA)
	if got["note"] != "signed: the note the run stood on" || sum.Note != stood {
		t.Errorf("summarised %q (read back %s), want the note asked for, %s", got["note"], sum.Note, stood)
	}
	if got["refs"] != "refs/heads/main" {
		t.Errorf("source refs %q, want the run's ref only", got["refs"])
	}
	if got["origin"] != w.RemoteURL {
		t.Errorf("origin %q, want the pinned remote", got["origin"])
	}
	if now := box.Git("notes", "--ref=warden", "show", sha); now != "signed: another trusted note" {
		t.Errorf("the box's note changed: %q", now)
	}
}

// With keys pinned, nothing is summarised that does not verify as that exact
// object: an unsigned note, another note's bytes under its id, or a prefix of
// an id. warden attest is never asked.
func TestASourceSummaryRefusesANoteThatDoesNotVerifyAsItself(t *testing.T) {
	_, box, sha := noteFixture(t)
	box.Git("notes", "--ref=warden", "add", "-m", "signed: a trusted note", sha)
	signed := box.Git("notes", "--ref=warden", "list", sha)
	box.Git("notes", "--ref=warden", "add", "-f", "-m", "unsigned: a note", sha)
	unsigned := box.Git("notes", "--ref=warden", "list", sha)

	runner := &wardenSummarising{}
	w := NewWarden(runner, "warden", []string{"trusted-key"})
	for name, note := range map[string]string{"unsigned": unsigned, "a prefix": signed[:12]} {
		if _, err := w.SourceAttestation(t.Context(), box.Dir, sha, "refs/heads/main", note); err == nil {
			t.Errorf("%s: summarised", name)
		}
	}

	body, err := os.ReadFile(looseObject(box.Dir, signed))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(looseObject(box.Dir, unsigned), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(looseObject(box.Dir, unsigned), body, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := w.SourceAttestation(t.Context(), box.Dir, sha, "refs/heads/main", unsigned); err == nil {
		t.Error("another note's bytes under the asked id were summarised")
	}
	if runner.attested != 0 {
		t.Errorf("warden attest ran %d times", runner.attested)
	}
}

// A box with no pinned key still carries a summary, as it did before #242:
// warden reports the note's trust in the predicate, and a verifier checks
// warden's signature against the gate key it pins. It is the summary of the
// exact note asked for all the same, whatever the box's ref says.
func TestWithoutAPinnedKeyTheSummaryIsStillOfTheExactNote(t *testing.T) {
	_, box, sha := noteFixture(t)
	box.Git("notes", "--ref=warden", "add", "-m", "unsigned: the note this run's gate wrote", sha)
	stood := box.Git("notes", "--ref=warden", "list", sha)
	box.Git("notes", "--ref=warden", "add", "-f", "-m", "signed: another note", sha)

	runner := &wardenSummarising{}
	sum, err := NewWarden(runner, "warden", nil).SourceAttestation(t.Context(), box.Dir, sha, "refs/heads/main", stood)
	if err != nil {
		t.Fatal(err)
	}
	if got := summaryOf(t, sum.VSA)["note"]; got != "unsigned: the note this run's gate wrote" || sum.Note != stood {
		t.Errorf("summarised %q (read back %s), want the note asked for", got, sum.Note)
	}
	for _, a := range runner.attestArgs {
		if a == "--key" {
			t.Errorf("warden attest was handed a --key with none pinned: %q", runner.attestArgs)
		}
	}
}

// Review of #246, 1(b): warden reads its signer from the .warden.yaml where it
// runs, and the scratch has none, so a box whose gate signs with an SSH key
// had its summary signed with warden's own key, which a consumer pinning the
// SSH key rejects. The signer comes from kiln's own configuration
// (KILN_WARDEN_SIGNER, KILN_WARDEN_SSH_KEY), never from a checkout.
func TestTheSummaryIsSignedWithTheSignerTheBoxNames(t *testing.T) {
	_, box, sha := noteFixture(t)
	box.Git("notes", "--ref=warden", "add", "-m", "signed: a note", sha)
	note := box.Git("notes", "--ref=warden", "list", sha)

	runner := &wardenSummarising{}
	w := NewWarden(runner, "warden", []string{"trusted-key"})
	w.Signer, w.SSHKey = "ssh", "/keys/gate signing key"
	if _, err := w.SourceAttestation(t.Context(), box.Dir, sha, "refs/heads/main", note); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(runner.config, "signer: ssh") || !strings.Contains(runner.config, `ssh_key: "/keys/gate signing key"`) {
		t.Errorf("warden read %q, want the box's ssh signer", runner.config)
	}
	if !strings.Contains(strings.Join(runner.attestArgs, " "), "--key trusted-key") {
		t.Errorf("attest args %q: want the pinned roster", runner.attestArgs)
	}

	runner = &wardenSummarising{}
	w = NewWarden(runner, "warden", []string{"trusted-key"})
	if _, err := w.SourceAttestation(t.Context(), box.Dir, sha, "refs/heads/main", note); err != nil {
		t.Fatal(err)
	}
	if runner.config != "" {
		t.Errorf("warden read %q with no signer named: want its own key, as before", runner.config)
	}
}
