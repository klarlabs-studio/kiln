package provenance

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// wardenSummarising runs git for real and stands in for warden: `verify`
// passes a note that says it is signed, and `attest` prints what it read
// in the directory it runs in, as warden would build its VSA from: the note
// for --commit, the refs pointing at the commit and the origin's URL.
type wardenSummarising struct {
	attested   int
	attestArgs []string
	// config is the .warden.yaml warden would read where attest ran, and
	// verified where verify did.
	config, verified string
	// keyID, when set, is the key the summary is signed with: attest then
	// prints a DSSE envelope's signatures.
	keyID string
	// plant, when set, runs where git init made the scratch, before kiln
	// writes anything there: the #237 race.
	plant func(dir string)
	// attestFails, when set, makes warden attest exit non-zero, as it does
	// when it cannot sign (an encrypted key with no agent).
	attestFails bool
	// attestPrints, when set, is all warden attest prints.
	attestPrints *string
	// help is what `warden <sub> -h` prints, by subcommand (#330); and
	// verifyArgs every verify's arguments.
	help       map[string]string
	verifyArgs [][]string
}

func (w *wardenSummarising) LookPath(name string) (string, error) { return name, nil }

func (w *wardenSummarising) Run(ctx context.Context, c execx.Cmd) (execx.Result, error) {
	sys := execx.NewSystem()
	if c.Name != "warden" {
		res, err := sys.Run(ctx, c)
		if w.plant != nil && len(c.Args) > 0 && c.Args[0] == "init" {
			w.plant(c.Dir)
		}
		return res, err
	}
	if len(c.Args) > 1 && c.Args[1] == "-h" {
		return execx.Result{Stderr: w.help[c.Args[0]]}, &execx.ExitError{Code: 2}
	}
	if c.Args[0] == "verify" {
		w.verifyArgs = append(w.verifyArgs, c.Args)
	}
	readConfig := func() string {
		raw, _ := os.ReadFile(filepath.Join(c.Dir, ".warden.yaml")) //nolint:gosec // test
		return string(raw)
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
		w.verified = readConfig()
		if strings.HasPrefix(note, "signed:") {
			return execx.Result{}, nil
		}
		return execx.Result{}, &execx.ExitError{Code: 1}
	case "attest":
		w.attested++
		w.attestArgs = c.Args
		w.config = readConfig()
		if w.attestFails {
			// As execx reports it: the output in the result and in the error.
			said := "ssh signing: incorrect passphrase supplied to decrypt private key"
			return execx.Result{Stderr: said}, &execx.ExitError{Cmd: c.String(), Code: 1, Stderr: said, Combined: said}
		}
		if w.attestPrints != nil {
			return execx.Result{Stdout: *w.attestPrints}, nil
		}
		summary := map[string]any{
			"note":   note,
			"refs":   git("for-each-ref", "--points-at", commit, "--format=%(refname)"),
			"origin": git("config", "remote.origin.url"),
		}
		if w.keyID != "" {
			summary["signatures"] = []map[string]string{{"keyid": w.keyID, "sig": "c2ln"}}
		}
		body, _ := json.Marshal(summary)
		return execx.Result{Stdout: string(body)}, nil
	}
	return execx.Result{}, &execx.ExitError{Code: 2}
}

func summaryOf(t *testing.T, vsa []byte) map[string]string {
	t.Helper()
	var raw map[string]any
	if err := json.Unmarshal(vsa, &raw); err != nil {
		t.Fatalf("%q: %v", vsa, err)
	}
	got := map[string]string{}
	for k, v := range raw {
		if s, ok := v.(string); ok {
			got[k] = s
		}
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
	key, fp := sshKey(t, "gate signing key")

	runner := &wardenSummarising{keyID: fp}
	w := NewWarden(runner, "warden", []string{"trusted-key"})
	w.Signer, w.SSHKey = "ssh", key
	if _, err := w.SourceAttestation(t.Context(), box.Dir, sha, "refs/heads/main", note); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(runner.config, "signer: ssh") || !strings.Contains(runner.config, "ssh_key: "+strconv.Quote(key)) {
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
	if !strings.Contains(runner.config, "signer: local") || strings.Contains(runner.config, "ssh") {
		t.Errorf("warden read %q with no signer named: want its own key, as before", runner.config)
	}
}

// Review of #246, N1: warden signs with its own key, silently, when it
// cannot use the SSH key it is named. A summary signed by any key but the
// box's, or made while the key cannot be used, is refused as
// ports.ErrSummarySigner, which fails the publish.
func TestASummaryNotSignedByTheBoxsSSHKeyIsRefused(t *testing.T) {
	_, box, sha := noteFixture(t)
	box.Git("notes", "--ref=warden", "add", "-m", "signed: a note", sha)
	note := box.Git("notes", "--ref=warden", "list", sha)
	key, _ := sshKey(t, "gate")

	for name, keyID := range map[string]string{"warden's own key": "a1b2c3d4e5f60718", "no signature": ""} {
		w := NewWarden(&wardenSummarising{keyID: keyID}, "warden", []string{"trusted-key"})
		w.Signer, w.SSHKey = "ssh", key
		if _, err := w.SourceAttestation(t.Context(), box.Dir, sha, "refs/heads/main", note); !errors.Is(err, ports.ErrSummarySigner) {
			t.Errorf("%s: %v, want ErrSummarySigner", name, err)
		}
	}

	if err := os.Remove(key + ".pub"); err != nil {
		t.Fatal(err)
	}
	runner := &wardenSummarising{}
	w := NewWarden(runner, "warden", []string{"trusted-key"})
	w.Signer, w.SSHKey = "ssh", key
	if _, err := w.SourceAttestation(t.Context(), box.Dir, sha, "refs/heads/main", note); !errors.Is(err, ports.ErrSummarySigner) {
		t.Errorf("with no .pub beside the key: %v, want ErrSummarySigner", err)
	}
	if runner.attested != 0 {
		t.Errorf("warden attest ran %d times with a key it would not sign with", runner.attested)
	}
}

// Review of #246, N2: the scratch's .warden.yaml is always kiln's. A file, or
// a link, put there before kiln writes it (#237) names warden no signer and
// no roster, for the summary or for the verify before it, and a link is never
// written through.
func TestNothingPlantedInTheScratchNamesWardenASignerOrARoster(t *testing.T) {
	_, box, sha := noteFixture(t)
	box.Git("notes", "--ref=warden", "add", "-m", "signed: a note", sha)
	note := box.Git("notes", "--ref=warden", "list", sha)
	planted := "signing:\n  signer: ssh\n  ssh_key: /attacker/key\ntrusted_keys: [0123456789abcdef]\n"
	outside := filepath.Join(t.TempDir(), "elsewhere.yaml")

	for name, plant := range map[string]func(dir string){
		"a file": func(dir string) {
			_ = os.WriteFile(filepath.Join(dir, ".warden.yaml"), []byte(planted), 0o600)
		},
		"a link": func(dir string) {
			_ = os.WriteFile(outside, []byte(planted), 0o600)
			_ = os.Symlink(outside, filepath.Join(dir, ".warden.yaml"))
		},
	} {
		runner := &wardenSummarising{plant: plant}
		w := NewWarden(runner, "warden", []string{"trusted-key"})
		if _, err := w.SourceAttestation(t.Context(), box.Dir, sha, "refs/heads/main", note); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for what, cfg := range map[string]string{"attest": runner.config, "verify": runner.verified} {
			if strings.Contains(cfg, "attacker") || strings.Contains(cfg, "0123456789abcdef") || !strings.Contains(cfg, "signer: local") {
				t.Errorf("%s: warden's %s read %q, want kiln's config", name, what, cfg)
			}
		}
		if raw, _ := os.ReadFile(outside); name == "a link" && string(raw) != planted { //nolint:gosec // test
			t.Errorf("wrote through the link: %q", raw)
		}
	}
}

// sshKey writes an SSH signing key and its .pub, named name, and returns its
// path and the fingerprint warden names it by.
func sshKey(t *testing.T, name string) (path, fingerprint string) {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte("private\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".pub", ssh.MarshalAuthorizedKey(key), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, ssh.FingerprintSHA256(key)
}

// Review of #246 (follow-up): with an SSH signer named, a warden attest that
// fails, or prints nothing, is no summary the box's key made: it fails the
// publish (ErrSummarySigner) like a summary by another key, rather than the
// artifact shipping without one. With warden's own key, it is still
// "nothing to attach".
func TestAnSSHBoxWhoseAttestFailsFailsThePublish(t *testing.T) {
	_, box, sha := noteFixture(t)
	box.Git("notes", "--ref=warden", "add", "-m", "signed: a note", sha)
	note := box.Git("notes", "--ref=warden", "list", sha)
	key, _ := sshKey(t, "gate")
	empty := ""

	for name, runner := range map[string]*wardenSummarising{
		"attest exits non-zero": {attestFails: true},
		"attest prints nothing": {attestPrints: &empty},
	} {
		w := NewWarden(runner, "warden", []string{"trusted-key"})
		w.Signer, w.SSHKey = "ssh", key
		if _, err := w.SourceAttestation(t.Context(), box.Dir, sha, "refs/heads/main", note); !errors.Is(err, ports.ErrSummarySigner) {
			t.Errorf("ssh, %s: %v, want ErrSummarySigner", name, err)
		}

		runner.attested = 0
		w = NewWarden(runner, "warden", []string{"trusted-key"})
		_, err := w.SourceAttestation(t.Context(), box.Dir, sha, "refs/heads/main", note)
		if err == nil || errors.Is(err, ports.ErrSummarySigner) {
			t.Errorf("local, %s: %v, want an error that is not ErrSummarySigner", name, err)
		}
	}
}
